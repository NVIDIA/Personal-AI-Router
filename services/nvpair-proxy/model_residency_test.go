// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

func TestReserveCandidate_PrefersPeerWithRequestedModelLoaded(t *testing.T) {
	const model = "gemma"
	profile, ok := profileFor("lmstudio")
	require.True(t, ok)
	discovery := NewDiscovery()
	add := func(id, ip, loaded string) {
		t.Helper()
		node, routable := subscribedToNode(profile, noderec.DirectoryNode{
			HostUUID: id, IP: ip, Trusted: true, IdentityVerification: noderec.IdentityPinned,
			Services:       map[noderec.ServiceKey]noderec.ServiceStatus{profile.DiscoveryService: {Port: 1234}},
			ModelsByEngine: map[string][]string{profile.Name: {model, "other"}},
			LoadedByEngine: map[string][]string{profile.Name: {loaded}},
		})
		require.True(t, routable, "node %s should advertise LM Studio", id)
		require.True(t, discovery.AddManual(node))
	}
	const cold = "11111111-1111-1111-1111-111111111111"
	const warm = "22222222-2222-2222-2222-222222222222"
	add(cold, "192.0.2.10", "other")
	add(warm, "192.0.2.20", model)

	cases := []struct {
		name         string
		warmPending  int
		warmCooling  bool
		selectedNode string
		want         string
	}{
		{name: "equal load prefers the resident model", want: warm},
		{name: "less loaded node still wins", warmPending: 1, want: cold},
		{name: "cooldown still demotes the resident node", warmCooling: true, want: cold},
		{name: "eligible manual selection still wins", selectedNode: cold, want: cold},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			proxy := testProxy(profile, discovery, 11435)
			applySnapshot(proxy, schedulerwire.Priority{
				Nodes: []string{cold, warm},
				Ranks: []schedulerwire.NodeRank{{ID: cold, Rank: 0}, {ID: warm, Rank: 1, Pending: test.warmPending}},
			})
			facade := proxy.soleFacade()
			if test.selectedNode != "" {
				facade.SetSelected(test.selectedNode)
			}
			if test.warmCooling {
				proxy.noteNoFirstByte(warm, time.Now())
			}
			candidates := facade.resolveCandidates(model)
			require.Len(t, candidates, 2)

			ordered, _ := proxy.reserveCandidate(facade, candidates)

			require.Equal(t, test.want, ordered[0].id)
		})
	}
}

func TestDiscoveryNodes_UsesResidencyFromTheLatestLocalDirectoryEntry(t *testing.T) {
	discovery := NewDiscovery()
	discovery.SetLocal(Node{ID: "local", Models: []string{"gemma", "other"}})
	discovery.SetSubscribed([]Node{{ID: "local", loadedModels: []string{"gemma"}}})

	nodes := discovery.Nodes()
	require.Len(t, nodes, 1)
	require.Equal(t, []string{"gemma", "other"}, nodes[0].Models)
	require.Equal(t, []string{"gemma"}, nodes[0].loadedModels)

	discovery.SetSubscribed(nil)
	require.Empty(t, discovery.Nodes()[0].loadedModels)
}
