// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package latencyprediction

import (
	"context"
	"reflect"
	"testing"
	"time"
)

type fixture struct {
	input     Snapshot
	result    Ranking
	published bool
}

func (f *fixture) Snapshot(context.Context) (Snapshot, error)      { return f.input, nil }
func (f *fixture) Rank(context.Context, Snapshot) (Ranking, error) { return f.result, nil }
func (f *fixture) Publish(_ context.Context, result Ranking) error {
	f.published = reflect.DeepEqual(result, f.result)
	return nil
}

func TestRankOnce(t *testing.T) {
	nodes := []Node{{HostUUID: "a"}, {HostUUID: "b"}}
	negative := -time.Millisecond
	for _, tt := range []struct {
		name   string
		nodes  []Node
		result Ranking
		valid  bool
	}{
		{"empty cluster", nil, nil, true},
		{"algorithm order", nodes, Ranking{{HostUUID: "b"}, {HostUUID: "a"}}, true},
		{"missing node", nodes, Ranking{{HostUUID: "a"}}, false},
		{"duplicate node", nodes, Ranking{{HostUUID: "a"}, {HostUUID: "a"}}, false},
		{"unknown node", nodes, Ranking{{HostUUID: "a"}, {HostUUID: "c"}}, false},
		{"negative estimate", nodes, Ranking{{HostUUID: "b"}, {HostUUID: "a", PredictedLatency: &negative}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fixture{input: Snapshot{Nodes: tt.nodes}, result: tt.result}
			err := RankOnce(context.Background(), f, f, f)
			if (err == nil) != tt.valid || f.published != tt.valid {
				t.Fatalf("error=%v published=%t want valid=%t", err, f.published, tt.valid)
			}
		})
	}
}
