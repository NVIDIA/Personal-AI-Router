// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-ui-broker/workloadstore"
)

func storeIncoming(t *testing.T, id, origin, engine, runID, state, scheduledOn string) workloadstore.Incoming {
	t.Helper()
	m := map[string]any{
		"id": id, "originatedFrom": origin, "engine": engine, "runId": runID,
		"state": state, "scheduledOn": scheduledOn, "createdAt": 1, "model": "m",
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	in, _ := workloadstore.ParseIncoming(b)
	return in
}

func TestProxyCrash_FailsOnlyUnfinishedJobsFromThatRun(t *testing.T) {
	b := &Broker{workloads: workloadstore.New(), nodeID: "host"}
	proxy := &proxyProcess{onNotify: b.routeProxyWorkload}
	b.setLMStudioProxy(proxy)
	proxy.handleNotify("workload:submitted", json.RawMessage(`{"workloadInfo":{
		"id":"1","engine":"lmstudio","runId":"r1","model":"m","state":"queued","createdAt":1,"seq":1
	}}`))
	peer := storeIncoming(t, "1", "peer", "lmstudio", "r1", "running", "host")
	otherRun := storeIncoming(t, "1", "host", "lmstudio", "r2", "running", "host")
	require.True(t, b.workloads.Apply(peer))
	require.True(t, b.workloads.Apply(otherRun))
	require.True(t, b.workloads.Apply(storeIncoming(t, "2", "host", "lmstudio", "r1", "completed", "peer")))
	require.Len(t, b.workloads.ActiveSnapshot(), 3)

	sup := &supervisor{}
	b.configureProxySupervisorCallbacks(sup)
	sup.onCrash(1)

	active := b.workloads.ActiveSnapshot()
	require.Len(t, active, 2)
	require.ElementsMatch(t, []json.RawMessage{peer.Info, otherRun.Info}, active)
	completed, ok := b.workloads.Get("host", "2")
	require.True(t, ok)
	require.Equal(t, "completed", completed.State)
}

func TestProxyCrash_PublishesFailureEvenAfterInferredNodeLoss(t *testing.T) {
	b := &Broker{workloads: workloadstore.New(), nodeID: "host"}
	proxy := &proxyProcess{onNotify: b.routeProxyWorkload}
	b.setProxy(proxy)
	proxy.handleNotify("workload:started", json.RawMessage(`{"workloadInfo":{
		"id":"1","engine":"ollama","runId":"r1","model":"m","state":"running",
		"scheduledOn":"peer","createdAt":1,"startedAt":2,"seq":3
	}}`))
	b.failWorkloadsForNode("peer", "peer")
	before, ok := b.workloads.Get("host", "1")
	require.True(t, ok)
	require.True(t, before.Inferred)

	var scheduler bytes.Buffer
	b.setScheduler(&rpcWorker{peer: NewPeer(NewCodec(&scheduler))})
	writer := &nodeInfoFrameWriter{frames: make(chan []byte, 2)}
	b.setWorkloadMgr(&workloadManagerProcess{stdin: writer})

	sup := &supervisor{}
	b.configureProxySupervisorCallbacks(sup)
	sup.onCrash(1)

	job, ok := b.workloads.Get("host", "1")
	require.True(t, ok)
	require.False(t, job.Inferred)
	require.Equal(t, "failed", job.State)
	require.Positive(t, job.CompletedAt)
	var info struct {
		Seq   int64  `json:"seq"`
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(job.Info, &info))
	require.Equal(t, int64(4), info.Seq)
	require.NotEmpty(t, info.Error)
	require.Len(t, writer.frames, 1)
	var broadcast Message
	require.NoError(t, json.Unmarshal(<-writer.frames, &broadcast))
	require.Equal(t, "workload:errored", broadcast.Method)
	update := readSchedulerTestMessage(t, NewCodec(&scheduler))
	require.Equal(t, "workloads:upsert", update.Method)
	require.JSONEq(t, string(broadcast.Params), string(update.Params))
}

// TestActiveLocalReplayFrames verifies the rehydration set the broker replays to
// a (re)started workload-manager: this node's active AND recently-terminal
// local-origin workloads (so the manager's terminal re-sync window survives a
// restart) — never peer-origin jobs merely scheduled here (the origin is the
// single writer). The terminal time-window and the inferred-exclusion are
// covered at the store level (TestReplayForNode), where the clock is settable.
func TestActiveLocalReplay_EmitsFramesForLocalActiveWorkloads(t *testing.T) {
	b := &Broker{workloads: workloadstore.New(), nodeID: "host"}

	b.workloads.Apply(storeIncoming(t, "1", "host", "ollama", "r1", "running", "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e")) // local-origin active → replay
	b.workloads.Apply(storeIncoming(t, "2", "host", "ollama", "r1", "failed", "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e"))  // local-origin recent terminal → replay
	b.workloads.Apply(storeIncoming(t, "3", "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e", "ollama", "r2", "running", "host")) // peer-origin (scheduled here) → skip
	b.workloads.Apply(storeIncoming(t, "4", "host", "lmstudio", "r3", "queued", "host"))                                // local-origin active (other engine) → replay
	b.workloads.Apply(storeIncoming(t, "5", "host", "ollama", "r4", "completed", "host"))                               // local-origin recent terminal → replay

	frames := b.activeLocalReplayFrames()
	require.Len(t, frames, 4)

	got := map[string]string{} // id -> method
	for _, f := range frames {
		var env struct {
			WorkloadInfo struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"workloadInfo"`
		}
		require.NoError(t, json.Unmarshal(f.params, &env), "bad replay frame params")
		got[env.WorkloadInfo.ID] = f.method
	}
	assert.Equal(t, "workload:started", got["1"], "id 1 (running) method")
	assert.Equal(t, "workload:errored", got["2"], "id 2 (failed) method")
	assert.Equal(t, "workload:submitted", got["4"], "id 4 (queued) method")
	assert.Equal(t, "workload:completed", got["5"], "id 5 (completed) method")
	assert.NotContains(t, got, "3", "peer-origin workload 3 must not be replayed")
}

// TestWorkloadHistoryFlusherFlushesOnShutdown is the shutdown-flush regression:
// a workload that finishes shortly before shutdown — before the first periodic
// flush — must still be persisted, because the stop func cancels AND joins the
// flusher's final flush before returning. Without the join, the process could
// exit after cancel() but before the goroutine writes, silently dropping it.
func TestWorkloadHistoryFlusher_FlushesOnShutdown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads-history.json")
	b := &Broker{workloads: workloadstore.New().WithPersistence(path)}

	stop := b.runWorkloadHistoryFlusher(context.Background())

	// A terminal completes. With the default 5 s periodic flush and an immediate
	// shutdown, only the flusher's shutdown (join) flush can have persisted it.
	require.True(t, b.workloads.Apply(storeIncoming(t, "1", "host", "ollama", "r1", "completed", "host")), "terminal apply should be accepted")
	stop() // cancels + joins the flusher; its final flush must have completed

	// Restart: a fresh store loading the same file must see the terminal —
	// proving the shutdown flush ran before stop() returned, not raced with exit.
	s2 := workloadstore.New().WithPersistence(path)
	require.NoError(t, s2.Load(), "load")
	_, ok := s2.Get("host", "1")
	require.True(t, ok, "terminal workload lost on shutdown before the first periodic flush")
}

// TestWorkloadHistoryFlusherOutlivesParentCancel is the normal-cancellation-path
// regression: SIGINT / JSON-RPC shutdown cancels Serve's context BEFORE the
// deferred worker teardown, and a proxy tearing down can still emit a terminal
// workload:errored. The flusher must not final-flush-and-exit on that parent
// cancel — it stays alive until stop() (deferred after producer teardown) — so a
// terminal applied after parent cancel but before stop() is still persisted.
func TestWorkloadHistoryFlusher_OutlivesParentCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads-history.json")
	b := &Broker{workloads: workloadstore.New().WithPersistence(path)}

	parent, cancelParent := context.WithCancel(context.Background())
	stop := b.runWorkloadHistoryFlusher(parent)

	// Simulate the shutdown signal cancelling Serve's context. A flusher whose
	// context descended from parent would final-flush and exit here.
	cancelParent()
	time.Sleep(150 * time.Millisecond) // give a (hypothetically coupled) flusher time to exit

	// A producer emits a terminal during teardown — after parent cancel, before stop().
	require.True(t, b.workloads.Apply(storeIncoming(t, "1", "host", "ollama", "r1", "failed", "host")), "terminal apply should be accepted")
	stop() // now cancel + join the flusher; its final flush must include the terminal

	s2 := workloadstore.New().WithPersistence(path)
	require.NoError(t, s2.Load(), "load")
	_, ok := s2.Get("host", "1")
	require.True(t, ok, "terminal applied after parent cancel (during teardown) was lost — flusher exited too early")
}

// TestFailWorkloadsForNodeMatchesByHostUUID: the node-loss sweep must match
// workloads by the stable HostUUID (what the proxy stamps as originatedFrom /
// scheduledOn), not the display hostname. Sweeping by name leaves a
// UUID-stamped workload incorrectly running.
func TestFailWorkloadsForNode_MatchesByHostUUID(t *testing.T) {
	b := &Broker{workloads: workloadstore.New(), nodeID: "590f53e8-6998-47c6-8a49-8cc11a4cbe63"}
	// A peer-origin running workload stamped with the peer's HostUUID.
	require.True(t, b.workloads.Apply(storeIncoming(t, "7", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "ollama", "r1", "running", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")), "running apply should be accepted")

	// Sweeping by the display name must NOT match (it's not the workload's key).
	b.failWorkloadsForNode("peer-friendly-name", "peer-friendly-name")
	r, _ := b.workloads.Get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "7")
	require.Equal(t, "running", r.State, "state after name-keyed sweep")

	// Sweeping by the HostUUID must fail it.
	b.failWorkloadsForNode("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "peer-friendly-name")
	r, _ = b.workloads.Get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "7")
	require.Equal(t, "failed", r.State, "state after UUID-keyed sweep")
}
