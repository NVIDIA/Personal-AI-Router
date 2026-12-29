// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// (The lsof fixture keeps a real SIZE/OFF column so a parser that counts
// columns, instead of locating the NAME field, fails the same way it would
// on real output.)

func TestParseLsofListen_PicksLoopbackListenersOnly(t *testing.T) {
	out := `COMMAND  PID USER   FD   TYPE             DEVICE SIZE/OFF NODE NAME
node    4242 steven   18u  IPv4 0x6526f8411f6b3b09      0t0  TCP 127.0.0.1:47831 (LISTEN)
node    4242 steven   19u  IPv6 0x6526f8411f6b3b10      0t0  TCP [::1]:47832 (LISTEN)
node    4242 steven   20u  IPv4 0x6526f8411f6b3b11      0t0  TCP 10.0.0.5:9999 (LISTEN)
node    4242 steven   21u  IPv4 0x6526f8411f6b3b12      0t0  TCP 127.0.0.1:55555->127.0.0.1:80 (ESTABLISHED)
`
	assert.Equal(t, []int{47831, 47832}, parseLsofListen(out))
}

func TestParseLsofListen_MalformedOutputIsEmpty(t *testing.T) {
	assert.Empty(t, parseLsofListen("lsof: statement error\n"))
	assert.Empty(t, parseLsofListen(""))
	assert.Empty(t, parseLsofListen("TCP garbage\n"))
}

func TestParseSSListen_PicksMatchingPIDPorts(t *testing.T) {
	out := `State  Recv-Q Send-Q Local Address:Port  Peer Address:Port Process
LISTEN 0      511    127.0.0.1:47831       0.0.0.0:*    users:(("node",pid=4242,fd=18))
LISTEN 0      128    [::1]:47832           [::]:*       users:(("node",pid=4242,fd=22))
LISTEN 0      128    127.0.0.1:9999        0.0.0.0:*    users:(("other",pid=1,fd=7))
LISTEN 0      128    0.0.0.0:22            0.0.0.0:*    users:(("sshd",pid=4242,fd=3))
`
	assert.Equal(t, []int{47831, 47832}, parseSSListen(out, 4242))
}
