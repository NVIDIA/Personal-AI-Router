// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prediction "nvpair-latency-prediction"
	"nvpair-latency-prediction/latency-prediction/waiting"
)

// stubQuality stands in for mf_router. It answers the predicted quality of
// each model it was trained on and leaves the other models out, which is what
// mf_router does for a request with on_unknown set to skip.
type stubQuality struct {
	*httptest.Server
	mu      sync.Mutex
	trained map[string]float64
	last    qualityRequest
}

func newStubQuality(t *testing.T, trained map[string]float64) *stubQuality {
	t.Helper()
	stub := &stubQuality{trained: trained}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request qualityRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stub.mu.Lock()
		stub.last = request
		stub.mu.Unlock()

		models := []string{}
		scores := []float64{}
		for _, model := range request.Candidates {
			if score, ok := stub.trained[model]; ok {
				models = append(models, model)
				scores = append(scores, score)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(qualityResponse{Models: models, Scores: [][]float64{scores}}))
	}))
	t.Cleanup(stub.Close)
	return stub
}

func (s *stubQuality) lastRequest() qualityRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *stubQuality) client() *qualityClient {
	return newQualityClient(s.URL)
}

const (
	chatBody = `{"messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"What is 2+2?"}]}`

	// loadedHost has the model the request asks for in memory.
	loadedHost = "host-loaded"
)

var trainedModels = map[string]float64{"qwen3.8-27b": 0.8, "gemma-4-26b-a4b": 0.6}

func testSpeeds() speedRegistry {
	return speedRegistry{"qwen3.8-27b": 1000, "gemma-4-26b-a4b": 500}
}

func testConfig() Config {
	return Config{
		Lambda:       defaultLambda,
		Decode:       2 * time.Second,
		DefaultSlots: 1,
		Hosts:        map[string]hostConfig{},
		Models:       map[string]modelConfig{},
	}
}

// node is a host that runs the ollama engine.
func node(host string, advertised, loaded []string) availableNode {
	return availableNode{
		HostUUID:       host,
		ModelsByEngine: map[string][]string{"ollama": advertised},
		LoadedByEngine: map[string][]string{"ollama": loaded},
	}
}

func chatRequest(hosts ...string) estimateRequest {
	return estimateRequest{
		Engine:  "ollama",
		Path:    "/api/chat",
		Request: json.RawMessage(chatBody),
		Hosts:   hosts,
	}
}

func TestService_EstimateScoresQualityAndEveryLatencyStageForEachHost(t *testing.T) {
	config := testConfig()
	config.Models["qwen3.8-27b"] = modelConfig{WeightBytes: 4_000_000_000}
	config.Hosts["host-cold"] = hostConfig{LoadBytesPerSecond: 1_000_000_000}
	quality := newStubQuality(t, trainedModels)
	st := newState()
	st.applyNodes([]availableNode{
		node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"}),
		node("host-cold", []string{"qwen3.8-27b:latest"}, nil),
		node("host-other-model", []string{"gemma-4-26b-a4b"}, []string{"gemma-4-26b-a4b"}),
	}, time.Now())
	service, err := testService(config, testSpeeds(), quality.client(), st)
	require.NoError(t, err)

	estimates, err := service.estimate(context.Background(), chatRequest(loadedHost, "host-cold", "host-other-model"))

	require.NoError(t, err)
	// The request reads 7 tokens. qwen3.8-27b reads 1000 tokens a second and
	// gemma-4-26b-a4b reads 500, so the prompt takes 7 ms and 14 ms.
	assert.Equal(t, map[string]estimate{
		loadedHost: {
			RequestEstimates: prediction.RequestEstimates{
				Quality: predictionQuality(0.8),
				Stages:  &prediction.StageEstimates{Prefill: 7 * time.Millisecond, Decode: 2 * time.Second},
			},
			Model: "qwen3.8-27b:latest",
		},
		"host-cold": {
			// The model is not in memory and weighs 4 GB, which the host
			// reads at 1 GB a second.
			RequestEstimates: prediction.RequestEstimates{
				Quality: predictionQuality(0.8),
				Stages:  &prediction.StageEstimates{Loading: 4 * time.Second, Prefill: 7 * time.Millisecond, Decode: 2 * time.Second},
			},
			Model: "qwen3.8-27b:latest",
		},
		"host-other-model": {
			RequestEstimates: prediction.RequestEstimates{
				Quality: predictionQuality(0.6),
				Stages:  &prediction.StageEstimates{Prefill: 14 * time.Millisecond, Decode: 2 * time.Second},
			},
			Model: "gemma-4-26b-a4b",
		},
	}, estimates)

	// Two hosts serve the same model, but the predictor is asked about each
	// model once, under the name its registry uses.
	assert.Equal(t, qualityRequest{
		Queries:    []string{"What is 2+2?"},
		Candidates: []string{"qwen3.8-27b", "gemma-4-26b-a4b"},
		OnUnknown:  "skip",
	}, quality.lastRequest())
}

func TestService_EstimateLeavesOutHostsItCannotScore(t *testing.T) {
	loadedNode := node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"})
	// recordHosts records the given hosts next to loadedHost, so loadedHost
	// stays in the latest snapshot of every case.
	recordHosts := func(st *state, nodes ...availableNode) {
		st.applyNodes(append([]availableNode{loadedNode}, nodes...), time.Now())
	}
	// leavesOut scores a request for loadedHost, which can always be scored,
	// and one more host, and checks that the second host is left out.
	leavesOut := func(name, host string, config Config, trained map[string]float64, prepare func(st *state)) {
		t.Run(name, func(t *testing.T) {
			quality := newStubQuality(t, trained)
			st := newState()
			prepare(st)
			service, err := testService(config, testSpeeds(), quality.client(), st)
			require.NoError(t, err)

			estimates, err := service.estimate(context.Background(), chatRequest(loadedHost, host))

			require.NoError(t, err)
			assert.Contains(t, estimates, loadedHost)
			assert.NotContains(t, estimates, host)
		})
	}

	leavesOut("host is not in the node snapshot", "host-unknown", testConfig(), trainedModels,
		func(st *state) { recordHosts(st) })
	leavesOut("host's model has no prefill speed", "host-slow-model", testConfig(), trainedModels,
		func(st *state) {
			recordHosts(st, node("host-slow-model", []string{"unlisted-model:latest"}, []string{"unlisted-model:latest"}))
		})
	leavesOut("host's model was not used to train the quality predictor", "host-untrained", testConfig(),
		map[string]float64{"qwen3.8-27b": 0.8},
		func(st *state) {
			recordHosts(st, node("host-untrained", []string{"gemma-4-26b-a4b:latest"}, []string{"gemma-4-26b-a4b:latest"}))
		})
	leavesOut("host has not loaded the model and its weight size is not configured", "host-cold", testConfig(), trainedModels,
		func(st *state) {
			recordHosts(st, node("host-cold", []string{"qwen3.8-27b:latest"}, nil))
		})
	leavesOut("node snapshot is older than the loading estimate accepts", "host-stale", testConfig(), trainedModels,
		func(st *state) {
			st.applyNodes([]availableNode{node("host-stale", []string{"qwen3.8-27b:latest"}, nil)}, time.Now().Add(-inventoryMaxAge-time.Second))
			recordHosts(st)
		})
}

func TestService_EstimateAddsTheWaitBehindTheRequestsAlreadyQueued(t *testing.T) {
	quality := newStubQuality(t, trainedModels)
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"})}, time.Now())
	// The host runs one request at a time. One request is being answered and
	// another is waiting for its turn.
	st.upsertWorkload(runningWorkload("w-running"), time.Now())
	st.upsertWorkload(queuedWorkload("w-queued"), time.Now())
	service, err := testService(testConfig(), testSpeeds(), quality.client(), st)
	require.NoError(t, err)

	service.readWaiting = func(ctx context.Context, host, engine string) (*waitingSnapshot, error) {
		q, _ := emptyQueue(ctx, host, engine)
		r := waiting.TaskKey{OriginatedFrom: "origin-1", Engine: engine, RunID: "run-1", ID: "w-running"}
		k := r
		k.ID = "w-queued"
		q.Running = []waiting.RunningTask{{Key: r, Phase: "decode"}}
		q.Queued = []waiting.TaskKey{k}
		remaining, prefill, decode := time.Second, 33*time.Millisecond, 4*time.Second
		q.Predictions = []taskPrediction{{Key: r, HistoricalRemaining: &remaining}, {Key: k, Prefill: &prefill, Decode: &decode}}
		return q, nil
	}
	estimates, err := service.estimate(context.Background(), chatRequest(loadedHost))

	require.NoError(t, err)
	// The existing tasks contribute 1 s and (33 ms + 4 s).
	assert.Equal(t, &prediction.StageEstimates{
		AdmissionWait: 5*time.Second + 33*time.Millisecond,
		Prefill:       7 * time.Millisecond,
		Decode:        2 * time.Second,
	}, estimates[loadedHost].Stages)
}

func TestService_OmitsHostWhenObservedQueueOmitsActiveWork(t *testing.T) {
	quality := newStubQuality(t, trainedModels)
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"})}, time.Now())
	// The default is one slot, but two requests are being answered: the host
	// plainly runs two at a time.
	st.upsertWorkload(runningWorkload("w-1"), time.Now())
	st.upsertWorkload(runningWorkload("w-2"), time.Now())
	service, err := testService(testConfig(), testSpeeds(), quality.client(), st)
	require.NoError(t, err)

	estimates, err := service.estimate(context.Background(), chatRequest(loadedHost))

	require.NoError(t, err)
	assert.NotContains(t, estimates, loadedHost)
}

func TestService_EstimateSelectsBestOfAllAdvertisedModels(t *testing.T) {
	config := testConfig()
	config.Hosts["host-two-models"] = hostConfig{Model: "gemma-4-26b-a4b"}
	quality := newStubQuality(t, trainedModels)
	st := newState()
	st.applyNodes([]availableNode{
		node("host-two-models", []string{"qwen3.8-27b:latest", "gemma-4-26b-a4b:latest"}, []string{"qwen3.8-27b:latest", "gemma-4-26b-a4b:latest"}),
	}, time.Now())
	service, err := testService(config, testSpeeds(), quality.client(), st)
	require.NoError(t, err)

	estimates, err := service.estimate(context.Background(), chatRequest("host-two-models"))

	require.NoError(t, err)
	assert.Equal(t, predictionQuality(0.8), estimates["host-two-models"].Quality)
	// Model is the name the host's engine knows it by, tag included.
	assert.Equal(t, "qwen3.8-27b:latest", estimates["host-two-models"].Model)
}

func TestService_EstimateFailsWhenTheQualityPredictorDoesNotAnswer(t *testing.T) {
	closed := newStubQuality(t, trainedModels)
	closed.Close()
	st := newState()
	st.applyNodes([]availableNode{node(loadedHost, []string{"qwen3.8-27b:latest"}, []string{"qwen3.8-27b:latest"})}, time.Now())
	service, err := testService(testConfig(), testSpeeds(), newQualityClient(closed.URL), st)
	require.NoError(t, err)

	estimates, err := service.estimate(context.Background(), chatRequest(loadedHost))

	assert.ErrorContains(t, err, "predict quality")
	assert.Nil(t, estimates)
}

func TestService_EstimateRejectsARequestItCannotRead(t *testing.T) {
	quality := newStubQuality(t, trainedModels)
	service, err := testService(testConfig(), testSpeeds(), quality.client(), newState())
	require.NoError(t, err)

	rejects := func(name string, request estimateRequest) {
		t.Run(name, func(t *testing.T) {
			estimates, err := service.estimate(context.Background(), request)

			assert.ErrorIs(t, err, errInvalidRequest)
			assert.Nil(t, estimates)
		})
	}
	rejects("no host", estimateRequest{Engine: "ollama", Request: json.RawMessage(chatBody)})
	rejects("no engine", estimateRequest{Request: json.RawMessage(chatBody), Hosts: []string{loadedHost}})
	rejects("body is neither a chat nor a generate request", estimateRequest{Engine: "ollama", Hosts: []string{loadedHost}, Request: json.RawMessage(`{"model":"qwen3.8-27b"}`)})
}

func predictionQuality(value float64) *float64 {
	return &value
}

// runningWorkload is a request on loadedHost that is being answered.
func runningWorkload(id string) workloadInfo {
	return workloadInfo{
		ID:             id,
		Model:          "qwen3.8-27b:latest",
		Engine:         "ollama",
		RunID:          "run-1",
		State:          stateRunning,
		OriginatedFrom: "origin-1",
		ScheduledOn:    loadedHost,
		CreatedAt:      epochMilliseconds(1_700_000_000_000),
	}
}

// queuedWorkload is a request on loadedHost that waits for its turn.
func queuedWorkload(id string) workloadInfo {
	queued := runningWorkload(id)
	queued.State = stateQueued
	queued.CreatedAt = epochMilliseconds(1_700_000_000_001)
	return queued
}

func epochMilliseconds(milliseconds float64) *float64 {
	return &milliseconds
}

func emptyQueue(_ context.Context, host, engine string) (*waitingSnapshot, error) {
	return &waitingSnapshot{HostUUID: host, Engine: engine, K: 1, Running: []waiting.RunningTask{}, Queued: []waiting.TaskKey{}}, nil
}
func testService(config Config, speeds speedRegistry, quality *qualityClient, st *state) (*Service, error) {
	s, err := newService(config, speeds, quality, st)
	if err == nil {
		s.readWaiting = emptyQueue
		s.prefill = fixturePrefill
		s.commitPrefill = func(context.Context, estimateRequest, deployment, time.Duration) error { return nil }
	}
	return s, err
}
func TestLoadingPreservesModelSize(t *testing.T) {
	assert.Equal(t, "qwen:32b", loadedName([]string{"qwen:7b"}, "qwen:32b"))
	assert.Equal(t, "qwen:latest", loadedName([]string{"qwen:latest"}, "qwen"))
}

func TestExplicitModelUsesObservedQueueAndMatchingDeployment(t *testing.T) {
	queue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, loadedHost, r.URL.Query().Get("hostUUID"))
		assert.Equal(t, "ollama", r.URL.Query().Get("engine"))
		_, err := w.Write([]byte(`{"HostUUID":"host-loaded","Engine":"ollama","K":2,"Running":[],"Queued":[]}`))
		require.NoError(t, err)
	}))
	t.Cleanup(queue.Close)
	t.Setenv("NVPAIR_WAITING_URL", queue.URL)
	st := newState()
	st.applyNodes([]availableNode{
		node(loadedHost, []string{"qwen3.8-27b:latest", "gemma-4-26b-a4b"}, []string{"qwen3.8-27b:latest"}),
		node("other", []string{"gemma-4-26b-a4b"}, []string{"gemma-4-26b-a4b"}),
	}, time.Now())
	svc, err := newService(testConfig(), testSpeeds(), newStubQuality(t, trainedModels).client(), st)
	require.NoError(t, err)
	svc.prefill = fixturePrefill
	req := chatRequest(loadedHost, "other")
	req.Model = "qwen3.8-27b"
	result, err := svc.estimate(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, "qwen3.8-27b:latest", result[loadedHost].Model)
	t.Setenv("NVPAIR_WAITING_URL", "")
	result, err = svc.estimate(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, result)
}

func fixturePrefill(_ context.Context, _ estimateRequest, d deployment) (time.Duration, error) {
	speed, ok := testSpeeds()[d.model]
	if !ok {
		return 0, errInvalidRequest
	}
	return time.Duration(7 / speed * float64(time.Second)), nil
}
