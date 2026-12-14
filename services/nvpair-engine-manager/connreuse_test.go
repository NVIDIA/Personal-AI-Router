// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
)

// TestRemoteClient_ReusesPeerConnections is the regression for the
// engine:remote-* leak: remoteClient used to build a fresh Transport per call,
// so every remote op paid a full mTLS handshake and then leaked the socket.
func TestRemoteClient_ReusesPeerConnections(t *testing.T) {
	selfDir := t.TempDir()
	peerDir := t.TempDir()
	clustertrusttest.WriteKeypair(t, selfDir, "eecada3c-6537-4b68-8c80-aee75d11c54b")
	clustertrusttest.WriteKeypair(t, peerDir, "5088aeab-21ea-4eec-8df5-75e2f4fa017b")
	clustertrusttest.WriteAdmission(t, selfDir, "cluster-1", 1)
	clustertrusttest.WriteAdmission(t, peerDir, "cluster-1", 1)
	writePinFromCert(t, selfDir, "5088aeab-21ea-4eec-8df5-75e2f4fa017b", filepath.Join(peerDir, "node.crt"))
	writePinFromCert(t, peerDir, "eecada3c-6537-4b68-8c80-aee75d11c54b", filepath.Join(selfDir, "node.crt"))

	selfMesh := clustertrust.Open(selfDir)
	peerMesh := clustertrust.Open(peerDir)
	require.True(t, selfMesh.Clustered(), "both nodes must read as clustered")
	require.True(t, peerMesh.Clustered(), "both nodes must read as clustered")

	var mu sync.Mutex
	newConns := 0
	mux := http.NewServeMux()
	mux.HandleFunc(controlEnginesPath, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := peerMesh.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"engines": []any{}}))
	})
	ts := httptest.NewUnstartedServer(mux)
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			mu.Lock()
			newConns++
			mu.Unlock()
		}
	}
	ts.TLS = peerMesh.ServerTLSConfig()
	ts.StartTLS()
	defer ts.Close()

	host, portStr, err := net.SplitHostPort(ts.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	var out bytes.Buffer
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, selfMesh)
	defer m.remoteHTTP.CloseIdle()
	defer m.readyHTTP.CloseIdle()

	client, err := m.remoteClient(context.Background(), ecPeer{
		nodeID:      "host-peer",
		addresses:   []string{host},
		port:        port,
		clusterUUID: "5088aeab-21ea-4eec-8df5-75e2f4fa017b",
	})
	require.NoError(t, err)

	const rounds = 5
	for i := range rounds {
		_, gerr := client.getEngines(context.Background())
		require.NoError(t, gerr, "round (%v, %v)", i, gerr)
	}

	mu.Lock()
	got := newConns
	mu.Unlock()
	require.Equal(t, 1, got, "peer accepted (%v, %v)", got, rounds)
}

func writePinFromCert(t *testing.T, clusterDir, peerUUID, certPath string) {
	t.Helper()
	certPEM, err := os.ReadFile(certPath)
	require.NoError(t, err)
	trusted := filepath.Join(clusterDir, "trusted")
	require.NoError(t, os.MkdirAll(trusted, 0o700))
	body, err := json.Marshal(map[string]string{"nodeUuid": peerUUID, "certPem": string(certPEM)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(trusted, peerUUID+".json"), body, 0o600))
}
