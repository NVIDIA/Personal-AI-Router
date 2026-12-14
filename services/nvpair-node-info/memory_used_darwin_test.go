// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// vmStatFromAppleSiliconHost is a snapshot taken from a 64 GiB Apple silicon host
// while it held a large model. Its figures are the point of the fixture: the
// macOS tools called 35.5 GiB of that 64 GiB "used" at this instant, while the
// formula this file replaces reported 44.9 GiB, so a fixture that only proves the
// parser reads numbers would pass either way.
const vmStatFromAppleSiliconHost = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                     40233.
Pages active:                                 1237000.
Pages inactive:                               1210000.
Pages speculative:                              40000.
Pages throttled:                                    0.
Pages wired down:                              228000.
Pages purgeable:                                22736.
"Translation faults":                     3214294699.
Pages copy-on-write:                       267691702.
Pages zero filled:                        2068986795.
Pages reactivated:                         294342988.
Pages purged:                               16499213.
File-backed pages:                           1688475.
Anonymous pages:                               739216.
Pages stored in compressor:                  2274002.
Pages occupied by compressor:                1383225.
Decompressions:                             99736763.
Compressions:                              138163499.
Pageins:                                   323143584.
Pageouts:                                     277071.
Swapins:                                      576785.
Swapouts:                                    1869107.
`

// (739216 anonymous − 22736 purgeable + 228000 wired + 1383225 compressor) ×
// 16384 = 38137118720, i.e. 35.5 GiB — the figure the OS tool showed alongside.
const vmStatHostUsedBytes uint64 = 38137118720

// What `total − free − inactive` yields for the same snapshot: 44.9 GiB. Kept as
// a named constant so the regression test can say what must *not* come out.
const vmStatHostUsedBytesByTotalMinusFreeMinusInactive uint64 = 48235659264

func TestParseDarwinVMStat_ReadsEveryTermIncludingThePageSizeItRanWith(t *testing.T) {
	pages, ok := parseDarwinVMStat(vmStatFromAppleSiliconHost)
	if !ok {
		t.Fatal("a complete vm_stat snapshot must parse")
	}

	tests := []struct {
		name string
		got  uint64
		want uint64
	}{
		{name: "page size comes from the banner", got: pages.pageSizeBytes, want: 16384},
		{name: "anonymous pages", got: pages.anonymous, want: 739216},
		{name: "purgeable pages", got: pages.purgeable, want: 22736},
		{name: "wired pages", got: pages.wired, want: 228000},
		{name: "compressor occupancy", got: pages.compressorUsed, want: 1383225},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("got %d, want %d", tc.got, tc.want)
			}
		})
	}
}

func TestDarwinSystemMemoryUsed_SumsAppWiredAndCompressedAsMacOSDoes(t *testing.T) {
	pages, ok := parseDarwinVMStat(vmStatFromAppleSiliconHost)
	if !ok {
		t.Fatal("a complete vm_stat snapshot must parse")
	}

	if got := darwinSystemMemoryUsedBytes(pages); got != vmStatHostUsedBytes {
		t.Errorf("got %d bytes, want %d", got, vmStatHostUsedBytes)
	}
}

func TestDarwinSystemMemoryUsed_DoesNotReportActiveFileCacheAsUsed(t *testing.T) {
	// The defect being removed: `total − free − inactive` counts the OS's active
	// file-backed cache as used and anonymous app memory as available, so the
	// card disagreed with the OS tool by ~9 GiB on this host.
	pages, ok := parseDarwinVMStat(vmStatFromAppleSiliconHost)
	if !ok {
		t.Fatal("a complete vm_stat snapshot must parse")
	}

	got := darwinSystemMemoryUsedBytes(pages)
	if got == vmStatHostUsedBytesByTotalMinusFreeMinusInactive {
		t.Errorf("the system figure repeats the inherited formula it replaced: %d", got)
	}
}

func TestDarwinSystemMemoryUsed_NeverReadsTheCompressorsPrecompressionSize(t *testing.T) {
	// "Pages stored in compressor" sits directly above the wanted line and counts
	// pages before compression. If a label match ever widened, this line — inflated
	// here beyond the host's whole memory — would have to show up in the figure.
	inflated := strings.Replace(
		vmStatFromAppleSiliconHost,
		"Pages stored in compressor:                  2274002.",
		"Pages stored in compressor:                 99999999.",
		1,
	)
	if inflated == vmStatFromAppleSiliconHost {
		t.Fatal("fixture lost the decoy line")
	}

	pages, ok := parseDarwinVMStat(inflated)
	if !ok {
		t.Fatal("a complete vm_stat snapshot must parse")
	}
	if got := darwinSystemMemoryUsedBytes(pages); got != vmStatHostUsedBytes {
		t.Errorf("the stored-in-compressor line leaked into the figure: got %d, want %d", got, vmStatHostUsedBytes)
	}
}

func TestDarwinSystemMemoryUsed_SaturatesAtZeroWhenPurgeableExceedsAnonymous(t *testing.T) {
	// Accounting passes do not update the two counts together, and a wrapped
	// subtraction would publish a figure near the uint64 maximum as the node's
	// used memory.
	got := darwinSystemMemoryUsedBytes(darwinVMStatPages{
		pageSizeBytes:  16384,
		anonymous:      100,
		purgeable:      240,
		wired:          60,
		compressorUsed: 60,
	})

	if want := uint64((60 + 60) * 16384); got != want {
		t.Errorf("got %d bytes, want %d", got, want)
	}
}

func TestParseDarwinVMStat_YieldsNoFigureWhenAnyTermIsMissing(t *testing.T) {
	tests := []struct {
		name     string
		dropLine string
	}{
		{name: "no page size banner", dropLine: "Mach Virtual Memory Statistics:"},
		{name: "no anonymous pages", dropLine: "Anonymous pages:"},
		{name: "no purgeable pages", dropLine: "Pages purgeable:"},
		{name: "no wired pages", dropLine: "Pages wired down:"},
		{name: "no compressor occupancy", dropLine: "Pages occupied by compressor:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var kept []string
			for _, line := range strings.Split(vmStatFromAppleSiliconHost, "\n") {
				if !strings.HasPrefix(line, tc.dropLine) {
					kept = append(kept, line)
				}
			}
			if len(kept) == len(strings.Split(vmStatFromAppleSiliconHost, "\n")) {
				t.Fatalf("fixture has no line starting with %q", tc.dropLine)
			}

			if pages, ok := parseDarwinVMStat(strings.Join(kept, "\n")); ok {
				t.Errorf("a snapshot missing %s must yield no figure, got %+v", tc.name, pages)
			}
		})
	}
}

func TestParseDarwinVMStat_YieldsNoFigureWhenATermOrTheScaleIsUnreadable(t *testing.T) {
	tests := []struct {
		name  string
		match string
		to    string
	}{
		{name: "count is not a number", match: "Pages purgeable:                                22736.", to: "Pages purgeable:                                n/a."},
		{name: "count is truncated", match: "Pages wired down:                              228000.", to: "Pages wired down:"},
		{name: "page size is not a number", match: "(page size of 16384 bytes)", to: "(page size of sixteenth mibibytes)"},
		{name: "banner carries no page size", match: "(page size of 16384 bytes)", to: "(compressed)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			broken := strings.Replace(vmStatFromAppleSiliconHost, tc.match, tc.to, 1)
			if broken == vmStatFromAppleSiliconHost {
				t.Fatalf("fixture does not contain %q", tc.match)
			}

			if _, ok := parseDarwinVMStat(broken); ok {
				t.Error("an unreadable term must yield no figure")
			}
		})
	}
}

func TestReadDarwinMemoryUsed_YieldsNoFigureRatherThanAPartialSum(t *testing.T) {
	tests := []struct {
		name string
		run  func(context.Context) ([]byte, error)
	}{
		{
			name: "the tool is unavailable",
			run: func(context.Context) ([]byte, error) {
				return nil, errors.New("no such file")
			},
		},
		{
			name: "the tool exits successfully with nothing to read",
			run: func(context.Context) ([]byte, error) {
				return []byte(""), nil
			},
		},
		{
			name: "the output is cut off mid-snapshot",
			run: func(context.Context) ([]byte, error) {
				cut := strings.SplitN(vmStatFromAppleSiliconHost, "Anonymous pages:", 2)
				return []byte(cut[0]), nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runDarwinVMStat(context.Background(), darwinVMStatTimeout, tc.run)
			if err != nil {
				return // the unavailable case is reported by error, which is also no figure
			}
			if _, ok := parseDarwinVMStat(out); ok {
				t.Error("a snapshot that cannot be read in full must yield no figure")
			}
		})
	}
}

func TestRunDarwinVMStat_StopsASubprocessThatOutlivesTheTick(t *testing.T) {
	// The reader runs every second and has no caller context to inherit, so the
	// bound here is the only thing between one wedged subprocess and a node that
	// stops publishing CPU and memory telemetry.
	release := make(chan struct{})
	defer close(release)

	out, err := runDarwinVMStat(context.Background(), 10*time.Millisecond, func(ctx context.Context) ([]byte, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return []byte(vmStatFromAppleSiliconHost), nil
		}
	})

	if err == nil {
		t.Errorf("a subprocess that ignores the tick must be bounded, got %q", out)
	}
}

func TestReadDarwinMemoryUsed_ReadsThisHostThroughTheRealTool(t *testing.T) {
	// End-to-end against /usr/bin/vm_stat: the shape must be right on the machine
	// that ships this code, not only against a fixture someone transcribed.
	used, ok := readDarwinMemoryUsed()
	if !ok {
		t.Fatal("this host's vm_stat must yield a figure")
	}
	const gib = uint64(1) << 30
	total := detectMemoryTotal()
	if total == 0 {
		t.Skipf("this host exposes no memory total to compare against")
	}
	if used == 0 || used > total {
		t.Errorf("got %d bytes, want a figure within the %d bytes this machine has", used, total)
	}
	t.Logf("darwin system memory used %.1f GiB of %.0f GiB", float64(used)/float64(gib), float64(total)/float64(gib))
}
