// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

const statsTickInterval = time.Second

type darwinCPUTimes struct {
	idle  float64
	total float64
	valid bool
}

type darwinGPUReading struct {
	inventory          []GPUInfo
	stats              map[string]gpuStat
	utilizationSamples int
	sampledAt          time.Time
}

type statsCollector struct {
	latest    atomic.Pointer[statsSnapshot]
	latestGPU atomic.Pointer[darwinGPUReading]

	prevCPU darwinCPUTimes
	readCPU func() darwinCPUTimes
	// readMemory yields the node's system memory usage in bytes, or false when the
	// host cannot report it. What the figure means is defined next to the reader:
	// readDarwinMemoryUsed in memory_used_darwin.go on macOS, and the per-OS
	// equivalents beside it.
	readMemory func() (uint64, bool)
	readGPU    func(context.Context) (darwinGPUReading, error)
	interval   time.Duration

	gpuWarning sync.Once
	cancel     context.CancelFunc
	done       sync.WaitGroup
	stopOnce   sync.Once
}

func startStatsCollector() *statsCollector {
	return newDarwinStatsCollector(
		readDarwinCPUTimes,
		readDarwinMemoryUsed,
		readDarwinGPUStats,
		statsTickInterval,
	)
}

func newDarwinStatsCollector(
	readCPU func() darwinCPUTimes,
	readMemory func() (uint64, bool),
	readGPU func(context.Context) (darwinGPUReading, error),
	interval time.Duration,
) *statsCollector {
	ctx, cancel := context.WithCancel(context.Background())
	c := &statsCollector{
		readCPU:    readCPU,
		readMemory: readMemory,
		readGPU:    readGPU,
		interval:   interval,
		cancel:     cancel,
	}
	c.latest.Store(initialDarwinMemorySnapshot(readMemory))
	c.prevCPU = readCPU()
	c.done.Go(func() { c.runSystem(ctx) })
	c.done.Go(func() { c.runGPU(ctx) })
	return c
}

func initialDarwinMemorySnapshot(readMemory func() (uint64, bool)) *statsSnapshot {
	snap := &statsSnapshot{}
	if used, ok := readMemory(); ok {
		snap.MemUsedBytes = used
		snap.MemUsedSampled = true
	}
	return snap
}

func (c *statsCollector) runSystem(ctx context.Context) {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.latest.Store(c.decodeSystemSnapshot())
		}
	}
}

func (c *statsCollector) runGPU(ctx context.Context) {
	for {
		c.collectGPU(ctx)
		timer := time.NewTimer(c.interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *statsCollector) collectGPU(ctx context.Context) {
	reading, err := c.readGPU(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.gpuWarning.Do(func() {
				slog.Warn("ioreg GPU metrics unavailable; retrying", "err", err)
			})
		}
		return
	}
	if len(reading.stats) == 0 {
		return
	}
	if reading.utilizationSamples > 0 {
		reading.sampledAt = time.Now()
		c.latestGPU.Store(&reading)
		return
	}
	previous := c.latestGPU.Load()
	if previous == nil || previous.sampledAt.IsZero() {
		c.latestGPU.Store(&reading)
	}
}

func (c *statsCollector) decodeSystemSnapshot() *statsSnapshot {
	snap := &statsSnapshot{}
	cur := c.readCPU()
	snap.CPUUtilPct = darwinCPUUtilization(c.prevCPU, cur)
	if cur.valid {
		c.prevCPU = cur
	}
	if used, ok := c.readMemory(); ok {
		snap.MemUsedBytes = used
		snap.MemUsedSampled = true
	}
	return snap
}

func (c *statsCollector) Snapshot() statsSnapshot {
	p := c.latest.Load()
	if p == nil {
		return statsSnapshot{}
	}
	snap := *p
	if gpu := c.latestGPU.Load(); gpu != nil {
		snap.GPU = gpu.stats
		snap.GPUInventory = gpu.inventory
		snap.GPUSampledAt = gpu.sampledAt
	}
	return snap
}

func (c *statsCollector) Stop() {
	c.stopOnce.Do(func() {
		c.cancel()
		c.done.Wait()
	})
}

func readDarwinCPUTimes() darwinCPUTimes {
	times, err := cpu.Times(false)
	if err != nil || len(times) != 1 {
		slog.Debug("read Darwin CPU times failed", "err", err)
		return darwinCPUTimes{}
	}
	t := times[0]
	total := t.User + t.System + t.Idle + t.Nice
	if total <= 0 {
		return darwinCPUTimes{}
	}
	return darwinCPUTimes{idle: t.Idle, total: total, valid: true}
}

func darwinCPUUtilization(prev, cur darwinCPUTimes) uint32 {
	if !prev.valid || !cur.valid || cur.total < prev.total || cur.idle < prev.idle {
		return 0
	}
	totalDelta := cur.total - prev.total
	idleDelta := cur.idle - prev.idle
	if totalDelta <= 0 || idleDelta > totalDelta {
		return 0
	}
	return uint32(math.Round((totalDelta - idleDelta) * 100 / totalDelta))
}

func readDarwinGPUStats(ctx context.Context) (darwinGPUReading, error) {
	data, err := readDarwinIORegistryContext(ctx)
	if err != nil {
		return darwinGPUReading{}, err
	}
	return dynamicGPUReadingFromIORegistry(data, gpuPoolBudgetBytes())
}

func dynamicGPUReadingFromIORegistry(data []byte, gpuBudget uint64) (darwinGPUReading, error) {
	records, err := parseIORegistryGPUs(data, gpuBudget)
	if err != nil {
		return darwinGPUReading{}, err
	}
	reading := darwinGPUReading{
		inventory: make([]GPUInfo, 0, len(records)),
		stats:     make(map[string]gpuStat, len(records)),
	}
	for _, record := range records {
		reading.inventory = append(reading.inventory, GPUInfo{
			Name:      record.name,
			VramBytes: record.vramTotal,
			statsKey:  record.statsKey,
			poolKind:  record.poolKind,
		})
		if record.utilizationValid {
			reading.utilizationSamples++
		}
		reading.stats[record.statsKey] = gpuStat{
			VRAMUsed:        record.vramUsed,
			VRAMUsedSampled: record.vramUsedSampled,
			UtilizationPct:  record.utilizationPct,
		}
	}
	return reading, nil
}
