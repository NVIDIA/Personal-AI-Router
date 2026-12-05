// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

// Dropping to a lower pressure band requires more headroom than entering it.
// This prevents small utilization fluctuations from repeatedly changing node order.
func TestTelemetryPressure_UsesBandsAndDownwardHysteresis(t *testing.T) {
	bands := []struct {
		utilization float64
		want        int
	}{
		{0, 0},
		{39.999, 0},
		{40, 1},
		{69.999, 1},
		{70, 2},
		{84.999, 2},
		{85, 3},
		{100, 3},
	}
	for _, test := range bands {
		assert.Equal(t, test.want, pressureBand(test.utilization), "pressureBand(%v)", test.utilization)
	}

	hysteresis := []struct {
		name        string
		utilization float64
		previous    int
		want        int
	}{
		{"hold one above 35", 35, 1, 1},
		{"drop one below 35", 34.9, 1, 0},
		{"hold two above 65", 65, 2, 2},
		{"drop two below 65", 64.9, 2, 1},
		{"hold three above 80", 80, 3, 3},
		{"drop three below 80", 79.9, 3, 2},
		{"promote at ordinary boundary", 70, 1, 2},
		{"cross multiple bands upward", 90, 0, 3},
		{"cross multiple bands downward", 20, 3, 0},
	}
	for _, test := range hysteresis {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, pressureWithHysteresis(test.utilization, test.previous), "pressureWithHysteresis")
		})
	}
}

func TestApplyTelemetry_SmoothsUtilizationBeforeChangingPressure(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)
	sample := noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
	}

	assert.True(t, manager.applyTelemetryAt(sample, now), "first idle sample should move unknown pressure 1 to idle pressure 0")
	sample.GPUUtilizationPct = 100
	assert.False(t, manager.applyTelemetryAt(sample, now.Add(time.Second)), "one hot sample should not move the EWMA across 40%")
	manager.mu.Lock()
	firstEWMA := manager.telemetry["node-a"].ewma
	manager.mu.Unlock()
	assert.InDelta(t, 35, firstEWMA, 0.001, "EWMA after first hot sample")

	assert.True(t, manager.applyTelemetryAt(sample, now.Add(2*time.Second)), "second hot sample should move pressure from 0 to 1")
	manager.mu.Lock()
	secondEWMA := manager.telemetry["node-a"].ewma
	manager.mu.Unlock()
	assert.InDelta(t, 57.75, secondEWMA, 0.001, "EWMA after second hot sample")
	assert.Equal(t, 1, manager.gpuPressureAt("node-a", now.Add(2*time.Second)), "pressure after smoothed hot samples")
}

// TestApplyTelemetry_TreatsUnmeasuredUtilizationAsUnknown proves that a frame
// carrying no GPU reading cannot place a node in the idle band, even though the
// node still certifies its telemetry as fresh and valid. This is the state a
// Windows node reaches when its GPU counters fall out of reach: the scheduler
// must decline to rank it rather than prefer it.
func TestApplyTelemetry_TreatsUnmeasuredUtilizationAsUnknown(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)

	// This is the state a Windows node reaches when its GPU counters fall out of
	// reach: every frame is fresh and valid, and none of them carries a reading.
	unmeasured := noderec.NodeTelemetry{HostUUID: "node-a", TelemetryValid: true}
	for elapsed := range 5 {
		at := now.Add(time.Duration(elapsed) * time.Second)
		manager.applyTelemetryAt(unmeasured, at)
		assert.Equal(t, unknownGPUPressure, manager.gpuPressureAt("node-a", at),
			"frame %d must not rank an unmeasured GPU as idle", elapsed)
	}
}

// The EWMA is the durable half of this: folding fabricated zeros into it would
// understate a busy GPU for minutes after its counters came back.
func TestApplyTelemetry_KeepsUnmeasuredSamplesOutOfTheEWMA(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)
	busy := noderec.NodeTelemetry{
		HostUUID: "node-a", GPUUtilizationPct: 90, GPUUtilizationKnown: true, TelemetryValid: true,
	}
	require.True(t, manager.applyTelemetryAt(busy, now))

	unmeasured := noderec.NodeTelemetry{HostUUID: "node-a", TelemetryValid: true}
	for elapsed := range 3 {
		manager.applyTelemetryAt(unmeasured, now.Add(time.Duration(elapsed+1)*time.Second))
	}

	manager.mu.Lock()
	state := manager.telemetry["node-a"]
	manager.mu.Unlock()
	assert.InDelta(t, 90.0, state.ewma, 0.001, "EWMA must still hold the last measured utilization")
	assert.False(t, state.valid, "the node is not currently measurable")
}

func TestApplyTelemetry_RanksMeasuredIdleBelowUnmeasured(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)
	idle := noderec.NodeTelemetry{
		HostUUID: "measured-idle", GPUUtilizationPct: 0, GPUUtilizationKnown: true, TelemetryValid: true,
	}
	unmeasured := noderec.NodeTelemetry{HostUUID: "unmeasured", TelemetryValid: true}
	manager.applyTelemetryAt(idle, now)
	manager.applyTelemetryAt(unmeasured, now)

	assert.Equal(t, 0, manager.gpuPressureAt("measured-idle", now), "a measured idle GPU is the best candidate")
	assert.Equal(t, unknownGPUPressure, manager.gpuPressureAt("unmeasured", now),
		"a GPU that was never measured cannot outrank one measured idle")
}

func TestTelemetryFreshness_TransitionsThroughUnknownAndRecovery(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)
	hot := noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationPct:   90,
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
		MSSince:             9_999,
	}
	assert.True(t, manager.applyTelemetryAt(hot, now), "fresh hot sample should move unknown pressure to 3")
	assert.Equal(t, 3, manager.gpuPressureAt("node-a", now.Add(time.Millisecond)), "pressure at exactly 10s effective age")
	assert.Equal(t, unknownGPUPressure, manager.gpuPressureAt("node-a", now.Add(2*time.Millisecond)), "stale pressure")

	cool := noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationPct:   20,
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
	}
	recoveredAt := now.Add(2 * time.Millisecond)
	assert.True(t, manager.applyTelemetryAt(cool, recoveredAt), "fresh recovery should move unknown pressure to 0")
	manager.mu.Lock()
	recovered := manager.telemetry["node-a"]
	manager.mu.Unlock()
	assert.Equal(t, 20.0, recovered.ewma, "recovered EWMA")
	assert.Equal(t, 0, recovered.pressure, "recovered state (%v)", recovered)

	invalid := cool
	invalid.TelemetryValid = false
	assert.True(t, manager.applyTelemetryAt(invalid, recoveredAt.Add(time.Second)), "invalid telemetry should move pressure from 0 to unknown")
	assert.Equal(t, unknownGPUPressure, manager.gpuPressureAt("node-a", recoveredAt.Add(time.Second)), "invalid pressure")
}

func TestTelemetryOlderThanFreshness_StartsUnknown(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	now := time.Unix(1_700_000_000, 0)
	changed := manager.applyTelemetryAt(noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationPct:   100,
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
		MSSince:             10_001,
	}, now)
	require.False(t, changed, "stale first sample should remain at unknown pressure")
	assert.Equal(t, unknownGPUPressure, manager.gpuPressureAt("node-a", now), "stale first pressure")
}

func TestNodeRemoval_DropsTelemetryState(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	manager.applyTelemetryAt(noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
	}, time.Now())
	manager.applyNodesChanged(json.RawMessage(`[{"hostUuid":"node-b"}]`))
	manager.mu.Lock()
	assert.NotContains(t, manager.telemetry, "node-a", "removed node retained telemetry state")
	manager.mu.Unlock()
}

func TestHandleMessage_AppliesTelemetryNotification(t *testing.T) {
	manager := NewManager(NewCodec(nopRW{}), time.Second)
	params, err := json.Marshal(noderec.NodeTelemetry{
		HostUUID:            "node-a",
		GPUUtilizationPct:   90,
		GPUUtilizationKnown: true,
		TelemetryValid:      true,
	})
	require.NoError(t, err, "marshal telemetry")
	manager.handleMessage(&Message{
		JSONRPC: "2.0",
		Method:  schedulerwire.MethodTelemetry,
		Params:  params,
	})

	manager.mu.Lock()
	state, ok := manager.telemetry["node-a"]
	manager.mu.Unlock()
	require.True(t, ok, "handled telemetry state (%v, %v)", state, ok)
	assert.Equal(t, 3, state.pressure, "handled telemetry state (%v, %v)", state, ok)
	assert.True(t, state.valid, "handled telemetry state (%v, %v)", state, ok)
}

func TestTelemetryNotification_EmitsOnlyOnPressureChange(t *testing.T) {
	recorder := &capRW{}
	manager := NewManager(NewCodec(recorder), time.Second)
	manager.handleMessage(&Message{
		JSONRPC: "2.0",
		Method:  "discovery:nodes-changed",
		Params:  json.RawMessage(`[{"hostUuid":"a"},{"hostUuid":"b"}]`),
	})

	send := func(node string, utilization uint32) {
		t.Helper()
		params, err := json.Marshal(noderec.NodeTelemetry{
			HostUUID:            node,
			GPUUtilizationPct:   utilization,
			GPUUtilizationKnown: true,
			TelemetryValid:      true,
		})
		require.NoError(t, err, "marshal telemetry")
		manager.handleMessage(&Message{
			JSONRPC: "2.0",
			Method:  schedulerwire.MethodTelemetry,
			Params:  params,
		})
	}

	send("a", 50) // pressure 1 matches the unknown baseline
	send("b", 0)  // pressure changes from unknown 1 to idle 0
	send("b", 20) // EWMA changes within pressure band 0

	for _, engine := range schedulerEngines {
		got := recorder.priorities(t, engine)
		require.Len(t, got, 2, " (%v)", engine)
		assertStrs(t, got[1].Nodes, []string{"b", "a"})
		assert.Equal(t, 0, pressureOf(got[1].Ranks, "b"), " (%v)", engine)
		assert.Equal(t, 1, pressureOf(got[1].Ranks, "a"), " (%v)", engine)
	}
}
