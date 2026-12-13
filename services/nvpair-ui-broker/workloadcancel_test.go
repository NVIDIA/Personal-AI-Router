// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelBroker returns a broker for node "local-node" whose output the test can
// read back, with no proxy attached.
func cancelBroker() (*Broker, *bytes.Buffer) {
	var output bytes.Buffer
	return &Broker{codec: NewCodec(&output), nodeID: "local-node"}, &output
}

func cancelRequest(t *testing.T, params map[string]string) *Message {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	id := json.RawMessage(`9`)
	return &Message{JSONRPC: "2.0", ID: &id, Method: "workloads:cancel", Params: raw}
}

func readBrokerResponse(t *testing.T, output *bytes.Buffer) *Message {
	t.Helper()
	response, err := NewCodec(output).Read()
	require.NoError(t, err)
	return response
}

// A cancel for a local job goes to the facade for the job's engine, carrying
// only the identity that facade needs, and the proxy's answer comes back to the
// client unchanged.
func TestWorkloadsCancel_RelaysLocalJobToItsEngineFacade(t *testing.T) {
	broker, output := cancelBroker()
	profile := mustEngineProxyProfile("lmstudio")
	worker, proxyEnd := newTestRPCWorkerPipe(t)
	broker.setEngineProxyHandle(profile, &proxyProcess{peer: worker.peer})
	received := make(chan *Message, 1)
	go func() {
		message, err := proxyEnd.Read()
		if !assert.NoError(t, err) {
			received <- nil
			return
		}
		assert.NoError(t, proxyEnd.Respond(message.ID, map[string]bool{"cancelled": true}))
		received <- message
	}()

	broker.handleWorkloadsCancel(cancelRequest(t, map[string]string{
		"originatedFrom": "local-node", "engine": "lmstudio", "runId": "run-1", "id": "7",
	}))

	forwarded := <-received
	require.NotNil(t, forwarded)
	assert.Equal(t, "lmstudio:workload/cancel", forwarded.Method, "method sent to the proxy")
	assert.JSONEq(t, `{"runId":"run-1","id":"7"}`, string(forwarded.Params), "params sent to the proxy")
	response := readBrokerResponse(t, output)
	assert.Nil(t, response.Error, "error returned to the client")
	assert.JSONEq(t, `{"cancelled":true}`, string(response.Result), "result returned to the client")
}

// The proxy's error code has to reach the client intact: it is how the client
// tells a job that already finished apart from a proxy it could not reach.
func TestWorkloadsCancel_PassesProxyErrorCodeThrough(t *testing.T) {
	broker, output := cancelBroker()
	profile := mustEngineProxyProfile("ollama")
	worker, proxyEnd := newTestRPCWorkerPipe(t)
	broker.setEngineProxyHandle(profile, &proxyProcess{peer: worker.peer})
	go func() {
		message, err := proxyEnd.Read()
		if assert.NoError(t, err) {
			assert.NoError(t, proxyEnd.RespondError(message.ID, -32011, "no job in flight"))
		}
	}()

	broker.handleWorkloadsCancel(cancelRequest(t, map[string]string{
		"originatedFrom": "local-node", "engine": "ollama", "runId": "run-1", "id": "7",
	}))

	response := readBrokerResponse(t, output)
	require.NotNil(t, response.Error, "error returned to the client")
	assert.Equal(t, -32011, response.Error.Code, "error code returned to the client")
}

// Requests the broker cannot route are refused before any proxy is contacted.
func TestWorkloadsCancel_RefusesRequestsItCannotRoute(t *testing.T) {
	cases := []struct {
		name     string
		params   map[string]string
		wantCode int
	}{
		{
			name:     "job requested from another node",
			params:   map[string]string{"originatedFrom": "other-node", "engine": "ollama", "runId": "run-1", "id": "7"},
			wantCode: codeWorkloadNotLocal,
		},
		{
			name:     "unknown engine",
			params:   map[string]string{"originatedFrom": "local-node", "engine": "not-an-engine", "runId": "run-1", "id": "7"},
			wantCode: -32602,
		},
		{
			name:     "missing run id",
			params:   map[string]string{"originatedFrom": "local-node", "engine": "ollama", "id": "7"},
			wantCode: -32602,
		},
		{
			name:     "engine with no running proxy",
			params:   map[string]string{"originatedFrom": "local-node", "engine": "ollama", "runId": "run-1", "id": "7"},
			wantCode: -32000,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			broker, output := cancelBroker()

			broker.handleWorkloadsCancel(cancelRequest(t, c.params))

			response := readBrokerResponse(t, output)
			require.NotNil(t, response.Error, "error returned to the client")
			assert.Equal(t, c.wantCode, response.Error.Code, "error code returned to the client")
		})
	}
}
