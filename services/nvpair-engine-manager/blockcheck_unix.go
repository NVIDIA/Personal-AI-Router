// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

// markerProcessLive probes the recorded process without ever signalling it.
// Strata records a process creation time in its markers on Windows only,
// so on unix there is nothing to compare against and existence alone decides.
func markerProcessLive(pid int64, started int64, haveStarted bool) bool {
	return pidAlive(int(pid))
}
