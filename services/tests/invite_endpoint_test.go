// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"nvpair-shared/noderec"
)

func TestClusterInvite_PairsOnSelectedOrEnteredRemotePort(t *testing.T) {
	startPeer := func(t *testing.T) (*cmProc, int) {
		t.Helper()
		peer := startCM(t, t.TempDir(), 0)
		t.Cleanup(peer.stop)
		identity := decodeResult[struct{ PairingPort int }](t, peer.call("cluster:get-node-id", nil))
		require.Positive(t, identity.PairingPort)
		return peer, identity.PairingPort
	}
	for _, tc := range []struct {
		name, host string
		selected   bool
	}{
		{name: "selected discovery", host: "127.0.0.1", selected: true},
		{name: "typed IPv4 endpoint", host: "127.0.0.1"},
		{name: "typed hostname", host: "localhost"},
		{name: "typed bracketed IPv6 endpoint", host: "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.host == "::1" {
				listener, err := net.Listen("tcp6", "[::1]:0")
				if err != nil {
					t.Skipf("IPv6 loopback unavailable: %v", err)
				}
				require.NoError(t, listener.Close())
			}
			sender, senderPort := startPeer(t)
			receiver, receiverPort := startPeer(t)
			require.NotEqual(t, senderPort, receiverPort)
			params := map[string]string{"address": net.JoinHostPort(tc.host, strconv.Itoa(receiverPort))}
			if tc.selected {
				row := noderec.DirectoryNode{
					DiscoveryRecordID: "observation:fixture", HostUUID: "receiver", Name: "receiver",
					IP: tc.host, IdentityVerification: noderec.IdentityUnverified,
					Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceCluster: {Port: receiverPort}},
				}
				writeNotification(t, sender.stdin, noderec.NotifyNodes, noderec.GetNodesResult{Nodes: []noderec.DirectoryNode{row}})
				params = map[string]string{"address": tc.host, "nodeId": row.DiscoveryRecordID}
			}
			type invitation struct{ InviteID, State, Pin string }
			invite := decodeResult[invitation](t, sender.call("cluster:invite-node", params))
			require.Equal(t, "pending", invite.State)
			receiver.waitNotify("cluster:invite-received")
			res := decodeResult[struct{ State string }](t, receiver.call("cluster:respond-to-invite", map[string]any{
				"inviteId": invite.InviteID, "accept": true, "pin": invite.Pin,
			}))
			require.Equal(t, "paired", res.State)
			waitInviteState(t, sender, invite.InviteID, "paired")
		})
	}
	t.Run("invalid or conflicting port never starts pairing", func(t *testing.T) {
		sender, _ := startPeer(t)
		for _, address := range []string{"host:0", "host:65536", "[::1]:bad", ":14321", "[::1]:14322"} {
			result := sender.callExpectError("cluster:invite-node", map[string]any{"address": address, "port": 14321})
			require.NotNil(t, result.Error, address)
			require.EqualValues(t, -32602, result.Error.Code, address)
		}
	})
}
