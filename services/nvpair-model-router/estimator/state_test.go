// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

func TestState_ApplyNodesForgetsHostsMissingFromTheLatestSnapshot(t *testing.T) {
	st := newState()
	first := time.Now()
	st.applyNodes([]availableNode{node("host-a", []string{"m:latest"}, []string{"m:latest"}), node("host-b", []string{"m:latest"}, nil)}, first)
	st.applyTelemetry(noderec.NodeTelemetry{HostUUID: "host-a", GPUUtilizationPct: 41, TelemetryValid: true}, first.Add(time.Second))

	st.applyNodes([]availableNode{node("host-a", []string{"m:latest"}, nil)}, first.Add(2*time.Second))

	_, hasHostB := st.view("host-b", "ollama")
	assert.False(t, hasHostB, "a host missing from the latest snapshot is forgotten")
	view, ok := st.view("host-a", "ollama")
	require.True(t, ok)
	assert.Empty(t, view.loadedByEngine["ollama"], "the loaded list follows the latest snapshot")

	status := st.status(first.Add(3 * time.Second))
	require.Len(t, status, 1)
	assert.Equal(t, hostStatus{
		Host:                "host-a",
		AdvertisedModels:    1,
		SecondsSinceNodes:   1,
		GPUUtilizationPct:   41,
		SecondsSinceGPUSamp: 2,
	}, status[0])
}

func TestState_ApplyTelemetryKeepsOnlyValidSamplesOfKnownHosts(t *testing.T) {
	st := newState()
	st.applyNodes([]availableNode{node("host-a", []string{"m:latest"}, nil)}, time.Now())

	st.applyTelemetry(noderec.NodeTelemetry{HostUUID: "host-a", GPUUtilizationPct: 90}, time.Now())
	st.applyTelemetry(noderec.NodeTelemetry{HostUUID: "host-b", GPUUtilizationPct: 55, TelemetryValid: true}, time.Now())

	_, hasHostB := st.view("host-b", "ollama")
	assert.False(t, hasHostB, "a sample does not add a host that discovery has not reported")
	status := st.status(time.Now())
	require.Len(t, status, 1)
	assert.Zero(t, status[0].GPUUtilizationPct, "a sample the reporter marked invalid is not stored")
	assert.Zero(t, status[0].SecondsSinceGPUSamp)
}

func TestState_ViewListsTheActiveWorkloadsOfOneHostAndEngineOldestFirst(t *testing.T) {
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"m:latest"}, nil), node("host-b", []string{"m:latest"}, nil)}, time.Now())
	onOtherEngine := runningWorkload("w-other-engine")
	onOtherEngine.Engine = "vllm"
	onOtherHost := runningWorkload("w-other-host")
	onOtherHost.ScheduledOn = "host-b"
	finished := runningWorkload("w-finished")
	finished.State = "completed"
	// w-early is recorded after w-late although it was created first.
	late := runningWorkload("w-late")
	late.CreatedAt = epochMilliseconds(1_700_000_000_005)
	early := queuedWorkload("w-early")
	early.CreatedAt = epochMilliseconds(1_700_000_000_000)
	for _, workload := range []workloadInfo{late, early, onOtherEngine, onOtherHost, finished} {
		st.upsertWorkload(workload, time.Now())
	}

	view, ok := st.view(loadedHost, "ollama")

	require.True(t, ok)
	// Only this host's and engine's unfinished workloads are listed, in the
	// order they were created.
	ids := []string{}
	for _, workload := range view.workloads {
		ids = append(ids, workload.ID)
	}
	assert.Equal(t, []string{"w-early", "w-late"}, ids)
}

func TestState_UpsertWorkloadForgetsAWorkloadThatHasFinished(t *testing.T) {
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"m:latest"}, nil)}, time.Now())
	st.upsertWorkload(runningWorkload("w-1"), time.Now())

	finished := runningWorkload("w-1")
	finished.State = "failed"
	st.upsertWorkload(finished, time.Now())

	view, ok := st.view(loadedHost, "ollama")
	require.True(t, ok)
	assert.Empty(t, view.workloads)
}

func TestState_RemoveWorkloadForgetsEveryRecordOfTheRequest(t *testing.T) {
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"m:latest"}, nil)}, time.Now())
	// One request can be recorded under two engines before one accepts it.
	// Another request happens to share its ID but comes from another node.
	onVLLM := runningWorkload("w-1")
	onVLLM.Engine = "vllm"
	elsewhere := runningWorkload("w-1")
	elsewhere.OriginatedFrom = "origin-2"
	for _, workload := range []workloadInfo{runningWorkload("w-1"), onVLLM, elsewhere} {
		st.upsertWorkload(workload, time.Now())
	}

	st.removeWorkload("w-1", "origin-1")

	view, ok := st.view(loadedHost, "ollama")
	require.True(t, ok)
	require.Len(t, view.workloads, 1)
	assert.Equal(t, "origin-2", view.workloads[0].OriginatedFrom)
}
