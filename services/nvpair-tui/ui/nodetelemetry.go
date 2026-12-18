// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"fmt"
	"strconv"

	"nvpair-shared/noderec"
)

// hardwareSummary renders the broker's snapshot directly. Valid GPU utilization
// includes its sample age; validity alone does not mean a reading is recent.
func hardwareSummary(t noderec.NodeInfo) []string {
	lines := make([]string, 0, len(t.GPUs)+2)
	for _, g := range t.GPUs {
		lines = append(lines, "  "+gpuLine(g, poolFor(t, g), t.TelemetryValid, t.MSSince))
	}
	if t.CPU != nil {
		name := t.CPU.Name
		if name == "" {
			name = "CPU"
		}
		detail := fmt.Sprintf("  %-28s %3d%%", truncate(name, 28), t.CPU.UtilizationPercent)
		if t.CPU.Cores > 0 {
			detail += fmt.Sprintf("  %d cores", t.CPU.Cores)
		}
		lines = append(lines, detail)
	}
	if t.Memory != nil && t.Memory.TotalBytes > 0 {
		// A unified pool is measured by both the GPU lines and this one, so the
		// label must not present it as a second, additive pool.
		label := "RAM"
		if hasUnifiedGPU(t) {
			label = "RAM (shared pool)"
		}
		detail := fmt.Sprintf("  %-28s %s / %s", label,
			usedFigure(t.Memory.UsedBytes), humanBytes(t.Memory.TotalBytes))
		// The headroom clause forwards the host pool's published available_bytes
		// and never derives them: the producer decides the pool's
		// total − used subtraction, and a second definition here would be the
		// same figure computed twice. available_bytes is omitempty, so a pool
		// saturated at zero and a pool whose usage was never read arrive as the
		// same bytes, and both omit the clause — printing "0 B free for a
		// model" would assert an emptiness nobody measured, the same documented
		// cost usedFigure carries.
		if host := hostPool(t); host != nil && host.AvailableBytes > 0 {
			detail += fmt.Sprintf("  %s free for a model", humanBytes(host.AvailableBytes))
		}
		lines = append(lines, detail)
	}
	return lines
}

// gpuLine renders one GPU. Utilization is omitted when the node reports its
// dynamic sample as unusable, rather than printing a zero that reads as idle.
// pool is the pool this GPU draws on, or nil when the GPU names no pool or
// names one this response does not contain.
func gpuLine(g noderec.GPUInfo, pool *noderec.MemoryPool, valid bool, msSince int64) string {
	name := g.Name
	if name == "" {
		name = "GPU"
	}
	util := "  --%"
	if valid {
		util = fmt.Sprintf("%3d%% (%s ago)", g.UtilizationPercent, hardwareSampleAge(msSince))
	}
	// The marker follows the padded name so the name column stays aligned, and
	// it does not depend on a published capacity: a unified GPU with no
	// vram_bytes still has to say why its line carries no byte figure.
	line := fmt.Sprintf("%-28s", truncate(name, 28))
	unified := pool != nil && pool.Kind == noderec.MemoryPoolUnified
	if unified {
		line += " unified"
	}
	line += " " + util
	if unified {
		// A unified GPU draws on the pool the RAM line also measures, so a
		// used / total pair would report the same bytes twice, as if the GPU
		// held a bucket of its own. What the line may carry is the budget the
		// producer publishes for GPU use of that pool — and only when one is
		// published. A Linux unified host has no cap to publish, and a macOS
		// unified pool whose wired limit could not be read publishes none
		// either (node-info spec §12: both or neither); where the condition
		// lands, the line ends after the utilization rather than reserving a
		// zero slot.
		if pool.GPUBudgetBytes > 0 {
			line += fmt.Sprintf("  limit %s", humanBytes(pool.GPUBudgetBytes))
		}
	} else if g.VramBytes > 0 {
		line += fmt.Sprintf("  %s / %s", usedFigure(g.VramUsedBytes), humanBytes(g.VramBytes))
	}
	return line
}

// usedFigure renders the numerator of a memory byte pair, or "--" when the node
// reported none. vram_used_bytes and memory.used_bytes are both omitempty, so an
// omitted figure and a measured zero arrive as the same bytes on the wire, and
// "0 B / 56.0 GiB" states a measurement nobody made. The cost, unavoidable on
// this wire, is that a device genuinely idle at zero reads "--" too. A pointer
// on the producer is what would tell the two shapes apart.
func usedFigure(used uint64) string {
	if used == 0 {
		return "--"
	}
	return humanBytes(used)
}

// poolFor reports the pool a GPU draws on, or nil when the GPU names no pool
// or names one this response does not contain.
func poolFor(info noderec.NodeInfo, g noderec.GPUInfo) *noderec.MemoryPool {
	return poolByID(info, g.PoolID)
}

// hostPoolID is the id the producer reserves for the pool that describes system
// RAM, whatever kind that pool carries — plain host memory, or unified when a
// GPU draws on it. It is a response-local label, but the reservation is what
// lets a consumer find the host pool the way the desktop does: by id.
const hostPoolID = "host"

// hostPool reports the pool that describes system RAM, or nil when the response
// carries no pool with that id — version skew and a dropped field both look
// like the nil shape from here.
func hostPool(info noderec.NodeInfo) *noderec.MemoryPool {
	return poolByID(info, hostPoolID)
}

// poolByID finds a pool in the response by its response-local id. The nil
// guards protect against a peer that does not follow the contract, not our own
// producer: pools travel inside the memory object, so a compliant response
// never carries a pool id without one. A hand-built preview response can, and
// the lookup runs inside View(), where a panic is a crash in front of a person.
func poolByID(info noderec.NodeInfo, id string) *noderec.MemoryPool {
	if id == "" || info.Memory == nil {
		return nil
	}
	for i, p := range info.Memory.Pools {
		if p.ID == id {
			return &info.Memory.Pools[i]
		}
	}
	return nil
}

// hasUnifiedGPU reports whether any GPU draws on a pool shared with the host.
func hasUnifiedGPU(t noderec.NodeInfo) bool {
	for _, g := range t.GPUs {
		if pool := poolFor(t, g); pool != nil && pool.Kind == noderec.MemoryPoolUnified {
			return true
		}
	}
	return false
}

func hardwareSampleAge(msSince int64) string {
	seconds := max(msSince, 0) / 1000
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 60*60:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 24*60*60:
		return fmt.Sprintf("%dh", seconds/(60*60))
	default:
		return fmt.Sprintf("%dd", seconds/(24*60*60))
	}
}

// humanBytes renders a byte count in the largest unit that keeps it readable.
func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return strconv.FormatUint(b, 10) + " B"
	}
	value := float64(b)
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	idx := -1
	for value >= unit && idx < len(units)-1 {
		value /= unit
		idx++
	}
	if value >= 100 {
		return fmt.Sprintf("%.0f %s", value, units[idx])
	}
	return fmt.Sprintf("%.1f %s", value, units[idx])
}
