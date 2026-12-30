// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

	pid, found := findAppHostPID(context.Background(), marker)
	require.True(t, found, "the marked helper process must be findable by script suffix")
	assert.Equal(t, cmd.Process.Pid, pid)

	_, missing := findAppHostPID(context.Background(), "host/server/no-such-script.mjs")
	assert.False(t, missing, "a marker nobody carries must not resolve")
}

func TestPidDescendsFrom_BoundsAndMatches(t *testing.T) {
	assert.True(t, pidDescendsFrom(context.Background(), os.Getpid(), os.Getppid(), 4),
		"a direct child descends from its parent within four hops")
	assert.False(t, pidDescendsFrom(context.Background(), os.Getpid(), os.Getppid(), 0),
		"zero hops cannot reach even the parent")
	assert.False(t, pidDescendsFrom(context.Background(), os.Getpid(), 999999, 8),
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

// TestFindAppHostPID_ExhaustedContextStopsTheScan pins that the process scan
// respects the sweep's context: a status poll whose probe budget is gone must
// stop rather than complete a full enumeration — and must not report a found
// host, because the caller discards the answer with the expired context
// anyway, and a half-read table is not a fact.
func TestFindAppHostPID_ExhaustedContextStopsTheScan(t *testing.T) {
	const marker = "host/server/index-scanstop-test.mjs"
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldMarkerProcess",
		"/opt/Strata.app/Contents/Resources/"+marker)
	cmd.Env = append(os.Environ(), "NVPTR_GATEWAY_HELPER=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	// The marker is carried and findable — the empty answer must come from
	// the exhausted context, not from a scan that missed the process.
	_, found := findAppHostPID(context.Background(), marker)
	require.True(t, found, "the helper must be findable for this test to mean anything")

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	_, found = findAppHostPID(dead, marker)
	assert.False(t, found, "an expired context must stop the scan, not complete it")
}

// TestProbeServesModel_IgnoresRefusedResponses pins that the model preference
// re-fetch confirms a success status: the identity probe proved the port
// answered moments earlier, but a refusal that lands in between must count as
// "not serving this model", never as a body-decoding success.
func TestProbeServesModel_IgnoresRefusedResponses(t *testing.T) {
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"object":"list","data":[{"id":"wanted-model"}]}`)
	}))
	t.Cleanup(refused.Close)
	e := &Executor{client: &http.Client{Timeout: 2 * time.Second}}
	assert.False(t, probeServesModel(context.Background(), e, gatewayTestPort(refused), "wanted-model"),
		"a 401 body must not name a served model")
}

// TestRefreshAppGateway_CachesRefusalsUntilTheTTLExpires pins the negative
// cache: the full discovery costs a process enumeration with per-process argv
// reads, and a machine without any app host — or a terminal-started instance
// with one installed — would otherwise pay it on every status poll forever.
// Inside the TTL the recorded refusal comes back untouched; after it the
// answer is re-scanned, so an app opened after the refusal is still found.
func TestRefreshAppGateway_CachesRefusalsUntilTheTTLExpires(t *testing.T) {
	ttl := appGatewayTTL
	appGatewayTTL = 200 * time.Millisecond
	t.Cleanup(func() { appGatewayTTL = ttl })

	dir := t.TempDir()
	// A ready record naming a live pid (this test process) so discovery gets
	// past the record stage and reaches findAppHostPID, where a marker nobody
	// carries fails the scan — the refusal whose cost is being cached.
	record, err := json.Marshal(map[string]any{
		"bound_port": 55555, "pid": os.Getpid(), "model_id": "cached-refusal-model",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ready-live.json"), record, 0o644))
	apf := &AdoptPortFiles{Globs: []string{filepath.Join(dir, "ready-*.json")}, PortField: "bound_port"}
	appHost := &AppHost{
		ArgvMarker: "no-such-host-server.mjs",
		Probe: &Probe{
			HTTP: "http://127.0.0.1:{port}/v1/models", Status: 200,
			JSONMatch: &ProbeJSONMatch{Field: "object", Value: "list"},
		},
	}
	e := &Executor{client: &http.Client{Timeout: time.Second}}
	ctx := context.Background()

	first := e.refreshAppGateway(ctx, apf, appHost, "strata", 55555, appGatewayCache{})
	require.Zero(t, first.port)
	require.False(t, first.at.IsZero(), "a refusal must be stamped so it can be cached")

	second := e.refreshAppGateway(ctx, apf, appHost, "strata", 55555, first)
	require.Equal(t, first, second, "inside the TTL a refusal must be returned as-is, not re-scanned")

	time.Sleep(250 * time.Millisecond)
	third := e.refreshAppGateway(ctx, apf, appHost, "strata", 55555, second)
	require.Zero(t, third.port)
	require.True(t, third.at.After(second.at), "after the TTL the refusal must be re-scanned, not cached forever")
}

// The app host on Windows runs as `node.exe C:\Users\me\Strata\host\server\
// index.mjs`: the same script the manifest names, spelled with backslashes.
// The matcher folds separators before the suffix compare, so both spellings
// adopt — and a marker-shaped substring that is not the script path still
// must not match.
func TestHostArgCarriesMarker_FoldsWindowsSeparators(t *testing.T) {
	const marker = "host/server/index.mjs"
	assert.True(t, hostArgCarriesMarker("/opt/Strata.app/Contents/Resources/host/server/index.mjs", marker),
		"the POSIX spelling the matcher was written for")
	assert.True(t, hostArgCarriesMarker(`C:\Users\steven\Strata\host\server\index.mjs`, marker),
		"the Windows spelling a real app host carries")
	assert.False(t, hostArgCarriesMarker(`C:\Users\steven\Strata\host\server\index.mjs.bak`, marker),
		"a different file must not match")
	assert.False(t, hostArgCarriesMarker("/opt/strata/host/client/index.mjs", marker),
		"a script that merely shares the file name is not the app host")
	assert.True(t, hostArgCarriesMarker(`--app=C:\Strata\host\server\index.mjs`, marker),
		"a flag value ending in the script still matches — the matcher is a suffix test by design, and the pid-descent tie is the real gate")
}

// End to end through the process scan: a helper whose argv carries the
// Windows spelling must be found by findAppHostPID on any OS — the scan
// itself, not just the compare, has to be separator-blind.
func TestFindAppHostPID_MatchesWindowsSpelledScriptArgument(t *testing.T) {
	const marker = "host/server/index-winhost-test.mjs"
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldMarkerProcess",
		`C:\fake\Strata\`+`host\server\index-winhost-test.mjs`)
	cmd.Env = append(os.Environ(), "NVPTR_GATEWAY_HELPER=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	pid, found := findAppHostPID(context.Background(), marker)
	require.True(t, found, "a backslash-spelled app host argument must be findable")
	assert.Equal(t, cmd.Process.Pid, pid)
}

// The Strata app detaches its control runtime from the app host's process
// tree on every OS — the ancestry walk can never reach the host — and ties
// lifetime instead with `--die-with-pid <host pid>` on the control process
// (confirmed on real Windows and macOS hosts: the control runtime carries
// the host's exact pid in that flag). The flag IS the launch tie there: the
// process it decorates dies with the host, so a gateway it serves can only
// answer while that host lives. Wrong pids, bare tokens, and a flag with no
// value must not tie.
func TestArgvTiesLifetimeToHost_MatchesOnlyTheExactFlagAndPid(t *testing.T) {
	tie := []string{
		`C:\Users\steven\Strata\control\python\python.exe`, `-m`, `strata_control.runtime`,
		`--host`, `app-1`, `--shutdown-timeout`, `45.0`, `--die-with-pid`, `4720`, `--die-with-token`, `w:13443`,
	}
	assert.True(t, argvTiesLifetimeToHost(tie, 4720), "the observed control-runtime argv")
	assert.False(t, argvTiesLifetimeToHost(tie, 4721), "a different host pid is a different host")
	assert.False(t, argvTiesLifetimeToHost([]string{"python", "-m", "x", "4720"}, 4720),
		"a bare 4720 token without the flag ties nothing")
	assert.False(t, argvTiesLifetimeToHost([]string{"python", "--die-with-pid"}, 4720),
		"the flag with no value is malformed, not a tie")
}

// The walk used for the adoption tie accepts ancestry on every OS (proved
// here with the real process table) and, through the same call, the Windows
// lifetime tie.
func TestInstanceTiedToHost_DirectChildStillTiesByDescent(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperHoldMarkerProcess",
		"/opt/Strata.app/Contents/Resources/host/server/index-tie-test.mjs")
	cmd.Env = append(os.Environ(), "NVPTR_GATEWAY_HELPER=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	assert.True(t, instanceTiedToHost(context.Background(), cmd.Process.Pid, os.Getpid(), 5),
		"a launched child ties by descent exactly as pidDescendsFrom did")
	assert.False(t, instanceTiedToHost(context.Background(), cmd.Process.Pid, cmd.Process.Pid+1000, 5),
		"a host nobody descends from must not tie")
}

// The lifetime tie is not a Windows special case. Confirmed on macOS against
// the real app: the control runtime that spawns the serving instance detaches
// from the app host's tree there too (it re-parents to launchd, ppid 1), and
// it carries --die-with-pid with the host's pid exactly like its Windows twin.
// This recreates that shape portably: the marker helper is backgrounded by a
// shell that exits at once, so the helper re-parents away from the test and
// must tie only through the handshake.
func TestInstanceTiedToHost_HandshakeTiesWithoutAncestryOnEveryOS(t *testing.T) {
	hostPID := os.Getpid()
	out, err := exec.Command("/bin/sh", "-c",
		fmt.Sprintf("NVPTR_GATEWAY_HELPER=1 %q -test.run=TestHelperHoldMarkerProcess dummy --die-with-pid %d >/dev/null 2>&1 & echo $!",
			os.Args[0], hostPID)).Output()
	require.NoError(t, err)
	orphan, conv := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, conv, "the shell must report the backgrounded helper's pid")
	require.NotZero(t, orphan)
	t.Cleanup(func() { _ = syscall.Kill(orphan, syscall.SIGKILL) })

	assert.True(t, instanceTiedToHost(context.Background(), orphan, hostPID, 5),
		"a detached process naming the host in --die-with-pid ties on any OS, not only Windows")
	assert.False(t, instanceTiedToHost(context.Background(), orphan, hostPID+1, 5),
		"a different host pid is still no tie")
}
