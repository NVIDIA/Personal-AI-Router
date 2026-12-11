// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package latencyprediction

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	latency "nvpair-latency-prediction/latency-prediction"
)

type StageEstimates struct {
	AdmissionWait, Loading, Prefill, Decode time.Duration
}

// ScoreRanker providers must refer to the same request or reference workload.
// A provider returns (nil, nil) for missing data, or an error for a failed lookup.
type ScoreRanker struct {
	Lambda  float64 // quality points per second
	Quality func(context.Context, Snapshot, Node) (*float64, error)
	Stages  func(context.Context, Snapshot, Node) (*StageEstimates, error)
}

func (r ScoreRanker) Rank(ctx context.Context, snapshot Snapshot) (Ranking, error) {
	if math.IsNaN(r.Lambda) || math.IsInf(r.Lambda, 0) || r.Lambda < 0 {
		return nil, fmt.Errorf("lambda must be finite and non-negative")
	}
	if r.Quality == nil || r.Stages == nil {
		return nil, fmt.Errorf("quality and stage providers are required")
	}
	result := make(Ranking, 0, len(snapshot.Nodes))
	for _, node := range snapshot.Nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := NodeEstimate{HostUUID: node.HostUUID}
		q, err := r.Quality(ctx, snapshot, node)
		if err != nil {
			return nil, fmt.Errorf("quality for %q: %w", node.HostUUID, err)
		}
		if q != nil {
			value := *q
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("non-finite quality for %q", node.HostUUID)
			}
			entry.Quality = &value
		}
		s, err := r.Stages(ctx, snapshot, node)
		if err != nil {
			return nil, fmt.Errorf("stage estimates for %q: %w", node.HostUUID, err)
		}
		if s != nil {
			total, err := latency.TotalLatency(s.AdmissionWait, s.Loading, s.Prefill, s.Decode)
			if err != nil {
				return nil, fmt.Errorf("latency for %q: %w", node.HostUUID, err)
			}
			entry.PredictedLatency = &total
		}
		if entry.Quality != nil && (entry.PredictedLatency != nil || r.Lambda == 0) {
			score := *entry.Quality
			if r.Lambda > 0 {
				score -= r.Lambda * entry.PredictedLatency.Seconds()
			}
			if math.IsInf(score, 0) {
				return nil, fmt.Errorf("score overflow for %q", node.HostUUID)
			}
			entry.Score = &score
		}
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i], result[j]
		if a.Score == nil || b.Score == nil {
			if (a.Score == nil) != (b.Score == nil) {
				return a.Score != nil
			}
		} else if *a.Score != *b.Score {
			return *a.Score > *b.Score
		}
		return a.HostUUID < b.HostUUID
	})
	return result, nil
}

// RequestEstimates contains the four predicted durations (in nanoseconds on
// the JSON wire) and Q for one request on one host. Missing inputs stay nil.
type RequestEstimates struct {
	Quality *float64        `json:"quality"`
	Stages  *StageEstimates `json:"stages"`
}

// RankRequest uses only the supplied eligible hosts. Estimates belong to this
// request and are never reused across concurrent requests.
func RankRequest(ctx context.Context, hosts []string, estimates map[string]RequestEstimates, lambda float64) (Ranking, error) {
	snapshot := Snapshot{Nodes: make([]Node, len(hosts))}
	for i, id := range hosts {
		snapshot.Nodes[i] = Node{HostUUID: id}
	}
	ranker := ScoreRanker{
		Lambda: lambda,
		Quality: func(_ context.Context, _ Snapshot, n Node) (*float64, error) {
			return estimates[n.HostUUID].Quality, nil
		},
		Stages: func(_ context.Context, _ Snapshot, n Node) (*StageEstimates, error) {
			return estimates[n.HostUUID].Stages, nil
		},
	}
	return ranker.Rank(ctx, snapshot)
}
