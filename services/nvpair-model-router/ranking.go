// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package latencyprediction defines the inputs and output of a node ranker.
package latencyprediction

import (
	"context"
	"fmt"
	"time"
)

// Snapshot is an immutable view as of ObservedAt. Nodes contain the current
// scheduling universe. Workloads may include historical, completed requests.
type Snapshot struct {
	ObservedAt time.Time
	Nodes      []Node
	Workloads  []Workload
}

type Node struct {
	HostUUID string
	GPU      *GPUSample // nil when no valid utilization sample is available
}

type GPUSample struct {
	UtilizationPercent uint32
	SampledAt          time.Time
}

// Workload identity comprises OriginatedFrom, Engine, RunID and ID.
type Workload struct {
	OriginatedFrom string
	Engine         string
	RunID          string
	ID             string
	Seq            int64
	Model          string
	State          string
	ScheduledOn    string
	CreatedAt      time.Time
	StartedAt      *time.Time
	CompletedAt    *time.Time
}

// SnapshotSource is the southbound port. Its adapter owns event ingestion,
// deduplication, timestamp conversion and the history retention policy.
type SnapshotSource interface {
	Snapshot(context.Context) (Snapshot, error)
}

// Ranking lists every input node exactly once, best first. A nil estimate
// denotes insufficient data. A known zero duration remains distinguishable.
type Ranking []NodeEstimate

type NodeEstimate struct {
	HostUUID         string
	PredictedLatency *time.Duration
	Quality          *float64
	Score            *float64
}

type Ranker interface {
	Rank(context.Context, Snapshot) (Ranking, error)
}

// RankingSink is the northbound port. An empty ranking clears prior results.
type RankingSink interface {
	Publish(context.Context, Ranking) error
}

// RankOnce executes one cycle. The caller owns scheduling and retry policy.
func RankOnce(ctx context.Context, source SnapshotSource, ranker Ranker, sink RankingSink) error {
	snapshot, err := source.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("read scheduling snapshot: %w", err)
	}
	remaining := make(map[string]bool, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		if node.HostUUID == "" || remaining[node.HostUUID] {
			return fmt.Errorf("invalid snapshot node %q", node.HostUUID)
		}
		remaining[node.HostUUID] = true
	}
	ranking, err := ranker.Rank(ctx, snapshot)
	if err != nil {
		return fmt.Errorf("rank nodes: %w", err)
	}
	for _, entry := range ranking {
		if !remaining[entry.HostUUID] {
			return fmt.Errorf("unknown or repeated ranked node %q", entry.HostUUID)
		}
		if entry.PredictedLatency != nil && *entry.PredictedLatency < 0 {
			return fmt.Errorf("negative latency for node %q", entry.HostUUID)
		}
		delete(remaining, entry.HostUUID)
	}
	if len(remaining) != 0 {
		return fmt.Errorf("ranking omitted %d nodes", len(remaining))
	}
	if err := sink.Publish(ctx, ranking); err != nil {
		return fmt.Errorf("publish node ranking: %w", err)
	}
	return nil
}
