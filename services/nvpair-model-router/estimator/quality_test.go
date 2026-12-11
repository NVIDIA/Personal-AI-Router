// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQualityClient_SendsTheQueryAndTheModelsAndReturnsEachScore(t *testing.T) {
	var served atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		assert.Equal(t, "/v1/quality", r.URL.Path)
		var request qualityRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The predictor answers only for the models it was trained on.
		models, scores := []string{}, []float64{}
		for i, model := range request.Candidates {
			if model != "untrained-model" {
				models = append(models, model)
				scores = append(scores, float64(i)+0.5)
			}
		}
		assert.NoError(t, json.NewEncoder(w).Encode(qualityResponse{Models: models, Scores: [][]float64{scores}}))
	}))
	t.Cleanup(server.Close)
	client := newQualityClient(server.URL)

	scores, err := client.scores(context.Background(), "What is 2+2?", []string{"qwen3.8-27b", "untrained-model", "gemma-4-26b-a4b"})

	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"qwen3.8-27b": 0.5, "gemma-4-26b-a4b": 2.5}, scores)
	assert.True(t, client.ready(), "a predictor that answered is ready")
	assert.Equal(t, int32(1), served.Load())
}

func TestQualityClient_MakesNoRequestWhenThereIsNoModelToScore(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the predictor must not be asked about no model")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	scores, err := newQualityClient(server.URL).scores(context.Background(), "What is 2+2?", nil)

	require.NoError(t, err)
	assert.Empty(t, scores)
}

func TestQualityClient_FailsWhenThePredictorDoesNotAnswer(t *testing.T) {
	reject := func(name string, handler http.HandlerFunc) {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)

			scores, err := newQualityClient(server.URL).scores(context.Background(), "What is 2+2?", []string{"qwen3.8-27b"})

			assert.Error(t, err)
			assert.Nil(t, scores)
		})
	}

	reject("predictor reports an error", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error": "bad request"}`, http.StatusUnprocessableEntity)
	})
	reject("predictor returns another number of scores than models", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(qualityResponse{Models: []string{"qwen3.8-27b"}, Scores: [][]float64{{0.5, 0.6}}}))
	})
	reject("predictor returns an answer that is not valid JSON", func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"models": ["qwen3.8-27b"], "scores": [[NaN]]}`))
		assert.NoError(t, err)
	})
}

func TestQualityClient_FailsWhenThePredictorIsNotRunning(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	scores, err := newQualityClient(url).scores(context.Background(), "What is 2+2?", []string{"qwen3.8-27b"})

	assert.Error(t, err)
	assert.Nil(t, scores)
}

func TestKeepWarm_AsksThePredictorAgainUntilItAnswers(t *testing.T) {
	// mf_router is still loading its encoder for the first two requests.
	var calls atomic.Int32
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "loading", http.StatusServiceUnavailable)
			return
		}
		var request qualityRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		queries = request.Queries
		assert.NoError(t, json.NewEncoder(w).Encode(qualityResponse{Models: []string{}, Scores: [][]float64{{}}}))
	}))
	t.Cleanup(server.Close)
	client := newQualityClient(server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go client.keepWarm(ctx)

	require.Eventually(t, client.ready, 5*time.Second, 10*time.Millisecond)
	cancel()

	assert.Equal(t, int32(3), calls.Load())
	// The warm-up carries a fixed word, never a user's request.
	assert.Equal(t, []string{"warm-up"}, queries)
}
