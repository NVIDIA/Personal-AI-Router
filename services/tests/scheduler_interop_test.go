// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process tests for nvpair-job-scheduler and the proxy node/set-priority
// method the broker fans schedule:priority out to.
//
//   - Scheduler process tests drive workload, telemetry, staleness, and restart
//     baselines over stdin and inspect complete schedule:priority snapshots.
//   - TestProxySetPriorityViaBroker exercises the proxy's node/set-priority
//     through the broker's ollama-proxy:<method> relay end-to-end.
//   - TestProxyConcurrentBurstDistribution holds real upstream requests open and
//     verifies the proxy balances before scheduler feedback can arrive.
//   - TestBrokerSpawnsScheduler confirms the broker comes up healthy with the
//     scheduler adopted as a supervised worker.
package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/jsonrpc"
	"nvpair-shared/schedulerwire"
)

// startSchedulerProc starts the scheduler binary and returns its stdin, a
// reader over its stdout JSON-RPC frames, and a cleanup.
func startSchedulerProc(t *testing.T, args ...string) (io.WriteCloser, <-chan jsonrpc.Message, func()) {
	t.Helper()
	cmd := exec.Command(schedulerBin, args...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err, "scheduler stdin pipe")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err, "scheduler stdout pipe")
	require.NoError(t, cmd.Start(), "start scheduler")
	ch := startMsgReader(t, stdout)
	return stdin, ch, sync.OnceFunc(func() {
		stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
}

// waitForPriorityPair returns the next complete priority emission for both
// engine outputs. A shared node-wide ranking changes both outputs together.
func waitForPriorityPair(t *testing.T, ch <-chan jsonrpc.Message, timeout time.Duration) map[string]schedulerwire.EnginePriority {
	t.Helper()
	to := time.After(timeout)
	got := make(map[string]schedulerwire.EnginePriority, 2)
	for {
		select {
		case msg, ok := <-ch:
			require.True(t, ok, "stream closed before both schedule:priority outputs")
			if msg.Method != "schedule:priority" {
				continue
			}
			var p schedulerwire.EnginePriority
			require.NoError(t, json.Unmarshal(msg.Params, &p))
			if p.Engine == "ollama" || p.Engine == "lmstudio" {
				got[p.Engine] = p
			}
			if len(got) == 2 {
				return got
			}
		case <-to:
			require.FailNow(t, fmt.Sprintf("timed out (%s) waiting for both schedule:priority outputs; got %v", timeout, got))
		}
	}
}

func waitForSchedulePair(t *testing.T, ch <-chan jsonrpc.Message, timeout time.Duration) map[string][]string {
	t.Helper()
	priorities := waitForPriorityPair(t, ch, timeout)
	return map[string][]string{
		"ollama":   priorities["ollama"].Nodes,
		"lmstudio": priorities["lmstudio"].Nodes,
	}
}

func assertSchedulePair(t *testing.T, got map[string][]string, want []string) {
	t.Helper()
	assertScheduleOrder(t, "ollama", got["ollama"], want)
	assertScheduleOrder(t, "lmstudio", got["lmstudio"], want)
}

func assertScheduleOrder(t *testing.T, engine string, got, want []string) {
	t.Helper()
	require.Equal(t, want, got, "schedule order for %s", engine)
}

// TestSchedulerRanksNodeWideWithoutWaitingForTimer uses a one-hour periodic
// interval: the mixed-engine C,B,A result must therefore come from immediate
// workload-event recomputation, not the timer.
func TestScheduler_RanksNodeWideWithoutWaitingForTimer(t *testing.T) {
	stdin, msgs, cleanup := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "ready", 10*time.Second)

	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"id":"a","hostUuid":"a"},{"id":"b","hostUuid":"b"},{"id":"c","hostUuid":"c"}]}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"a", "b", "c"})

	// A=3 (two Ollama, one LM Studio), B=1 (LM Studio), C=0.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"wl1","engine":"ollama","runId":"o","state":"running","originatedFrom":"x","scheduledOn":"a"}}}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"b", "c", "a"})
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"wl2","engine":"lmstudio","runId":"l","state":"queued","originatedFrom":"x","scheduledOn":"a"}}}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"b", "c", "a"})
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"wl3","engine":"ollama","runId":"o","state":"queued","originatedFrom":"x","scheduledOn":"a"}}}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"b", "c", "a"})
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"wl4","engine":"lmstudio","runId":"l","state":"running","originatedFrom":"x","scheduledOn":"b"}}}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"c", "b", "a"})
}

func TestScheduler_RanksFreshUnknownAndStaleTelemetry(t *testing.T) {
	stdin, msgs, cleanup := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "ready", 10*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"a","gpuUtilizationKnown":true,"gpuUtilizationPercent":0,"telemetryValid":true,"msSince":0}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"c","gpuUtilizationKnown":true,"gpuUtilizationPercent":100,"telemetryValid":true,"msSince":10001}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"d","gpuUtilizationKnown":true,"gpuUtilizationPercent":90,"telemetryValid":true,"msSince":0}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"a"},{"hostUuid":"b"},{"hostUuid":"c"},{"hostUuid":"d"}]}`)

	initial := waitForPriorityPair(t, msgs, 5*time.Second)
	assertPriorityPair(t, initial, []string{"a", "b", "c", "d"}, map[string]int{
		"a": 0,
		"b": 1,
		"c": 1,
		"d": 3,
	})

	// A fresh sample promotes c from stale/unknown pressure 1 to pressure 2.
	// Its order is unchanged, but the complete rank snapshot must still emit.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"c","gpuUtilizationKnown":true,"gpuUtilizationPercent":75,"telemetryValid":true,"msSince":0}}`)
	fresh := waitForPriorityPair(t, msgs, 5*time.Second)
	assertPriorityPair(t, fresh, []string{"a", "b", "c", "d"}, map[string]int{
		"a": 0,
		"b": 1,
		"c": 2,
		"d": 3,
	})

	// Invalidating d immediately returns it to neutral pressure and moves it
	// ahead of c without waiting for the one-hour reconciliation timer.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"d","gpuUtilizationKnown":true,"gpuUtilizationPercent":90,"telemetryValid":false,"msSince":0}}`)
	invalid := waitForPriorityPair(t, msgs, 5*time.Second)
	assertPriorityPair(t, invalid, []string{"a", "b", "d", "c"}, map[string]int{
		"a": 0,
		"b": 1,
		"c": 2,
		"d": 1,
	})
}

// TestScheduler_KeepsAnUnmeasuredGPUOutOfTheIdleBand reproduces the incident at
// the process boundary. A Windows node whose GPU counters fall out of reach keeps
// certifying fresh, valid telemetry, and the pre-fix scanner framed that as a
// confident "0% utilized". Such a frame must land on neutral pressure, behind a
// node measured idle, instead of ahead of it.
func TestScheduler_KeepsAnUnmeasuredGPUOutOfTheIdleBand(t *testing.T) {
	stdin, msgs, cleanup := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "ready", 10*time.Second)

	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"idle","gpuUtilizationKnown":true,"gpuUtilizationPercent":0,"telemetryValid":true,"msSince":0}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"unmeasured","gpuUtilizationPercent":0,"telemetryValid":true,"msSince":0}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"idle"},{"hostUuid":"unmeasured"}]}`)

	initial := waitForPriorityPair(t, msgs, 5*time.Second)
	assertPriorityPair(t, initial, []string{"idle", "unmeasured"}, map[string]int{
		"idle":       0,
		"unmeasured": 1,
	})
}

// TestScheduler_RanksALegacyPeerOverAHotMeasuredPeer pins what happens during an
// upgrade window, when one node runs a PAIR that predates gpuUtilizationKnown and
// therefore sends no flag at all. Such a frame decodes as "no reading", so the
// legacy node lands on neutral pressure 1 however busy it is, while a peer that
// reports its utilization honestly lands on 3 and ranks behind it.
//
// This is the behavior, not an aspiration: a missing flag is indistinguishable
// from a GPU whose counters went unread, and guessing that an unflagged number is
// real would reintroduce the confident-zero this pair of fixes removed. The test
// exists so the consequence stays visible and documented in docs/known-issues.mdx
// rather than surfacing as a mystery during a rollout.
func TestScheduler_RanksALegacyPeerOverAHotMeasuredPeer(t *testing.T) {
	stdin, msgs, cleanup := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "ready", 10*time.Second)

	// A pre-flag peer: utilization present, provenance absent.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"legacy","gpuUtilizationPercent":95,"telemetryValid":true,"msSince":0}}`)
	// An upgraded peer running just as hot, and saying so.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"upgraded","gpuUtilizationKnown":true,"gpuUtilizationPercent":95,"telemetryValid":true,"msSince":0}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"legacy"},{"hostUuid":"upgraded"}]}`)

	initial := waitForPriorityPair(t, msgs, 5*time.Second)
	assertPriorityPair(t, initial, []string{"legacy", "upgraded"}, map[string]int{
		"legacy":   1,
		"upgraded": 3,
	})
}

func TestSchedulerRestartBaseline_UsesTelemetryReplay(t *testing.T) {
	stdin, msgs, stopFirst := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(stopFirst)
	waitForMethod(t, msgs, "ready", 10*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"a"},{"hostUuid":"b"}]}`)
	waitForSchedulePair(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"a","gpuUtilizationKnown":true,"gpuUtilizationPercent":90,"telemetryValid":true,"msSince":0}}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"b", "a"})
	stopFirst()

	// The broker replays telemetry before discovery to a replacement scheduler.
	// Its first non-empty snapshot must therefore already be GPU-aware.
	stdin, msgs, stopSecond := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(stopSecond)
	waitForMethod(t, msgs, "ready", 10*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"scheduler:telemetry","params":{"hostUuid":"a","gpuUtilizationKnown":true,"gpuUtilizationPercent":90,"telemetryValid":true,"msSince":250}}`)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"a"},{"hostUuid":"b"}]}`)
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), []string{"b", "a"})
}

func assertPriorityPair(
	t *testing.T,
	got map[string]schedulerwire.EnginePriority,
	wantOrder []string,
	wantPressure map[string]int,
) {
	t.Helper()
	for _, engine := range []string{"ollama", "lmstudio"} {
		priority := got[engine]
		assertScheduleOrder(t, engine, priority.Nodes, wantOrder)
		require.Len(t, priority.Ranks, len(wantPressure), "engine %s expected pressure %v", engine, wantPressure)
		for _, rank := range priority.Ranks {
			require.Contains(t, wantPressure, rank.ID, "engine %s rank %v", engine, rank)
			require.Equal(t, wantPressure[rank.ID], rank.GPUPressure, "engine %s", engine)
		}
	}
}

// TestSchedulerSyntheticMixedEngineBurst feeds each emitted first choice back
// as the next assignment. Across 50 alternating-engine jobs, node depths must
// remain within one even after every node is well above depth three.
func TestScheduler_BalancesMixedEngineBurstAcrossNodes(t *testing.T) {
	stdin, msgs, cleanup := startSchedulerProc(t, "--interval", "1h")
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "ready", 10*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","method":"discovery:nodes-changed","params":[{"hostUuid":"a"},{"hostUuid":"b"},{"hostUuid":"c"}]}`)
	initial := []string{"a", "b", "c"}
	assertSchedulePair(t, waitForSchedulePair(t, msgs, 5*time.Second), initial)

	depths := map[string]int{"a": 0, "b": 0, "c": 0}
	current := initial
	for i := range 50 {
		target := current[0]
		engine := "ollama"
		if i%2 == 1 {
			engine = "lmstudio"
		}
		depths[target]++
		want := rankSyntheticDepths(depths)
		writeRawFrame(t, stdin, fmt.Sprintf(
			`{"jsonrpc":"2.0","method":"workloads:upsert","params":{"workloadInfo":{"id":"burst-%d","engine":"%s","runId":"burst","state":"running","originatedFrom":"local","scheduledOn":"%s"}}}`,
			i, engine, target,
		))
		got := waitForSchedulePair(t, msgs, 5*time.Second)
		assertSchedulePair(t, got, want)
		current = want
	}

	minDepth, maxDepth := 50, 0
	for _, depth := range depths {
		if depth < minDepth {
			minDepth = depth
		}
		if depth > maxDepth {
			maxDepth = depth
		}
	}
	require.Greater(t, minDepth, 3, "50-job mixed-engine depths (%v)", depths)
	require.LessOrEqual(t, maxDepth-minDepth, 1, "50-job mixed-engine depths (%v)", depths)
}

func rankSyntheticDepths(depths map[string]int) []string {
	nodes := make([]string, 0, len(depths))
	for node := range depths {
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if depths[nodes[i]] != depths[nodes[j]] {
			return depths[nodes[i]] < depths[nodes[j]]
		}
		return nodes[i] < nodes[j]
	})
	return nodes
}

// TestProxyConcurrentBurstDistribution drives the real broker and proxy
// binaries against blocked upstream HTTP servers. Because every request stays
// in flight until all destinations have been observed, scheduler feedback
// cannot explain the distribution: the proxy's atomic reservations must do it.
func TestProxy_DistributesConcurrentRequestsAcrossNodes(t *testing.T) {
	t.Run("equal load", func(t *testing.T) {
		pending := []int{0, 0, 0, 0}
		pressure := []int{0, 0, 0, 0}
		counts, ids := runBlockedProxyBurst(t, pending, pressure, 100)
		assertBurstTotalsSkew(t, counts, ids, pending, pressure, 1)
	})

	t.Run("unequal load converges", func(t *testing.T) {
		pending := []int{0, 2, 4}
		pressure := []int{0, 0, 0}
		counts, ids := runBlockedProxyBurst(t, pending, pressure, 6)
		assertBurstTotalsSkew(t, counts, ids, pending, pressure, 0)
	})

	t.Run("GPU pressure converges", func(t *testing.T) {
		pending := []int{0, 1, 0}
		pressure := []int{3, 0, 2}
		counts, ids := runBlockedProxyBurst(t, pending, pressure, 3)
		assertBurstTotalsSkew(t, counts, ids, pending, pressure, 0)
	})
}

func runBlockedProxyBurst(t *testing.T, pending, pressure []int, requests int) (map[string]int, []string) {
	t.Helper()
	require.Len(t, pending, len(pressure), "pending/pressure length mismatch")

	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	hits := make(chan string, requests*len(pending))
	ids := make([]string, len(pending))
	servers := make([]*httptest.Server, len(pending))
	for i := range pending {
		id := fmt.Sprintf("burst-%c", 'a'+i)
		ids[i] = id
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case hits <- id:
			case <-r.Context().Done():
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, writeErr := io.WriteString(w, `{"done":true}`)
			assert.NoError(t, writeErr)
		}))
	}

	stdin, msgs, stderr, cleanup := startBrokerWith(t, "--proxy-path", proxyBin, "--proxy-engines", "ollama")
	t.Cleanup(cleanup)
	t.Cleanup(func() {
		unblock()
		for _, server := range servers {
			server.Close()
		}
	})
	go func() {
		for range stderr {
		}
	}()

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	proxyPort := waitProxyReady(t, stdin, msgs, 15*time.Second)

	requestID := 100
	for i, server := range servers {
		callBrokerRPC(t, stdin, msgs, requestID, "ollama-proxy:node/add-manual", map[string]any{
			"id":        ids[i],
			"host":      "127.0.0.1",
			"port":      portOfURL(t, server.URL),
			"addresses": []string{"127.0.0.1"},
			"models":    []string{"burst-model"},
		})
		requestID++
	}

	order := append([]string(nil), ids...)
	pendingByID := make(map[string]int, len(ids))
	pressureByID := make(map[string]int, len(ids))
	for i, id := range ids {
		pendingByID[id] = pending[i]
		pressureByID[id] = pressure[i]
	}
	sort.Slice(order, func(i, j int) bool {
		left := pendingByID[order[i]] + pressureByID[order[i]]
		right := pendingByID[order[j]] + pressureByID[order[j]]
		if left != right {
			return left < right
		}
		if pressureByID[order[i]] != pressureByID[order[j]] {
			return pressureByID[order[i]] < pressureByID[order[j]]
		}
		return order[i] < order[j]
	})
	ranks := make([]schedulerwire.NodeRank, 0, len(order))
	for rank, id := range order {
		ranks = append(ranks, schedulerwire.NodeRank{
			ID:          id,
			Pending:     pendingByID[id],
			GPUPressure: pressureByID[id],
			Rank:        rank,
		})
	}
	callBrokerRPC(t, stdin, msgs, requestID, "ollama-proxy:node/set-priority",
		schedulerwire.Priority{Generation: 1, Nodes: order, Ranks: ranks})

	// Workload and request notifications can exceed the reader's buffer while
	// the upstreams are blocked. Drain them after setup so proxy writes never
	// become an accidental serialization point.
	go func() {
		for range msgs {
		}
	}()

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        requests,
			MaxIdleConnsPerHost: requests,
			MaxConnsPerHost:     requests,
		},
	}
	t.Cleanup(func() { client.CloseIdleConnections() })
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/api/chat", proxyPort)
	start := make(chan struct{})
	results := make(chan error, requests)
	for range requests {
		go func() {
			<-start
			resp, err := client.Post(endpoint, "application/json",
				bytes.NewReader([]byte(`{"model":"burst-model","messages":[]}`)))
			if err != nil {
				results <- err
				return
			}
			_, copyErr := io.Copy(io.Discard, resp.Body)
			assert.NoError(t, copyErr)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				results <- fmt.Errorf("proxy status %d", resp.StatusCode)
				return
			}
			results <- nil
		}()
	}
	close(start)

	counts := make(map[string]int, len(ids))
	hitTimer := time.NewTimer(25 * time.Second)
	defer hitTimer.Stop()
	for range requests {
		select {
		case id := <-hits:
			counts[id]++
		case <-hitTimer.C:
			require.FailNow(t, fmt.Sprintf("timed out waiting for %d blocked upstream hits; got %v", requests, counts))
		}
	}

	unblock()
	resultTimer := time.NewTimer(25 * time.Second)
	defer resultTimer.Stop()
	for range requests {
		select {
		case err := <-results:
			require.NoError(t, err, "burst request failed")
		case <-resultTimer.C:
			require.FailNow(t, fmt.Sprintf("timed out waiting for %d burst responses", requests))
		}
	}
	return counts, ids
}

func callBrokerRPC(t *testing.T, stdin io.Writer, msgs <-chan jsonrpc.Message, id int, method string, params any) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	require.NoError(t, err, "marshal %s", method)
	writeRawFrame(t, stdin, string(frame))
	response := waitForResponseID(t, msgs, id, 5*time.Second)
	require.Nil(t, response.Error, "RPC %s", method)
}

func assertBurstTotalsSkew(
	t *testing.T,
	counts map[string]int,
	ids []string,
	pending, pressure []int,
	wantMaxSkew int,
) {
	t.Helper()
	minTotal, maxTotal := int(^uint(0)>>1), 0
	totals := make(map[string]int, len(ids))
	for i, id := range ids {
		total := pending[i] + pressure[i] + counts[id]
		totals[id] = total
		if total < minTotal {
			minTotal = total
		}
		if total > maxTotal {
			maxTotal = total
		}
	}
	require.LessOrEqual(t, maxTotal-minTotal, wantMaxSkew, "burst assignments did not balance: assigned (%v, %v)", counts, totals)
}

// TestProxySetPriorityViaBroker: the proxy's node/set-priority is reachable
// through the broker's ollama-proxy:<method> relay and returns {count}.
func TestProxy_AppliesPrioritySnapshotRelayedByBroker(t *testing.T) {
	stdin, msgs, cleanup := startBrokerProc(t,
		"--scanner-path", scannerBin,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	waitProxyReady(t, stdin, msgs, 15*time.Second)

	// A generation is required: an unversioned snapshot would clear the
	// reservations without advancing the epoch, so the proxy rejects one.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":70,"method":"ollama-proxy:node/set-priority","params":{"generation":1,"nodes":["alpha","beta","gamma"]}}`)
	resp := waitForResponse(t, msgs, 5*time.Second)
	var r struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &r), "node/set-priority result")
	require.Equal(t, 3, r.Count, "node/set-priority count")
	t.Logf("proxy accepted priority list of %d nodes via broker relay", r.Count)
}

// TestLMStudioProxyIgnoresPriorityNodesAbsentFromDiscovery: the scheduler
// emits a node-wide ranking that may include peers without LM Studio. The
// lmstudio-proxy must intersect that list with its own discovery set and never
// dial a priority id that never advertised the lm service.
func TestLMStudioProxy_IgnoresPriorityNodesAbsentFromDiscovery(t *testing.T) {
	if portBusy(1234) {
		t.Skip("lmstudio-proxy default port 1234 already in use; skipping")
	}

	var hitsMu sync.Mutex
	hits := map[string]int{}
	realEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits["real-lm"]++
		hitsMu.Unlock()
		_, copyErr := io.Copy(io.Discard, r.Body)
		assert.NoError(t, copyErr)
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := io.WriteString(w, `{"choices":[]}`)
		assert.NoError(t, writeErr)
	}))
	t.Cleanup(realEngine.Close)
	realPort := portOfURL(t, realEngine.URL)

	stdin, msgs, stderr, cleanup := startBrokerWith(t,
		"--proxy-path", proxyBin, "--proxy-engines", "lmstudio",
	)
	t.Cleanup(cleanup)
	go func() {
		for range stderr {
		}
	}()

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	proxyPort := waitLMStudioProxyReady(t, stdin, msgs, 15*time.Second)

	writeRawFrame(t, stdin, fmt.Sprintf(
		`{"jsonrpc":"2.0","id":90,"method":"lmstudio-proxy:node/add-manual","params":{"id":"real-lm","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["chat-model"]}}`,
		realPort,
	))
	require.Nil(t, waitForResponse(t, msgs, 5*time.Second).Error, "lmstudio-proxy:node/add-manual rejected")

	// Priority puts a peer that never advertised LM Studio first. The proxy must
	// skip it and route to the discovered real-lm node.
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":91,"method":"lmstudio-proxy:node/set-priority","params":{"generation":1,"nodes":["no-lm-peer","real-lm"]}}`)
	require.Nil(t, waitForResponse(t, msgs, 5*time.Second).Error, "lmstudio-proxy:node/set-priority rejected")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(
		fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort),
		"application/json",
		bytes.NewReader([]byte(`{"model":"chat-model","messages":[]}`)),
	)
	require.NoError(t, err, "chat request failed")
	_, copyErr := io.Copy(io.Discard, resp.Body)
	require.NoError(t, copyErr)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "proxy status")

	hitsMu.Lock()
	defer hitsMu.Unlock()
	require.Equal(t, 1, hits["real-lm"], "real-lm hits")
}

// TestBrokerSpawnsScheduler: with the scheduler adopted, the broker still
// reaches app:ready (a fatal spawn would abort startup) and a log/set-level
// round-trips (proving the read loop is alive with the scheduler in the tree).
func TestBroker_SpawnsScheduler(t *testing.T) {
	stdin, msgs, cleanup := startBrokerProc(t,
		"--scanner-path", scannerBin,
		"--scheduler-path", schedulerBin,
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":80,"method":"log/set-level","params":{"level":"debug"}}`))
	resp := waitForResponse(t, msgs, 5*time.Second)
	var r struct {
		Level string `json:"level"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &r), "log/set-level result")
	require.Equal(t, "debug", r.Level, "log/set-level result")
}
