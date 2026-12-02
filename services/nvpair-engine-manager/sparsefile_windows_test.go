// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// growSparse makes path report size bytes without using that much disk. NTFS
// reserves clusters for the whole length of a file it extends unless the file
// is marked sparse first, so a fixture standing in for 16 GB of model weights
// would otherwise need 16 GB free on the temp volume.
func growSparse(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer func() { assert.NoError(t, f.Close()) }()

	var returned uint32
	err = windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil)
	require.NoError(t, err, "mark %s sparse", path)
	require.NoError(t, f.Truncate(size))
}
