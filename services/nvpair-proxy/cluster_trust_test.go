// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
)

// TestResolveCandidatesFollowsLivePinSet reproduces the join ordering that made
// a freshly-joined node route to nobody. The peer is discovered BEFORE this node
// has any cluster identity, and its discovery record never changes again — which
// is the normal steady state, because the relay only re-sends a node when its
// mDNS record actually moves. Routing must still pick the peer up the moment the
// pin lands, and drop it again the moment the pin is removed, because it reads
// the live pin set rather than a trust flag cached at discovery time.
func TestResolveCandidates_FollowsLivePinSet(t *testing.T) {
	const peerUUID = "58991a8e-a87f-4701-8313-b6390bf3525c"
	clusterDir := filepath.Join(t.TempDir(), "cluster")

	disc := NewDiscovery()
	disc.SetSubscribed([]Node{{
		ID: "peer-a", Host: "peer-a", Port: 11434,
		Addresses:   []string{"192.0.2.10"},
		IP:          "192.0.2.10",
		ClusterUUID: peerUUID,
	}})
	p := testProxy(anyProfile(t), disc, 11435)
	p.mesh = clustertrust.Open(clusterDir)

	// Pre-join: no identity, no pins, so the peer is not a routable target.
	require.Empty(t, p.soleFacade().resolveCandidates(""), "pre-join candidates")

	// The cluster-manager lands the join on disk while the proxy is running. No
	// new discovery snapshot arrives — the peer's mDNS record has not changed.
	clustertrusttest.Join(t, clusterDir, "cluster-xyz", "d5fe8c42-8c6d-4e95-87a5-1fa04110a153", peerUUID)

	cands := p.soleFacade().resolveCandidates("")
	require.Len(t, cands, 1, "post-join candidates")
	require.Equal(t, "peer-a", cands[0].id, "post-join candidate (%v)", peerUUID)
	require.Equal(t, peerUUID, cands[0].peerUUID, "post-join candidate (%v)", peerUUID)
	require.Equal(t, "https", cands[0].url.Scheme, "post-join candidate (%v)", peerUUID)

	// Removing the peer from the cluster retires it as a target just as promptly,
	// again with no discovery event involved.
	clustertrusttest.RemovePeerPin(t, clusterDir, peerUUID)
	require.Empty(t, p.soleFacade().resolveCandidates(""), "post-removal candidates")
}

// TestResolveCandidatesRejectsUnpinnedClusteredPeer keeps the isolation property
// honest now that trust is read locally: a peer that advertises a cluster
// principal we hold no pin for is not routable, even though this node is itself
// a healthy cluster member. Two clusters on one LAN must not route to each other.
func TestResolveCandidates_RejectsUnpinnedClusteredPeer(t *testing.T) {
	clusterDir := filepath.Join(t.TempDir(), "cluster")
	clustertrusttest.Join(t, clusterDir, "cluster-ours", "d5fe8c42-8c6d-4e95-87a5-1fa04110a153", "7419875f-c9cd-44be-8f6a-dff85c717ea6")

	disc := NewDiscovery()
	disc.SetSubscribed([]Node{{
		ID: "7fbf8a8b-90bc-4b2b-8650-cc8b0714b739", Host: "7fbf8a8b-90bc-4b2b-8650-cc8b0714b739", Port: 11434,
		Addresses:   []string{"192.0.2.30"},
		IP:          "192.0.2.30",
		ClusterUUID: "639e701d-20f8-40a4-8e8f-1348de105e8f",
	}})
	p := testProxy(anyProfile(t), disc, 11435)
	p.mesh = clustertrust.Open(clusterDir)

	require.Empty(t, p.soleFacade().resolveCandidates(""), "candidates")
}

// A manual entry that proved a pinned cluster identity must be dialed over
// mTLS like a relay peer. If the pin is later removed, the candidate must
// disappear instead of falling back to the plaintext manual bypass.
func TestResolveCandidates_ManualPinnedPeerUsesMTLSAndNeverDowngrades(t *testing.T) {
	const peerUUID = "58991a8e-a87f-4701-8313-b6390bf3525c"
	clusterDir := filepath.Join(t.TempDir(), "cluster")
	clustertrusttest.Join(t, clusterDir, "cluster-xyz", "d5fe8c42-8c6d-4e95-87a5-1fa04110a153", peerUUID)

	disc := NewDiscovery()
	disc.AddManual(Node{
		ID: peerUUID, Host: "192.0.2.10", Port: 11434,
		Addresses: []string{"192.0.2.10"}, IP: "192.0.2.10",
		ClusterUUID: peerUUID,
	})
	p := testProxy(anyProfile(t), disc, 11435)
	p.mesh = clustertrust.Open(clusterDir)

	cands := p.soleFacade().resolveCandidates("")
	require.Len(t, cands, 1, "pinned manual candidates")
	require.Equal(t, peerUUID, cands[0].peerUUID, "pinned manual peer")
	require.Equal(t, "https", cands[0].url.Scheme, "pinned manual scheme")

	clustertrusttest.RemovePeerPin(t, clusterDir, peerUUID)
	require.Empty(t, p.soleFacade().resolveCandidates(""), "unpinned manual peer must not downgrade to plaintext")
}

// The broker hands a pinned manual peer to the proxy as node/add-manual with
// its clusterUuid. That field is internal routing metadata, so it must land
// on the routing node without becoming part of Node's outward JSON.
func TestAddManual_CarriesClusterIdentityFromBrokerPayload(t *testing.T) {
	const peerUUID = "58991a8e-a87f-4701-8313-b6390bf3525c"
	disc := NewDiscovery()
	p := testProxy(anyProfile(t), disc, 11435)
	id := json.RawMessage(`1`)
	p.handleMessage(&Message{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  "ollama:node/add-manual",
		Params: json.RawMessage(`{"id":"` + peerUUID + `","host":"192.0.2.10","port":11434,` +
			`"addresses":["192.0.2.10"],"models":["llama3.2:latest"],"clusterUuid":"` + peerUUID + `"}`),
	})

	nodes := disc.Nodes()
	require.Len(t, nodes, 1, "manual nodes")
	require.Equal(t, peerUUID, nodes[0].ClusterUUID, "manual node cluster identity")
	encoded, err := json.Marshal(nodes[0].withPrimaryIP())
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "clusterUuid", "outward node JSON")
}

// A manual entry with no cluster identity is the deliberate plaintext
// bypass for an unpaired endpoint the user configured explicitly.
func TestResolveCandidates_UnpairedManualNodeStaysPlaintext(t *testing.T) {
	disc := NewDiscovery()
	disc.AddManual(Node{
		ID: "manual-lab", Host: "192.0.2.10", Port: 11434,
		Addresses: []string{"192.0.2.10"}, IP: "192.0.2.10",
	})
	p := testProxy(anyProfile(t), disc, 11435)

	cands := p.soleFacade().resolveCandidates("")
	require.Len(t, cands, 1, "unpaired manual candidates")
	require.Empty(t, cands[0].peerUUID, "unpaired manual peer")
	require.Equal(t, "http", cands[0].url.Scheme, "unpaired manual scheme")
}
