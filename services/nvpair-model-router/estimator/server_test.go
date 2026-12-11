// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prediction "nvpair-latency-prediction"
	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

func newTestServer(t *testing.T, config Config) *Server {
	t.Helper()
	speeds := testSpeeds()
	server, err := NewServer(config, speeds)
	require.NoError(t, err)
	server.service.readWaiting = emptyQueue
	server.service.prefill = fixturePrefill
	return server
}

func scoringRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8261/estimates", strings.NewReader(body))
	require.NoError(t, err)
	return request
}

// loadedNodeSnapshot is what the broker sends when one host is discovered.
func loadedNodeSnapshot(t *testing.T) json.RawMessage {
	t.Helper()
	params, err := json.Marshal([]availableNode{node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"})})
	require.NoError(t, err)
	return params
}

func TestHandler_AnswersAScoringRequestWithLambdaAndAnEstimatePerHost(t *testing.T) {
	quality := newStubQuality(t, trainedModels)
	config := testConfig()
	config.Lambda = 0.25
	config.QualityURL = quality.URL
	server := newTestServer(t, config)
	require.NoError(t, server.ApplyNotification("discovery:nodes-changed", loadedNodeSnapshot(t)))
	body := `{"engine":"ollama","model":"qwen3.8-27b","path":"/api/chat","request":` + chatBody + `,"hosts":["` + loadedHost + `"]}`
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, scoringRequest(t, body))

	require.Equal(t, http.StatusOK, recorder.Code)
	var response estimateResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, 0.25, response.Lambda)
	assert.Equal(t, map[string]estimate{
		loadedHost: {
			RequestEstimates: prediction.RequestEstimates{
				Quality: predictionQuality(0.8),
				Stages:  &prediction.StageEstimates{Prefill: 7 * time.Millisecond, Decode: 2 * time.Second},
			},
			Model: "qwen3.8-27b:latest",
		},
	}, response.Estimates)
}

func TestHandler_RejectsAScoringRequestItCannotScore(t *testing.T) {
	quality := newStubQuality(t, trainedModels)
	config := testConfig()
	config.QualityURL = quality.URL
	server := newTestServer(t, config)
	require.NoError(t, server.ApplyNotification("discovery:nodes-changed", loadedNodeSnapshot(t)))

	tests := []struct {
		name     string
		body     string
		expected int
	}{
		{"request is not JSON", `{"engine":`, http.StatusBadRequest},
		{"request has no host", `{"engine":"ollama","request":` + chatBody + `}`, http.StatusBadRequest},
		{"request body has no prompt", `{"engine":"ollama","hosts":["` + loadedHost + `"],"request":{"model":"qwen3.8-27b"}}`, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()

			server.Handler().ServeHTTP(recorder, scoringRequest(t, test.body))

			assert.Equal(t, test.expected, recorder.Code)
		})
	}
}

func TestHandler_AnswersServiceUnavailableWhenTheQualityPredictorIsDown(t *testing.T) {
	closed := newStubQuality(t, trainedModels)
	closed.Close()
	config := testConfig()
	config.QualityURL = closed.URL
	server := newTestServer(t, config)
	require.NoError(t, server.ApplyNotification("discovery:nodes-changed", loadedNodeSnapshot(t)))
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, scoringRequest(t, `{"engine":"ollama","request":`+chatBody+`,"hosts":["`+loadedHost+`"]}`))

	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
}

func TestHandler_ServesTheScoringEndpointOnEveryPath(t *testing.T) {
	server := newTestServer(t, testConfig())
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, scoringRequest(t, `{}`))

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
}

func TestHandler_StatusReportsTheHostsAndTheActiveWorkloadsTheBrokerSent(t *testing.T) {
	server := newTestServer(t, testConfig())
	nodes, err := json.Marshal([]availableNode{
		node("host-b", []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"}),
		node("host-a", []string{"qwen3.8-27b:latest", "gemma-4-26b-a4b:latest"}, nil),
	})
	require.NoError(t, err)
	require.NoError(t, server.ApplyNotification("discovery:nodes-changed", nodes))
	require.NoError(t, server.ApplyNotification(schedulerwire.MethodTelemetry, telemetrySample(t, "host-a", 73)))
	active := runningWorkload("w-1")
	active.ScheduledOn = "host-a"
	finished := runningWorkload("w-2")
	finished.ScheduledOn = "host-a"
	finished.State = "completed"
	require.NoError(t, server.ApplyNotification("workloads:upsert", workloadUpsert(t, active)))
	require.NoError(t, server.ApplyNotification("workloads:upsert", workloadUpsert(t, finished)))
	recorder := httptest.NewRecorder()
	statusRequest, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8261/status", nil)
	require.NoError(t, err)

	server.Handler().ServeHTTP(recorder, statusRequest)

	require.Equal(t, http.StatusOK, recorder.Code)
	var status statusResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &status))
	assert.False(t, status.QualityReady, "the quality predictor has not been asked yet")
	require.Len(t, status.Hosts, 2)
	assert.Equal(t, hostStatus{Host: "host-a", AdvertisedModels: 2, GPUUtilizationPct: 73, ActiveWorkloads: 1}, status.Hosts[0])
	assert.Equal(t, hostStatus{Host: "host-b", AdvertisedModels: 1, LoadedModels: 1}, status.Hosts[1])
}

func TestHandler_StatusAnswersAnEmptyHostListBeforeTheBrokerSendsAnything(t *testing.T) {
	server := newTestServer(t, testConfig())
	recorder := httptest.NewRecorder()
	statusRequest, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8261/status", nil)
	require.NoError(t, err)

	server.Handler().ServeHTTP(recorder, statusRequest)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"hosts":[]`)
}

func TestApplyNotification_ReturnsAnErrorWhenTheParamsCannotBeRead(t *testing.T) {
	server := newTestServer(t, testConfig())

	err := server.ApplyNotification("discovery:nodes-changed", json.RawMessage(`{"hostUuid":"host-a"}`))

	assert.ErrorContains(t, err, "discovery:nodes-changed")
}

func TestApplyNotification_IgnoresMethodsThatCarryNoNodeOrWorkloadState(t *testing.T) {
	server := newTestServer(t, testConfig())

	err := server.ApplyNotification("workload:submitted", json.RawMessage(`{"workloadId":"w-1"}`))

	require.NoError(t, err)
	assert.Empty(t, server.state.status(time.Now()))
}

func TestApplyNotification_FollowsWorkloadRemoval(t *testing.T) {
	server := newTestServer(t, testConfig())
	require.NoError(t, server.ApplyNotification("discovery:nodes-changed", loadedNodeSnapshot(t)))
	require.NoError(t, server.ApplyNotification("workloads:upsert", workloadUpsert(t, runningWorkload("w-1"))))
	require.NoError(t, server.ApplyNotification("workloads:remove", json.RawMessage(`{"workloadId":"w-1","originatedFrom":"origin-1"}`)))

	view, ok := server.state.view(loadedHost, "ollama")
	require.True(t, ok)
	assert.Empty(t, view.workloads)
}

func workloadUpsert(t *testing.T, workload workloadInfo) json.RawMessage {
	t.Helper()
	params, err := json.Marshal(map[string]workloadInfo{"workloadInfo": workload})
	require.NoError(t, err)
	return params
}

func telemetrySample(t *testing.T, host string, gpuPercent uint32) json.RawMessage {
	t.Helper()
	params, err := json.Marshal(noderec.NodeTelemetry{HostUUID: host, GPUUtilizationPct: gpuPercent, TelemetryValid: true})
	require.NoError(t, err)
	return params
}
