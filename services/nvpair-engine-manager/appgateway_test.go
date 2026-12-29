// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHelperHoldMarkerProcess is not a test: it is the held-open child the
// findAppHostPID test spawns, argv-marked with a Strata-shaped script path.
func TestHelperHoldMarkerProcess(t *testing.T) {
	if os.Getenv("NVPTR_GATEWAY_HELPER") != "1" {
		t.Skip("hold helper runs only when spawned by TestFindAppHostPID")
	}
	select {}
}

func TestFindAppHostPID_MatchesScriptArgument(t *testing.T) {
	// A marker unique to this test: this very machine may (and does) run a
	// real Strata host carrying the production marker, and discovery rightly
	// finds it too — the test may only claim what it started itself.
	const marker = "host/server/index-findhost-test.mjs"
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldMarkerProcess",
		"/opt/Strata.app/Contents/Resources/"+marker)
	cmd.Env = append(os.Environ(), "NVPTR_GATEWAY_HELPER=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	pid, found := findAppHostPID(marker)
	require.True(t, found, "the marked helper process must be findable by script suffix")
	assert.Equal(t, cmd.Process.Pid, pid)

	_, missing := findAppHostPID("host/server/no-such-script.mjs")
	assert.False(t, missing, "a marker nobody carries must not resolve")
}

func TestPidDescendsFrom_BoundsAndMatches(t *testing.T) {
	assert.True(t, pidDescendsFrom(os.Getpid(), os.Getppid(), 4),
		"a direct child descends from its parent within four hops")
	assert.False(t, pidDescendsFrom(os.Getpid(), os.Getppid(), 0),
		"zero hops cannot reach even the parent")
	assert.False(t, pidDescendsFrom(os.Getpid(), 999999, 8),
		"an unclaimed pid is never an ancestor")
}

func TestSelectGatewayPort_PrefersModelThenLowest(t *testing.T) {
	const servedModel = "Qwen3.8-Flash-Next-Q2_0"
	answer := func(body string, status int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	named := answer(`{"object":"list","data":[{"id":"`+servedModel+`"}]}`, http.StatusOK)
	other := answer(`{"object":"list","data":[{"id":"other-model"}]}`, http.StatusOK)
	wrongShape := answer(`{"hello":"world"}`, http.StatusOK)
	keyed := answer(`{"error":"missing or wrong API key"}`, http.StatusUnauthorized)

	probeSpec := &Probe{
		HTTP:      "http://127.0.0.1:{port}/v1/models",
		Status:    200,
		JSONMatch: &ProbeJSONMatch{Field: "object", Value: "list"},
	}
	e := &Executor{client: &http.Client{Timeout: 2 * time.Second}}
	ctx := context.Background()

	allPorts := []int{gatewayTestPort(keyed), gatewayTestPort(other), gatewayTestPort(wrongShape), gatewayTestPort(named)}
	assert.Equal(t, gatewayTestPort(named), selectGatewayPort(ctx, e, probeSpec, allPorts, strings.ToLower(servedModel)),
		"the listener serving the adopted instance's model is the gateway (matched case-insensitively)")
	wantLowest := min(gatewayTestPort(named), gatewayTestPort(other))
	assert.Equal(t, wantLowest, selectGatewayPort(ctx, e, probeSpec, allPorts, ""),
		"with no model preference the lowest OpenAI-shaped answerer wins; wrong-shape and 401 ports never qualify")

	wrongShape.Close()
	keyed.Close()
	named.Close()
	other.Close()
	assert.Equal(t, 0, selectGatewayPort(ctx, e, probeSpec, allPorts, servedModel),
		"no answerer means no gateway, never a guessed port")
}

// gatewayTestPort extracts the loopback port an httptest server bound to.
func gatewayTestPort(srv *httptest.Server) int {
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		panic(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		panic(err)
	}
	return port
}
