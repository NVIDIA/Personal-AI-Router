// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package waiting

import (
	"context"
	"errors"
	"testing"
	"time"

	prediction "nvpair-latency-prediction"
)

type fixture struct {
	running []RunningTask
	queued  []TaskKey
}

func (f fixture) ReadQueue(context.Context, string, string) (int, []RunningTask, []TaskKey, error) {
	return 2, f.running, f.queued, nil
}
func (fixture) LookupPrefill(context.Context, TaskKey, string) (time.Duration, error) {
	return time.Second, nil
}
func (fixture) LookupFullDecode(context.Context, TaskKey, string) (time.Duration, error) {
	return 3 * time.Second, nil
}
func (fixture) LookupDecodeProgressEstimate(context.Context, TaskKey, string) (float64, time.Duration, error) {
	return 100, 100 * time.Millisecond, nil
}

type withHistory struct{ fixture }

func (withHistory) LookupHistoricalRemaining(context.Context, TaskKey, string) (time.Duration, error) {
	return 2 * time.Second, nil
}

func TestEstimateWaiting(t *testing.T) {
	a, b, c := TaskKey{"origin", "engine", "a", "1"}, TaskKey{"origin", "engine", "b", "1"}, TaskKey{"origin", "engine", "c", "1"}
	workloads := []prediction.Workload{}
	for _, key := range []TaskKey{c, b, a} {
		workloads = append(workloads, prediction.Workload{OriginatedFrom: key.OriginatedFrom, Engine: key.Engine, RunID: key.RunID, ID: key.ID, ScheduledOn: "host", State: "queued"})
	}
	workloads = append(workloads, prediction.Workload{Engine: "engine", ScheduledOn: "other", State: "running"})
	first, second := 70, 20
	f := fixture{[]RunningTask{{a, "decode", &first}, {b, "decode", &second}}, []TaskKey{c}}
	check := func(f fixture, decode DecodeProvider, jobs []prediction.Workload, wantA, wantD time.Duration, wantErr error) {
		t.Helper()
		a, d, err := NewWaiting(f, f, decode).EstimateWaiting(context.Background(), "host", "engine", jobs)
		if !errors.Is(err, wantErr) || a != wantA || d != wantD {
			t.Fatalf("got (%v, %v, %v), want (%v, %v, %v)", a, d, err, wantA, wantD, wantErr)
		}
	}
	check(f, f, workloads, 7*time.Second, 8*time.Second, nil)
	f.running[0].GeneratedTokens = nil
	check(f, f, workloads, 0, 0, ErrWaitingUnavailable)
	check(f, withHistory{f}, workloads, 6*time.Second, 8*time.Second, nil)
	first = 101
	f.running[0].GeneratedTokens = &first
	check(f, withHistory{f}, workloads, 6*time.Second, 8*time.Second, nil)
	f.running[0].Phase = "prefill"
	check(f, f, workloads, 8*time.Second, 8*time.Second, nil)
	f.queued = []TaskKey{a}
	check(f, f, workloads, 0, 0, ErrWaitingUnavailable)
	check(fixture{}, f, workloads, 0, 0, ErrWaitingUnavailable)
	check(fixture{}, f, nil, 0, 0, nil)
}

func TestSimulateFCFS(t *testing.T) {
	// The two idle slots take 5 and 1 first. The third job starts at 1.
	a, d := SimulateWaiting(2, nil, []time.Duration{5, 1, 7})
	if a != 5 || d != 8 {
		t.Fatalf("got %v, %v", a, d)
	}
	a, d = SimulateWaiting(3, []time.Duration{9}, []time.Duration{2})
	if a != 0 || d != 9 {
		t.Fatalf("got %v, %v", a, d)
	}
}
