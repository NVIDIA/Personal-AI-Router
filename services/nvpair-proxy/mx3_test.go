// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"nvpair-shared/engines"
)

func TestMemryXFacade_AdmitsOnlyNativeTensorRoutes(t *testing.T) {
	p, ok := profileFor(engines.NameMemryX)
	require.True(t, ok)
	f := &facade{profile: p}
	for _, tc := range []struct {
		method  string
		path    string
		allowed bool
	}{
		{http.MethodGet, "/health", true},
		{http.MethodGet, "/v1/models", true},
		{http.MethodPost, engines.MX3InferencePath, true},
		{http.MethodPost, "/v1/chat/completions", false},
		{http.MethodPost, "/v1/embeddings", false},
		{http.MethodPost, "/api/runtime/prepare-stop", false},
		{http.MethodGet, engines.MX3InferencePath, false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			require.Equal(t, tc.allowed, f.allowTypedRoute(w, httptest.NewRequest(tc.method, tc.path, nil)))
			if !tc.allowed {
				require.Equal(t, http.StatusMethodNotAllowed, w.Code)
			}
		})
	}
	require.True(t, isInferenceRequest(p, http.MethodPost, engines.MX3InferencePath))
	require.False(t, isInferenceRequest(p, http.MethodPost, "/v1/chat/completions"))
}

func TestMX3InferenceEnvelope_RejectsChatAndUnboundTensor(t *testing.T) {
	require.True(t, validMX3InferenceBody([]byte(`{"model":"mx3:face","input":[[0,1],[2,3]],"request_id":"42"}`)))
	for _, raw := range []string{
		`{"model":"chat","input":[1]}`,
		`{"model":"mx3:","input":[1]}`,
		`{"model":"mx3:x","input":["1"]}`,
		`{"model":"mx3:x","input":[]}`,
		`{"model":"mx3:x","input":[null]}`,
		`{"model":"mx3:x","input":[1e999]}`,
		`{"model":"mx3:x","input":[1],"messages":[]}`,
		`{"model":"mx3:x","prompt":"hello"}`,
		`{"model":"mx3:x","input":[1]}{}`,
	} {
		require.False(t, validMX3InferenceBody([]byte(raw)), raw)
	}
}

func TestMemryXFacade_NeverReplaysUncertainNativeDispatch(t *testing.T) {
	p, ok := profileFor(engines.NameMemryX)
	require.True(t, ok)
	const model = "mx3:hand"
	const body = `{"model":"mx3:hand","input":[1,2,3],"request_id":"correlation-only"}`
	for _, mode := range []string{"http-5xx", "lost-response"} {
		t.Run(mode, func(t *testing.T) {
			var count atomic.Int32
			var idempotencyHeaders atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
					idempotencyHeaders.Add(1)
				}
				// Backend has consumed this dispatch before returning an
				// uncertain result. A second attempt may duplicate hardware work.
				_, _ = io.Copy(io.Discard, r.Body)
				if mode == "lost-response" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"execution outcome uncertain"}`)
			}
			a := httptest.NewServer(http.HandlerFunc(handler))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(handler))
			defer b.Close()
			disc := NewDiscovery()
			disc.AddManual(nodeForModel(t, "native-a", a.URL, model))
			disc.AddManual(nodeForModel(t, "native-b", b.URL, model))
			proxy := testProxy(p, disc, p.FacadePort)
			proxy.SetPriority([]string{"native-a", "native-b"})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, engines.MX3InferencePath, strings.NewReader(body))
			req.Header.Set("Idempotency-Key", "not-supported")
			req.Header.Set("X-Idempotency-Key", "not-supported")
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
			proxy.soleFacade().handleHTTP(rec, req)
			require.Equal(t, int32(1), count.Load(), "only one native dispatch may be sent")
			require.Zero(t, idempotencyHeaders.Load(), "unsupported replay hints must not reach the transport")
			if mode == "http-5xx" {
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.JSONEq(t, `{"error":"execution outcome uncertain"}`, rec.Body.String())
			} else {
				require.Equal(t, http.StatusBadGateway, rec.Code)
			}
		})
	}
}
