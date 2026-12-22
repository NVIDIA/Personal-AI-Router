// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
)

// componentFolderName is the only shape a pointer file may name: one plain
// folder inside the pointer's own directory. PAIR executes what this resolves
// to, so a name with a separator or a ".." hop is refused rather than cleaned.
// It is the rule the engine applies to its own pointer before it hands a
// command line over to the folder the pointer names - including the two names
// that match this pattern and are still not folders to enter.
var componentFolderName = regexp.MustCompile(`^[\w.+-]+$`)

func usableComponentFolder(name string) bool {
	return name != "." && name != ".." && componentFolderName.MatchString(name)
}

// resolveCLIComponent finds the engine's control CLI inside a component the
// engine replaces wholesale, following the pointer file the engine itself
// maintains for it.
//
// Some engines keep several versions of their own command-line tool and record
// the live one in a small JSON file, because a folder named for a version
// cannot be what a launcher, a PATH entry or another program points at. Strata
// keeps components/control/<version>/bin/strata and writes
// components/control/active.json for it; its desktop app follows that pointer,
// so a person who installed only the app has a working CLI at a path that
// changes every few days. Manifest paths are fixed, so the manifest names the
// pointer instead and the version comes from the engine.
//
// Pointer files are tried in manifest order and the first whose folder holds
// the declared entry wins, which keeps an install the person made - and any
// detect path that already matched - ahead of a component copy. Nothing here
// installs or updates anything: an unreadable pointer, a folder the engine has
// not finished writing, and a folder that no longer exists all resolve to no
// CLI, and the caller reports the engine as not installed.
func resolveCLIComponent(cc *CLIComponent, vars map[string]string) string {
	if cc == nil {
		return ""
	}
	for _, declared := range cc.PointerFiles {
		raw, err := resolvePlaceholders(declared, vars)
		if err != nil {
			continue // the pointer is written against a directory PAIR does not have
		}
		// A pointer path follows the same rule as a probe glob: a manifest
		// lists every root the engine might use, and a root whose variable the
		// person did not set expands to a path rooted at the filesystem root.
		expanded, ok := expandProbeGlob(raw)
		if !ok {
			continue
		}
		doc := readComponentPointer(expanded)
		if doc == nil {
			continue
		}
		folder, _ := doc[cc.FolderField].(string)
		if !usableComponentFolder(folder) {
			slog.Debug("engine component pointer names no usable folder",
				"path", expanded, "field", cc.FolderField)
			continue
		}
		entry := filepath.Join(filepath.Dir(expanded), folder, filepath.FromSlash(cc.Entry))
		if !fileExists(entry) {
			slog.Debug("engine component pointer names a folder without the CLI",
				"path", expanded, "folder", folder)
			continue
		}
		slog.Debug("engine control CLI found through the engine's own component pointer",
			"cli", entry, "pointer", expanded)
		return entry
	}
	return ""
}

// readComponentPointer parses one pointer file, or nil when it cannot be read
// or is not a JSON object. The engine writes these in place during an update,
// so a half-written file is expected and says nothing about the engine.
func readComponentPointer(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Debug("engine component pointer could not be read", "path", path, "err", err)
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Debug("engine component pointer is not readable JSON", "path", path, "err", err)
		return nil
	}
	return doc
}
