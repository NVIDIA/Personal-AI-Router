// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os/exec"
	"time"

	"nvpair-shared/noderec"
)

const (
	ioRegistryPath    = "/usr/sbin/ioreg"
	ioRegistryTimeout = 3 * time.Second
)

func detectGPUs() []GPUInfo {
	data, err := readDarwinIORegistry()
	if err != nil {
		log.Printf("GPU detection error: %v", err)
		return nil
	}
	budget := gpuPoolBudgetBytes()
	gpus, err := staticGPUsFromIORegistry(data, budget)
	if err != nil {
		log.Printf("GPU detection error: %v", err)
		return nil
	}
	// A missing wired limit is a capability loss rather than a transient read:
	// every unified GPU on this host reports no capacity until it is fixed. It
	// is reported once here, at startup enumeration, because the figure is
	// memoized for the process lifetime — the collector's per-sample calls
	// reuse this read's result rather than performing another one — so this one
	// report covers every response the process will ever publish. Warn because
	// the default log level does not render Debug. This matches how the other
	// platforms report losing a figure they would otherwise publish.
	if budget == 0 {
		for _, gpu := range gpus {
			if gpu.poolKind == noderec.MemoryPoolUnified {
				slog.Warn("iogpu.wired_limit_mb unavailable; unified GPUs will report no capacity")
				break
			}
		}
	}
	return gpus
}

func readDarwinIORegistry() ([]byte, error) {
	return readDarwinIORegistryContext(context.Background())
}

func readDarwinIORegistryContext(parent context.Context) ([]byte, error) {
	return readDarwinIORegistryWithRunner(parent, ioRegistryTimeout, func(ctx context.Context) ([]byte, error) {
		return exec.CommandContext(
			ctx,
			ioRegistryPath,
			"-a",
			"-r",
			"-d",
			"1",
			"-c",
			"IOAccelerator",
		).Output()
	})
}

func readDarwinIORegistryWithRunner(
	parent context.Context,
	timeout time.Duration,
	run func(context.Context) ([]byte, error),
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	data, err := run(ctx)
	if err != nil {
		return nil, fmt.Errorf("query IOAccelerator: %w", err)
	}
	return data, nil
}

func staticGPUsFromIORegistry(data []byte, gpuBudget uint64) ([]GPUInfo, error) {
	records, err := parseIORegistryGPUs(data, gpuBudget)
	if err != nil {
		return nil, err
	}
	gpus := make([]GPUInfo, 0, len(records))
	for _, record := range records {
		gpus = append(gpus, GPUInfo{
			Name:      record.name,
			VramBytes: record.vramTotal,
			statsKey:  record.statsKey,
			poolKind:  record.poolKind,
		})
	}
	return gpus, nil
}
