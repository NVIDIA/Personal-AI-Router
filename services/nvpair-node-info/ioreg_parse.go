// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"

	"howett.net/plist"

	"nvpair-shared/noderec"
)

type ioRegistryPerformance struct {
	DeviceUtilization   *uint64 `plist:"Device Utilization %"`
	GPUActivity         *uint64 `plist:"GPU Activity(%)"`
	AllocSystemMemory   *uint64 `plist:"Alloc system memory"`
	VRAMUsedBytes       *uint64 `plist:"vramUsedBytes"`
	InUseVidMemoryBytes *uint64 `plist:"inUseVidMemoryBytes"`
	VRAMFreeBytes       *uint64 `plist:"vramFreeBytes"`
}

type ioRegistryEntry struct {
	EntryID               uint64                `plist:"IORegistryEntryID"`
	EntryName             string                `plist:"IORegistryEntryName"`
	ObjectClass           string                `plist:"IOObjectClass"`
	Model                 string                `plist:"model"`
	VRAMTotalMB           uint64                `plist:"VRAM,totalMB"`
	Performance           ioRegistryPerformance `plist:"PerformanceStatistics"`
	RegistryEntryChildren []ioRegistryEntry     `plist:"IORegistryEntryChildren"`
}

type darwinGPURecord struct {
	statsKey         string
	name             string
	vramTotal        uint64
	vramUsed         uint64
	vramUsedSampled  bool
	poolKind         noderec.MemoryPoolKind
	utilizationPct   uint32
	utilizationValid bool
}

func parseIORegistryGPUs(data []byte, gpuBudget uint64) ([]darwinGPURecord, error) {
	var roots []ioRegistryEntry
	if _, err := plist.Unmarshal(data, &roots); err != nil {
		return nil, fmt.Errorf("decode ioreg plist: %w", err)
	}

	records := make([]darwinGPURecord, 0, len(roots))
	for _, root := range roots {
		appendIORegistryGPUs(root, gpuBudget, &records)
	}
	return records, nil
}

func appendIORegistryGPUs(entry ioRegistryEntry, gpuBudget uint64, records *[]darwinGPURecord) {
	if entry.EntryID != 0 {
		name := strings.TrimSpace(entry.Model)
		if name == "" {
			name = strings.TrimSpace(entry.EntryName)
		}
		if name == "" {
			name = strings.TrimSpace(entry.ObjectClass)
		}
		if name != "" {
			*records = append(*records, normalizeIORegistryGPU(entry, name, gpuBudget))
		}
	}
	for _, child := range entry.RegistryEntryChildren {
		appendIORegistryGPUs(child, gpuBudget, records)
	}
}

func normalizeIORegistryGPU(entry ioRegistryEntry, name string, gpuBudget uint64) darwinGPURecord {
	isApple := strings.HasPrefix(entry.ObjectClass, "AGXAccelerator") ||
		strings.HasPrefix(name, "Apple ")
	record := darwinGPURecord{
		statsKey: fmt.Sprintf("ioreg:%x", entry.EntryID),
		name:     name,
	}
	if isApple {
		// An Apple GPU draws on the host's unified memory, so its capacity is
		// the Metal working-set budget — never total system RAM — and its
		// usage is the "Alloc system memory" commitment, which tracks Metal
		// allocations. "In use system memory" is blind to them. An unknown
		// budget reports zero capacity rather than a RAM-derived fallback.
		record.vramTotal = gpuBudget
		if alloc := entry.Performance.AllocSystemMemory; alloc != nil {
			record.vramUsed = *alloc
			record.vramUsedSampled = true
		}
		record.poolKind = noderec.MemoryPoolUnified
	} else {
		record.vramTotal = entry.VRAMTotalMB * 1024 * 1024
		dedicatedUsed := entry.Performance.VRAMUsedBytes
		if dedicatedUsed == nil {
			dedicatedUsed = entry.Performance.InUseVidMemoryBytes
		}
		if dedicatedUsed != nil {
			// The flag follows the counter's presence, never its value: an
			// explicit zero is a reading, and that is the pair of states that
			// separates "measured idle" from "no reading".
			record.vramUsed = *dedicatedUsed
			record.vramUsedSampled = true
		} else if alloc := entry.Performance.AllocSystemMemory; alloc != nil {
			// The substitute fills the figure but proves nothing about this
			// adapter's own VRAM counter: it is a different accounting
			// domain, so it claims no provenance and no pool headroom is
			// derived from it.
			record.vramUsed = *alloc
		}
		if record.vramTotal == 0 && dedicatedUsed != nil &&
			entry.Performance.VRAMFreeBytes != nil {
			record.vramTotal = *dedicatedUsed + *entry.Performance.VRAMFreeBytes
		}
		// A discrete GPU's VRAM is its own pool exactly when a total was
		// derived; without one the GPU names no pool.
		if record.vramTotal > 0 {
			record.poolKind = noderec.MemoryPoolDevice
		}
	}
	var utilization uint64
	if entry.Performance.DeviceUtilization != nil {
		utilization = *entry.Performance.DeviceUtilization
		record.utilizationValid = true
	} else if entry.Performance.GPUActivity != nil {
		utilization = *entry.Performance.GPUActivity
		record.utilizationValid = true
	}
	if utilization > 100 {
		utilization = 100
	}
	record.utilizationPct = uint32(utilization)
	return record
}
