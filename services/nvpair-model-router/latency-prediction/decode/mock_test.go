// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package decode_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"nvpair-latency-prediction/latency-prediction/decode"
	"nvpair-latency-prediction/latency-prediction/waiting"
)

func ExampleMockProvider() {
	task := waiting.TaskKey{OriginatedFrom: "client", Engine: "vllm", RunID: "run-1", ID: "1"}
	host := "node-a"
	historical := 2 * time.Second
	provider := decode.MockProvider{
		{Task: task, HostUUID: host}: {FullDecode: 10 * time.Second, ExpectedTokens: 100, TPOT: 100 * time.Millisecond, HistoricalRemaining: &historical},
	}
	ctx := context.Background()
	full, _ := provider.LookupFullDecode(ctx, task, host)
	tokens, tpot, _ := provider.LookupDecodeProgressEstimate(ctx, task, host)
	remaining, _ := provider.LookupHistoricalRemaining(ctx, task, host)
	fmt.Println(full, tokens, tpot, remaining)
	// Output: 10s 100 100ms 2s
}

func TestUnavailableAndCancellation(t *testing.T) {
	task := waiting.TaskKey{OriginatedFrom: "client", Engine: "vllm", RunID: "run-1", ID: "1"}
	m := decode.MockProvider{{Task: task, HostUUID: "a"}: {FullDecode: 0}}
	ctx := context.Background()
	if d, err := m.LookupFullDecode(ctx, task, "a"); d != 0 || err != nil {
		t.Fatalf("known zero: %v, %v", d, err)
	}
	if _, err := m.LookupFullDecode(ctx, task, "b"); !errors.Is(err, waiting.ErrWaitingUnavailable) {
		t.Fatalf("unknown host: %v", err)
	}
	if _, err := m.LookupHistoricalRemaining(ctx, task, "a"); !errors.Is(err, waiting.ErrWaitingUnavailable) {
		t.Fatalf("missing history: %v", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := m.LookupDecodeProgressEstimate(ctx, task, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v", err)
	}
}
