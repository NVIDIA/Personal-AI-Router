// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-latency-prediction/estimator"
)

// brokerSide is the broker's end of the pipe to the estimator.
type brokerSide struct {
	*json.Decoder
	net.Conn
}

func newEstimator(t *testing.T) (*estimator.Server, *brokerSide) {
	t.Helper()
	registry := filepath.Join(t.TempDir(), "models.yaml")
	contents := "models:\n  - name: qwen3.8-27b\n    speed:\n      prefill_tps: 367.8\n"
	require.NoError(t, os.WriteFile(registry, []byte(contents), 0o600))
	speeds, err := estimator.LoadSpeedRegistry(registry)
	require.NoError(t, err)
	server, err := estimator.NewServer(estimator.Config{
		ListenAddress: "127.0.0.1:8261",
		QualityURL:    "http://127.0.0.1:8200",
		Lambda:        0.1,
		Decode:        2 * time.Second,
		DefaultSlots:  1,
	}, speeds)
	require.NoError(t, err)

	conn, workerSide := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- newManager(NewCodec(workerSide), server).Run(context.Background()) }()
	t.Cleanup(func() {
		conn.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the manager did not stop when the broker closed the pipe")
		}
	})

	var ready struct {
		Method string `json:"method"`
		Params struct {
			Version string `json:"version"`
		} `json:"params"`
	}
	require.NoError(t, json.NewDecoder(conn).Decode(&ready))
	assert.Equal(t, "ready", ready.Method)
	return server, &brokerSide{Decoder: json.NewDecoder(conn), Conn: conn}
}

func TestManager_AppliesTheBrokerNotificationsToTheEstimator(t *testing.T) {
	server, broker := newEstimator(t)
	require.NoError(t, json.NewEncoder(broker).Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  "discovery:nodes-changed",
		"params": []map[string]any{{
			"hostUuid":       "host-a",
			"modelsByEngine": map[string][]string{"ollama": {"qwen3.8-27b:latest"}},
			"loadedByEngine": map[string][]string{"ollama": {"qwen3.8-27b:latest"}},
		}},
	}))

	status := func() []string {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/status", nil))
		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Hosts []struct {
				Host string `json:"host"`
			} `json:"hosts"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		hosts := []string{}
		for _, host := range response.Hosts {
			hosts = append(hosts, host.Host)
		}
		return hosts
	}
	require.Eventually(t, func() bool { return len(status()) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"host-a"}, status())
}

func TestManager_StopsWhenTheBrokerRequestsShutdown(t *testing.T) {
	_, broker := newEstimator(t)
	done := make(chan error, 1)
	// The shutdown response arrives before the manager returns.
	go func() {
		var response struct {
			ID    *json.RawMessage `json:"id"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, broker.Decoder.Decode(&response))
		require.NotNil(t, response.ID)
		assert.Nil(t, response.Error)
		done <- nil
	}()

	require.NoError(t, json.NewEncoder(broker).Encode(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "shutdown"}))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the manager did not answer the shutdown request")
	}
}

func TestManager_RejectsARequestForAnUnknownMethod(t *testing.T) {
	_, broker := newEstimator(t)
	answered := make(chan *json.RawMessage, 1)
	go func() {
		var response struct {
			ID    *json.RawMessage `json:"id"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, broker.Decoder.Decode(&response))
		require.NotNil(t, response.Error)
		assert.Equal(t, -32601, response.Error.Code)
		answered <- response.ID
	}()

	require.NoError(t, json.NewEncoder(broker).Encode(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "estimator:unknown"}))

	select {
	case id := <-answered:
		require.NotNil(t, id)
	case <-time.After(5 * time.Second):
		t.Fatal("the manager did not answer the request")
	}
}
