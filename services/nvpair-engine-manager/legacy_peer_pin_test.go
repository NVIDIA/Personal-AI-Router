// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
)

// A pin file left behind under an identifier that is not a canonical UUID, for
// example by an earlier build, must not authorize anyone on the cluster-scoped
// engine surface, however many times the service starts.
func TestControlEngines_RefusesPeerPinnedUnderNonCanonicalID(t *testing.T) {
	const serverID = "4140221c-aea8-4e64-85e4-5958b0fc89fe"
	test := func(name, peerID string, wantServed bool) {
		t.Run(name, func(t *testing.T) {
			serverDir, _ := settingsMesh(t, serverID)
			peerDir, peerCert := settingsMesh(t, peerID)
			settingsPin(t, serverDir, peerID, peerCert)

			// get returns the HTTP status, or 0 when the server refused the handshake.
			get := func() int {
				mesh := clustertrust.Open(serverDir) // a fresh Open is a service restart
				server := httptest.NewUnstartedServer((&controlServer{exec: settingsExecutor(t, false), mesh: mesh}).mux())
				server.TLS = mesh.ServerTLSConfig()
				server.StartTLS()
				defer server.Close()
				// Present the peer's original certificate directly: a legacy peer
				// cannot build a pinned client through this build's own mesh.
				clientCert, err := tls.LoadX509KeyPair(filepath.Join(peerDir, "node.crt"), filepath.Join(peerDir, "node.key"))
				require.NoError(t, err, "load peer certificate")
				transport := &http.Transport{TLSClientConfig: &tls.Config{
					Certificates:       []tls.Certificate{clientCert},
					InsecureSkipVerify: true, // the server's self-signed leaf is not under test
				}}
				defer transport.CloseIdleConnections()
				response, err := (&http.Client{Transport: transport}).Get(server.URL + "/v1/engines")
				if err != nil {
					return 0
				}
				require.NoError(t, response.Body.Close())
				return response.StatusCode
			}
			check := func(status int, when string) {
				if wantServed {
					assert.Equal(t, http.StatusOK, status, when)
				} else {
					assert.NotEqual(t, http.StatusOK, status, "%s: the former peer received an engine list", when)
					assert.Contains(t, []int{0, http.StatusForbidden}, status, when)
				}
			}
			check(get(), "first start")
			check(get(), "after restart")
		})
	}
	test("canonical peer is served", "26a51f62-0c5f-417e-8961-0a44e9ed3458", true)
	test("non-canonical peer is refused", "peer.name-1", false)
}
