// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/applog"
	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"

	"nvpair-ui-broker/workloadstore"
)

// feedRecorder stands in for a worker that consumes the scheduler feed and
// keeps every frame it is sent.
type feedRecorder struct {
	name   string
	output bytes.Buffer
}

func newFeedRecorder(name string) *feedRecorder {
	return &feedRecorder{name: name}
}

func (r *feedRecorder) worker() *rpcWorker {
	return &rpcWorker{name: r.name, peer: NewPeer(NewCodec(&r.output))}
}

// frames decodes every notification the recorder has received so far.
func (r *feedRecorder) frames(t *testing.T) []*Message {
	t.Helper()
	var frames []*Message
	codec := NewCodec(&r.output)
	for {
		message, err := codec.Read()
		if err != nil {
			require.ErrorIs(t, err, io.EOF, "read %s frames", r.name)
			return frames
		}
		frames = append(frames, message)
	}
}

// The estimator scores the nodes a request may be routed to, so it has to see
// what the scheduler sees: the node universe, each GPU sample and every
// workload transition.
func TestEstimatorFeed_ReceivesTheSchedulerFeeds(t *testing.T) {
	const hostUUID = "node-a"
	const gpuUtilization = uint32(50)
	b := newManualTestBroker()
	b.workloads = workloadstore.New()
	scheduler := newFeedRecorder("scheduler")
	estimator := newFeedRecorder("estimator")
	b.setScheduler(scheduler.worker())
	b.setEstimator(estimator.worker())
	b.store.Upsert(EnrichedNode{HostUUID: hostUUID, IdentityVerification: noderec.IdentityLocal}, sourceScanner)

	b.emitNodesChanged()
	b.ingestTelemetry(sourceScanner, noderec.NodeTelemetry{HostUUID: hostUUID, GPUUtilizationPct: gpuUtilization, TelemetryValid: true})
	workload, err := json.Marshal(map[string]json.RawMessage{
		"workloadInfo": storeIncoming(t, "workload-1", "host", "ollama", "run-1", "running", hostUUID).Info,
	})
	require.NoError(t, err, "marshal workload")
	b.emitWorkloadEvent("workloads:upsert", workload)

	recorders := map[string]*feedRecorder{"scheduler": scheduler, "estimator": estimator}
	for name, recorder := range recorders {
		frames := recorder.frames(t)
		require.Len(t, frames, 3, "%s frames", name)
		assert.Equal(t, "discovery:nodes-changed", frames[0].Method, "%s first frame", name)
		assert.Equal(t, schedulerwire.MethodTelemetry, frames[1].Method, "%s second frame", name)
		assert.Equal(t, "workloads:upsert", frames[2].Method, "%s third frame", name)

		var sample noderec.NodeTelemetry
		require.NoError(t, json.Unmarshal(frames[1].Params, &sample), "decode %s telemetry", name)
		assert.Equal(t, hostUUID, sample.HostUUID, "%s telemetry host", name)
		assert.Equal(t, gpuUtilization, sample.GPUUtilizationPct, "%s telemetry GPU utilization", name)
		assert.Equal(t, "workload-1", workloadIDFromParams(t, frames[2].Params), "%s workload", name)
	}
}

// A starting estimator learns the state that predates it in the order the
// scheduler does: active workloads, then telemetry, then the node universe. A
// workload that already finished occupies no node, so it is not replayed.
func TestEstimatorFeed_ReceivesActiveWorkloadsTelemetryThenNodes(t *testing.T) {
	const hostUUID = "node-a"
	brokerSide, estimatorSide := net.Pipe()
	t.Cleanup(func() {
		_ = brokerSide.Close()
		_ = estimatorSide.Close()
	})
	estimator := &rpcWorker{name: "estimator", peer: NewPeer(NewCodec(brokerSide))}
	b := &Broker{workloads: workloadstore.New(), telemetry: newTelemetryCache()}
	b.workloads.Apply(storeIncoming(t, "running", "host", "ollama", "run-1", "running", hostUUID))
	b.workloads.Apply(storeIncoming(t, "finished", "host", "ollama", "run-1", "completed", hostUUID))
	b.telemetry.Upsert(sourceScanner, noderec.NodeTelemetry{HostUUID: hostUUID, GPUUtilizationPct: 50, TelemetryValid: true}, time.Now(), time.Now())

	// net.Pipe writes wait for a reader, so the baseline runs beside the reads
	// below. This is the lock order and baseline sequence spawnEstimator uses.
	replayed := make(chan int, 1)
	go func() {
		b.workloadEmitMu.Lock()
		b.schedulerFeedMu.Lock()
		b.setEstimator(estimator)
		count := b.replayActiveWorkloadsToScheduler(estimator)
		b.replayTelemetryToScheduler(estimator)
		assert.NoError(t, estimator.Notify("discovery:nodes-changed", []AvailableNode{{HostUUID: hostUUID}}))
		b.schedulerFeedMu.Unlock()
		b.workloadEmitMu.Unlock()
		replayed <- count
	}()

	require.NoError(t, estimatorSide.SetReadDeadline(time.Now().Add(2*time.Second)), "set read deadline")
	codec := NewCodec(estimatorSide)
	first := readSchedulerTestMessage(t, codec)
	second := readSchedulerTestMessage(t, codec)
	third := readSchedulerTestMessage(t, codec)

	assert.Equal(t, "workloads:upsert", first.Method, "first estimator frame")
	assert.Equal(t, "running", workloadIDFromParams(t, first.Params), "first estimator frame")
	assert.Equal(t, schedulerwire.MethodTelemetry, second.Method, "second estimator frame")
	assert.Equal(t, "discovery:nodes-changed", third.Method, "third estimator frame")
	select {
	case count := <-replayed:
		assert.Equal(t, 1, count, "replayed workloads")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "estimator initialization did not finish")
	}
}

// A log-level change the client asks for reaches the estimator like every other
// worker, so a scoring problem can be diagnosed at the same verbosity.
func TestEstimatorFeed_ForwardsLogLevelChanges(t *testing.T) {
	b := &Broker{}
	estimator := newFeedRecorder("estimator")
	b.setEstimator(estimator.worker())

	b.forwardLogLevel("debug")

	frames := estimator.frames(t)
	require.Len(t, frames, 1, "estimator frames")
	assert.Equal(t, applog.SetLevelMethod, frames[0].Method, "estimator frame")
	var params applog.SetLevelParams
	require.NoError(t, json.Unmarshal(frames[0].Params, &params), "decode log level")
	assert.Equal(t, "debug", params.Level, "log level")
}
