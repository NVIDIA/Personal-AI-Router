// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"bytes"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// execImage returns the path a macOS process was executed from, read from the
// kern.procargs2 sysctl: a 32-bit argc followed by the NUL-terminated exec
// path. It is the path as passed to exec, unresolved, so it compares directly
// with the binPath PAIR launched the engine from. A relative or unreadable
// path returns "", which keeps the caller failing closed.
func execImage(pid int) string {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(buf) <= 4 {
		return ""
	}
	path, _, found := bytes.Cut(buf[4:], []byte{0})
	if !found || !filepath.IsAbs(string(path)) {
		return ""
	}
	return string(path)
}
