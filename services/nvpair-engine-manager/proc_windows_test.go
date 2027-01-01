// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"net"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner-PID listener table is the only pid→port channel on Windows, so
// the test proves it against a live loopback listener owned by this very
// process: the port PAIR would route through must come back from the table.
func TestListenPortsForPID_FindsThisProcessListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	ports, ok := listenPortsForPID(os.Getpid())
	require.True(t, ok, "the listener table must answer for this process, not fail closed")
	assert.Contains(t, ports, port, "the in-process loopback listener is missing from the table walk")
}
