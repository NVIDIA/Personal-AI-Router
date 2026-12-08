// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/engines"
	"nvpair-shared/noderec"
)

// manualNodeStatus is the subset of nvpair-manual-nodes' ManualNodeStatus the
// broker needs. Its JSON tags match the producer's so node/discovered|
// updated|removed payloads unmarshal straight into it (the GPU/CPU/memory
// sub-objects reuse the broker's discovery types, whose tags are identical).
// The ollama_* / lmstudio_* fields drive the per-engine manual→proxy bridge
// (bridgeManualNode); the rest project into the discovery store via
// manualToEnriched.
type manualNodeStatus struct {
	DiscoveryRecordID    string                       `json:"discoveryRecordId,omitempty"`
	IdentityVerification noderec.IdentityVerification `json:"identityVerification"`
	ID                   string                       `json:"id"`
	Address              string                       `json:"address"`
	OllamaUp             bool                         `json:"ollama_up"`
	OllamaPort           int                          `json:"ollama_port"`
	OllamaModels         []string                     `json:"ollama_models,omitempty"`
	LMStudioUp           bool                         `json:"lmstudio_up"`
	LMStudioPort         int                          `json:"lmstudio_port"`
	LMStudioModels       []string                     `json:"lmstudio_models,omitempty"`
	NodeInfoPort         int                          `json:"node_info_port"`
	GPUs                 []GPUInfo                    `json:"gpus"`
	CPU                  *CPUInfo                     `json:"cpu"`
	Memory               *MemoryInfo                  `json:"memory"`
	TelemetryValid       bool                         `json:"telemetryValid"`
	MSSince              int64                        `json:"msSince"`
	ObservedAt           int64                        `json:"observedAt,omitempty"`
	Preview              *noderec.NodeInfo            `json:"preview,omitempty"`
	// HostUUID is the authenticated remote identity shared with its scanner
	// record. It stays empty until a pinned hardware probe succeeds.
	HostUUID string `json:"hostUuid,omitempty"`
}

// withoutVerification keeps only the explicitly configured engine target. All
// identity-bound inventory and samples are discarded when its proof expires.
func (s manualNodeStatus) withoutVerification() manualNodeStatus {
	s.IdentityVerification = noderec.IdentityUnverified
	s.DiscoveryRecordID, s.HostUUID = "", ""
	s.GPUs, s.CPU, s.Memory = nil, nil, nil
	s.TelemetryValid, s.MSSince = false, 0
	s.ObservedAt = 0
	s.Preview = nil
	return s
}

type manualNodeStatusEntry struct {
	key              string
	status           manualNodeStatus
	receivedAt       time.Time
	peerHostUUID     string
	peerBindingSaved bool
	peerHint         noderec.ManualPeerHint
}

func (e manualNodeStatusEntry) enriched() EnrichedNode {
	node := manualToEnriched(e.status, e.receivedAt)
	node.manualPeerHostUUID = e.peerHostUUID
	return node
}

// manualNodeRemoveParams distinguishes a worker entry ID from a broker node key.
// The caller must supply exactly one selector.
type manualNodeRemoveParams struct {
	ID     string `json:"id,omitempty"`
	NodeID string `json:"nodeId,omitempty"`
}

type persistedManualNode struct {
	ID           string `json:"id,omitempty"`
	Address      string `json:"address"`
	Name         string `json:"name,omitempty"`
	TLSPort      int    `json:"tls_port,omitempty"`
	MTLS         bool   `json:"mtls,omitempty"`
	PeerHostUUID string `json:"peerHostUuid,omitempty"`
}

func (e persistedManualNode) key() string {
	if e.ID != "" {
		return e.ID
	}
	if e.Name != "" {
		return e.Name
	}
	return "manual:" + e.Address
}

func defaultManualNodesConfigPath() string {
	if path, err := appdir.Path("configs", "manual-nodes.json"); err == nil {
		return path
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "configs", "manual-nodes.json")
	}
	return filepath.Join("configs", "manual-nodes.json")
}

func loadPersistedManualNodes(path string) ([]persistedManualNode, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []persistedManualNode
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	valid := entries[:0]
	for _, entry := range entries {
		if entry.Address != "" {
			valid = append(valid, entry)
		}
	}
	return valid, nil
}

func writePersistedManualNodes(path string, entries []persistedManualNode) error {
	slices.SortFunc(entries, func(a, b persistedManualNode) int {
		return cmp.Compare(a.key(), b.key())
	})
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (b *Broker) persistManualNode(entry persistedManualNode) error {
	if entry.ID == "" {
		entry.ID = entry.key()
	}
	b.manualPersistMu.Lock()
	defer b.manualPersistMu.Unlock()
	entries, err := loadPersistedManualNodes(b.manualNodesConfigPath)
	if err != nil {
		return err
	}
	// Only the broker can set a peer binding, using an accepted proof.
	b.manualMu.Lock()
	entry.PeerHostUUID = b.manualNodeStatuses[entry.ID].peerHostUUID
	b.manualMu.Unlock()
	replaced := false
	for i := range entries {
		if entries[i].key() == entry.key() {
			if entries[i].PeerHostUUID != "" {
				entry.PeerHostUUID = entries[i].PeerHostUUID
			}
			entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		entries = append(entries, entry)
	}
	return writePersistedManualNodes(b.manualNodesConfigPath, entries)
}

// persistManualPeerBinding associates a saved alias with the first PAIR peer
// it authenticated. Removal or a proof for a superseded address cannot create
// or modify an entry. A proof arriving during node/add is saved by that add.
func (b *Broker) persistManualPeerBinding(status manualNodeStatus) (bool, error) {
	if b.manualNodesConfigPath == "" {
		return false, nil
	}
	b.manualPersistMu.Lock()
	defer b.manualPersistMu.Unlock()
	entries, err := loadPersistedManualNodes(b.manualNodesConfigPath)
	if err != nil {
		return false, err
	}
	for i := range entries {
		entry := &entries[i]
		if entry.key() != status.ID || entry.Address != status.Address {
			continue
		}
		if entry.PeerHostUUID == "" {
			entry.PeerHostUUID = status.HostUUID
			err := writePersistedManualNodes(b.manualNodesConfigPath, entries)
			return err == nil, err
		}
		return entry.PeerHostUUID == status.HostUUID, nil
	}
	return false, nil
}

// applyManualEntryChange retires the old endpoint as soon as the worker accepts
// an edit. If the new endpoint already reported a probe, keep that observation.
func (b *Broker) applyManualEntryChange(worker *rpcWorker, status manualNodeStatus) {
	if status.ID == "" || status.Address == "" || status.NodeInfoPort == 0 {
		return
	}
	b.discoveryMu.Lock()
	defer b.discoveryMu.Unlock()
	if b.getManualNodes() != worker {
		return
	}
	b.manualMu.Lock()
	previous, exists := b.manualNodeStatuses[status.ID]
	b.manualMu.Unlock()
	if exists && previous.status.ID != "" &&
		(previous.status.Address != status.Address || previous.status.NodeInfoPort != status.NodeInfoPort) {
		b.upsertManualNode(status)
	}
}

func (b *Broker) removePersistedManualNode(id string) error {
	b.manualPersistMu.Lock()
	defer b.manualPersistMu.Unlock()
	entries, err := loadPersistedManualNodes(b.manualNodesConfigPath)
	if err != nil {
		return err
	}
	out := entries[:0]
	for _, entry := range entries {
		if entry.key() != id && entry.ID != id && entry.Name != id {
			out = append(out, entry)
		}
	}
	return writePersistedManualNodes(b.manualNodesConfigPath, out)
}

// restoreManualNodes loads saved bindings before publishing the worker handle.
// Otherwise a concurrent add could probe an already-bound alias as standalone.
func (b *Broker) restoreManualNodes(worker *rpcWorker) {
	b.manualMutationMu.Lock()
	b.manualPersistMu.Lock()
	entries, err := loadPersistedManualNodes(b.manualNodesConfigPath)
	b.manualPersistMu.Unlock()

	b.discoveryMu.Lock()
	b.manualMu.Lock()
	for _, entry := range entries {
		if _, exists := b.manualNodeStatuses[entry.key()]; !exists && entry.PeerHostUUID != "" {
			b.manualNodeStatuses[entry.key()] = manualNodeStatusEntry{peerHostUUID: entry.PeerHostUUID, peerBindingSaved: true}
		}
	}
	b.manualMu.Unlock()
	b.setManualNodes(worker)
	b.discoveryMu.Unlock()
	if err != nil {
		b.manualMutationMu.Unlock()
		slog.Warn("failed to load persisted manual nodes", "err", err)
		return
	}
	go b.replayPersistedManualNodes(worker, entries)
}

func (b *Broker) replayPersistedManualNodes(worker *rpcWorker, entries []persistedManualNode) {
	defer b.manualMutationMu.Unlock()
	for _, entry := range entries {
		entry.PeerHostUUID = "" // The binding belongs to broker configuration only.
		params, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		if _, rpcErr, err := worker.Call(context.Background(), "node/add", params); err != nil {
			slog.Warn("failed to replay manual node", "id", entry.key(), "err", err)
		} else if rpcErr != nil {
			slog.Warn("manual node replay rejected", "id", entry.key(), "code", rpcErr.Code, "msg", rpcErr.Message)
		}
	}
}

// publishManualPeerHints sends manual and roster endpoints for current pins.
// Callers hold discoveryMu to order complete snapshots with removals
// and scanner replacement.
func (b *Broker) publishManualPeerHints() {
	scanner := b.getScanner()
	if scanner == nil {
		return
	}
	mesh := b.currentDiscoveryMesh()
	mesh.Refresh()
	hints := make([]noderec.ManualPeerHint, 0)
	for _, hint := range b.rosterPeerHints {
		if hint.DiscoveryRecordID == mesh.PeerRecordID(hint.HostUUID) {
			hints = append(hints, hint)
		}
	}
	b.manualMu.Lock()
	for _, entry := range b.manualNodeStatuses {
		hint := entry.peerHint
		if hint.DiscoveryRecordID != "" && hint.DiscoveryRecordID == mesh.PeerRecordID(hint.HostUUID) {
			hints = append(hints, hint)
		}
		// A saved alias may use a custom node-info port outside the peer's
		// service block. Try that port on its new roster address as well.
		if roster, ok := b.rosterPeerHints[entry.peerHostUUID]; ok && entry.status.NodeInfoPort > 0 &&
			roster.DiscoveryRecordID == mesh.PeerRecordID(entry.peerHostUUID) {
			roster.NodeInfoPort = entry.status.NodeInfoPort
			hints = append(hints, roster)
		}
	}
	b.manualMu.Unlock()
	slices.SortFunc(hints, func(a, b noderec.ManualPeerHint) int {
		return cmp.Or(cmp.Compare(a.HostUUID, b.HostUUID), cmp.Compare(a.Address, b.Address), cmp.Compare(a.NodeInfoPort, b.NodeInfoPort))
	})
	scanner.queueManualPeerHints(slices.Compact(hints))
}

// manualAliasForKey resolves only broker node keys. A matching entry ID cannot
// take precedence over another entry's node key. No match returns an empty ID.
func (b *Broker) manualAliasForKey(key string) string {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	id, _, hasCurrentAlias := b.survivingAliasLocked(key)
	if !hasCurrentAlias && key != "" {
		for candidate, entry := range b.manualNodeStatuses {
			if entry.peerHostUUID == key && (id == "" || candidate < id) {
				id = candidate
			}
		}
		if id != "" && !b.store.verifiedSource(key, sourceScanner) {
			return ""
		}
	}
	return id
}

func manualNodeTelemetry(status manualNodeStatus, hostUUID string) noderec.NodeTelemetry {
	var utilization uint32
	for i := range status.GPUs {
		if status.GPUs[i].UtilizationPercent > utilization {
			utilization = status.GPUs[i].UtilizationPercent
		}
	}
	return noderec.NodeTelemetry{
		HostUUID:          hostUUID,
		GPUUtilizationPct: utilization,
		TelemetryValid:    status.TelemetryValid,
		MSSince:           status.MSSince,
	}
}

// manualToEnriched projects a manual node's status onto the EnrichedNode
// the discovery store holds, so manual nodes share the single
// discovery:get-nodes / discovery:nodes-changed snapshot with mDNS nodes.
// Port is the node-info HTTPS port the prober attempted; scanner uses the
// advertised ni port for discovered nodes. The user-entered address
// becomes the node's host/address so the snapshot's ipAddress projection
// can resolve it when the address is an IP literal.
// receivedAt stays unchanged when a cached status is projected again.
func manualToEnriched(s manualNodeStatus, receivedAt time.Time) EnrichedNode {
	// Only a pinned response may join a canonical host. The explicit manual
	// engine target otherwise uses a separate key shared with its proxy route.
	// Treat the worker's ID as opaque: an unnamed "1.2.3.4" entry already has
	// ID "manual:1.2.3.4", so our namespace produces "manual:manual:1.2.3.4".
	// Stripping that inner prefix would collide with a named "1.2.3.4" entry,
	// whose worker ID is "1.2.3.4" and whose broker key is "manual:1.2.3.4".
	hostUUID := s.HostUUID
	if hostUUID == "" || s.IdentityVerification != noderec.IdentityPinned {
		hostUUID = "manual:" + s.ID
	}
	en := EnrichedNode{
		DiscoveryRecordID:    "manual:" + s.ID,
		IdentityVerification: s.IdentityVerification,
		ID:                   s.ID,
		HostUUID:             hostUUID,
		Host:                 s.Address,
		Port:                 s.NodeInfoPort,
		Models:               mergeModels(s.OllamaModels, s.LMStudioModels),
		ModelsByEngine:       manualModelsByEngine(s),
	}
	if s.IdentityVerification == noderec.IdentityPinned {
		en.DiscoveryRecordID = s.DiscoveryRecordID
		en.Trusted = true
		en.Clustered = true
		principal := s.HostUUID
		en.Info = &noderec.NodeInfo{
			HostUUID: s.HostUUID, ClusterUUID: &principal,
			GPUs: s.GPUs, CPU: s.CPU, Memory: s.Memory,
			TelemetryValid: s.TelemetryValid, MSSince: s.MSSince,
		}
		en.infoReceivedAt = receivedAt
	} else {
		en.IdentityVerification = noderec.IdentityUnverified
		if s.Preview != nil {
			preview := *s.Preview
			preview.HostUUID, preview.ClusterUUID, preview.Peer = "", nil, nil
			en.Info, en.infoReceivedAt = &preview, receivedAt
		}
	}
	if en.Info != nil {
		// The owned worker stamps each read once. Public response clocks and
		// later status deliveries cannot turn cached hardware into a new sample.
		en.Info.ObservedAt = s.ObservedAt
	}
	if s.Address != "" {
		en.Addresses = []string{s.Address}
	}
	return en
}

// manualModelsByEngine builds the per-engine attribution for a manual node from
// the per-engine lists the prober already collected, keyed by the same
// engine-manager engine names discovered nodes use ("ollama", "lmstudio") so the
// two discovery sources present ModelsByEngine identically. An engine with no
// models adds no key; returns nil when neither engine reports any.
func manualModelsByEngine(s manualNodeStatus) map[string][]string {
	byEngine := map[string][]string{}
	if len(s.OllamaModels) > 0 {
		byEngine["ollama"] = s.OllamaModels
	}
	if len(s.LMStudioModels) > 0 {
		byEngine["lmstudio"] = s.LMStudioModels
	}
	if len(byEngine) == 0 {
		return nil
	}
	return byEngine
}

// mergeModels unions per-engine model lists into one de-duplicated,
// order-preserving slice, so a manual node surfaces its models on
// AvailableNode.models the same way a discovered node does. Manual nodes are
// probed directly by nvpair-manual-nodes (models arrive on the status), rather than
// enriched over engine-manager's em HTTP endpoint like discovered nodes.
func mergeModels(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, m := range l {
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	return out
}

// proxyManualNode is the node/add-manual payload the broker hands
// ollama-proxy to bridge a reachable manual node into inference routing.
// It mirrors the proxy's Node wire shape (id/host/port/addresses[/txt]);
// the proxy requires a non-empty address list and a port to forward to.
type proxyManualNode struct {
	ID        string   `json:"id"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	Addresses []string `json:"addresses"`
	TXT       []string `json:"txt,omitempty"`
	Models    []string `json:"models,omitempty"`
}

type manualProxyTarget struct {
	node      *proxyManualNode // nil withdraws a previously attempted target
	revision  uint64
	attempted uint64
}

// manualProxyBridge retains current targets rather than an event queue. One
// sender per engine reconciles them outside discoveryMu, so bridge I/O cannot
// hold discovery processing or accumulate a goroutine for every update. Attempted
// revisions include in-flight writes: a later withdrawal must remove a target
// even if its add was applied without an answer. Each status update advances its
// revision, allowing a failed request to be retried without a busy loop.
type manualProxyBridge struct {
	mu       sync.Mutex
	targets  map[string]manualProxyTarget
	revision uint64
	proxy    *proxyProcess
	sending  bool
}

// bridgeManualNode publishes explicit standalone engine targets. PAIR peers
// reach the proxies through the scanner's authenticated service directory.
func (b *Broker) bridgeManualNode(s manualNodeStatus, key string) {
	b.bridgeToProxy(ollamaProxyProfile, s, key, s.OllamaUp, s.OllamaPort, s.OllamaModels)
	b.bridgeToProxy(lmstudioProxyProfile, s, key, s.LMStudioUp, s.LMStudioPort, s.LMStudioModels)
}

// bridgeToProxy requests the node's addition when its engine is reachable, or removal
// otherwise. up/port/models are the engine-specific fields the caller pulled
// off the node's status. The proxy candidate is keyed by `key` — the node's
// operational identity (its hostUuid once node-info reports it, else the manual
// id) — the same key the discovery store and scheduler use, so the scheduler's
// priority list and scheduledOn resolve to this candidate.
func (b *Broker) bridgeToProxy(profile engineProxyProfile, s manualNodeStatus, key string, up bool, port int, models []string) {
	if up && s.Address != "" && port > 0 {
		node := proxyManualNode{
			ID:        key,
			Host:      s.Address,
			Port:      port,
			Addresses: []string{s.Address},
			Models:    slices.Clone(models),
		}
		b.queueManualProxyTarget(profile, key, &node)
		return
	}
	// Engine unreachable (down, or this node doesn't run it): make sure the
	// proxy isn't left holding a stale manual entry it would try to route to.
	b.queueManualProxyTarget(profile, key, nil)
}

// removeManualNodeFromProxies drops a manual node from every supervised proxy.
// Idempotent: a no-op for a proxy where the node was never bridged or that
// isn't supervised (the proxy's RemoveManual just reports removed=false).
func (b *Broker) removeManualNodeFromProxies(id string) {
	b.queueManualProxyTarget(ollamaProxyProfile, id, nil)
	b.queueManualProxyTarget(lmstudioProxyProfile, id, nil)
}

func (b *Broker) queueManualProxyTarget(profile engineProxyProfile, key string, node *proxyManualNode) {
	bridge := &b.engineProxy(profile).manualBridge
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if bridge.targets == nil {
		bridge.targets = make(map[string]manualProxyTarget)
	}
	target := bridge.targets[key]
	if node == nil && target.attempted == 0 {
		// An add canceled before any send cannot have left a route behind.
		delete(bridge.targets, key)
		return
	}
	bridge.revision++
	target.node, target.revision = node, bridge.revision
	bridge.targets[key] = target
	if !bridge.sending {
		bridge.sending = true
		go b.sendManualProxyTargets(profile)
	}
}

// nextTarget runs under mu. Remove retired keys before adding replacements,
// including when an alias acquires or loses its authenticated host identity.
func (bridge *manualProxyBridge) nextTarget() (string, manualProxyTarget) {
	key := ""
	for candidate, target := range bridge.targets {
		if target.attempted != target.revision {
			key = candidate
			if target.node == nil {
				break
			}
		}
	}
	target := bridge.targets[key]
	if key != "" {
		target.attempted = target.revision
		bridge.targets[key] = target
	}
	return key, target
}

func (b *Broker) sendManualProxyTargets(profile engineProxyProfile) {
	bridge := &b.engineProxy(profile).manualBridge
	ctx := b.getServeCtx()
	for {
		bridge.mu.Lock()
		proxy := b.engineProxyHandle(profile)
		if bridge.proxy != proxy {
			bridge.proxy = proxy
			for key, target := range bridge.targets {
				if target.node == nil {
					delete(bridge.targets, key) // a new process starts with no old routes
				} else {
					target.attempted = 0
					bridge.targets[key] = target
				}
			}
		}
		if proxy == nil || (ctx != nil && ctx.Err() != nil) {
			bridge.sending = false
			bridge.mu.Unlock()
			return
		}
		key, target := bridge.nextTarget()
		if key == "" {
			bridge.sending = false
			bridge.mu.Unlock()
			return
		}
		bridge.mu.Unlock()
		if target.node == nil {
			if b.callProxyManual(proxy, profile.Name, "node/remove-manual", map[string]string{"id": key}, key) {
				bridge.mu.Lock()
				if bridge.targets[key].revision == target.revision {
					delete(bridge.targets, key)
				}
				bridge.mu.Unlock()
			}
		} else {
			b.callProxyManual(proxy, profile.Name, "node/add-manual", target.node, key)
		}
	}
}

// Facades are enabled after their handles are published. Force a replay after
// startup so any add rejected during that interval is retried on the live facade.
func (b *Broker) replayManualProxyTargets() {
	for _, profile := range []engineProxyProfile{ollamaProxyProfile, lmstudioProxyProfile} {
		bridge := &b.engineProxy(profile).manualBridge
		bridge.mu.Lock()
		for key, target := range bridge.targets {
			bridge.revision++
			target.revision = bridge.revision
			bridge.targets[key] = target
		}
		if !bridge.sending {
			bridge.sending = true
			go b.sendManualProxyTargets(profile)
		}
		bridge.mu.Unlock()
	}
}

// callProxyManual issues a best-effort node/add-manual|remove-manual to one
// engine's facade. The bridge is advisory plumbing the broker owns, not part of
// the manual-node request's own response, so a failure is logged and swallowed
// rather than surfaced to the client. A nil proxy (not supervised) is a no-op.
// Manual discovery updates call this only from their per-engine sender, outside
// discoveryMu; the synchronous exchange keeps each engine's writes ordered.
//
// Every method routed here is facade-scoped — a manual node belongs to one
// engine's routing set — so the engine is addressed on the wire rather than
// left implicit in which process was picked.
func (b *Broker) callProxyManual(p *proxyProcess, engine, method string, params any, id string) bool {
	if p == nil {
		return false
	}
	raw, err := json.Marshal(params)
	if err != nil {
		slog.Warn("manual->proxy bridge: marshal failed", "engine", engine, "method", method, "id", id, "err", err)
		return false
	}
	if _, rpcErr, err := p.Call(context.Background(), engines.AddressMethod(engine, method), raw); err != nil {
		slog.Warn("manual->proxy bridge failed", "engine", engine, "method", method, "id", id, "err", err)
		return false
	} else if rpcErr != nil {
		slog.Warn("manual->proxy bridge rejected", "engine", engine, "method", method, "id", id, "code", rpcErr.Code, "msg", rpcErr.Message)
		return false
	}
	return true
}
