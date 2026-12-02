// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stop confirms that the listener on a managed port is PAIR's own engine by
// comparing its executable with the engine's install path. macOS has no /proc,
// so that path has to come from the kernel's record of the exec.
//
// The copy lives under t.TempDir, which on macOS sits below /var, a symlink to
// /private/var. The expected path is the unresolved one PAIR launched, because
// that is the form binPath has.
func TestExecImage_ReportsThePathAnEngineWasStartedFrom(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-engine")
	copyFile(t, fakeEngineBin, bin)
	port, err := freePort()
	require.NoError(t, err)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "OLLAMA_HOST=127.0.0.1:"+strconv.Itoa(port))
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	waitPortServing(t, port)

	assert.Equal(t, bin, execImage(cmd.Process.Pid))
}

// A PID that names no process cannot be confirmed as anything, so Stop must
// decline rather than act on it.
func TestExecImage_ReturnsNothingForAMissingProcess(t *testing.T) {
	assert.Empty(t, execImage(-1), "negative PID")
	assert.Empty(t, execImage(0x7ffffff0), "PID beyond the process table")
}
