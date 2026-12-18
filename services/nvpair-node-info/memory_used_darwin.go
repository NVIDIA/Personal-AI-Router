// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// darwinSystemMemoryUsed computes the figure macOS itself calls "Memory Used" —
// the number in Activity Monitor and in Stats, which is what a person compares
// this one against. Their measure is App Memory + Wired + Compressed, where App
// Memory is anonymous memory minus the purgeable share, because memory a process
// has declared disposable is not being used by anyone.
//
// The alternative was to inherit a library's formula, and inheriting is how this
// figure lost its meaning: gopsutil computes `total − free − inactive`, which
// counts the OS's active file cache as used (this host measured 44.9 GiB used
// against the same instant's 35.5 GiB from the OS tool, the gap being ~9 GiB of
// active file-backed cache) and counts *all* inactive memory as available —
// including an app's anonymous pages, which is exactly the term "App Memory"
// names. A figure that matches no tool cannot be checked, so it is computed here
// from the counters the OS displays.
//
// `vm_stat` is the source because it publishes all four counters. The compressor
// occupancy is the largest term on a host under pressure, no dependency in use
// here exposes it, and the two paging sysctl OIDs that do exist
// (`vm.page_pageable_internal_count`, `vm.page_purgeable_count`) cover only
// anonymous and purgeable. Deriving the compressor by subtraction would be
// inventing a definition, so every term — page size included — comes from one
// snapshot of one tool.
const (
	darwinVMStatPath    = "/usr/bin/vm_stat"
	darwinVMStatTimeout = 500 * time.Millisecond

	vmStatBanner           = "Mach Virtual Memory Statistics"
	vmStatAnonymousPages   = "Anonymous pages"
	vmStatPurgeable        = "Pages purgeable"
	vmStatWiredDown        = "Pages wired down"
	vmStatCompressorUsed   = "Pages occupied by compressor"
	vmStatCompressorStored = "Pages stored in compressor"
)

// darwinVMStatPages holds the page counts the figure needs, exactly as reported.
// The page size travels with them on purpose: it is printed in the same banner,
// so scale and counts cannot come from different snapshots, and a hard-coded 4096
// on this 16 KiB host would multiply every term by four.
type darwinVMStatPages struct {
	pageSizeBytes  uint64
	anonymous      uint64
	purgeable      uint64
	wired          uint64
	compressorUsed uint64
}

// darwinSystemMemoryUsedBytes returns (anonymous − purgeable) + wired + compressor
// occupied, in bytes. Purgeable can legitimately exceed the anonymous count
// between accounting passes, and a wrapped subtraction would publish an
// astronomically large figure, so it saturates at zero.
func darwinSystemMemoryUsedBytes(pages darwinVMStatPages) uint64 {
	anonymous := pages.anonymous
	if pages.purgeable > anonymous {
		anonymous = 0
	} else {
		anonymous -= pages.purgeable
	}
	return (anonymous + pages.wired + pages.compressorUsed) * pages.pageSizeBytes
}

// readDarwinMemoryUsed returns the node's system memory usage, or false when it
// cannot be computed at all. Absence is the only substitute: summing whatever
// counters happened to parse would be a false figure, and this reader runs once
// per tick, so one careless reading becomes the memory the whole cluster sees.
func readDarwinMemoryUsed() (uint64, bool) {
	out, err := runDarwinVMStat(context.Background(), darwinVMStatTimeout, func(ctx context.Context) ([]byte, error) {
		return exec.CommandContext(ctx, darwinVMStatPath).Output()
	})
	if err != nil {
		slog.Debug("read Darwin system memory failed", "err", err)
		return 0, false
	}
	pages, ok := parseDarwinVMStat(out)
	if !ok {
		slog.Debug("parse Darwin system memory failed", "outputBytes", len(out))
		return 0, false
	}
	return darwinSystemMemoryUsedBytes(pages), true
}

// runDarwinVMStat bounds the subprocess. There is no caller context to inherit —
// the stats loop owns its own — and the tick interval is one second, so this
// bound is what keeps a wedged vm_stat from starving the node's CPU and memory
// telemetry.
func runDarwinVMStat(
	parent context.Context,
	timeout time.Duration,
	run func(context.Context) ([]byte, error),
) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	data, err := run(ctx)
	if err != nil {
		return "", fmt.Errorf("run %s: %w", darwinVMStatPath, err)
	}
	return string(data), nil
}

// parseDarwinVMStat reads one vm_stat snapshot. Labels are matched whole, never
// by prefix or substring: "Pages stored in compressor" sits directly above the
// wanted line and holds the *uncompressed* size, which on a host running models
// is ~40 % larger, and "Compressions:" sits below it.
func parseDarwinVMStat(out string) (darwinVMStatPages, bool) {
	var pages darwinVMStatPages
	var banner, anonymous, purgeable, wired, compressor bool
	for _, line := range strings.Split(out, "\n") {
		label, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch strings.Trim(strings.TrimSpace(label), `"`) {
		case vmStatBanner:
			size, ok := parseDarwinPageSize(value)
			if !ok {
				return darwinVMStatPages{}, false
			}
			pages.pageSizeBytes, banner = size, true
		case vmStatAnonymousPages:
			count, ok := parseDarwinPageCount(value)
			if !ok {
				return darwinVMStatPages{}, false
			}
			pages.anonymous, anonymous = count, true
		case vmStatPurgeable:
			count, ok := parseDarwinPageCount(value)
			if !ok {
				return darwinVMStatPages{}, false
			}
			pages.purgeable, purgeable = count, true
		case vmStatWiredDown:
			count, ok := parseDarwinPageCount(value)
			if !ok {
				return darwinVMStatPages{}, false
			}
			pages.wired, wired = count, true
		case vmStatCompressorUsed:
			count, ok := parseDarwinPageCount(value)
			if !ok {
				return darwinVMStatPages{}, false
			}
			pages.compressorUsed, compressor = count, true
		}
	}
	if !banner || !anonymous || !purgeable || !wired || !compressor {
		return darwinVMStatPages{}, false
	}
	return pages, true
}

// parseDarwinPageSize reads the page size out of the banner value, which reads
// "(page size of 16384 bytes)". A host whose banner changes shape yields absence
// rather than a guessed scale.
func parseDarwinPageSize(value string) (uint64, bool) {
	const marker = "page size of "
	at := strings.Index(value, marker)
	if at < 0 {
		return 0, false
	}
	digits := strings.TrimSpace(value[at+len(marker):])
	if end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); end >= 0 {
		digits = digits[:end]
	}
	size, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || size == 0 {
		return 0, false
	}
	return size, true
}

// parseDarwinPageCount reads a count that vm_stat right-aligns and terminates
// with a period, as in "                                    14203.".
func parseDarwinPageCount(value string) (uint64, bool) {
	text := strings.Trim(strings.TrimSpace(value), ".")
	if text == "" {
		return 0, false
	}
	count, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false
	}
	return count, true
}
