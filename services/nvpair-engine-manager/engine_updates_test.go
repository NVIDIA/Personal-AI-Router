// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func restartUpdateFixture(t *testing.T, seed *Executor) *Executor {
	t.Helper()
	restarted := NewExecutor(seed.reg, NewReporter(nil), nil, seed.baseDir)
	t.Cleanup(restarted.StopAll)
	return restarted
}

func TestDismissUpdateNotice_AcknowledgesOnlyTheCurrentReleaseAcrossRestarts(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	offer, err := e.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	require.NotNil(t, offer)
	require.NoError(t, e.desired.set("ollama", true))
	var changes []EngineStatus
	e.emit = func(method string, data any) {
		if method == "engine:state-changed" {
			changes = append(changes, data.(EngineStatus))
		}
	}
	require.ErrorIs(t, e.DismissUpdateNotice("ollama", "0.9.0"), errUpdateOfferChanged)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- e.DismissUpdateNotice("ollama", offer.LatestVersion) }()
	}
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	require.Len(t, changes, 1)
	assert.True(t, changes[0].UpdateNoticeDismissed)
	assert.True(t, changes[0].Enabled)
	assert.Equal(t, offer, changes[0].Update)

	restarted := restartUpdateFixture(t, e)
	restarted.client = e.client
	_, err = restarted.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.True(t, status.UpdateNoticeDismissed)
	require.Equal(t, offer, status.Update)

	st, err := restarted.state("ollama")
	require.NoError(t, err)
	newer := *offer
	newer.LatestVersion = "1.2.0"
	restarted.recordUpdate("ollama", st, st.updateCheckGen, st.installGen, &newer, nil)
	require.ErrorIs(t, restarted.DismissUpdateNotice("ollama", offer.LatestVersion), errUpdateOfferChanged)
	status, err = restarted.Status("ollama")
	require.NoError(t, err)
	assert.Equal(t, &newer, status.Update)
	assert.False(t, status.UpdateNoticeDismissed)
}

func TestDismissUpdateNotice_KeepsTheNoticeWhenPersistenceFails(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	offer, err := e.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	require.NotNil(t, offer)
	e.desired.path = t.TempDir() // A directory cannot hold the JSON file.
	changes := e.nextUpdateNoticeChange()
	require.Error(t, e.DismissUpdateNotice("ollama", offer.LatestVersion))
	select {
	case <-changes:
		t.Fatal("a failed save signaled connected peers")
	default:
	}
	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.False(t, status.UpdateNoticeDismissed)
	assert.Equal(t, offer, status.Update)
}

// Leave the previous installation at the backup path and a newer owned
// candidate at the canonical path, as they appear after promotion.
func promotedOllamaFixture(t *testing.T) (*Executor, string) {
	t.Helper()
	seed, installed := ollamaUpdateFixture(t, "1.1.0", false)
	dir := filepath.Dir(installed)
	require.NoError(t, renameEngineDirectory(dir, dir+".update-backup"))
	require.NoError(t, writeInstallMarker(dir, "ollama"))
	copyFile(t, fakeEngineBin, installed)
	require.NoError(t, os.WriteFile(installed+".version", []byte("1.1.0"), 0o600))
	return seed, installed
}

func requireOllamaVersion(t *testing.T, installed, expected string) {
	t.Helper()
	version, err := ollamaBinaryVersion(t.Context(), installed)
	require.NoError(t, err)
	require.Equal(t, expected, version)
}

func recordUnconfirmedPromotion(t *testing.T, installed string, port int) {
	t.Helper()
	pending := filepath.Join(filepath.Dir(installed), pendingEngineUpdate)
	require.NoError(t, os.WriteFile(pending, []byte(strconv.Itoa(port)), 0o600))
}

func TestRestoreEnabled_RestartsPreviousEngineWhenPromotionWasInterruptedBetweenRenames(t *testing.T) {
	seed, installed := ollamaUpdateFixture(t, "1.1.0", false)
	require.NoError(t, seed.setDesiredEnabled("ollama", true))
	dir := filepath.Dir(installed)
	require.NoError(t, renameEngineDirectory(dir, dir+".update-backup"))
	restarted := restartUpdateFixture(t, seed)

	require.NoError(t, restarted.RestoreEnabled(t.Context()))

	requireOllamaVersion(t, installed, "1.0.0")
	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.True(t, status.Healthy)
}

func TestRestoreEnabled_RestartsPreviousEngineAfterUnconfirmedPromotion(t *testing.T) {
	seed, installed := promotedOllamaFixture(t)
	require.NoError(t, seed.setDesiredEnabled("ollama", true))
	port, err := freePort()
	require.NoError(t, err)
	recordUnconfirmedPromotion(t, installed, port)
	require.NoError(t, os.WriteFile(installed+".fail-start", nil, 0o600))
	requireOllamaVersion(t, installed, "1.1.0")
	restarted := restartUpdateFixture(t, seed)

	require.NoError(t, restarted.RestoreEnabled(t.Context()))

	requireOllamaVersion(t, installed, "1.0.0")
	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.True(t, status.Healthy)
}

func TestRestoreEnabled_KeepsConfirmedReleaseWithLeftoverBackup(t *testing.T) {
	seed, installed := promotedOllamaFixture(t)
	require.NoError(t, seed.setDesiredEnabled("ollama", true))
	restarted := restartUpdateFixture(t, seed)

	require.NoError(t, restarted.RestoreEnabled(t.Context()))

	requireOllamaVersion(t, installed, "1.1.0")
	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.True(t, status.Healthy)
}

func TestRestoreEnabled_LeavesEngineOffAfterInterruptedPromotion(t *testing.T) {
	seed, installed := promotedOllamaFixture(t)
	recordUnconfirmedPromotion(t, installed, 0)
	require.NoError(t, seed.setDesiredEnabled("ollama", false))
	startLog := filepath.Join(t.TempDir(), "launches")
	t.Setenv("FAKE_START_LOG", startLog)
	restarted := restartUpdateFixture(t, seed)

	require.NoError(t, restarted.RestoreEnabled(t.Context()))
	status, err := restarted.Status("ollama")

	require.NoError(t, err)
	assert.False(t, status.Enabled)
	assert.False(t, status.Running)
	assert.NoFileExists(t, startLog)
	requireOllamaVersion(t, installed, "1.0.0")
}

func waitForEngineStartupGate(t *testing.T, gate string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(gate + ".waiting")
		return err == nil
	}, 15*time.Second, 10*time.Millisecond, "engine never reached its readiness gate")
}

func TestRestoreEnabled_HonorsStopWhileRestartingRecoveredEngine(t *testing.T) {
	seed, installed := promotedOllamaFixture(t)
	port, err := freePort()
	require.NoError(t, err)
	recordUnconfirmedPromotion(t, installed, port)
	require.NoError(t, seed.setDesiredEnabled("ollama", true))
	gate := filepath.Join(t.TempDir(), "ready")
	t.Setenv("FAKE_START_GATE", gate)
	restarted := restartUpdateFixture(t, seed)
	result := make(chan error, 1)
	go func() { result <- restarted.RestoreEnabled(t.Context()) }()
	waitForEngineStartupGate(t, gate)

	require.NoError(t, restarted.Stop("ollama"))
	require.Error(t, <-result)
	require.NoError(t, restarted.RestoreEnabled(t.Context()))

	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.False(t, status.Enabled)
	assert.False(t, status.Running)
	requireOllamaVersion(t, installed, "1.0.0")
}

func TestUpdateEngine_ConfirmsPromotionAfterCandidateBecomesReady(t *testing.T) {
	e, installed := ollamaUpdateFixture(t, "1.1.0", false)
	require.NoError(t, e.Start(t.Context(), "ollama"))
	status, err := e.Status("ollama")
	require.NoError(t, err)
	gate := filepath.Join(t.TempDir(), "ready")
	t.Setenv("FAKE_START_GATE", gate)
	result := make(chan error, 1)
	go func() { result <- e.UpdateEngine(t.Context(), "ollama") }()
	waitForEngineStartupGate(t, gate)
	pending := filepath.Join(filepath.Dir(installed), pendingEngineUpdate)
	recordedPort, err := os.ReadFile(pending)
	assert.NoError(t, err)
	assert.Equal(t, strconv.Itoa(status.Port), string(recordedPort))

	require.NoError(t, os.WriteFile(gate, nil, 0o600))
	require.NoError(t, <-result)

	assert.NoFileExists(t, pending)
	requireOllamaVersion(t, installed, "1.1.0")
}

func TestUpdateRecovery_LeavesBothInstallationsInPlaceWhilePortIsOccupied(t *testing.T) {
	seed, installed := promotedOllamaFixture(t)
	dir := filepath.Dir(installed)
	previous := filepath.Join(dir+".update-backup", filepath.Base(installed))
	listener := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(listener.Close)
	recordUnconfirmedPromotion(t, installed, listener.Listener.Addr().(*net.TCPAddr).Port)
	restarted := restartUpdateFixture(t, seed)

	_, err := restarted.Status("ollama")

	require.NoError(t, err)
	requireOllamaVersion(t, installed, "1.1.0")
	requireOllamaVersion(t, previous, "1.0.0")
	listener.Close()
	require.NoError(t, restarted.Stop("ollama"))
	requireOllamaVersion(t, installed, "1.0.0")
	assert.NoDirExists(t, dir+".update-backup")
	status, err := restarted.Status("ollama")
	require.NoError(t, err)
	assert.False(t, status.Enabled)
	assert.False(t, status.Running)
}

func TestUpdateRecovery_PreservesBothInstallationsWhenRecoveryCannotVerifyThem(t *testing.T) {
	test := func(name string, invalidate func(*testing.T, string), wantError string) {
		t.Run(name, func(t *testing.T) {
			seed, installed := promotedOllamaFixture(t)
			dir := filepath.Dir(installed)
			recordUnconfirmedPromotion(t, installed, 0)
			invalidate(t, dir)
			restarted := restartUpdateFixture(t, seed)

			_, err := restarted.Status("ollama")

			require.ErrorContains(t, err, wantError)
			requireOllamaVersion(t, installed, "1.1.0")
			requireOllamaVersion(t, filepath.Join(dir+".update-backup", filepath.Base(installed)), "1.0.0")
		})
	}
	test("pending marker contains an invalid port", func(t *testing.T, dir string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, pendingEngineUpdate), []byte("bad"), 0o600))
	}, "invalid pending ollama update port")
	test("canonical installation is unowned", func(t *testing.T, dir string) {
		require.NoError(t, os.Remove(installMarkerPath(dir)))
	}, "no valid PAIR install marker for ollama")
}
