// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// loadedModelsFromStateFiles answers what the instance PAIR is pointed at serves,
// read from the state the engine wrote for itself rather than by asking it. It
// exists for the shape where asking fails: Strata mints an API key for an
// instance a person starts themselves, so PAIR sees that instance serving, its
// health endpoint answers, and GET /v1/models replies 401. The engine still
// records the model it serves, because its own launcher needs to know, and that
// record is what this reads.
//
// The manifest names everything vendor-shaped - which files, which key holds a
// model name, which key holds the port - so no Strata knowledge lives here.
//
// A file that cannot be read or parsed is skipped rather than treated as a
// failure: an engine writes these as it starts, so a half-written record is one
// instance among several and should not cost the report of the others.
func (e *Executor) loadedModelsFromStateFiles(name string, port int) ([]string, bool) {
	es, err := e.state(name)
	if err != nil {
		return nil, false
	}
	es.mu.Lock()
	spec := es.plat.Runtime.LoadedModelFiles
	es.mu.Unlock()
	if spec == nil || len(spec.Globs) == 0 {
		return nil, false
	}
	var found []string
	for _, glob := range spec.Globs {
		// The expansion the port-adopt probes use: absolute, ~ and environment
		// forms, with a glob whose variable is absent skipped rather than
		// resolved to a pattern rooted at the filesystem root.
		expanded, ok := expandProbeGlob(glob)
		if !ok {
			continue
		}
		matches, err := filepath.Glob(expanded)
		if err != nil {
			slog.Debug("engine:models state files could not be listed",
				"engine", name, "glob", expanded, "err", err)
			continue
		}
		for _, path := range matches {
			for _, model := range stateFileModels(name, path, spec, port) {
				if model != "" && !slices.Contains(found, model) {
					found = append(found, model)
				}
			}
		}
	}
	if len(found) == 0 {
		slog.Debug("engine:models state files named no model for this instance",
			"engine", name, "globs", len(spec.Globs), "port", port)
		return nil, false
	}
	slog.Debug("engine:models read the served model from engine state",
		"engine", name, "models", len(found), "port", port)
	return found, true
}

// stateFileModels reads one state file and returns the model names it records.
// The manifest names a port key, and the file must record the port PAIR is
// pointed at: an engine that serves one instance per port writes one record per
// instance, and reading them all would claim a model belonging to a launch on
// another port.
func stateFileModels(name, path string, spec *LoadedModelFiles, port int) []string {
	doc := readJSON(name, path)
	if doc == nil {
		return nil
	}
	if port == 0 {
		slog.Debug("engine:models cannot tell which instance a state file describes",
			"engine", name, "path", path)
		return nil
	}
	recorded, ok := jsonFieldStrings(doc, spec.PortField)
	if !ok || len(recorded) != 1 || !samePort(recorded[0], port) {
		return nil
	}
	models, ok := jsonFieldStrings(doc, spec.Field)
	if !ok {
		slog.Debug("engine:models state file has no model name where the manifest expects one",
			"engine", name, "path", path, "field", spec.Field)
	}
	return models
}

// readJSON decodes one engine-written file, or nil when it cannot be read: the
// engine owns these files and may be rewriting one right now.
func readJSON(name, path string) any {
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Debug("engine:models state file could not be read", "engine", name, "path", path, "err", err)
		return nil
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Debug("engine:models state file is not readable JSON", "engine", name, "path", path, "err", err)
		return nil
	}
	return doc
}

// jsonFieldStrings walks a dot-separated object path and returns the strings it
// finds: one for a string or number leaf, every element for an array of
// strings.
func jsonFieldStrings(doc any, path string) ([]string, bool) {
	if doc == nil {
		return nil, false
	}
	cur := doc
	for _, key := range strings.Split(path, ".") {
		object, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = object[key]
		if !ok {
			return nil, false
		}
	}
	switch value := cur.(type) {
	case string:
		return []string{value}, true
	case float64:
		return []string{strconv.FormatFloat(value, 'f', -1, 64)}, true
	case []any:
		var out []string
		for _, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	}
	return nil, false
}

// samePort compares a port as a state file recorded it with PAIR's own. JSON
// numbers decode as float64 and a file may carry a string, so both spellings
// are accepted.
func samePort(recorded string, port int) bool {
	if n, err := strconv.Atoi(strings.TrimSpace(recorded)); err == nil {
		return n == port
	}
	var f float64
	if err := json.Unmarshal([]byte(recorded), &f); err == nil {
		return int(f) == port
	}
	return false
}
