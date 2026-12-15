// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/discovery"
	"nvpair-shared/httpcon"
	"nvpair-shared/mdns"
	"nvpair-shared/netmon"
	"nvpair-shared/netpick"
	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
	"nvpair-shared/reach"
)

// mdnsResponder and discoveryBrowser are the daemon's two mDNS counterparts:
// the record this node advertises, and the browser watching for everyone
// else's. They are interfaces only so a test can control when each shuts
// down — nothing else supplies them, and production always wires
// mdns.Responder and discovery.Browser, which already satisfy both. Their
// shutdowns matter together: responder.Run returns only once it has sent its
// RFC 6762 §10.1 retraction, while the browser closes its events channel as
// it stops, which is the same instant ctx is cancelled.
type (
	// mdnsResponder advertises this node's service record, answering
	// queries for it until ctx is cancelled, then sends the retraction that
	// withdraws it before returning.
	mdnsResponder interface {
		Run(ctx context.Context) error

		// UpdateTXT swaps the advertised TXT records and re-announces
		// immediately, so it is safe before or during Run.
		UpdateTXT(txt []string)

		// AdvertisedHost is the FQDN this node claims as its own host
		// record — the SRV target and the owner of its A records, trailing
		// dot included.
		AdvertisedHost() string
	}

	// discoveryBrowser scans the service type and forwards each change on
	// events, which it closes when it stops — which is when ctx is
	// cancelled. SendFailures reports the interfaces whose multicast sends
	// could not leave, the evidence localAddresses ranks this host's own
	// addresses on.
	discoveryBrowser interface {
		Run(ctx context.Context, events chan<- DiscoveryEvent)

		SendFailures() map[string]bool
	}
)

// daemon owns local registration, candidate discovery, and authenticated peer
// inventory. It publishes discovery:node-* events for the broker relay, which
// delivers directory snapshots to service consumers.
type daemon struct {
	codec     *Codec
	mesh      *clustertrust.Mesh
	reg       *registry
	dir       *directory
	responder mdnsResponder
	browser   discoveryBrowser
	// instance is this node's mDNS instance name (the hostname). It names the
	// registry-driven self directory entry (publishSelf), which is anchored to
	// our own identity rather than to hearing our own multicast.
	instance string
	// modelsHTTP reads the owned engine-manager over loopback. Model sweeps have
	// a longer timeout than node-info because they may inspect several engines.
	modelsHTTP *http.Client
	// modelsClients is the long-lived per-peer mTLS pool for LAN /v1/models
	// fetches. A throwaway Transport every 15s paid a full handshake each time.
	modelsClients *clustertrust.PeerClientPool
	// modelsWake coalesces registrations and changed model sources into a sweep.
	modelsWake chan struct{}
	// nodeInfoClients uses exact cluster pins, independently of public display HTTP.
	nodeInfoClients *clustertrust.PeerClientPool
	// peerMu serializes candidate generations, proof invalidation, and accepted
	// results. No network request runs while it is held.
	peerMu      sync.Mutex
	candidates  map[string]*discoveryCandidate
	authWake    chan struct{}
	authRetries telemetryRetryGate

	// nodeInfoOrigins queues verified same-origin reads before http.Client starts
	// its timeout. Candidate authentication skips busy origins and retries later.
	// The peer client pool enforces the matching connection bound.
	nodeInfoOrigins nodeInfoOriginGate

	// baseDir is the config base nodeid.Resolve reads identity from. Derived
	// from --cluster-dir (its parent) so the scanner's uuid= tracks the same
	// identity.json cluster-manager writes, even under a non-default cluster dir;
	// empty selects nodeid's shared default (production's default layout).
	baseDir string

	// hostLabel is the single DNS label PAIR claims as its mDNS host record —
	// the SRV target and A owner name the responder advertises — derived from
	// the node UUID by noderec.HostLabel, never the machine's name. Empty when
	// HostLabel refused and this node advertises nothing over mDNS.
	hostLabel string

	// clusterDir is the cluster trust subtree (--cluster-dir) holding this node's
	// keypair, pins, and admission record. It gates whether we advertise a
	// cluster-uuid=: we advertise only while actually a member
	// (clustertrust.Clustered), never merely because a keypair from a past
	// membership is still on disk — a left/removed node keeps its keypair, and
	// advertising off keypair presence makes it falsely appear clustered so peers
	// can never invite it back.
	clusterDir string

	// selfMu serializes registry publications, identity/address changes and owned
	// hardware snapshots so they agree on this node's identity. Local hardware and
	// model updates also share peerMu to order directory changes and publications.
	selfMu sync.Mutex
	// localInfo is supplied only by the owned worker IPC path, under selfMu.
	localInfo *noderec.NodeInfo

	// infoMu guards accepted-read timestamps and outage transitions per peer.
	infoMu         sync.Mutex
	nodeInfoStatus map[string]peerInfoStatus
	// localModels preserves owned inventory when publication rebuilds the local
	// record, including after its UUID changes. Guarded by peerMu. Remote models
	// stay in the directory.
	localModels modelInventory

	// activityMu guards lastActivityAt, when each peer was last seen returning
	// inference response bytes to one of this node's proxies (keyed by hostUuid,
	// relayed by the broker from the proxies).
	//
	// It is separate from the enrichment caches above because it is evidence of a
	// different kind. Those record what we managed to ask a peer; this records
	// what a peer sent us unprompted, on the data plane, as a by-product of doing
	// real work. That makes it the one liveness signal that gets STRONGER as a
	// node gets busier, which is precisely when the control-plane probes fail.
	activityMu     sync.Mutex
	lastActivityAt map[string]time.Time

	// enrichHosts remembers which of a node's published addresses answered, per
	// service, so a sweep asks that one instead of walking the list from the top
	// every peerRefreshInterval. It carries its own lock (see hostMemory).
	enrichHosts hostMemory
	// telemetryRetries owns one active telemetry attempt per node and suppresses
	// repeated remote attempts after failures at the same node-info target.
	telemetryRetries telemetryRetryGate
	// Public hardware previews have independent permits, retry timing, and address
	// memory so unauthenticated endpoints cannot delay verified telemetry.
	previewRetries telemetryRetryGate
	previewHosts   hostMemory

	// observedMu guards observed, this host's own addresses that remote peers
	// have actually connected to. nvpair-node-info sees those connections and the
	// broker relays the set here, because this daemon decides what the node
	// publishes and a peer-completed connection is the only direct proof that an
	// address works from somewhere other than this machine.
	observedMu sync.Mutex
	observed   map[string]bool
}

type peerInfoStatus struct {
	lastRequestStarted  time.Time
	lastAcceptedAt      time.Time
	advertisedAddresses []string
	down                bool
}

// nodeInfoFetchTimeout bounds authenticated node-info requests after origin queuing.
const nodeInfoFetchTimeout = 3 * time.Second

// nodeInfoDialTimeout bounds only the TCP connect of that GET.
//
// The two are separated because the failures they cover are not the same. A peer
// that answers slowly is doing work — reading GPU inventory — and deserves the
// whole request budget. A peer whose address silently drops packets, which is
// what a host firewall or an address only its own side can reach looks like from
// here, never gets as far as a request, and waiting the full budget for it costs
// that much on every sweep and never learns anything. Connecting is a round trip
// on any working link, so a connect that has not completed in this long is not
// going to.
//
// It is reach.DefaultTimeout because an address a reachability probe would have
// already written off is not worth waiting longer for here.
const nodeInfoDialTimeout = reach.DefaultTimeout

// modelsFetchTimeout bounds a peer /v1/models GET. It exceeds engine-manager's
// own models-sweep cap (modelsTimeout, 5s) so the fetch waits for a bounded
// sweep to finish instead of timing out partway through it.
const modelsFetchTimeout = 6 * time.Second
const modelsMaxResponseBytes = 16 << 20

// peerRefreshInterval is the cadence of the mDNS-independent convergence loop
// (refreshPeersLoop). Newly authenticated peers wake model refresh immediately;
// this is the background sweep that catches changes that never move
// the mDNS record (a model pull/delete, a late engine start) and announcements
// that did move it but were not received (a peer joining or leaving a cluster).
// It comfortably exceeds modelsFetchTimeout so a worst-case sweep finishes well
// before the next tick.
const peerRefreshInterval = 15 * time.Second

// telemetryRefreshInterval keeps utilization observations fresh enough for the
// scheduler while leaving node-info's one-second collector as the faster
// sampling layer. Slow requests remain in flight across ticks without delaying
// dispatch to healthy nodes.
const telemetryRefreshInterval = 2 * time.Second
const telemetryRefreshJitter = 250 * time.Millisecond
const telemetryRetryMax = 30 * time.Second

// modelsRefreshConcurrency caps how many peer /v1/models fetches a single sweep
// runs at once. It sits well above realistic LAN node counts, so it only bounds
// a pathological fan-out (an unexpectedly large network) rather than throttling
// normal operation — the per-node goroutines still run concurrently so one slow
// peer never consumes another's timeout budget.
const modelsRefreshConcurrency = 16

// telemetryRefreshConcurrency limits simultaneous node-info GETs across every
// telemetry tick.
const telemetryRefreshConcurrency = 16

type telemetryRetryState struct {
	consecutiveFailures int
	retryAt             time.Time
	retryTargetKey      string
	token               uint64
	inFlight            bool
	activeTargetKey     string
	discardActive       bool
}

// telemetryRetryGate is zero-value ready. Active-attempt ownership and retry
// timing are deliberately separate: a changed endpoint can discard another
// target's backoff, but it cannot release a request that has not finished.
// Removal clears retry timing and marks any active result stale while preserving
// the claim until its matching finish.
type telemetryRetryGate struct {
	mu        sync.Mutex
	nextToken uint64
	peers     map[string]telemetryRetryState
}

func (g *telemetryRetryGate) claim(hostUUID, targetKey string, now time.Time) (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	state, exists := g.peers[hostUUID]
	if exists && state.inFlight {
		return 0, false
	}
	if exists && state.retryTargetKey == targetKey && now.Before(state.retryAt) {
		return 0, false
	}
	if state.retryTargetKey != targetKey {
		state.consecutiveFailures = 0
		state.retryAt = time.Time{}
		state.retryTargetKey = ""
	}
	g.nextToken++
	state.token = g.nextToken
	state.inFlight = true
	state.activeTargetKey = targetKey
	state.discardActive = false
	if g.peers == nil {
		g.peers = make(map[string]telemetryRetryState)
	}
	g.peers[hostUUID] = state
	return state.token, true
}

func (g *telemetryRetryGate) finish(hostUUID string, token uint64, ok bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()

	state, exists := g.peers[hostUUID]
	if !exists || !state.inFlight || state.token != token {
		return
	}
	state.inFlight = false
	if state.discardActive {
		delete(g.peers, hostUUID)
		return
	}
	if ok {
		delete(g.peers, hostUUID)
		return
	}
	if state.retryTargetKey != state.activeTargetKey {
		state.consecutiveFailures = 0
	}
	state.consecutiveFailures++
	state.retryTargetKey = state.activeTargetKey
	state.retryAt = now.Add(telemetryRetryDelay(state.consecutiveFailures))
	state.activeTargetKey = ""
	g.peers[hostUUID] = state
}

func (g *telemetryRetryGate) forget(hostUUID string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	state, exists := g.peers[hostUUID]
	if !exists {
		return
	}
	if !state.inFlight {
		delete(g.peers, hostUUID)
		return
	}
	state.consecutiveFailures = 0
	state.retryAt = time.Time{}
	state.retryTargetKey = ""
	state.discardActive = true
	g.peers[hostUUID] = state
}

func telemetryTargetKey(hosts []string, port int) string {
	return strconv.Itoa(port) + "\x00" + strings.Join(hosts, "\x00")
}

func telemetryRetryDelay(consecutiveFailures int) time.Duration {
	delay := telemetryRefreshInterval
	for range consecutiveFailures {
		if delay >= telemetryRetryMax/2 {
			return telemetryRetryMax
		}
		delay *= 2
	}
	return delay
}

// newDaemon builds the registry publisher and pinned peer discovery daemon.
// hostLabelOf is the source of the advertised mDNS host label. It is a
// variable only so a test can force the no-entropy error the real
// noderec.HostLabel cannot produce in-process (os.Hostname() never fails or
// empties here); production always uses noderec.HostLabel.
var hostLabelOf = noderec.HostLabel

func newDaemon(codec *Codec, mesh *clustertrust.Mesh, clusterDir string) *daemon {
	// nodeid reads <base>/cluster/identity.json; --cluster-dir is that cluster
	// subdir, so its parent is the base. Empty -> nodeid's shared default.
	baseDir := ""
	if clusterDir != "" {
		baseDir = filepath.Dir(clusterDir)
	}
	// The daemon is the single stamper of node identity: hostUuid from
	// cluster-manager's persisted identity when present (nodeid.Resolve prefers
	// it), clusterUuid from the cluster trust dir, addresses from the local
	// ranker.
	hostUUID := nodeid.Resolve(baseDir)
	var cluUUID string
	if mesh.Clustered() {
		cluUUID = mesh.NodeUUID()
	}
	// Cold start has no peer or send evidence yet, so this is the route- and
	// interface-only answer. refreshAdvertisedAddressesOnce converges it as
	// evidence arrives.
	reg := newRegistry(hostUUID, cluUUID, netpick.LocalCandidates(netpick.Evidence{}))

	instance, _ := os.Hostname()
	// The host record advertised over mDNS is PAIR's own label from the node
	// UUID, never `instance`: claiming the machine's name is the contention
	// that makes macOS append a digit to the computer's Local hostname (issue
	// #229). The instance name stays the hostname — it is a display name and is
	// legal even when the hostname is not a single DNS label.
	hostLabel, labelErr := hostLabelOf(hostUUID, instance)
	d := &daemon{
		codec:           codec,
		mesh:            mesh,
		reg:             reg,
		instance:        instance,
		hostLabel:       hostLabel,
		baseDir:         baseDir,
		clusterDir:      clusterDir,
		dir:             newDirectory(),
		modelsHTTP:      &http.Client{Timeout: modelsFetchTimeout},
		modelsClients:   clustertrust.NewPeerClientPool(mesh, modelsFetchTimeout),
		modelsWake:      make(chan struct{}, 1),
		nodeInfoClients: newNodeInfoClients(mesh),
		candidates:      make(map[string]*discoveryCandidate),
		authWake:        make(chan struct{}, 1),
		nodeInfoStatus:  make(map[string]peerInfoStatus),
		lastActivityAt:  make(map[string]time.Time),
	}
	// Track connection candidates independently of identity claims. Promoted
	// peers survive multicast gaps using authenticated reads or inference.
	d.browser = NewDiscovery(noderec.ServiceType, noderec.Domain,
		WithKeyFunc(nodeDiscoveryRecordID),
	)
	if labelErr != nil {
		// No entropy to name this host with; advertising a fixed placeholder
		// would give every host on this path the same record, recreating the
		// contention the synthetic label exists to avoid. Advertise nothing.
		slog.Error("mDNS advertising disabled for _nvpair-node: no host label to advertise",
			"err", labelErr, "baseDir", baseDir)
	} else {
		// HostLabel is pure by design — it cannot log which rule produced the
		// label — so ask it the fallback question directly: the same call with
		// no node UUID is hostname-derived by definition, and an equal answer
		// means the UUID passed in was empty or unusable, so the advertised
		// name moves if the hostname moves.
		if derived, derivedErr := noderec.HostLabel("", instance); derivedErr == nil && derived == hostLabel {
			slog.Warn("advertising a hostname-derived mDNS host label",
				"hostLabel", hostLabel, "hostUUID", hostUUID,
				"reason", "no usable node identity, so the label follows the hostname and will move with it")
		}
		if resp, err := mdns.NewResponder(instance, hostLabel, noderec.ServiceType, noderec.Domain,
			noderec.SRVPort, reg.txt()); err != nil {
			slog.Warn("mDNS advertising disabled for _nvpair-node", "err", err)
		} else {
			d.responder = resp
			slog.Info("advertising _nvpair-node", "instance", instance, "advertisedHost", resp.AdvertisedHost())
		}
	}
	return d
}

// run starts the _nvpair-node responder and browser, folding browse events into
// the directory and emitting discovery:node-* until ctx is cancelled.
func (d *daemon) run(ctx context.Context) {
	// responderDone closes when responder.Run returns — including the
	// shutdown goodbye it sends after ctx is cancelled (RFC 6762 §10.1),
	// which is why Scanner.Run joins this before allowing process exit.
	// Nil when the responder is disabled, meaning there is nothing to wait
	// for.
	var responderDone <-chan struct{}
	if d.responder != nil {
		done := make(chan struct{})
		responderDone = done
		go func() {
			defer close(done)
			if err := d.responder.Run(ctx); err != nil {
				slog.Warn("_nvpair-node responder exited", "err", err)
			}
		}()
		// Keep the advertised ip= tracking the host's live network the same way
		// the responder keeps its A records live (both via netmon).
		go d.watchAddress(ctx)
	}

	// Common cleanup, deferred so it runs whichever way the browse loop
	// below ends. Cancelling ctx makes both ctx.Done() and the browser's
	// closed events channel ready at the same instant, and select takes
	// either: with this wait written into the ctx.Done() branch, a select
	// that happened to take the closed channel returned as soon as the
	// browser stopped, with responder.Run still inside its shutdown. Only
	// the responder is joined — it returns once the RFC 6762 §10.1 goodbye
	// has gone out, and Scanner.Run cannot let the process exit before this
	// returns. The other background loops are not joined: after
	// cancellation they hold nothing the wire still needs, and joining them
	// could outlast the responder send for no retraction benefit.
	defer func() {
		if d.modelsClients != nil {
			d.modelsClients.CloseIdle()
		}
		if d.nodeInfoClients != nil {
			d.nodeInfoClients.CloseIdle()
		}
		waitForShutdown(responderDone, shutdownJoinTimeout, "_nvpair-node mDNS responder")
	}()

	// Publish our own directory entry from the local registry BEFORE the browse
	// loop runs. Self presence is registry-driven, not browse-driven: on Windows
	// the host frequently does not loop its own multicast back to the browsing
	// socket, so aging self like a peer evicts the local node from its own
	// directory. Anchoring self to the identity/services we already own
	// makes it present the instant we start and immune to self-multicast loss.
	d.publishSelf()

	events := make(chan DiscoveryEvent, 32)
	go d.browser.Run(ctx, events)
	// Refresh peer inventory periodically and models after authentication, so
	// model changes converge independently of mDNS. Stops with ctx.
	go d.refreshPeersLoop(ctx)
	go d.authenticateCandidatesLoop(ctx)
	go d.refreshTelemetryLoop(ctx)
	go d.refreshHardwarePreviewsLoop(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				// The browser has stopped, which it does as ctx is
				// cancelled. The deferred cleanup above still joins the
				// responder, whose goodbye may still be going out.
				return
			}
			d.onBrowse(ev)
		}
	}
}

type discoveryCandidate struct {
	node noderec.DirectoryNode
	// Retain the last authenticated source link across announcement updates
	// only while both identity claims stay unchanged. Pending claims need proof.
	peerUUID string
	// peerRecordID binds that association to the exact authenticated proof.
	peerRecordID string
	pending      bool
	// A manual candidate carries the broker's proof and contributes the
	// address the scanner itself reached once its handshake also succeeds.
	manualRecordID string
	connectedIP    string
}

type peerInfoSample struct {
	info        NodeInfoResponse
	certificate *x509.Certificate
	recordID    string
	startedAt   time.Time
	receivedAt  time.Time
	connectedIP string
}

func newNodeInfoClients(mesh *clustertrust.Mesh) *clustertrust.PeerClientPool {
	return clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
		Timeout: nodeInfoFetchTimeout, DialTimeout: nodeInfoDialTimeout, MaxConnsPerHost: 1,
	})
}

func (d *daemon) wakeAuthentication() {
	select {
	case d.authWake <- struct{}{}:
	default:
	}
}

// authenticateCandidatesLoop has its own permits and retry state. Pending
// discoveries cannot occupy the verified telemetry workers or their host memory.
func (d *daemon) authenticateCandidatesLoop(ctx context.Context) {
	ticker := time.NewTicker(telemetryRefreshInterval)
	defer ticker.Stop()
	sem := make(chan struct{}, telemetryRefreshConcurrency)
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.authWake:
		case <-ticker.C:
		}
		d.mesh.Refresh()
		d.reconcileTrust()
		d.dispatchCandidates(ctx, sem, &workers)
	}
}

func (d *daemon) dispatchCandidates(ctx context.Context, sem chan struct{}, workers *sync.WaitGroup) {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	for id, candidate := range d.candidates {
		if !candidate.pending {
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			return
		}
		target := telemetryTargetKey(candidate.node.CandidateIPs(), candidate.node.Services[noderec.ServiceNodeInfo].Port) + candidate.node.ClusterUUID
		token, due := d.authRetries.claim(id, target, time.Now())
		if !due {
			<-sem
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-sem }()
			ok := d.authenticateCandidate(ctx, id, candidate)
			d.authRetries.finish(id, token, ok, time.Now())
		}()
	}
}

func (d *daemon) authenticateCandidate(ctx context.Context, id string, candidate *discoveryCandidate) bool {
	sample, ok := d.readPeerInfo(ctx, candidate.node, candidate.manualRecordID)
	if !ok {
		return false
	}
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	if d.candidates[id] != candidate {
		if d.candidates[id] == nil {
			d.enrichHosts.forget(hostKey{recordKey: id, service: noderec.ServiceNodeInfo})
		}
		return false
	}
	if !d.currentPin(sample) || (candidate.manualRecordID != "" && candidate.manualRecordID != sample.recordID) {
		return false
	}
	if sample.info.HostUUID == d.reg.record().HostUUID {
		return false
	}
	candidate.peerUUID = sample.info.HostUUID
	candidate.peerRecordID = sample.recordID
	candidate.pending = false
	d.publishPeerInfo(id, sample)
	return true
}

// readPeerInfo authenticates the exact endpoint and response together. Claimed
// host identity cannot switch a known host to another pinned principal. A
// configured endpoint also carries the record ID under which it was verified.
func (d *daemon) readPeerInfo(ctx context.Context, node noderec.DirectoryNode, manualRecordID string) (peerInfoSample, bool) {
	principal := node.ClusterUUID
	if known, ok := d.dir.get(node.HostUUID); ok && known.IdentityVerification == noderec.IdentityPinned {
		principal = known.ClusterUUID
	}
	if principal == "" {
		principal = node.HostUUID
	}
	d.mesh.Refresh()
	if principal == "" || principal != node.HostUUID || !d.mesh.HasPin(principal) || d.nodeInfoClients == nil {
		return peerInfoSample{}, false
	}
	port := node.Services[noderec.ServiceNodeInfo].Port
	if port < 1 || port > 65535 {
		return peerInfoSample{}, false
	}
	ask := func(host string) (peerInfoSample, bool) {
		origin := "https://" + net.JoinHostPort(host, strconv.Itoa(port))
		var release func()
		var acquired bool
		if node.IdentityVerification == noderec.IdentityPinned {
			release, acquired = d.nodeInfoOrigins.acquire(ctx, origin)
		} else {
			release, acquired = d.nodeInfoOrigins.tryAcquire(origin)
		}
		if !acquired {
			return peerInfoSample{}, false
		}
		defer release()
		requestCtx, cancel := context.WithTimeout(ctx, nodeInfoFetchTimeout)
		defer cancel()
		recordID := d.mesh.PeerRecordID(principal)
		if manualRecordID != "" && manualRecordID != recordID {
			return peerInfoSample{}, false
		}
		client, ok := d.nodeInfoClients.Client(principal)
		if !ok {
			return peerInfoSample{}, false
		}
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, origin+"/v1/node-info", nil)
		if err != nil {
			return peerInfoSample{}, false
		}
		var connectedIP string
		trace := &httptrace.ClientTrace{GotConn: func(connection httptrace.GotConnInfo) {
			host, _, err := net.SplitHostPort(connection.Conn.RemoteAddr().String())
			if ip := net.ParseIP(host); err == nil && ip != nil {
				connectedIP = ip.String()
			}
		}}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
		started := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return peerInfoSample{}, false
		}
		defer httpcon.DrainAndClose(resp.Body)
		if resp.StatusCode != http.StatusOK || resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
			return peerInfoSample{}, false
		}
		info, err := noderec.DecodeNodeInfo(resp.Body)
		if err != nil {
			return peerInfoSample{}, false
		}
		if info.HostUUID != principal || info.ClusterUUID == nil || *info.ClusterUUID != principal || !validPeerMetadata(info.Peer) {
			return peerInfoSample{}, false
		}
		sample := peerInfoSample{
			info: info.Aged(time.Since(started)), certificate: resp.TLS.PeerCertificates[0],
			recordID: recordID, startedAt: started, receivedAt: time.Now(), connectedIP: connectedIP,
		}
		if !d.currentPin(sample) {
			return peerInfoSample{}, false
		}
		return sample, true
	}
	// Candidate address memory must never replace a verified host's target.
	key := node.DiscoveryRecordID
	_, sample, ok := askRemembered(&d.enrichHosts, hostKey{recordKey: key, service: noderec.ServiceNodeInfo}, node.CandidateIPs(), ask)
	return sample, ok
}

func validPeerMetadata(peer *noderec.PeerMetadata) bool {
	if peer == nil || peer.Name == "" || len(peer.Addresses) == 0 || len(peer.Addresses) > noderec.MaxAdvertisedIPs {
		return false
	}
	for _, ip := range peer.Addresses {
		if net.ParseIP(ip) == nil {
			return false
		}
	}
	if peer.Services[noderec.ServiceNodeInfo] == 0 {
		return false
	}
	for _, port := range peer.Services {
		if port < 1 || port > 65535 {
			return false
		}
	}
	return true
}

const manualPeerCandidatePrefix = "manual-peer:"

// setManualPeerHints updates candidates from manual entries and the roster. Their current
// proof constrains whom the scanner may contact, and an authenticated read is
// still required before contributing addresses or publishing service inventory.
func (d *daemon) setManualPeerHints(hints []noderec.ManualPeerHint) {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	d.mesh.Refresh()

	hintsByID := make(map[string]noderec.ManualPeerHint, len(hints))
	for _, hint := range hints {
		if hint.HostUUID == "" || hint.HostUUID == d.mesh.NodeUUID() ||
			hint.DiscoveryRecordID == "" || hint.DiscoveryRecordID != d.mesh.PeerRecordID(hint.HostUUID) ||
			hint.Address == "" || hint.NodeInfoPort < 1 || hint.NodeInfoPort > 65535 {
			continue
		}
		id := manualPeerCandidatePrefix + hint.HostUUID + "/" + net.JoinHostPort(hint.Address, strconv.Itoa(hint.NodeInfoPort))
		hintsByID[id] = hint
	}

	changedPeers := make(map[string]struct{})
	for id, candidate := range d.candidates {
		if candidate.manualRecordID == "" || hintsByID[id].DiscoveryRecordID == candidate.manualRecordID {
			continue
		}
		d.removeManualPeerCandidate(id)
		if candidate.connectedIP != "" {
			changedPeers[candidate.node.HostUUID] = struct{}{}
		}
	}
	for uuid := range changedPeers {
		d.withdrawManualPeerAddresses(uuid)
	}

	if d.candidates == nil {
		d.candidates = make(map[string]*discoveryCandidate)
	}
	for id, hint := range hintsByID {
		if d.candidates[id] != nil {
			continue
		}
		d.candidates[id] = &discoveryCandidate{
			manualRecordID: hint.DiscoveryRecordID,
			pending:        true,
			node: noderec.DirectoryNode{
				DiscoveryRecordID: id,
				HostUUID:          hint.HostUUID,
				ClusterUUID:       hint.HostUUID,
				IP:                hint.Address,
				Services:          map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceNodeInfo: {Port: hint.NodeInfoPort}},
			},
		}
		d.wakeAuthentication()
	}
}

// removeManualPeerCandidate invalidates pending reads for one configured
// endpoint. The caller holds peerMu.
func (d *daemon) removeManualPeerCandidate(id string) {
	delete(d.candidates, id)
	d.authRetries.forget(id)
	d.enrichHosts.forget(hostKey{recordKey: id, service: noderec.ServiceNodeInfo})
}

// peerServiceAddresses keeps authenticated dial addresses locally, ahead of
// the peer's ranked addresses. Scanner never republishes them as its own
// announcement or modifies the peer's service descriptor. Caller holds peerMu.
func (d *daemon) peerServiceAddresses(uuid, recordID string, advertised []string, connectedIP string) []string {
	if connectedIP == "" {
		for _, candidate := range d.candidates {
			if candidate.peerRecordID == recordID && candidate.peerUUID == uuid && candidate.connectedIP != "" {
				connectedIP = candidate.connectedIP
				break
			}
		}
	}
	if connectedIP == "" || slices.Contains(advertised, connectedIP) {
		return advertised
	}
	return append([]string{connectedIP}, advertised[:min(len(advertised), noderec.MaxAdvertisedIPs-1)]...)
}

// withdrawManualPeerAddresses removes a retired endpoint contribution while
// the observed peer continues through ordinary authenticated refresh and expiry.
func (d *daemon) withdrawManualPeerAddresses(uuid string) {
	node, ok := d.dir.get(uuid)
	if !ok || !d.currentPeerRecord(node) {
		return
	}
	d.infoMu.Lock()
	advertised := d.nodeInfoStatus[uuid].advertisedAddresses
	d.infoMu.Unlock()
	if len(advertised) == 0 {
		return
	}
	addresses := d.peerServiceAddresses(uuid, node.DiscoveryRecordID, advertised, "")
	if slices.Equal(addresses, node.CandidateIPs()) {
		return
	}
	node.IP, node.IPs = addresses[0], addresses
	// The previous model snapshot was authenticated for the previous endpoints.
	(modelInventory{}).applyTo(&node)
	d.publishPeerDirectory("", node)
}

func (d *daemon) currentPin(sample peerInfoSample) bool {
	d.mesh.Refresh()
	return sample.recordID != "" && sample.recordID == d.mesh.PeerRecordID(sample.info.HostUUID) && d.mesh.VerifyPeerCertificate(sample.info.HostUUID, sample.certificate)
}

// currentPeerRecord checks the proof binding stored by an authenticated read.
// The record ID already includes the exact certificate and admission generation.
// The caller must refresh mesh before checking it.
func (d *daemon) currentPeerRecord(node noderec.DirectoryNode) bool {
	return node.IdentityVerification == noderec.IdentityPinned && node.DiscoveryRecordID != "" && node.DiscoveryRecordID == d.mesh.PeerRecordID(node.ClusterUUID)
}

// candidatePeerCurrent checks the candidate's last authenticated association.
// The caller holds peerMu and has refreshed mesh. Pending claims remain unverified.
func (d *daemon) candidatePeerCurrent(candidate *discoveryCandidate) bool {
	peer, present := d.dir.get(candidate.peerUUID)
	return present && peer.Trusted && candidate.peerRecordID != "" &&
		candidate.peerRecordID == peer.DiscoveryRecordID && d.currentPeerRecord(peer)
}

// currentPeerResult also rejects results for an endpoint replaced while a read
// was queued or in flight. peerMu must be held through the subsequent write.
func (d *daemon) currentPeerResult(target noderec.DirectoryNode, sample peerInfoSample) bool {
	if !d.currentPin(sample) {
		return false
	}
	node, ok := d.dir.get(target.HostUUID)
	return ok && node.IdentityVerification == noderec.IdentityPinned && node.DiscoveryRecordID == sample.recordID && node.DiscoveryRecordID == target.DiscoveryRecordID && node.ClusterUUID == target.ClusterUUID && node.Services[noderec.ServiceNodeInfo].Port == target.Services[noderec.ServiceNodeInfo].Port && slices.Equal(node.CandidateIPs(), target.CandidateIPs())
}

// Reads of different endpoints can overlap for one pinned peer. A slow reply
// from its former address must not overwrite a newer inventory or renew its age.
func (d *daemon) acceptPeerInfo(sample peerInfoSample) bool {
	d.infoMu.Lock()
	defer d.infoMu.Unlock()
	uuid := sample.info.HostUUID
	if d.nodeInfoStatus == nil {
		d.nodeInfoStatus = make(map[string]peerInfoStatus)
	}
	status := d.nodeInfoStatus[uuid]
	if sample.startedAt.Before(status.lastRequestStarted) {
		return false
	}
	status.lastRequestStarted = sample.startedAt
	status.lastAcceptedAt = time.Now()
	status.advertisedAddresses = sample.info.Peer.Addresses
	d.nodeInfoStatus[uuid] = status
	return true
}

// publishPeerInfo stores authenticated inventory and emits directory changes.
// The caller must hold peerMu to serialize proof, cache, and directory updates
// with peer invalidation.
func (d *daemon) publishPeerInfo(candidateID string, sample peerInfoSample) {
	if !d.acceptPeerInfo(sample) {
		// Authentication still resolved the observation to the existing peer.
		if candidate := d.candidates[candidateID]; candidate != nil && d.dir.remove(candidateID) {
			d.forgetHardwarePreview(candidateID)
			d.emit(noderec.NotifyNodeRemoved, candidate.node)
		}
		return
	}
	if candidate := d.candidates[candidateID]; candidate != nil {
		candidate.connectedIP = sample.connectedIP
	}
	info := sample.info.Aged(time.Since(sample.receivedAt))
	services := make(map[noderec.ServiceKey]noderec.ServiceStatus, len(info.Peer.Services))
	for key, port := range info.Peer.Services {
		services[key] = noderec.ServiceStatus{Port: port}
	}
	// An authenticated refresh or dial-back can reveal an IP change. Keep the
	// newly reached address and the peer's current advertised interfaces.
	// Older configured endpoints remain candidates for a later recovery.
	if sample.connectedIP != "" {
		for _, previous := range d.candidates {
			if previous.peerRecordID == sample.recordID && previous.connectedIP != sample.connectedIP {
				previous.connectedIP = ""
			}
		}
	}
	addresses := d.peerServiceAddresses(info.HostUUID, sample.recordID, info.Peer.Addresses, sample.connectedIP)
	node := noderec.DirectoryNode{
		DiscoveryRecordID: sample.recordID, IdentityVerification: noderec.IdentityPinned,
		HostUUID: info.HostUUID, ClusterUUID: *info.ClusterUUID, Trusted: true,
		Name: info.Peer.Name, IP: addresses[0], IPs: addresses, Services: services,
		GPUs: info.GPUs, CPU: info.CPU, Memory: info.Memory,
	}
	d.publishPeerDirectory(candidateID, node)

	var utilization uint32
	for _, gpu := range info.GPUs {
		if gpu.UtilizationPercent > utilization {
			utilization = gpu.UtilizationPercent
		}
	}
	info = sample.info.Aged(time.Since(sample.receivedAt))
	d.emitTelemetry(noderec.NodeTelemetry{HostUUID: info.HostUUID, GPUUtilizationPct: utilization, TelemetryValid: info.TelemetryValid, MSSince: info.MSSince})
	d.emitNodeInfo(node, info)
}

// publishPeerDirectory publishes a canonical peer and prompts an inventory
// refresh when the set of eligible model endpoints changes. Caller holds peerMu.
func (d *daemon) publishPeerDirectory(candidateID string, node noderec.DirectoryNode) {
	previous, present := d.dir.get(node.HostUUID)
	refreshModels := node.HasService(noderec.ServiceEngineManager) && (!present || !sameModelSource(previous, node))
	removed, discovered, changed := d.dir.promote(candidateID, node)
	if removed.DiscoveryRecordID != "" {
		d.forgetHardwarePreview(removed.DiscoveryRecordID)
		d.emit(noderec.NotifyNodeRemoved, removed)
	}
	if changed {
		method := noderec.NotifyNodeUpdated
		if discovered {
			method = noderec.NotifyNodeDiscovered
		}
		current, _ := d.dir.get(node.HostUUID)
		d.emit(method, current)
	}
	if refreshModels {
		select {
		case d.modelsWake <- struct{}{}:
		default:
		}
	}
}

// onBrowse stores each discovery independently. Network claims never mutate a
// canonical host, including when a discovery changes or disappears.
func (d *daemon) onBrowse(ev DiscoveryEvent) {
	// Unusable identity updates withdraw the old observation through the same
	// cleanup as expiry. The verified peer keeps its own availability checks.
	var node noderec.DirectoryNode
	retireObservation := ev.Type == discovery.Removed
	if !retireObservation {
		var ok bool
		node, ok = toDirectoryNode(ev.Node)
		retireObservation = !ok || node.HostUUID == d.reg.record().HostUUID
	}
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	if retireObservation {
		// These unauthenticated events can remove only their own observation.
		// Verified peers expire through failed authenticated reads, not mDNS.
		recordID := nodeDiscoveryRecordID(ev.Node)
		candidate := d.candidates[recordID]
		if candidate == nil {
			return
		}
		delete(d.candidates, recordID)
		d.authRetries.forget(recordID)
		d.forgetHardwarePreview(recordID)
		d.enrichHosts.forget(hostKey{recordKey: recordID, service: noderec.ServiceNodeInfo})
		if d.dir.remove(recordID) {
			d.emit(noderec.NotifyNodeRemoved, candidate.node)
		}
		return
	}
	if d.candidates == nil {
		d.candidates = make(map[string]*discoveryCandidate)
	}
	d.mesh.Refresh()
	candidate := &discoveryCandidate{node: node, pending: true}
	if previous := d.candidates[node.DiscoveryRecordID]; previous != nil &&
		previous.node.HostUUID == node.HostUUID && previous.node.ClusterUUID == node.ClusterUUID {
		candidate.peerUUID, candidate.peerRecordID, candidate.connectedIP = previous.peerUUID, previous.peerRecordID, previous.connectedIP
	}
	d.candidates[node.DiscoveryRecordID] = candidate
	if node.HostUUID == candidate.peerUUID && d.candidatePeerCurrent(candidate) {
		if observation, present := d.dir.get(node.DiscoveryRecordID); present {
			d.dir.remove(node.DiscoveryRecordID)
			d.forgetHardwarePreview(node.DiscoveryRecordID)
			d.emit(noderec.NotifyNodeRemoved, observation)
		}
	} else {
		d.publishCandidate(node)
	}
	d.wakeAuthentication()
}

// publishCandidate exposes announcement claims under their independent record ID.
func (d *daemon) publishCandidate(node noderec.DirectoryNode) {
	node.LastSeen = time.Now().Unix()
	method := noderec.NotifyNodeUpdated
	if d.dir.upsert(node) {
		method = noderec.NotifyNodeDiscovered
	}
	d.emit(method, node)
}

// reloadTrust invalidates stale proofs and schedules authentication after a pin change.
func (d *daemon) reloadTrust() {
	d.mesh.Refresh()
	// A pin can flip membership on its own (a cluster dir predating admission.json
	// is clustered on pins alone), which changes what we advertise, so settle
	// identity before reconciling peer proofs.
	d.reconcileIdentity()
	d.reconcileTrust()
	d.peerMu.Lock()
	for id := range d.candidates {
		d.authRetries.forget(id)
	}
	d.peerMu.Unlock()
	d.wakeAuthentication()
}

// reconcileIdentity republishes local identity when current membership differs
// from the registry. Announcements expose membership for pairing displays;
// service trust still requires an authenticated peer inventory response.
func (d *daemon) reconcileIdentity() {
	want := ""
	if d.mesh.Clustered() {
		want = d.mesh.NodeUUID()
	}
	if d.reg.record().ClusterUUID == want {
		return
	}
	d.reloadIdentity()
}

// reconcileTrust removes proofs whose exact pin is no longer current.
// A new pin schedules authentication; it cannot make an announcement trusted.
func (d *daemon) reconcileTrust() {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	for _, node := range d.dir.snapshot("") {
		if node.IdentityVerification != noderec.IdentityPinned || d.currentPeerRecord(node) {
			continue
		}
		d.forget(node.HostUUID)
		d.dir.remove(node.HostUUID)
		d.emit(noderec.NotifyNodeRemoved, node)
	}
	for id, candidate := range d.candidates {
		if candidate.manualRecordID != "" {
			if candidate.manualRecordID != d.mesh.PeerRecordID(candidate.node.HostUUID) {
				d.removeManualPeerCandidate(id)
			}
			continue
		}
		if candidate.peerUUID == "" || d.candidatePeerCurrent(candidate) {
			continue
		}
		candidate.peerUUID, candidate.peerRecordID = "", ""
		candidate.pending = true
		d.authRetries.forget(candidate.node.DiscoveryRecordID)
		d.publishCandidate(candidate.node)
	}
	if d.nodeInfoClients != nil {
		d.nodeInfoClients.DropUnpinned()
	}
	if d.modelsClients != nil {
		d.modelsClients.DropUnpinned()
	}
}

// emit pushes a discovery:node-* event for a directory node. Nil-codec-safe so
// directory-only unit tests can drive the daemon without a wired codec.
func (d *daemon) emit(method string, node noderec.DirectoryNode) {
	if d.codec == nil {
		return
	}
	if err := d.codec.Notify(method, noderec.NodeEvent{Node: node}); err != nil {
		slog.Warn("failed to emit node event", "method", method, "err", err)
	}
}

func (d *daemon) emitTelemetry(telemetry noderec.NodeTelemetry) {
	if d.codec == nil {
		return
	}
	if err := d.codec.Notify(noderec.NotifyNodeTelemetry, telemetry); err != nil {
		slog.Warn("failed to emit node telemetry", "host_uuid", telemetry.HostUUID, "err", err)
	}
}

func (d *daemon) emitNodeInfo(node noderec.DirectoryNode, info noderec.NodeInfo) {
	if d.codec == nil {
		return
	}
	if err := d.codec.Notify(noderec.NotifyNodeInfo, noderec.NodeInfoEvent{
		DiscoveryRecordID: node.DiscoveryRecordID, HostUUID: node.HostUUID,
		ClusterUUID: node.ClusterUUID, IdentityVerification: node.IdentityVerification, Info: info,
	}); err != nil {
		slog.Warn("failed to emit node-info", "host_uuid", node.HostUUID, "err", err)
	}
}

// reloadIdentity resolves this host's current identity, membership, and addresses
// after cluster or network changes. It removes a superseded local UUID and
// republishes the registry without relying on a process restart.
// selfMu serializes it with registry publications and owned hardware snapshots.
func (d *daemon) reloadIdentity() {
	d.selfMu.Lock()
	defer d.selfMu.Unlock()

	oldHostUUID := d.reg.record().HostUUID
	hostUUID := nodeid.Resolve(d.baseDir)
	// Re-derive cluster-uuid= from live membership, not keypair presence: a
	// keypair persists across a leave/removal, so re-reading the admission record
	// here lets a join, a teardown, or a restore converge the advertised cluster
	// status without a worker restart. Refresh picks up freshly-written pins too.
	d.mesh.Refresh()
	var cluUUID string
	if d.mesh.Clustered() {
		cluUUID = d.mesh.NodeUUID()
	}
	if !d.reg.setIdentity(hostUUID, cluUUID, d.localAddresses()) {
		return
	}
	if d.responder != nil {
		d.responder.UpdateTXT(d.reg.txt())
	}
	// A changed hostUuid (fresh-host re-stamp onto the cluster principal) leaves
	// our old entry under the stale uuid. Drop it so no ghost is served, then
	// republish the owned inventory under the new identity below.
	if oldHostUUID != "" && oldHostUUID != hostUUID {
		d.dropSelf(oldHostUUID)
	}
	d.publishSelfLocked()
}

// localAddresses ranks this host's own addresses from the evidence the daemon has
// already gathered, producing the ip= / ips= values it publishes.
//
// Every input is a byproduct of work already done, so this costs no probe of its
// own: the browser records which interfaces its per-scan multicast query failed
// to leave, and the directory already holds the peers that answered — an
// interface whose own subnet contains one of them demonstrably reaches other
// nodes. That is what replaces guessing from subnet numbers, which is what made a
// multi-homed host publish a two-host direct-connect link as its address.
func (d *daemon) localAddresses() []string {
	ev := netpick.Evidence{PeerObserved: d.observedAddresses()}
	if d.browser != nil {
		ev.SendFailed = d.browser.SendFailures()
		ev.PeerOnLink = netpick.IfacesFacingPeers(d.peerAddresses())
	}
	return netpick.LocalCandidates(ev)
}

// setObservedAddresses replaces the peer-proven address set relayed from
// node-info and re-ranks if it changed anything. The set is replaced rather than
// merged so an address peers have stopped reaching stops counting as proof.
func (d *daemon) setObservedAddresses(addrs []string) {
	observed := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		if a != "" {
			observed[a] = true
		}
	}
	d.observedMu.Lock()
	changed := !maps.Equal(d.observed, observed)
	d.observed = observed
	d.observedMu.Unlock()
	if !changed {
		return
	}
	slog.Debug("peer-observed local addresses updated", "addresses", addrs)
	d.refreshAdvertisedAddressesOnce()
}

func (d *daemon) observedAddresses() map[string]bool {
	d.observedMu.Lock()
	defer d.observedMu.Unlock()
	return maps.Clone(d.observed)
}

// peerAddresses returns authenticated remote addresses for the on-link evidence
// used by localAddresses. Local and unverified discovery records contribute none.
func (d *daemon) peerAddresses() []string {
	self := ""
	if d.reg != nil {
		self = d.reg.record().HostUUID
	}
	var out []string
	for _, n := range d.dir.snapshot("") {
		if n.HostUUID == self || n.IdentityVerification != noderec.IdentityPinned {
			continue
		}
		if n.IP != "" {
			out = append(out, n.IP)
		}
		out = append(out, n.IPs...)
	}
	return out
}

// refreshAdvertisedAddressesOnce re-ranks this host's published addresses. It
// exists because the strongest address evidence is not available at startup: no
// peer has been discovered yet, and no send has failed yet. Without a periodic
// re-rank a node would publish its cold-start guess until the next network change,
// which on a stable host is never.
//
// It deliberately does not go through reloadIdentity: identity needs a file read
// and a trust-store re-read, and neither can change because a peer appeared. The
// common case here is "nothing changed", which must stay cheap.
func (d *daemon) refreshAdvertisedAddressesOnce() {
	d.selfMu.Lock()
	defer d.selfMu.Unlock()
	if !d.reg.setAddresses(d.localAddresses()) {
		return
	}
	rec := d.reg.record()
	slog.Info("advertised addresses re-ranked", "ip", rec.IP, "candidates", rec.IPs)
	if d.responder != nil {
		d.responder.UpdateTXT(d.reg.txt())
	}
	d.publishSelfLocked()
}

// dropSelf removes this node's stale directory entry after a uuid re-stamp and
// emits removed(old) so consumers reconcile. Owned model inventory is independent
// of the directory UUID and remains available to the next publication.
// The new entry is (re)published by the caller via publishSelfLocked. Must be
// called with selfMu held.
func (d *daemon) dropSelf(oldHostUUID string) {
	node, existed := d.dir.get(oldHostUUID)
	d.dir.remove(oldHostUUID)
	if existed {
		d.emit(noderec.NotifyNodeRemoved, node)
	}
}

// publishSelf (re)builds this node's own directory entry from the local registry
// and folds it in, emitting discovered/updated. It is the sole source of the
// self entry: self is anchored to the identity + services we already own, not to
// hearing our own mDNS record, so the local node stays present regardless of
// Windows self-multicast loopback loss. Called at startup, on each
// service (un)register, and after an identity/address change.
func (d *daemon) publishSelf() {
	d.selfMu.Lock()
	defer d.selfMu.Unlock()
	d.publishSelfLocked()
}

// publishSelfLocked is publishSelf's body; the caller must hold selfMu (so a
// registration burst and a concurrent reloadIdentity can't tear the self entry).
func (d *daemon) publishSelfLocked() {
	rec := d.reg.record()
	if rec.HostUUID == "" {
		return // no identity resolved yet — nothing to anchor self on
	}
	// Local consumers reach our own services over loopback, which is never
	// firewalled; fall back to it when the LAN ranker hasn't picked an address
	// yet so the self card always has a dialable host.
	ip := rec.IP
	ips := rec.IPs
	if ip == "" {
		ip = loopbackHost
		ips = []string{loopbackHost}
	}
	trusted := false
	if rec.ClusterUUID != "" {
		d.mesh.Refresh()
		trusted = d.mesh.HasPin(rec.ClusterUUID)
	}
	svcs := make(map[noderec.ServiceKey]noderec.ServiceStatus, len(rec.Services))
	for k, port := range rec.Services {
		svcs[k] = noderec.ServiceStatus{Port: port}
	}
	node := noderec.DirectoryNode{
		DiscoveryRecordID:    "local:" + rec.HostUUID,
		IdentityVerification: noderec.IdentityLocal,
		HostUUID:             rec.HostUUID,
		Name:                 d.instance,
		IP:                   ip,
		IPs:                  ips,
		ClusterUUID:          rec.ClusterUUID,
		Trusted:              trusted,
		Services:             svcs,
		LastSeen:             time.Now().Unix(),
	}
	if d.localInfo != nil && d.localInfo.HostUUID == rec.HostUUID {
		node.GPUs, node.CPU, node.Memory = d.localInfo.GPUs, d.localInfo.CPU, d.localInfo.Memory
	}
	// Publication never waits for HTTP while holding selfMu. The model sweep
	// refreshes the owned engine-manager independently and retains its last answer.
	// Serialize the cache copy and publication with its model apply/cache write.
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	if node.HasService(noderec.ServiceEngineManager) {
		d.localModels.applyTo(&node)
	}

	method := noderec.NotifyNodeUpdated
	if isNew := d.dir.upsert(node); isNew {
		method = noderec.NotifyNodeDiscovered
	}
	d.emit(method, node)
	select {
	case d.modelsWake <- struct{}{}:
	default:
	}
}

// acceptLocalNodeInfo applies an owned IPC snapshot to its matching local
// registry record. It updates changed inventory and emits maximum GPU usage
// for scheduling, including time spent processing the sample in its age.
func (d *daemon) acceptLocalNodeInfo(info noderec.NodeInfo) {
	receivedAt := time.Now()
	d.selfMu.Lock()
	defer d.selfMu.Unlock()
	self := d.reg.record().HostUUID
	if self == "" || info.HostUUID != self {
		return
	}
	info = info.Aged(0)
	d.localInfo = &info
	// Keep the captured full node and its notification ordered with model updates.
	d.peerMu.Lock()
	node, result := d.dir.applyLocalInfo(info)
	if result == localInfoUpdated {
		d.emit(noderec.NotifyNodeUpdated, node)
	}
	d.peerMu.Unlock()
	if result == localInfoMissing {
		// Build from the registry; publishSelfLocked takes peerMu for publication.
		d.publishSelfLocked()
	}
	var utilization uint32
	for _, gpu := range info.GPUs {
		if gpu.UtilizationPercent > utilization {
			utilization = gpu.UtilizationPercent
		}
	}
	aged := info.Aged(time.Since(receivedAt))
	d.emitTelemetry(noderec.NodeTelemetry{
		HostUUID: self, GPUUtilizationPct: utilization,
		TelemetryValid: aged.TelemetryValid, MSSince: aged.MSSince,
	})
	if current, ok := d.dir.get(self); ok {
		d.emitNodeInfo(current, info.Aged(time.Since(receivedAt)))
	}
}

// watchAddress re-derives the advertised ip= whenever the host's network changes
// (interface or address add/remove — VPN/dock toggles, DHCP re-lease, sleep/wake
// re-IP). Without it the ip= would be frozen at daemon startup and could point at
// an address the node no longer holds; since consumers prefer ip= over the live A
// records, a stale value would misroute them. netmon debounces, so a reload per
// change is cheap. Best-effort: if the monitor can't start, ip= stays static
// (the responder's A records still refresh on their own netmon watch).
func (d *daemon) watchAddress(ctx context.Context) {
	mon, err := netmon.Watch(ctx)
	if err != nil {
		slog.Warn("network monitor unavailable; advertised ip= is static", "err", err)
		return
	}
	for range mon.Subscribe() {
		d.reloadIdentity()
	}
}

// retainedPeerGrace gives peers a minute without
// authenticated inventory before removal. Recent inference also keeps them.
const retainedPeerGrace = time.Minute

// activityFreshness is how long a peer's reported inference traffic vouches for
// it without a probe of its own.
//
// This is the strongest liveness evidence available and the cheapest, because it
// is a by-product of work the node is already doing: the local proxies see
// response bytes arrive from a peer's engine, which proves the peer's OS,
// network path, and engine process are all alive. It matters most in exactly the
// case the probes get wrong — a node saturated by inference is the one least
// able to answer a control-plane probe and the one most certainly not offline.
//
// A single long generation streams for tens of seconds with gaps between chunks,
// so this covers a whole burst of load rather than requiring continuous traffic.
const activityFreshness = 60 * time.Second

// loopbackHost reaches the owned engine-manager for model inventory. Local
// node-info inventory and telemetry arrive over private worker IPC.
const loopbackHost = "127.0.0.1"

func (d *daemon) peerEvidenceFresh(uuid string) bool {
	d.infoMu.Lock()
	at := d.nodeInfoStatus[uuid].lastAcceptedAt
	d.infoMu.Unlock()
	if !at.IsZero() && time.Since(at) < retainedPeerGrace {
		return true
	}
	if since, ok := d.activitySince(uuid); ok && since < activityFreshness {
		return true
	}
	return false
}

// noteNodeInfo logs outage and recovery transitions once each. Failed samples
// leave the last accepted inventory in place while scheduling measurements age.
func (d *daemon) noteNodeInfo(hostUUID, endpoint string, ok bool) {
	d.infoMu.Lock()
	status := d.nodeInfoStatus[hostUUID]
	was := status.down
	status.down = !ok
	if d.nodeInfoStatus == nil {
		d.nodeInfoStatus = make(map[string]peerInfoStatus)
	}
	d.nodeInfoStatus[hostUUID] = status
	d.infoMu.Unlock()

	switch {
	case !ok && !was:
		slog.Warn("node-info is not answering; this node's inventory will not update",
			"hostUuid", hostUUID, "endpoint", endpoint)
	case ok && was:
		slog.Info("node-info is answering again", "hostUuid", hostUUID, "endpoint", endpoint)
	}
}

// fetchModels reads /v1/models and retains the server certificate so a remote
// result can be rechecked before updating the directory or caches. It reads the
// flat union and per-engine model, loaded, and downloaded inventories.
// Peers use pinned mTLS and their verified clusterUUID. The local engine-manager
// uses loopback HTTP, including outside a cluster.
func (d *daemon) fetchModels(ip string, port int, clusterUUID string) (modelInventory, bool) {
	client, scheme, ok := d.modelsClient(ip, clusterUUID)
	if !ok {
		slog.Debug("model enrichment skipped: peer is not a pinned cluster member",
			"ip", ip, "clusterUuid", clusterUUID)
		return modelInventory{}, false
	}
	url := scheme + "://" + net.JoinHostPort(ip, strconv.Itoa(port)) + "/v1/models"
	resp, err := client.Get(url)
	if err != nil {
		slog.Debug("model enrichment failed", "ip", ip, "url", url, "err", err)
		return modelInventory{}, false
	}
	defer httpcon.DrainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return modelInventory{}, false
	}
	var body struct {
		Models             []string            `json:"models"`
		ModelsByEngine     map[string][]string `json:"modelsByEngine"`
		LoadedByEngine     map[string][]string `json:"loadedByEngine"`
		DownloadedByEngine map[string][]string `json:"downloadedByEngine"`
	}
	reader := io.LimitReader(resp.Body, modelsMaxResponseBytes)
	if err := json.NewDecoder(reader).Decode(&body); err != nil {
		return modelInventory{}, false
	}
	inventory := modelInventory{
		models: body.Models, byEngine: body.ModelsByEngine, loadedByEngine: body.LoadedByEngine,
		downloadedByEngine: body.DownloadedByEngine,
	}
	if scheme == "https" {
		d.mesh.Refresh()
		if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 || !d.mesh.VerifyPeerCertificate(clusterUUID, resp.TLS.PeerCertificates[0]) {
			return modelInventory{}, false
		}
		inventory.certificate = resp.TLS.PeerCertificates[0]
	}
	return inventory, true
}

// modelsClient picks the transport for a model fetch: the plain client over
// loopback (this node's own engine-manager, which serves loopback in plaintext in
// every membership state), or a per-peer pinned mTLS client for a LAN peer. ok is
// false when a peer holds no pin here, which is the client-side cluster gate —
// there is deliberately no plaintext fallback for a peer.
func (d *daemon) modelsClient(ip, clusterUUID string) (*http.Client, string, bool) {
	if clusterUUID == "" && isLoopbackHost(ip) {
		return d.modelsHTTP, "http", true
	}
	d.mesh.Refresh()
	if d.modelsClients == nil {
		return nil, "", false
	}
	client, ok := d.modelsClients.Client(clusterUUID)
	if !ok {
		return nil, "", false
	}
	return client, "https", true
}

// isLoopbackHost reports whether a dial host addresses this machine.
func isLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// refreshPeersLoop refreshes models and local address selection periodically.
// Local publications and newly authenticated peers wake models immediately. Sweeps
// finish before the next starts, sharing the same model concurrency limit.
func (d *daemon) refreshPeersLoop(ctx context.Context) {
	ticker := time.NewTicker(peerRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.modelsWake:
			d.refreshModelsOnce()
		case <-ticker.C:
			d.refreshAdvertisedAddressesOnce()
			d.mesh.Refresh()
			if d.modelsClients != nil {
				d.modelsClients.DropUnpinned()
			}
			d.refreshModelsOnce()
		}
	}
}

func (d *daemon) refreshTelemetryLoop(ctx context.Context) {
	hostUUID := ""
	if d.reg != nil {
		hostUUID = d.reg.record().HostUUID
	}
	d.runTelemetryLoop(ctx, telemetryIntervalForNode(hostUUID))
}

func telemetryIntervalForNode(hostUUID string) time.Duration {
	if hostUUID == "" {
		return telemetryRefreshInterval
	}
	hash := uint32(2166136261)
	for i := 0; i < len(hostUUID); i++ {
		hash ^= uint32(hostUUID[i])
		hash *= 16777619
	}
	windowMillis := int64(2*telemetryRefreshJitter/time.Millisecond) + 1
	offsetMillis := int64(hash%uint32(windowMillis)) - windowMillis/2
	return telemetryRefreshInterval + time.Duration(offsetMillis)*time.Millisecond
}

// runTelemetryLoop dispatches compact scheduler telemetry on a fixed cadence.
// Requests may span ticks, but telemetryRetries excludes another request for
// the same node and the loop-owned semaphore bounds total active work. Shutdown
// cancels and drains every worker before returning.
func (d *daemon) runTelemetryLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	sem := make(chan struct{}, telemetryRefreshConcurrency)
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.dispatchTelemetry(ctx, time.Now(), sem, &workers)
		}
	}
}

// dispatchTelemetry starts every due node without waiting for requests already
// in flight. sem and workers belong to the enclosing loop so work remains
// bounded and drainable across ticks.
func (d *daemon) dispatchTelemetry(
	ctx context.Context,
	now time.Time,
	sem chan struct{},
	workers *sync.WaitGroup,
) {
	self := ""
	if d.reg != nil {
		self = d.reg.record().HostUUID
	}
	for _, n := range d.dir.snapshot(noderec.ServiceNodeInfo) {
		ni := n.Services[noderec.ServiceNodeInfo]
		if n.HostUUID == self || n.IdentityVerification != noderec.IdentityPinned {
			continue // local telemetry arrives through discovery:local-node-info
		}
		hosts := append([]string(nil), n.CandidateIPs()...)
		if len(hosts) == 0 {
			continue
		}
		targetKey := telemetryTargetKey(hosts, ni.Port)
		retryToken, due := d.telemetryRetries.claim(n.HostUUID, targetKey, now)
		if !due {
			continue
		}

		workers.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				d.telemetryRetries.finish(n.HostUUID, retryToken, true, time.Now())
				return
			}
			ok := d.refreshNodeTelemetryCandidates(ctx, n.HostUUID, hosts, ni.Port)
			if ctx.Err() != nil {
				ok = true
			}
			d.telemetryRetries.finish(n.HostUUID, retryToken, ok, time.Now())
		})
	}
}

// refreshNodeTelemetryCandidates reads the current canonical peer target once
// for inventory and scheduling. Failed reads retain inventory while samples age;
// an announcement alone cannot keep stale services routable.
func (d *daemon) refreshNodeTelemetryCandidates(ctx context.Context, hostUUID string, hosts []string, niPort int) bool {
	node, ok := d.dir.get(hostUUID)
	if !ok || node.IdentityVerification != noderec.IdentityPinned || node.Services[noderec.ServiceNodeInfo].Port != niPort || !slices.Equal(node.CandidateIPs(), hosts) {
		return false
	}
	sample, ok := d.readPeerInfo(ctx, node, "")
	if !ok {
		if ctx.Err() == nil {
			d.noteNodeInfo(hostUUID, net.JoinHostPort(node.IP, strconv.Itoa(niPort)), false)
			d.expireRetainedPeer(node)
		}
		return false
	}
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	if !d.currentPeerResult(node, sample) {
		return false
	}
	d.noteNodeInfo(hostUUID, net.JoinHostPort(node.IP, strconv.Itoa(niPort)), true)
	d.publishPeerInfo("", sample)
	return true
}

// expireRetainedPeer withdraws services when authenticated evidence expires.
// The caller has just failed to refresh target. Membership and pins stay.
func (d *daemon) expireRetainedPeer(target noderec.DirectoryNode) {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	peer, present := d.dir.get(target.HostUUID)
	if !present || peer.IdentityVerification != noderec.IdentityPinned ||
		peer.DiscoveryRecordID != target.DiscoveryRecordID || peer.ClusterUUID != target.ClusterUUID ||
		peer.Services[noderec.ServiceNodeInfo].Port != target.Services[noderec.ServiceNodeInfo].Port ||
		!slices.Equal(peer.CandidateIPs(), target.CandidateIPs()) {
		return
	}
	// The retained IP can go stale while the configured hostname still leads
	// to this peer. Retry that hostname without making the directory wait for
	// the retained peer's liveness grace period.
	for _, candidate := range d.candidates {
		if candidate.peerRecordID == peer.DiscoveryRecordID && !candidate.pending {
			candidate.pending = true
			d.wakeAuthentication()
		}
	}
	if d.peerEvidenceFresh(peer.HostUUID) {
		return
	}
	d.forget(peer.HostUUID)
	d.dir.remove(peer.HostUUID)
	d.emit(noderec.NotifyNodeRemoved, peer)
	for _, candidate := range d.candidates {
		if candidate.peerRecordID == peer.DiscoveryRecordID {
			candidate.peerUUID, candidate.peerRecordID, candidate.connectedIP = "", "", ""
		}
	}
}

// refreshModelsOnce refreshes local and authenticated peer model inventories.
// Each sweep waits for its bounded workers, preventing overlapping sweeps.
// Requests have independent timeouts, so one slow peer does not consume another's
// request budget.
func (d *daemon) refreshModelsOnce() {
	sem := make(chan struct{}, modelsRefreshConcurrency)
	var wg sync.WaitGroup
	for _, target := range d.dir.snapshot(noderec.ServiceEngineManager) {
		if !target.HasService(noderec.ServiceEngineManager) || target.IP == "" || (target.IdentityVerification != noderec.IdentityLocal && target.IdentityVerification != noderec.IdentityPinned) {
			continue
		}
		// Keep the addresses and endpoint from this sweep even while a previous
		// worker holds the last permit and newer inventory replaces the directory.
		target.IPs = slices.Clone(target.CandidateIPs())
		target.Services = maps.Clone(target.Services)
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			d.refreshNodeModels(target)
		})
	}
	wg.Wait()
}

// refreshNodeModels fetches inventory for a target captured before queuing. Its
// complete address and proof snapshot guards against queued or in-flight results
// from a replaced endpoint. Local reads use the owned engine-manager's loopback
// HTTP endpoint; remote reads require the verified peer's pinned mTLS.
func (d *daemon) refreshNodeModels(target noderec.DirectoryNode) bool {
	if _, present := d.dir.get(target.HostUUID); !present {
		return false
	}
	hosts := target.CandidateIPs()
	emPort := target.Services[noderec.ServiceEngineManager].Port
	clusterUUID := target.ClusterUUID
	if d.reg != nil && target.HostUUID == d.reg.record().HostUUID {
		hosts = []string{loopbackHost}
		clusterUUID = ""
	}
	ask := func(host string) (modelInventory, bool) {
		return d.fetchModels(host, emPort, clusterUUID)
	}
	key := hostKey{recordKey: target.HostUUID, service: noderec.ServiceEngineManager}
	_, inventory, fetched := askRemembered(&d.enrichHosts, key, hosts, ask)
	if !fetched {
		return false
	}
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	d.mesh.Refresh()
	if current, present := d.dir.get(target.HostUUID); present && current.IdentityVerification == noderec.IdentityPinned {
		if current.ClusterUUID != clusterUUID ||
			current.DiscoveryRecordID != target.DiscoveryRecordID ||
			!d.currentPeerRecord(current) ||
			!slices.Equal(current.CandidateIPs(), hosts) ||
			!d.mesh.VerifyPeerCertificate(clusterUUID, inventory.certificate) {
			return false
		}
	}
	node, changed, valid := d.dir.applyModels(target.HostUUID, target.IP, emPort, inventory)
	if !valid {
		return false
	}
	if node.IdentityVerification == noderec.IdentityLocal {
		d.localModels = inventory
	}

	if changed {
		d.emit(noderec.NotifyNodeUpdated, node)
	}
	return changed
}

// forget drops a node's cached enrichment when it's evicted, so a later
// re-discovery re-probes from scratch rather than resurrecting stale metrics.
func (d *daemon) forget(hostUUID string) {
	d.telemetryRetries.forget(hostUUID)
	if d.dir != nil {
		if node, present := d.dir.get(hostUUID); present {
			d.enrichHosts.forget(hostKey{recordKey: node.DiscoveryRecordID, service: noderec.ServiceNodeInfo})
		}
	}
	d.enrichHosts.forget(hostKey{recordKey: hostUUID, service: noderec.ServiceEngineManager})
	d.infoMu.Lock()
	delete(d.nodeInfoStatus, hostUUID)
	d.infoMu.Unlock()
	d.activityMu.Lock()
	delete(d.lastActivityAt, hostUUID)
	d.activityMu.Unlock()
}

// noteActivity records that a peer returned inference response bytes msSince
// milliseconds ago. The broker relays this from whichever proxy saw the bytes;
// an age rather than a timestamp keeps the two processes off each other's clock.
//
// Our own uuid is dropped. A proxy identifies targets by URL and port and cannot
// tell which uuid is this machine's, so it reports every node it streamed from
// and the filtering happens here, where identity actually lives. Self is never
// evicted by a browse miss anyway (onBrowse ignores our own uuid), so recording
// it would only grow the map.
func (d *daemon) noteActivity(hostUUID string, msSince int64) {
	if hostUUID == "" {
		return
	}
	if d.reg != nil && hostUUID == d.reg.record().HostUUID {
		return
	}
	// Bound the age at both ends before it becomes a duration. A negative value,
	// or one large enough to overflow the multiplication, would place the
	// observation in the future — and a future observation never expires, so the
	// node could never be probed again. This is the consumer, so it validates the
	// number rather than assuming the relay already did.
	if msSince < 0 {
		msSince = 0
	}
	if maxMS := int64(activityFreshness / time.Millisecond); msSince > maxMS {
		msSince = maxMS
	}
	at := time.Now().Add(-time.Duration(msSince) * time.Millisecond)
	d.activityMu.Lock()
	defer d.activityMu.Unlock()
	// Reports from two proxies can arrive out of order; keep the newest.
	if prev, ok := d.lastActivityAt[hostUUID]; ok && prev.After(at) {
		return
	}
	d.lastActivityAt[hostUUID] = at
}

// activitySince reports how long ago a peer last returned inference bytes, and
// whether anything has ever been reported for it.
func (d *daemon) activitySince(hostUUID string) (time.Duration, bool) {
	d.activityMu.Lock()
	defer d.activityMu.Unlock()
	at, ok := d.lastActivityAt[hostUUID]
	if !ok {
		return 0, false
	}
	return time.Since(at), true
}

// handle dispatches the discovery:* methods, returning true if msg was one of
// them. register/unregister/update-txt update the registry and re-advertise on a
// real change; register is acked when sent as a request. get-nodes returns the
// filtered directory snapshot.
func (d *daemon) handle(msg *Message) bool {
	switch msg.Method {
	case noderec.MethodLocalNodeInfo:
		var params noderec.LocalNodeInfoParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			slog.Warn("invalid local node-info snapshot", "err", err)
			return true
		}
		d.acceptLocalNodeInfo(params.InfoAt(time.Now()))
		return true

	case noderec.MethodRegister, noderec.MethodUpdateTXT:
		var p noderec.RegisterParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			if msg.IsRequest() {
				_ = d.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return true
		}
		if d.reg.register(p) {
			if d.responder != nil {
				d.responder.UpdateTXT(d.reg.txt())
			}
			// Reflect the new service set into our own directory entry. Async so a
			// registration burst at startup can't serialize the read loop behind
			// the loopback enrichment fetch.
			go d.publishSelf()
		}
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodUnregister:
		var p noderec.UnregisterParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			if msg.IsRequest() {
				_ = d.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return true
		}
		if d.reg.unregister(p.Service) {
			if d.responder != nil {
				d.responder.UpdateTXT(d.reg.txt())
			}
			// Drop the service from our own directory entry (e.g. an engine going
			// away). Self stays present; only its service set shrinks.
			go d.publishSelf()
		}
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodGetNodes:
		var p noderec.GetNodesParams
		_ = json.Unmarshal(msg.Params, &p) // an unparseable/empty filter returns all
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, noderec.GetNodesResult{Nodes: d.dir.snapshot(p.Service)})
		}
		return true

	case noderec.MethodReloadIdentity:
		d.reloadIdentity()
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodReloadTrust:
		d.reloadTrust()
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodSetManualPeerHints:
		var p noderec.ManualPeerHintsParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			if msg.IsRequest() {
				_ = d.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return true
		}
		d.setManualPeerHints(p.Hints)
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodSetObservedAddresses:
		var p noderec.ObservedAddressesParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			if msg.IsRequest() {
				_ = d.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return true
		}
		d.setObservedAddresses(p.Addresses)
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true

	case noderec.MethodNodeActivity:
		var p noderec.NodeActivityParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			if msg.IsRequest() {
				_ = d.codec.RespondError(msg.ID, -32602, err.Error())
			}
			return true
		}
		d.noteActivity(p.HostUUID, p.MSSince)
		if msg.IsRequest() {
			_ = d.codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
		return true
	}
	return false
}
