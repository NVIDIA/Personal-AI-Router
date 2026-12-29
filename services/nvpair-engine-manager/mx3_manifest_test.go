// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMemryXManifest_DeclaresOnlyLocalHardwareAdapterContract(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	m, ok := reg.Get("memryx")
	require.True(t, ok)
	p, ok := m.Platforms["windows/amd64"]
	require.True(t, ok)
	require.Equal(t, "127.0.0.1", p.Runtime.Bind)
	require.Equal(t, 19001, p.Runtime.Port)
	require.NotNil(t, p.Runtime.Ready)
	require.NotNil(t, p.Runtime.Ready.JSONMatch)
	require.Equal(t, "memryx", p.Runtime.Ready.JSONMatch.Value)
	require.Empty(t, p.Detect, "no managed executable discovery or launch")
	require.Empty(t, p.Runtime.Args)
	require.Nil(t, p.Runtime.Stop)
	require.Nil(t, p.Install)
	require.Nil(t, p.Uninstall)
	require.Len(t, m.Actions, 1)
	require.Equal(t, "/v1/models", m.Actions["list_models"].HTTP.Path)
}

func TestMemryXManifest_AdoptsExternalReadyListenerOnly(t *testing.T) {
	// An isolated contract fixture; it does not claim a physical accelerator.
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	m, ok := reg.Get("memryx")
	require.True(t, ok)
	p := m.Platforms["windows/amd64"]
	for _, tc := range []struct {
		name   string
		body   string
		status int
		wanted bool
	}{
		{"ready", `{"engine":"memryx","hardware_ready":true}`, http.StatusOK, true},
		{"wrong identity", `{"engine":"different"}`, http.StatusOK, false},
		{"not ready", `{"engine":"memryx","hardware_ready":false}`, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/health" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			platform := p
			platform.Runtime.Port = portOf(t, srv.URL)
			candidate := *m
			candidate.Platforms = map[string]Platform{runtime.GOOS + "/" + runtime.GOARCH: platform}
			ex := newTestExecutor(t, &candidate)
			st, err := ex.Status("memryx")
			require.NoError(t, err)
			require.Equal(t, tc.wanted, st.Installed)
			require.Equal(t, tc.wanted, st.Running)
			require.Equal(t, tc.wanted, st.Healthy)
		})
	}
}
