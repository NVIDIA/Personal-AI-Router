// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package latencyprediction

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func TestScoreRanker(t *testing.T) {
	snapshot := Snapshot{Nodes: []Node{{HostUUID: "z"}, {HostUUID: "b"}, {HostUUID: "a"}, {HostUUID: "missing"}}}
	r := ScoreRanker{
		Quality: func(_ context.Context, _ Snapshot, n Node) (*float64, error) {
			q := 1.0
			if n.HostUUID == "b" {
				q = 2
			}
			return &q, nil
		},
		Stages: func(_ context.Context, _ Snapshot, n Node) (*StageEstimates, error) {
			if n.HostUUID == "missing" {
				return nil, nil
			}
			if n.HostUUID == "b" {
				return &StageEstimates{time.Second, time.Second, time.Second, 500 * time.Millisecond}, nil
			}
			return &StageEstimates{}, nil
		},
	}
	for _, tc := range []struct {
		lambda float64
		want   []string
		bScore float64
	}{
		{0, []string{"b", "a", "missing", "z"}, 2},
		{0.25, []string{"b", "a", "z", "missing"}, 1.125},
		{1, []string{"a", "z", "b", "missing"}, -1.5},
	} {
		r.Lambda = tc.lambda
		got, err := r.Rank(context.Background(), snapshot)
		if err != nil {
			t.Fatal(err)
		}
		for i, entry := range got {
			if entry.HostUUID != tc.want[i] {
				t.Fatalf("lambda=%v position=%d got %q want %q", tc.lambda, i, entry.HostUUID, tc.want[i])
			}
			if entry.HostUUID == "b" && (*entry.Score != tc.bScore || *entry.PredictedLatency != 3500*time.Millisecond) {
				t.Fatal("incorrect score or total latency")
			}
			if entry.HostUUID == "missing" && tc.lambda > 0 && entry.Score != nil {
				t.Fatal("missing latency produced a score")
			}
		}
	}
	r.Lambda = math.NaN()
	if _, err := r.Rank(context.Background(), snapshot); err == nil {
		t.Fatal("accepted NaN lambda")
	}
	r.Lambda = 1
	failure := errors.New("provider unavailable")
	r.Quality = func(context.Context, Snapshot, Node) (*float64, error) { return nil, failure }
	if _, err := r.Rank(context.Background(), snapshot); !errors.Is(err, failure) {
		t.Fatalf("expected provider error, got %v", err)
	}
}
