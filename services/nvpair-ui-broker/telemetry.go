// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"log/slog"
	"slices"
	"sync"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

type telemetryObservation struct {
	value      noderec.NodeTelemetry
	receivedAt time.Time
}

type telemetrySources struct {
	scanner *telemetryObservation
	manual  *telemetryObservation
}

func (s *telemetrySources) setSource(source nodeSource, observation *telemetryObservation) {
	switch source {
	case sourceScanner:
		s.scanner = observation
	case sourceManual:
		s.manual = observation
	}
}

func (s telemetrySources) source(source nodeSource) *telemetryObservation {
	switch source {
	case sourceScanner:
		return s.scanner
	case sourceManual:
		return s.manual
	default:
		return nil
	}
}

func (s telemetrySources) projected() (*telemetryObservation, bool) {
	switch {
	case s.scanner == nil && s.manual == nil:
		return nil, false
	case s.scanner != nil:
		return s.scanner, true
	default:
		return s.manual, true
	}
}

type telemetryCache struct {
	mu    sync.RWMutex
	nodes map[string]telemetrySources
}

func newTelemetryCache() *telemetryCache {
	return &telemetryCache{nodes: make(map[string]telemetrySources)}
}

// Upsert caches both sources and returns a sample to forward only when the
// new observation is preferred. Scanner takes precedence over manual telemetry.
func (c *telemetryCache) Upsert(source nodeSource, value noderec.NodeTelemetry, receivedAt, now time.Time) (noderec.NodeTelemetry, bool) {
	if value.HostUUID == "" {
		return noderec.NodeTelemetry{}, false
	}
	observation := telemetryObservation{
		value:      value,
		receivedAt: receivedAt,
	}

	c.mu.Lock()
	sources := c.nodes[value.HostUUID]
	sources.setSource(source, &observation)
	c.nodes[value.HostUUID] = sources
	projected, _ := sources.projected()
	c.mu.Unlock()
	// Compare observations by identity. Two new readings with identical
	// utilization still count as two samples in the scheduler.
	if projected != &observation {
		return noderec.NodeTelemetry{}, false
	}
	return observedTelemetryAt(*projected, now), true
}

// Remove drops one source. Only removing the preferred source sends the
// scheduler a fallback sample or an invalidation if no source remains.
func (c *telemetryCache) Remove(hostUUID string, source nodeSource, now time.Time) (noderec.NodeTelemetry, bool) {
	if hostUUID == "" {
		return noderec.NodeTelemetry{}, false
	}
	c.mu.Lock()
	sources, ok := c.nodes[hostUUID]
	if !ok || sources.source(source) == nil {
		c.mu.Unlock()
		return noderec.NodeTelemetry{}, false
	}
	previous, _ := sources.projected()
	sources.setSource(source, nil)
	projected, survives := sources.projected()
	if survives {
		c.nodes[hostUUID] = sources
	} else {
		delete(c.nodes, hostUUID)
	}
	c.mu.Unlock()
	if projected == previous {
		return noderec.NodeTelemetry{}, false
	}
	if !survives {
		return noderec.NodeTelemetry{HostUUID: hostUUID}, true
	}
	return observedTelemetryAt(*projected, now), true
}

func (c *telemetryCache) Snapshot(now time.Time) []noderec.NodeTelemetry {
	c.mu.RLock()
	out := make([]noderec.NodeTelemetry, 0, len(c.nodes))
	for _, sources := range c.nodes {
		if projected, ok := sources.projected(); ok {
			out = append(out, observedTelemetryAt(*projected, now))
		}
	}
	c.mu.RUnlock()
	slices.SortFunc(out, func(a, b noderec.NodeTelemetry) int {
		return cmp.Compare(a.HostUUID, b.HostUUID)
	})
	return out
}

func observedTelemetryAt(observation telemetryObservation, now time.Time) noderec.NodeTelemetry {
	return observation.value.Aged(now.Sub(observation.receivedAt))
}

func (b *Broker) ingestTelemetry(source nodeSource, value noderec.NodeTelemetry) {
	b.ingestTelemetryAt(source, value, time.Now())
}

func (b *Broker) ingestTelemetryAt(source nodeSource, value noderec.NodeTelemetry, receivedAt time.Time) {
	if b.telemetry == nil || b.store == nil || !b.store.verifiedSource(value.HostUUID, source) {
		return
	}
	projectedAt := time.Now()
	projected, ok := b.telemetry.Upsert(source, value, receivedAt, projectedAt)
	if ok {
		b.fanTelemetryToScheduler(projected, projectedAt)
	}
}

func (b *Broker) removeTelemetry(source nodeSource, hostUUID string) {
	if b.telemetry == nil {
		return
	}
	projectedAt := time.Now()
	projected, ok := b.telemetry.Remove(hostUUID, source, projectedAt)
	if ok {
		b.fanTelemetryToScheduler(projected, projectedAt)
	}
}

// fanTelemetryToScheduler includes time waiting for the ordered scheduler feed
// and live authorization checks after the cache projected this sample.
func (b *Broker) fanTelemetryToScheduler(telemetry noderec.NodeTelemetry, projectedAt time.Time) {
	b.schedulerFeedMu.Lock()
	defer b.schedulerFeedMu.Unlock()
	if telemetry.TelemetryValid && b.clusterDir != "" && !b.currentTelemetrySource(telemetry.HostUUID) {
		telemetry = noderec.NodeTelemetry{HostUUID: telemetry.HostUUID}
	}

	scheduler := b.getScheduler()
	if scheduler == nil {
		return
	}
	telemetry = observedTelemetryAt(telemetryObservation{value: telemetry, receivedAt: projectedAt}, time.Now())
	if err := scheduler.Notify(schedulerwire.MethodTelemetry, telemetry); err != nil {
		slog.Warn("fan telemetry to scheduler failed", "host_uuid", telemetry.HostUUID, "err", err)
	}
}

// replayTelemetryToScheduler seeds a restarted scheduler from the cache. The
// caller holds schedulerFeedMu, so the replay is an ordered prefix of live
// scanner and manual observations.
func (b *Broker) replayTelemetryToScheduler(scheduler *rpcWorker) int {
	if b.telemetry == nil {
		return 0
	}
	replayed := 0
	snapshotAt := time.Now()
	for _, telemetry := range b.telemetry.Snapshot(snapshotAt) {
		if b.clusterDir != "" && !b.currentTelemetrySource(telemetry.HostUUID) {
			continue
		}
		telemetry = telemetry.Aged(time.Since(snapshotAt))
		if err := scheduler.Notify(schedulerwire.MethodTelemetry, telemetry); err != nil {
			slog.Warn("replay telemetry to scheduler failed", "host_uuid", telemetry.HostUUID, "err", err)
			break
		}
		replayed++
	}
	return replayed
}

// currentTelemetrySource checks the source the cache would project, rather
// than allowing a different, surviving source to authorize its old sample.
func (b *Broker) currentTelemetrySource(uuid string) bool {
	b.telemetry.mu.RLock()
	sources := b.telemetry.nodes[uuid]
	source := sourceManual
	if sources.scanner != nil {
		source = sourceScanner
	}
	b.telemetry.mu.RUnlock()
	mesh := b.currentDiscoveryMesh()
	mesh.Refresh()
	node, present := b.store.sourceNode(uuid, source)
	return present && (node.IdentityVerification == noderec.IdentityLocal || (node.IdentityVerification == noderec.IdentityPinned && node.Trusted && node.DiscoveryRecordID != "" && node.DiscoveryRecordID == mesh.PeerRecordID(uuid)))
}
