// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// growSparse makes path report size bytes without using that much disk.
// Extending a file leaves a hole on the Linux and macOS filesystems, so a
// plain truncate is enough here.
func growSparse(t *testing.T, path string, size int64) {
	t.Helper()
	require.NoError(t, os.Truncate(path, size))
}
