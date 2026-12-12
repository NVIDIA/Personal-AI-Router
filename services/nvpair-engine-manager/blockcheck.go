// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
)

// markerLiveness reports whether a recorded (pid, creation-time) pair names
// a running process. The platform files supply the real probe; tests inject
// a fake. haveStarted says the marker carried a creation time to compare
// (started is then that value); without one, PID existence alone decides.
type markerLiveness func(pid int64, started int64, haveStarted bool) bool

// blockStartMarkerLimit bounds how many markers one glob contributes to the
// double-serve guard. An engine writes one marker per instance it has launched
// and usually cleans it up, so a real machine has a handful; the bound exists
// only because the directory is the engine's, not PAIR's, and a scan that reads
// everything in it is work PAIR takes on someone else's behalf. Names come back
// sorted, so cutting the list drops an arbitrary tail rather than the oldest,
// and a live instance in that tail would let PAIR start a second serve: the
// count is reported, because nothing else about the refusal would say so.
const blockStartMarkerLimit = 1024

// blockingStartMarker returns the first block_start_files marker that still
// records a live process: the engine is already serving under another owner
// (a desktop app, another launcher), so a start would collide. Unreadable
// and malformed markers, and markers whose process died or whose PID number
// was reused, are ignored - PAIR never touches those files.
func blockingStartMarker(bsf *BlockStartFiles) string {
	return scanBlockStartMarkers(bsf, markerProcessLive)
}

func scanBlockStartMarkers(bsf *BlockStartFiles, live markerLiveness) string {
	pidField := bsf.PidField
	if pidField == "" {
		pidField = "pid"
	}
	seen := map[string]bool{}
	for _, g := range bsf.Globs {
		expanded, ok := expandProbeGlob(g)
		if !ok {
			continue
		}
		files, err := filepath.Glob(expanded)
		if err != nil {
			slog.Warn("block_start_files glob is not usable", "glob", g, "err", err)
			continue
		}
		if len(files) > blockStartMarkerLimit {
			slog.Warn("start-block markers exceed the number the guard reads",
				"glob", g, "found", len(files), "read", blockStartMarkerLimit)
			files = files[:blockStartMarkerLimit]
		}
		for _, path := range files {
			if seen[path] {
				continue
			}
			seen[path] = true
			if markerRecordsLiveProcess(path, pidField, bsf.StartedField, live) {
				return path
			}
		}
	}
	return ""
}

func markerRecordsLiveProcess(path, pidField, startedField string, live markerLiveness) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		// A marker that cannot be read is ignored, which is the safe reading
		// of the contract - but it also means the double-serve guard is not
		// looking, and that is worth one line when a user reports a collision.
		slog.Debug("start-block marker could not be read", "path", path, "err", err)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	// Windows creation times are FILETIME ticks beyond float64's exact
	// integer range; decode numbers as text so the comparison stays exact.
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		slog.Debug("start-block marker is not readable JSON", "path", path, "err", err)
		return false
	}
	pid, ok := markerInt(doc[pidField])
	if !ok || pid <= 0 {
		return false
	}
	var started int64
	haveStarted := false
	if startedField != "" {
		started, haveStarted = markerInt(doc[startedField])
	}
	return live(pid, started, haveStarted)
}

func markerInt(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return i, true
}

const bootSlackTicks = 60 * 10_000_000

func presentOnDenial(started int64, haveStarted bool, boot int64, haveBoot bool) bool {
	if !haveStarted || !haveBoot || started <= 0 || boot <= 0 {
		return true
	}
	return started >= boot-bootSlackTicks
}
