// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package loading

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

type testSource struct {
	inventory   Inventory
	size        int64
	path        string
	deployments int
	readErr     error
}

func (s *testSource) Inventory(context.Context, string) (Inventory, error) {
	return s.inventory, s.readErr
}
func (s *testSource) Deployment(context.Context, string, string, string) (int64, string, error) {
	s.deployments++
	return s.size, s.path, nil
}

func TestEstimateLoading(t *testing.T) {
	s := &testSource{inventory: Inventory{time.Now(), map[string][]string{"vllm": {"model"}}}, size: 8e9, path: "ssd"}
	e, err := NewEstimator(s, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want time.Duration, wantErr error) {
		t.Helper()
		got, err := e.EstimateLoading(context.Background(), "host", "vllm", "model")
		if got != want || !errors.Is(err, wantErr) {
			t.Fatalf("got (%v, %v), want (%v, %v)", got, err, want, wantErr)
		}
	}
	check(0, nil)
	if s.deployments != 0 {
		t.Fatal("resident model triggered deployment lookup")
	}
	s.inventory.LoadedByEngine["vllm"] = nil
	check(0, ErrUnavailable)
	if err := e.SetReference("host", "ssd", 1e9); err != nil {
		t.Fatal(err)
	}
	check(8*time.Second, nil)
	if err := e.RecordLoad("host", "ssd", 8e9, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := e.RecordLoad("host", "ssd", 1, 0); err == nil {
		t.Fatal("accepted invalid load")
	}
	check(4*time.Second, nil)
	s.path = "memory"
	check(0, ErrUnavailable)
	s.path = ""
	check(0, ErrUnavailable)
	s.path, s.size = "ssd", 0
	check(0, ErrUnavailable)
	s.size = 8e9
	delete(s.inventory.LoadedByEngine, "vllm")
	check(0, ErrUnavailable)
	s.inventory.LoadedByEngine["vllm"] = []string{"model"}
	s.inventory.ObservedAt = time.Now().Add(-time.Hour)
	check(0, ErrUnavailable)
	s.inventory.ObservedAt = time.Now()
	s.readErr = errors.New("offline")
	check(0, ErrUnavailable)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.EstimateLoading(ctx, "host", "vllm", "model"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, rate := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if err := e.SetReference("host", "ssd", rate); err == nil {
			t.Errorf("accepted rate %v", rate)
		}
	}
}
