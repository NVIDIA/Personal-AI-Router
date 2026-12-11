// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package decode provides mock decode predictions for Waiting integration.
package decode

import (
	"context"
	"fmt"
	"time"

	"nvpair-latency-prediction/latency-prediction/waiting"
)

// MockProvider stores fixture outputs per workload and target host.
// Populate it before sharing it with concurrent readers.
type MockProvider map[RecordKey]Estimate

type RecordKey struct {
	Task     waiting.TaskKey
	HostUUID string
}

type Estimate struct {
	FullDecode          time.Duration
	ExpectedTokens      float64
	TPOT                time.Duration
	HistoricalRemaining *time.Duration // nil when no calibrated fallback exists
}

var _ waiting.DecodeProvider = MockProvider(nil)
var _ waiting.HistoryProvider = MockProvider(nil)

func (m MockProvider) lookup(ctx context.Context, task waiting.TaskKey, host string) (Estimate, error) {
	if err := ctx.Err(); err != nil {
		return Estimate{}, err
	}
	estimate, ok := m[RecordKey{task, host}]
	if !ok {
		return Estimate{}, fmt.Errorf("%w: no mock decode record for %+v on %q", waiting.ErrWaitingUnavailable, task, host)
	}
	return estimate, nil
}

func (m MockProvider) LookupFullDecode(ctx context.Context, task waiting.TaskKey, host string) (time.Duration, error) {
	estimate, err := m.lookup(ctx, task, host)
	return estimate.FullDecode, err
}

func (m MockProvider) LookupDecodeProgressEstimate(ctx context.Context, task waiting.TaskKey, host string) (float64, time.Duration, error) {
	estimate, err := m.lookup(ctx, task, host)
	return estimate.ExpectedTokens, estimate.TPOT, err
}

func (m MockProvider) LookupHistoricalRemaining(ctx context.Context, task waiting.TaskKey, host string) (time.Duration, error) {
	estimate, err := m.lookup(ctx, task, host)
	if err != nil {
		return 0, err
	}
	if estimate.HistoricalRemaining == nil {
		return 0, fmt.Errorf("%w: no mock historical remaining time for %+v on %q", waiting.ErrWaitingUnavailable, task, host)
	}
	return *estimate.HistoricalRemaining, nil
}
