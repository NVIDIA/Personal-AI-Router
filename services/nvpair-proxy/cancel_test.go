// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/engines"
)

// These tests run on one arbitrary engine (anyCase). Cancellation lives in the
// facade's request handler and its job registry, neither of which consults the
// engine profile.

// cancelWorkload sends workload/cancel through the proxy's real dispatch, the
// path the broker's relay reaches.
func cancelWorkload(t *testing.T, p *Proxy, engine string, params map[string]string) {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	id := json.RawMessage(`41`)
	p.handleMessage(&Message{
		Method: engines.AddressMethod(engine, "workload/cancel"),
		Params: raw,
		ID:     &id,
	})
}

// handleInBackground runs one request through the facade and returns the
// recorder that receives the client's answer plus a channel closed when the
// handler returns.
func handleInBackground(p *Proxy, req *http.Request) (*httptest.ResponseRecorder, <-chan struct{}) {
	resp := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.soleFacade().handleHTTP(resp, req)
	}()
	return resp, done
}

// readRequestBody consumes the request body the way an engine does before it
// starts generating. Go's server only watches for the client closing the
// connection once the body has been read, so an upstream that skipped this
// would never see the proxy close the request.
func readRequestBody(t *testing.T, r *http.Request) {
	t.Helper()
	_, err := io.Copy(io.Discard, r.Body)
	assert.NoError(t, err)
}

func waitForHandler(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "handleHTTP did not return after the job was cancelled")
	}
}

// A job waiting between attempts has nothing upstream to tear down, so the
// cancel has to stop the retry loop itself, and the client, which is still
// connected, has to be told why it got no answer.
func TestWorkloadCancel_AnswersClientWhenJobIsWaitingToRetry(t *testing.T) {
	// Long enough that the cancel lands inside the wait before the second
	// dispatch.
	setForTest(t, &retryBackoff, []time.Duration{300 * time.Millisecond})
	tc := anyCase(t)
	brokenURL, hits := newCountingServer(t, http.StatusServiceUnavailable, "")
	rec := &recRW{}
	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "broken", brokenURL, tc.advertisedModel))
	p := newTestProxy(tc.profile, NewCodec(rec), disc, tc.profile.FacadePort)

	resp, done := handleInBackground(p, tc.inferenceRequest())
	waitForCond(t, 5*time.Second, "the first dispatch to reach the upstream",
		func() bool { return hits() > 0 })
	afterFirst := hits()
	cancelWorkload(t, p, tc.profile.Name, map[string]string{"runId": p.runID, "id": "1"})
	waitForHandler(t, done)

	assert.Contains(t, rec.String(), `"cancelled":true`, "the cancel call must report success")
	assert.LessOrEqual(t, hits(), afterFirst, "a cancelled job must not be dispatched again")
	assert.Equal(t, statusCancelledByUser, resp.Code, "status sent to the still-connected client")
	assert.JSONEq(t, `{"error":"job cancelled by user"}`, resp.Body.String(), "body sent to the client")
	assert.Equal(t, 1, rec.count("workload:errored"), "terminal events emitted")
	assert.Contains(t, rec.String(), `"state":"cancelled"`, "terminal state")
	assert.Contains(t, rec.String(), `"error":"cancelled by user"`, "the terminal event must say the user cancelled the job")
}

// A job that has been dispatched but has not produced output yet is waiting on
// the engine. Cancelling must close that upstream request and answer the client
// with the cancel, not with the 502 a failed attempt would get.
func TestWorkloadCancel_EndsUpstreamRequestBeforeFirstOutput(t *testing.T) {
	upstreamEnded := make(chan struct{})
	received := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readRequestBody(t, r)
		received <- struct{}{}
		<-r.Context().Done()
		close(upstreamEnded)
	}))
	defer upstream.Close()

	tc := anyCase(t)
	rec := &recRW{}
	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "slow", upstream.URL, tc.advertisedModel))
	p := newTestProxy(tc.profile, NewCodec(rec), disc, tc.profile.FacadePort)

	resp, done := handleInBackground(p, tc.inferenceRequest())
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the job never reached the upstream")
	}
	cancelWorkload(t, p, tc.profile.Name, map[string]string{"runId": p.runID, "id": "1"})
	waitForHandler(t, done)

	select {
	case <-upstreamEnded:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the upstream request was still open after the job was cancelled")
	}
	assert.Equal(t, statusCancelledByUser, resp.Code, "status sent to the still-connected client")
	assert.Contains(t, rec.String(), `"state":"cancelled"`, "terminal state")
	assert.Contains(t, rec.String(), `"error":"cancelled by user"`, "terminal message")
}

// Once output is streaming, cancelling has to cut the stream and close the
// upstream request so the engine can stop generating. The job must end as
// cancelled, not as the completion a cut 2xx stream is otherwise counted as.
func TestWorkloadCancel_EndsStreamingJobAndItsUpstreamRequest(t *testing.T) {
	upstreamEnded := make(chan struct{})
	streaming := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readRequestBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err := io.WriteString(w, `{"response":"first chunk","done":false}`+"\n")
		assert.NoError(t, err)
		w.(http.Flusher).Flush()
		streaming <- struct{}{}
		<-r.Context().Done()
		close(upstreamEnded)
	}))
	defer upstream.Close()

	tc := anyCase(t)
	rec := &recRW{}
	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "node-a", upstream.URL, tc.advertisedModel))
	p := newTestProxy(tc.profile, NewCodec(rec), disc, tc.profile.FacadePort)

	_, done := handleInBackground(p, tc.inferenceRequest())
	select {
	case <-streaming:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the upstream never started streaming")
	}
	waitForCond(t, 5*time.Second, "the job to be reported running",
		func() bool { return rec.has(`"state":"running"`) })
	cancelWorkload(t, p, tc.profile.Name, map[string]string{"runId": p.runID, "id": "1"})
	waitForHandler(t, done)

	select {
	case <-upstreamEnded:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the upstream request was still open after the job was cancelled")
	}
	assert.Equal(t, 1, rec.count("workload:errored"), "terminal events emitted")
	assert.NotContains(t, rec.String(), "workload:completed", "a cancelled stream must not be reported completed")
	assert.Contains(t, rec.String(), `"error":"cancelled by user"`, "terminal message")
}

// A cancel that names no job in flight must fail rather than report success,
// so the caller does not show a job as cancelled when nothing was stopped.
func TestWorkloadCancel_RejectsRequestsThatNameNoJobInFlight(t *testing.T) {
	tc := anyCase(t)
	cases := []struct {
		name     string
		params   func(p *Proxy) map[string]string
		wantCode int
	}{
		{
			name:     "unknown job id",
			params:   func(p *Proxy) map[string]string { return map[string]string{"runId": p.runID, "id": "999"} },
			wantCode: codeWorkloadNotFound,
		},
		{
			name:     "job id from an earlier proxy run",
			params:   func(p *Proxy) map[string]string { return map[string]string{"runId": "earlier-run", "id": "1"} },
			wantCode: codeWorkloadNotFound,
		},
		{
			name:     "missing run id",
			params:   func(p *Proxy) map[string]string { return map[string]string{"id": "1"} },
			wantCode: -32602,
		},
		{
			name:     "missing job id",
			params:   func(p *Proxy) map[string]string { return map[string]string{"runId": p.runID} },
			wantCode: -32602,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := &recRW{}
			p := newTestProxy(tc.profile, NewCodec(rec), NewDiscovery(), tc.profile.FacadePort)

			cancelWorkload(t, p, tc.profile.Name, c.params(p))

			assert.Contains(t, rec.String(), fmt.Sprintf(`"code":%d`, c.wantCode), "error code")
			assert.NotContains(t, rec.String(), `"cancelled":true`, "a rejected cancel must not report success")
		})
	}
}

// The job id is a counter that restarts with the proxy, so a cancel carrying an
// earlier run's id must leave the current job with that id running.
func TestWorkloadCancel_LeavesRunningJobAloneWhenRunIDIsStale(t *testing.T) {
	release := make(chan struct{})
	received := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readRequestBody(t, r)
		received <- struct{}{}
		select {
		case <-release:
			w.Header().Set("Content-Type", "application/json")
			_, err := io.WriteString(w, `{"response":"ok","done":true}`)
			assert.NoError(t, err)
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	tc := anyCase(t)
	rec := &recRW{}
	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "node-a", upstream.URL, tc.advertisedModel))
	p := newTestProxy(tc.profile, NewCodec(rec), disc, tc.profile.FacadePort)

	resp, done := handleInBackground(p, tc.inferenceRequest())
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the job never reached the upstream")
	}
	cancelWorkload(t, p, tc.profile.Name, map[string]string{"runId": "earlier-run", "id": "1"})
	close(release)
	waitForHandler(t, done)

	assert.Equal(t, http.StatusOK, resp.Code, "status sent to the client")
	assert.Contains(t, rec.String(), `"state":"completed"`, "the current job must run to completion")
	assert.NotContains(t, rec.String(), `"state":"cancelled"`, "a stale cancel must not stop the current job")
}
