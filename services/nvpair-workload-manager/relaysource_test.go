// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

// Feed a verified workload peer and an unverified copy of its UUID into the
// same snapshot. Only the verified endpoint may become a synchronization target;
// the later candidate must neither replace it nor add another target.
func TestRelayPeerSource_UnverifiedClaimsCannotReplaceVerifiedEndpoints(t *testing.T) {
	const peerAddress = "192.0.2.20"
	source := newRelayPeerSource("590f53e8-6998-47c6-8a49-8cc11a4cbe63")
	peer := noderec.DirectoryNode{
		HostUUID:             "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e",
		IdentityVerification: noderec.IdentityPinned,
		Trusted:              true,
		IP:                   peerAddress,
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{
			noderec.ServiceWorkload: {Port: 14320},
		},
	}
	candidate := peer
	candidate.IdentityVerification = noderec.IdentityUnverified
	candidate.IP = "192.0.2.30"

	source.set([]noderec.DirectoryNode{peer, candidate})

	peers, err := source.Nodes(context.Background())
	require.NoError(t, err)
	require.Len(t, peers, 1)
	assert.Equal(t, []string{peerAddress}, peers[0].Addresses)
}

func TestRelayPeerSource_RemovesPeersWhenTrustIsWithdrawn(t *testing.T) {
	const peerUUID = "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e"
	const peerAddress = "192.0.2.20"
	source := newRelayPeerSource("590f53e8-6998-47c6-8a49-8cc11a4cbe63")
	peer := noderec.DirectoryNode{
		HostUUID:             peerUUID,
		IdentityVerification: noderec.IdentityPinned,
		Trusted:              true,
		IP:                   peerAddress,
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{
			noderec.ServiceWorkload: {Port: 14320},
		},
	}
	source.set([]noderec.DirectoryNode{peer})
	peers, err := source.Nodes(context.Background())
	require.NoError(t, err)
	require.Len(t, peers, 1)
	assert.Equal(t, peerUUID, peers[0].ID)
	assert.Equal(t, []string{peerAddress}, peers[0].Addresses)

	peer.Trusted = false
	source.set([]noderec.DirectoryNode{peer})

	peers, err = source.Nodes(context.Background())
	require.NoError(t, err)
	assert.Empty(t, peers)
}

// TestSameNameDistinctUUIDPeersSurviveReplace: two peers
// that share a hostname but hold distinct hostUuids must remain two broadcast
// targets. relayPeerSource keys its map by hostUuid, but peerSet.Replace re-keys
// by PeerNode.ID — so PeerNode.ID must carry the hostUuid, not the (colliding)
// hostname, or one peer silently misses every workload broadcast.
func TestSameNameDistinctUUIDPeers_SurviveReplace(t *testing.T) {
	src := newRelayPeerSource("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	node := func(uuid, ip string) noderec.DirectoryNode {
		return noderec.DirectoryNode{
			IdentityVerification: noderec.IdentityPinned,
			Trusted:              true,
			HostUUID:             uuid,
			Name:                 "samehost",
			IP:                   ip,
			IPs:                  []string{ip, "192.168.1." + ip[len(ip)-1:]},
			Services: map[noderec.ServiceKey]noderec.ServiceStatus{
				noderec.ServiceWorkload: {Port: 14320},
			},
		}
	}
	src.set([]noderec.DirectoryNode{node("a6af7847-1b1e-4760-8c0d-e1813a6d3a09", "10.0.0.1"), node("a09e6bca-255b-4217-8f73-cb9601c80217", "10.0.0.2")})

	nodes, err := src.Nodes(context.Background())
	require.NoError(t, err)
	require.Len(t, nodes, 2)
	ids := map[string]bool{}
	wantAddresses := map[string][]string{
		"a6af7847-1b1e-4760-8c0d-e1813a6d3a09": {"10.0.0.1", "192.168.1.1"},
		"a09e6bca-255b-4217-8f73-cb9601c80217": {"10.0.0.2", "192.168.1.2"},
	}
	for _, n := range nodes {
		ids[n.ID] = true
		assert.Equal(t, wantAddresses[n.ID], n.Addresses, "addresses for %s", n.ID)
	}
	assert.Contains(t, ids, "a6af7847-1b1e-4760-8c0d-e1813a6d3a09", "PeerNode.ID must be the hostUuid")
	assert.Contains(t, ids, "a09e6bca-255b-4217-8f73-cb9601c80217", "PeerNode.ID must be the hostUuid")

	// peerSet.Replace keys the broadcast set by PeerNode.ID: both distinct-UUID
	// peers must be added, not collapsed into one under the shared hostname.
	ps := newPeerSet(14320)
	added, _ := ps.Replace(nodes)
	assert.Len(t, added, 2, "same-named peers must remain distinct")
	wantCandidates := map[string][]string{
		"a6af7847-1b1e-4760-8c0d-e1813a6d3a09": {"10.0.0.1:14320", "192.168.1.1:14320"},
		"a09e6bca-255b-4217-8f73-cb9601c80217": {"10.0.0.2:14320", "192.168.1.2:14320"},
	}
	for _, target := range ps.targets() {
		assert.Equal(t, wantCandidates[target.id], target.candidates, "candidates for %s", target.id)
	}
}

// TestSelfFilteredByUUID confirms the self-filter drops our own record by
// hostUuid, keeping a same-named peer that holds a different UUID.
func TestPeerDirectory_ExcludesLocalUUID(t *testing.T) {
	const selfUUID = "bc3b42fd-0371-4038-89ff-34eff3ef7305"
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	const name = "host"
	src := newRelayPeerSource(selfUUID)
	svc := map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceWorkload: {Port: 14320}}
	src.set([]noderec.DirectoryNode{
		{ // us
			IdentityVerification: noderec.IdentityLocal,
			HostUUID:             selfUUID,
			Name:                 name,
			IP:                   "10.0.0.1",
			Services:             svc,
		},
		{ // same name, different machine
			IdentityVerification: noderec.IdentityPinned,
			Trusted:              true,
			HostUUID:             peerUUID,
			Name:                 name,
			IP:                   "10.0.0.2",
			Services:             svc,
		},
	})
	nodes, err := src.Nodes(context.Background())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, peerUUID, nodes[0].ID, "self-filter should drop only our own UUID")
}
