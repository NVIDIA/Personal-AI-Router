// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	settings "nvpair-shared/enginesettings"
)

// externalInstance reports what the engine's own runtime state says about
// the instance PAIR adopted at port: the ready file that nominated it and,
// through the manifest's instance_info, the engine's launch config linked to
// it by name. Settings display only - nothing here is ever applied, started
// or stopped. Returns nil when the engine declares no instance_info, no live
// ready file matches the port, or the linked config cannot be read.
func (e *Executor) externalInstance(st *engineState, port int) *settings.ExternalInstance {
	st.mu.Lock()
	apf := st.plat.Runtime.AdoptPortFiles
	st.mu.Unlock()
	if apf == nil || apf.InstanceInfo == nil || port < 1 {
		return nil
	}
	ii := apf.InstanceInfo
	portField := apf.PortField
	if portField == "" {
		portField = "port"
	}
	for _, g := range apf.Globs {
		expanded, ok := expandProbeGlob(g)
		if !ok {
			continue
		}
		matches, err := filepath.Glob(expanded)
		if err != nil {
			continue
		}
		for _, path := range matches {
			doc := readJSONDoc(path)
			if doc == nil || intField(doc, portField) != port {
				continue
			}
			// A stale ready file for a dead instance must not describe the
			// live port; the same check discovery would want if it re-probed.
			// pidAlive is the platform's own probe: the signal-0 trick this used
			// to call is not implemented on Windows, where it reported every
			// process dead and so dropped every external instance there.
			if pid := intField(doc, "pid"); pid > 0 && !pidAlive(pid) {
				continue
			}
			info := &settings.ExternalInstance{
				Port:      port,
				Host:      stringField(doc, "bound_host"),
				Model:     stringField(doc, "model_id"),
				ReadyFile: path,
			}
			base := strings.TrimSuffix(filepath.Base(path), ".ready.json")
			base = strings.TrimPrefix(base, ii.StripPrefix)
			preset := stripTrailingHexToken(base)
			if preset == "" {
				slog.Debug("ready file names an instance no launch config can be found for",
					"path", path, "instance", base)
				continue
			}
			info.Preset = preset
			cfg, configPath := launchConfig(ii, preset)
			if cfg == nil {
				// The engine was started by its own app, not a Terminal launch,
				// so no run config exists - or it lives somewhere the manifest
				// did not name. Either way the instance stays hidden in
				// Settings, so say which candidates were tried.
				slog.Debug("running instance has no readable launch config",
					"instance", preset, "tried", strings.Join(ii.ConfigDirs, " "))
				continue
			}
			info.ConfigFile = configPath
			if h := stringField(cfg, "host"); h != "" {
				info.Host = h
			}
			argsField := ii.ArgsField
			if argsField == "" {
				argsField = "args"
			}
			info.Args = stringSlice(cfg, argsField)
			if mf := ii.ModelField; mf != "" {
				if m := stringField(cfg, mf); m != "" {
					info.Model = m
				}
			}
			return info
		}
	}
	return nil
}

// launchConfig finds the engine's own run config for one instance, trying each
// directory the manifest names, and returns it with the path it came from.
// Returns nil when none of them hold a readable file.
func launchConfig(ii *InstanceInfo, preset string) (map[string]any, string) {
	for _, dir := range ii.ConfigDirs {
		candidate := filepath.Join(expandPath(dir), preset+".json")
		if cfg := readJSONDoc(candidate); cfg != nil {
			return cfg, candidate
		}
	}
	return nil, ""
}

func readJSONDoc(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		// A file that is simply not there is a normal answer here (the engine
		// was started without a run config, or its marker was cleaned up);
		// anything else means PAIR could not look, which is worth a line.
		if !os.IsNotExist(err) {
			slog.Debug("engine state file could not be read", "path", path, "err", err)
		}
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Debug("engine state file is not readable JSON", "path", path, "err", err)
		return nil
	}
	return doc
}

func intField(doc map[string]any, field string) int {
	if field == "" {
		return 0
	}
	v, ok := doc[field].(float64)
	if !ok {
		return 0
	}
	return int(v)
}

func stringField(doc map[string]any, field string) string {
	if field == "" {
		return ""
	}
	s, _ := doc[field].(string)
	return s
}

func stringSlice(doc map[string]any, field string) []string {
	if field == "" {
		return nil
	}
	list, ok := doc[field].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// stripTrailingHexToken removes a final "-<hex>" segment of 12 or more
// characters: the token engines append to per-instance state file names
// (Strata: launch-<preset>-<hash>.ready.json). A preset name whose last
// segment is itself long lowercase hex would lose it - an accepted trade
// for name-based linking, documented in MANIFEST.md.
func stripTrailingHexToken(s string) string {
	i := strings.LastIndexByte(s, '-')
	if i <= 0 {
		return s
	}
	tok := s[i+1:]
	if len(tok) < 12 {
		return s
	}
	for _, c := range []byte(tok) {
		hex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !hex {
			return s
		}
	}
	return s[:i]
}
