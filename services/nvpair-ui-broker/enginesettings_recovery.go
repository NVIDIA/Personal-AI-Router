// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	settings "nvpair-shared/enginesettings"
)

// Convert pending/failed full-command settings before replay, preserving the
// accepted arguments and proxy port. Component launch_args/launch_env need no
// migration because they have always stored only literal user overrides.
func (b *Broker) migrateSettingsArgumentsLocked(ctx context.Context, engine string, record *engineSettingsRecord) error {
	if record == nil || record.Snapshot.Format != "pair-launch-v1" {
		return nil
	}
	var preview settings.Preview
	if err := b.settingsWorkerCall(ctx, "engine:preview-launch", settings.Request{
		Engine: engine, Settings: record.Snapshot.Settings, Format: "pair-launch-v1",
	}, &preview); err != nil {
		return err
	}
	if len(preview.Errors) != 0 || preview.Conflict != nil {
		return fmt.Errorf("saved full-command settings could not be converted; existing settings were preserved")
	}
	previous := record.Snapshot
	record.Snapshot.Settings = preview.Settings
	record.Snapshot.Format = "pair-arguments-v1"
	record.Snapshot.Revision++
	if previous.AppliedRevision == previous.Revision {
		record.Snapshot.AppliedRevision = record.Snapshot.Revision
	}
	if err := b.saveEngineSettingsLocked(); err != nil {
		record.Snapshot = previous
		return err
	}
	return nil
}

func (b *Broker) explicitEngineSettings(engine string) (settings.Config, bool) {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	return b.explicitEngineSettingsLocked(engine)
}

func (b *Broker) explicitEngineSettingsLocked(engine string) (settings.Config, bool) {
	if err := b.loadEngineSettingsLocked(); err != nil {
		return settings.Config{}, false
	}
	if record := b.engineSettings[engine]; record != nil && record.Explicit {
		return record.Snapshot.Settings, true
	}
	return settings.Config{}, false
}

func (b *Broker) prepareExplicitEngineSettings(engine string) bool {
	b.engineConfigMu.Lock()
	loadErr := b.loadEngineSettingsLocked()
	config, ok, phase := settings.Config{}, false, ""
	var previous settings.Config
	var observed settings.Snapshot
	if record := b.engineSettings[engine]; record != nil && record.Explicit {
		config, ok, phase, previous = record.Snapshot.Settings, true, record.Snapshot.Phase, record.Previous
		observed = record.Snapshot
	}
	b.engineConfigMu.Unlock()
	if loadErr != nil {
		return true
	} // preserve component stores; recovery reports the journal error
	if !ok {
		return false
	}
	if phase == "failed" {
		pick := func(eff, prev, current int) int {
			if eff > 0 {
				return eff
			}
			if prev > 0 {
				return prev
			}
			return current
		}
		config.ProxyPort = pick(observed.EffectiveProxyPort, previous.ProxyPort, config.ProxyPort)
		config.ServerPort = pick(observed.EffectiveServerPort, previous.ServerPort, config.ServerPort)
	}
	profile, _ := engineProxyProfileFor(engine)
	state := b.engineProxy(profile)
	state.explicitSettings.Store(true)
	state.managedFacade.Store(false)
	state.backendPort.Store(int32(config.ServerPort))
	state.startupPort.Store(int32(config.ProxyPort))
	if engine == "ollama" {
		b.managedOllamaBackend.Store(0)
		b.syncCurrentEngineOllamaHostAliasReservation()
	}
	return true
}

// Legacy proxy stores did not distinguish user choices from automatic moves.
// Preserve a valid non-colliding saved choice as explicit on first upgrade.
// LM Studio's old 1235 default is excluded, matching its existing migration.
func (b *Broker) migrateLegacyEngineSettings() {
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if b.loadEngineSettingsLocked() != nil || b.getEngineMgr() == nil {
		return
	}
	journal, err := b.engineSettingsPath()
	if err != nil {
		return
	}
	for _, engine := range []string{"ollama", "lmstudio"} {
		name := "proxy-port.json"
		if engine == "lmstudio" {
			name = "lmstudio-proxy-port.json"
		}
		if b.engineSettings[engine] != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(journal), name))
		if err != nil {
			continue
		}
		var saved struct {
			Port int `json:"port"`
		}
		if json.Unmarshal(data, &saved) != nil || saved.Port < 1 || saved.Port > 65535 || (engine == "lmstudio" && saved.Port == 1235) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = b.settingsWorkerCall(ctx, "engine:status", map[string]string{"engine": engine}, nil)
		var launch settings.LaunchState
		err = b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch)
		if err != nil || !launch.Editable || launch.ServerPort == saved.Port {
			cancel()
			continue
		}
		config := settings.Config{ServerPort: launch.ServerPort, ProxyPort: saved.Port, LaunchText: launch.LaunchText}
		current := settings.Snapshot{Running: launch.Running, EffectiveServerPort: launch.EffectivePort}
		if proxy := b.settingsProxy(engine); proxy != nil {
			_, current.EffectiveProxyPort = proxy.Status(engine)
		}
		err = b.validateSettingsPortsLocked(ctx, engine, config, current, false)
		cancel()
		if err != nil {
			continue
		}
		b.engineSettings[engine] = &engineSettingsRecord{Explicit: true, Receipts: map[string]settingsReceipt{}, Snapshot: settings.Snapshot{NodeID: b.nodeID, Engine: engine, Revision: 1, AppliedRevision: 1, Epoch: b.engineSettingsEpoch, Phase: "idle", Settings: settings.Config{ServerPort: launch.ServerPort, ProxyPort: saved.Port, LaunchText: launch.LaunchText}}}
		if err := b.saveEngineSettingsLocked(); err != nil {
			delete(b.engineSettings, engine)
			b.engineSettingsError = err
			return
		}
	}
}

// Replay accepted operations before automatic engine startup. Component stores
// can be at any phase after a crash; configure revalidates and converges them
// under the same engine lock used by a live Apply, then records its outcome.
func (b *Broker) recoverEngineSettings() bool {
	// Same order a live Apply uses: the operation lock, then the journal lock
	// that runSettingsOperationLocked releases around the engine restart.
	b.settingsApplyMu.Lock()
	defer b.settingsApplyMu.Unlock()
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	if err := b.loadEngineSettingsLocked(); err != nil {
		slog.Error("engine settings recovery blocked", "err", err)
		return false
	}
	for engine, record := range b.engineSettings {
		if record.Snapshot.Phase != "applying" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), settings.OperationBudget)
		_ = b.runSettingsOperationLocked(ctx, engine, record)
		cancel()
	}
	return true
}

// Legacy lifecycle/port RPCs share the node lock. Reconcile their component
// changes into the same revision stream before allowing another Apply.
func (b *Broker) reconcileLegacySettingsLocked() {
	if !b.engineSettingsLoaded || b.engineSettingsError != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// One predicate with the 2 s refresh, so the adopted-instance pointer in
	// Snapshot is compared the same way at both sites.
	names := slices.Collect(maps.Keys(b.engineSettings))
	if b.settingsChangedLocked(ctx, names) {
		b.publishSettingsLocked()
	}
}
