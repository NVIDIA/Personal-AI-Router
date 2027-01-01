// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExecCommandSpawnsBatchFileArgv0 is the Windows regression pin for the
// probe result the whole Windows manifest rests on: exec.Command runs a
// .cmd path as argv[0] directly, and a spaced value reaches it as one quoted argument.
func TestExecCommandSpawnsBatchFileArgv0(t *testing.T) {
	batch := filepath.Join(t.TempDir(), "strata.cmd")
	require.NoError(t, os.WriteFile(batch, []byte("@echo off\r\necho [%*]\r\n"), 0o644))
	out, err := exec.Command(batch, "--preset", "UD-Q4_K_XL 128K").CombinedOutput()
	require.NoError(t, err, "spawning a .cmd argv[0] failed: %s", out)
	require.Contains(t, string(out), `--preset "UD-Q4_K_XL 128K"`,
		"a spaced argument must arrive quoted as one argv element")
}
