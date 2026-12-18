// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// parseWiredLimitMB converts a Metal wired-limit value in MiB to bytes.
//
// It lives in an untagged file on purpose. The conversion is pure arithmetic,
// and the figure it produces is the capacity a unified GPU publishes, so
// pinning it has to run wherever `go test` runs. The CI services job is
// ubuntu-latest only, which means anything behind `//go:build darwin` — including
// the sysctl read itself — compiles on the macOS build job but never has a test
// executed against it there.
func parseWiredLimitMB(mb uint64) uint64 {
	return mb * 1024 * 1024
}
