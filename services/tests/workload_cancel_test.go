// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process tests for cancelling one job: the client asks the broker with
// workloads:cancel, the broker relays to the proxy facade holding the job, and
// the proxy cuts the job. The tests check what each party sees afterwards: the
// engine's request ends, the client gets its answer, and the workload stream
// reports the job cancelled by the user.
package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/jsonrpc"
)

// cancelWlInfo is the part of a workload record these tests need to address
// and check a job.
type cancelWlInfo struct {
	ID             string  `json:"id"`
	Engine         string  `json:"engine"`
	RunID          string  `json:"runId"`
	State          string  `json:"state"`
	OriginatedFrom string  `json:"originatedFrom"`
	ScheduledOn    string  `json:"scheduledOn"`
	Error          *string `json:"error"`
}

// heldEngine is a fake Ollama that holds every request open until the proxy
// closes it. With streamFirst it sends one chunk first, so the job reaches
// "running"; without it the job stays "queued", waiting on the engine.
type heldEngine struct {
	server *httptest.Server
	ended  chan struct{}
}

func newHeldEngine(t *testing.T, streamFirst bool) *heldEngine {
	e := &heldEngine{ended: make(chan struct{}, 1)}
	e.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		assert.NoError(t, err)
		if streamFirst {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			_, err := io.WriteString(w, `{"message":{"role":"assistant","content":"partial"},"done":false}`+"\n")
			assert.NoError(t, err)
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
		e.ended <- struct{}{}
	}))
	t.Cleanup(e.server.Close)
	return e
}

// clientResult is what the requesting client received.
type clientResult struct {
	status int
	body   string
	err    error
}

// startCancelScenario starts a broker with the Ollama proxy and the workload
// manager, pins the engine, sends one chat request through the proxy, and
// returns once the job has reached wantState. It returns the job's record and
// a channel that delivers what the client eventually received.
func startCancelScenario(t *testing.T, engine *heldEngine, wantState string) (io.Writer, <-chan jsonrpc.Message, cancelWlInfo, <-chan clientResult) {
	t.Helper()
	stdin, msgs, _, cleanup := startBrokerWith(t,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
		"--workload-manager-path", workloadMgrBin,
	)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":1,"method":"workloads:subscribe"}`)
	waitForResponseID(t, msgs, 1, 5*time.Second)
	proxyPort := waitProxyReady(t, stdin, msgs, 15*time.Second)

	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":50,"method":"ollama-proxy:node/add-manual","params":{"id":"fake-ollama","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["cancel-model"]}}`, portOfURL(t, engine.server.URL)))
	waitForResponseID(t, msgs, 50, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":51,"method":"ollama-proxy:node/select","params":{"id":"fake-ollama"}}`)
	waitForResponseID(t, msgs, 51, 5*time.Second)

	results := make(chan clientResult, 1)
	go func() {
		client := &http.Client{Timeout: 60 * time.Second}
		resp, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d/api/chat", proxyPort),
			"application/json", strings.NewReader(`{"model":"cancel-model","messages":[]}`))
		if err != nil {
			results <- clientResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		results <- clientResult{status: resp.StatusCode, body: string(body), err: readErr}
	}()

	job := waitForWorkloadState(t, msgs, wantState, 20*time.Second)
	return stdin, msgs, job, results
}

// waitForWorkloadState returns the first cancel-model workload record seen in
// the given state.
func waitForWorkloadState(t *testing.T, msgs <-chan jsonrpc.Message, state string, timeout time.Duration) cancelWlInfo {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed while waiting for a %s workload", state)
			if msg.Method != "workloads:upsert" {
				continue
			}
			var params struct {
				WorkloadInfo cancelWlInfo `json:"workloadInfo"`
			}
			require.NoError(t, json.Unmarshal(msg.Params, &params))
			if params.WorkloadInfo.State == state {
				return params.WorkloadInfo
			}
		case <-timer.C:
			require.FailNow(t, fmt.Sprintf("timed out waiting for a %s workload", state))
		}
	}
}

// cancelJob sends workloads:cancel for job and returns the broker's response.
func cancelJob(t *testing.T, stdin io.Writer, msgs <-chan jsonrpc.Message, job cancelWlInfo) jsonrpc.Message {
	t.Helper()
	response, _ := cancelJobAndAwaitTerminal(t, stdin, msgs, job, false)
	return response
}

// cancelJobAndAwaitTerminal sends workloads:cancel for job and, when
// wantTerminal is set, also waits for the job's "cancelled" record. The two
// are read in one loop because they race: the proxy's terminal event can reach
// the stream before the broker's response to the cancel.
func cancelJobAndAwaitTerminal(t *testing.T, stdin io.Writer, msgs <-chan jsonrpc.Message, job cancelWlInfo, wantTerminal bool) (jsonrpc.Message, cancelWlInfo) {
	t.Helper()
	params, err := json.Marshal(map[string]string{
		"originatedFrom": job.OriginatedFrom, "engine": job.Engine, "runId": job.RunID, "id": job.ID,
	})
	require.NoError(t, err)
	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":70,"method":"workloads:cancel","params":%s}`, params))

	var (
		response     jsonrpc.Message
		haveResponse bool
		terminal     cancelWlInfo
		haveTerminal = !wantTerminal
	)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for !haveResponse || !haveTerminal {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed while waiting for the cancel outcome")
			if msg.Method == "" && idEquals(t, msg.ID, 70) {
				response, haveResponse = msg, true
				continue
			}
			if msg.Method != "workloads:upsert" {
				continue
			}
			var p struct {
				WorkloadInfo cancelWlInfo `json:"workloadInfo"`
			}
			require.NoError(t, json.Unmarshal(msg.Params, &p))
			if p.WorkloadInfo.ID == job.ID && p.WorkloadInfo.State == "cancelled" {
				terminal, haveTerminal = p.WorkloadInfo, true
			}
		case <-timer.C:
			require.FailNow(t, fmt.Sprintf("timed out waiting for the cancel outcome (response seen: %v, cancelled record seen: %v)", haveResponse, haveTerminal))
		}
	}
	return response, terminal
}

func requireEngineRequestEnded(t *testing.T, engine *heldEngine) {
	t.Helper()
	select {
	case <-engine.ended:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the engine's request was still open after the job was cancelled")
	}
}

func awaitClient(t *testing.T, results <-chan clientResult) clientResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the client got no answer after its job was cancelled")
		return clientResult{}
	}
}

// A job that is streaming output is cut: the engine's request is closed so it
// can stop generating, and the job is reported cancelled by the user.
func TestWorkloadCancel_StopsRunningJobAcrossProcesses(t *testing.T) {
	engine := newHeldEngine(t, true)
	stdin, msgs, job, results := startCancelScenario(t, engine, "running")
	require.NotEmpty(t, job.RunID, "the workload record must carry the runId a cancel needs")

	response, terminal := cancelJobAndAwaitTerminal(t, stdin, msgs, job, true)

	require.Nil(t, response.Error, "workloads:cancel error")
	assert.JSONEq(t, `{"cancelled":true}`, string(response.Result), "workloads:cancel result")
	requireEngineRequestEnded(t, engine)
	require.NotNil(t, terminal.Error, "cancelled workload error")
	assert.Equal(t, "cancelled by user", *terminal.Error, "cancelled workload error")
	client := awaitClient(t, results)
	assert.Equal(t, http.StatusOK, client.status, "status of the already-streaming response")
}

// A job still waiting on the engine has sent the client nothing, so the client
// gets the cancel as its answer rather than a dropped connection.
func TestWorkloadCancel_AnswersClientOfQueuedJobAcrossProcesses(t *testing.T) {
	engine := newHeldEngine(t, false)
	stdin, msgs, job, results := startCancelScenario(t, engine, "queued")
	// The job is queued from admission; wait until the proxy has dispatched it,
	// so the cancel has an engine request to close.
	for job.ScheduledOn == "" {
		job = waitForWorkloadState(t, msgs, "queued", 10*time.Second)
	}

	response, _ := cancelJobAndAwaitTerminal(t, stdin, msgs, job, true)

	require.Nil(t, response.Error, "workloads:cancel error")
	requireEngineRequestEnded(t, engine)
	client := awaitClient(t, results)
	require.NoError(t, client.err, "client request")
	assert.Equal(t, 499, client.status, "status sent to the client")
	assert.JSONEq(t, `{"error":"job cancelled by user"}`, client.body, "body sent to the client")
}

// A second cancel for a job that has already ended must be refused, not
// reported as another success.
func TestWorkloadCancel_RefusesJobThatAlreadyEnded(t *testing.T) {
	engine := newHeldEngine(t, true)
	stdin, msgs, job, results := startCancelScenario(t, engine, "running")
	first, _ := cancelJobAndAwaitTerminal(t, stdin, msgs, job, true)
	require.Nil(t, first.Error, "first workloads:cancel error")
	awaitClient(t, results)

	response := cancelJob(t, stdin, msgs, job)

	require.NotNil(t, response.Error, "second workloads:cancel must fail")
	assert.Equal(t, -32011, response.Error.Code, "second workloads:cancel error code")
}
