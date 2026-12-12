// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"nvpair-shared/netpick"
	"nvpair-shared/noderec"
)

// toDirectoryNode projects announcement claims for display and authentication.
// A claimed UUID or principal never grants trust.
func toDirectoryNode(raw RawNode) (noderec.DirectoryNode, bool) {
	rec := noderec.ParseTXT(raw.TXT)
	if rec.HostUUID == "" {
		slog.Warn("skipping _nvpair-node record without uuid=; cannot key it by a stable identity",
			"instance", raw.ID, "addrs", raw.Addresses)
		return noderec.DirectoryNode{}, false
	}
	// netpick.Candidates unions the record's own ip= / ips= with whatever the
	// browse resolved, preserving the node's order and appending the rest.
	ips := netpick.Candidates(raw.TXT, raw.Addresses)
	var ip string
	if len(ips) > 0 {
		ip = ips[0]
	}
	svcs := make(map[noderec.ServiceKey]noderec.ServiceStatus, len(rec.Services))
	for k, port := range rec.Services {
		svcs[k] = noderec.ServiceStatus{Port: port}
	}
	return noderec.DirectoryNode{
		DiscoveryRecordID:    discoveryRecordID(raw, rec.Services[noderec.ServiceNodeInfo], ips),
		IdentityVerification: noderec.IdentityUnverified,
		HostUUID:             rec.HostUUID,
		Name:                 raw.ID,
		IP:                   ip,
		IPs:                  ips,
		ClusterUUID:          rec.ClusterUUID,
		Services:             svcs,
		// Models are absent from announcements. Only the verified peer record
		// receives them through the authenticated engine-manager refresh.
		LastSeen: time.Now().Unix(),
	}, true
}

// nodeDiscoveryRecordID identifies a connection candidate, not its claimed owner.
// Its inputs are the mDNS service instance name, the advertised node-info port,
// and the address set; address ordering and UUID or principal claims do not change
// that identity.
//
// The SRV target (RawNode.Host) is not an input, and must not become one. It is a
// host label PAIR claims for itself (noderec.HostLabel), so its value carries a
// host-identity claim from the network, and it moves on its own: a host whose
// config directory cannot be written and has no saved identity to read mints a
// new node UUID each start (nodeid.Resolve), so its label — and every record ID
// that hashed it — would change every boot. Every element of
// discoveryRecordID's input list is part of the key, so adding a field back
// there re-keys every unverified discovery fleet-wide rather than only new ones.
func nodeDiscoveryRecordID(raw RawNode) string {
	rec := noderec.ParseTXT(raw.TXT)
	return discoveryRecordID(raw, rec.Services[noderec.ServiceNodeInfo], netpick.Candidates(raw.TXT, raw.Addresses))
}

// discoveryRecordID is the only producer of the "observation:" record ID prefix,
// shared by the browser's key and the projected directory record so they cannot
// drift. Its inputs are the connection candidate alone; see nodeDiscoveryRecordID
// before changing them.
func discoveryRecordID(raw RawNode, nodeInfoPort int, addresses []string) string {
	addresses = slices.Clone(addresses)
	sort.Strings(addresses)
	fields := []string{raw.ID, strconv.Itoa(nodeInfoPort)}
	fields = append(fields, addresses...)
	return fmt.Sprintf("observation:%x", sha256.Sum256([]byte(fmt.Sprintf("%q", fields))))
}

// directory keeps canonical hosts by UUID and unverified discoveries by their
// scanner-assigned record ID. A network claim cannot select a canonical key.
// The mutex covers whole changes, such as removing a discovery record and storing
// its verified peer. sync.Map alone only protects individual map operations.
type directory struct {
	mu    sync.RWMutex
	nodes map[string]noderec.DirectoryNode
}

func newDirectory() *directory {
	return &directory{nodes: make(map[string]noderec.DirectoryNode)}
}

// upsert stores a node and reports whether it was new (vs. an update).
func (d *directory) upsert(n noderec.DirectoryNode) (isNew bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, existed := d.nodes[directoryKey(n)]
	d.nodes[directoryKey(n)] = n
	return !existed
}

// directoryKey keeps unverified claims outside the canonical host namespace.
func directoryKey(n noderec.DirectoryNode) string {
	if n.IdentityVerification == noderec.IdentityUnverified {
		return n.DiscoveryRecordID
	}
	return n.HostUUID
}

// promote atomically replaces the authenticated discovery with its peer record.
// Model and alias fields survive only while their authenticated source remains
// unchanged: they arrived on the same engine-manager fetch, so they enter and
// age together.
func (d *directory) promote(candidateID string, n noderec.DirectoryNode) (removed noderec.DirectoryNode, discovered, changed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	removed = d.nodes[candidateID]
	delete(d.nodes, candidateID)
	old, present := d.nodes[n.HostUUID]
	if present {
		if sameModelSource(old, n) {
			n.Models, n.ModelsByEngine, n.LoadedByEngine = old.Models, old.ModelsByEngine, old.LoadedByEngine
			n.DownloadedByEngine = old.DownloadedByEngine
			n.Aliases = old.Aliases
		}
		n.LastSeen = old.LastSeen
	}
	changed = !present || !old.Equals(n)
	if changed {
		n.LastSeen = time.Now().Unix()
	}
	d.nodes[n.HostUUID] = n
	return removed, !present, changed
}

// sameModelSource binds model inventory to the peer's proof and engine-manager
// endpoint, including every address that a model fetch may use for failover.
func sameModelSource(a, b noderec.DirectoryNode) bool {
	port := a.Services[noderec.ServiceEngineManager].Port
	return port > 0 && port == b.Services[noderec.ServiceEngineManager].Port &&
		a.IdentityVerification == b.IdentityVerification &&
		a.DiscoveryRecordID == b.DiscoveryRecordID && a.ClusterUUID == b.ClusterUUID &&
		slices.Equal(a.CandidateIPs(), b.CandidateIPs())
}

// remove drops a canonical host or a discovery by its storage key.
func (d *directory) remove(hostUUID string) (existed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, existed = d.nodes[hostUUID]
	delete(d.nodes, hostUUID)
	return existed
}

// get returns a canonical host by UUID or an unverified discovery by record ID.
func (d *directory) get(hostUUID string) (noderec.DirectoryNode, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	n, ok := d.nodes[hostUUID]
	return n, ok
}

// snapshot returns the directory, optionally filtered to nodes advertising a
// given service, sorted by hostUuid for stable rendering. An empty filter
// returns every node.
func (d *directory) snapshot(filter noderec.ServiceKey) []noderec.DirectoryNode {
	d.mu.RLock()
	out := make([]noderec.DirectoryNode, 0, len(d.nodes))
	for _, n := range d.nodes {
		if filter != "" && !n.HasService(filter) {
			continue
		}
		out = append(out, n)
	}
	d.mu.RUnlock()
	slices.SortFunc(out, func(a, b noderec.DirectoryNode) int {
		if a.HostUUID == b.HostUUID {
			return cmp.Compare(a.DiscoveryRecordID, b.DiscoveryRecordID)
		}
		return cmp.Compare(a.HostUUID, b.HostUUID)
	})
	return out
}

type localInfoResult uint8

const (
	localInfoMissing localInfoResult = iota
	localInfoUnchanged
	localInfoUpdated
)

// applyLocalInfo updates hardware while preserving the current model inventory.
// The daemon holds peerMu through mutation and publication to order the resulting
// full-node notification with model updates.
// Measurement-only changes retain LastSeen and do not report a directory update.
func (d *directory) applyLocalInfo(info noderec.NodeInfo) (noderec.DirectoryNode, localInfoResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	node, present := d.nodes[info.HostUUID]
	if !present {
		return node, localInfoMissing
	}
	previous := node
	node.GPUs, node.CPU, node.Memory = info.GPUs, info.CPU, info.Memory
	result := localInfoUnchanged
	if !previous.Equals(node) {
		node.LastSeen = time.Now().Unix()
		result = localInfoUpdated
	}
	d.nodes[info.HostUUID] = node
	return node, result
}

// applyModels atomically reconciles one node's model inventory from a completed
// /v1/models fetch, guarded against a node that was removed or re-addressed
// while the fetch was in flight. Both the post-authentication model sweep and
// periodic refresh use this write path through refreshNodeModels.
//
// It confirms the node still exists AND still advertises the same em endpoint
// (ip + port) the fetch targeted, so an in-flight result can never resurrect a
// removed node or overwrite one that has since been re-addressed. It then
// compares the fetched flat, per-engine, loaded, and downloaded inventories
// order-insensitively with the stored entry and, only when any changed, updates
// just the model fields in place, preserving identity, services, hardware, and
// trust from local registry publications or authenticated peer inventory.
//
// Returns the (possibly updated) node, whether the inventory changed, and
// whether the guarded apply was valid. ok == false means the result is stale
// (node gone or re-addressed) and the caller must not cache or emit it.
func (d *directory) applyModels(hostUUID, ip string, emPort int, inventory modelInventory) (node noderec.DirectoryNode, changed, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, present := d.nodes[hostUUID]
	if !present {
		return noderec.DirectoryNode{}, false, false
	}
	em, has := n.Services[noderec.ServiceEngineManager]
	if !has || n.IP != ip || em.Port != emPort {
		return n, false, false
	}
	if sameStringSet(n.Models, inventory.models) &&
		sameByEngine(n.ModelsByEngine, inventory.byEngine) &&
		sameByEngine(n.LoadedByEngine, inventory.loadedByEngine) &&
		sameByEngine(n.DownloadedByEngine, inventory.downloadedByEngine) &&
		sameAliases(n.Aliases, inventory.aliases) {
		return n, false, true
	}
	inventory.applyTo(&n)
	d.nodes[hostUUID] = n
	return n, true, true
}

// sameByEngine reports whether two per-engine model maps are semantically equal:
// the same set of engine keys, each mapping to the same set of model names
// (order-insensitive). A nil and an empty map compare equal (both mean "no
// per-engine attribution").
func sameByEngine(a, b map[string][]string) bool {
	return maps.EqualFunc(a, b, sameStringSet)
}

// sameAliases reports whether two announced alias lists mean the same thing:
// otherwise the pairs must match element for element (name and target,
// order-sensitive). A synonym names a model rather than a host, so one list
// compares as the two strings per entry that it is. Getting this false is what
// turns a peer's alias edit into a change push, so the routers downstream of the
// relay see it on the sweep that noticed it rather than never.
//
// A nil and an empty list do not mean the same thing and must not compare equal:
// nil is "the announcing node has not reported a document" and empty is "this
// node configures none", and a node that upgrades into reporting an empty
// document has to be seen to have changed, or the machines reading it keep
// believing nobody told them anything.
func sameAliases(a, b []noderec.ModelAlias) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}
