// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// See CreateProcess dwCreationFlags. DETACHED_PROCESS gives the server no
// console of its own, and CREATE_NEW_PROCESS_GROUP keeps it out of this
// process's group so a console Ctrl+C on the CLI does not reach it - the
// nearest equivalent to the unix session detach, and enough for the contract
// the fake models: the server outlives the CLI that started it, and the only
// way to stop it is `launch --stop`.
const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
)

func detachChild(child *exec.Cmd) {
	child.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup | detachedProcess,
	}
}
