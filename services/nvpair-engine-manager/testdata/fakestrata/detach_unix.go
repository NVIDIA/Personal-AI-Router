// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detachChild starts the server in a new session so it keeps running after the
// launching CLI exits, which is how `strata launch` daemonizes and why
// engine-manager follows the health endpoint instead of owning the process.
func detachChild(child *exec.Cmd) {
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
