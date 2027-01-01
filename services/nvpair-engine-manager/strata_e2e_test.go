// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStrataFakeEngine_LifecycleOverStdio drives the real engine-manager
// binary against the real strata manifest (paths rewritten to a fake
// `strata` CLI, port auto-assigned) and the fake CLI's detached server:
// detect, start with the readiness probe, a download while stopped,
// model listing from run configs, a model switch through launch_model's
// family split, and a stop through the CLI. It is the cross-process
// stand-in for a live Strata; no engine download or network is needed.
func TestStrataFakeEngine_LifecycleOverStdio(t *testing.T) {
	// The lifecycle is driven through the bundled manifest's entry for this host,
	// and Strata ships Apple Silicon macOS and AMD64 Windows: where it ships for
	// neither, the manager has no strata platform to install or drive, so there
	// is no engine here to run the lifecycle through and the test skips.
	bundledHostPlatform(t, "strata")

	cfg := t.TempDir()
	home := t.TempDir()
	// The manager resolves its per-user manifest-override directory from the
	// platform's app-data base - %LOCALAPPDATA% on Windows, $XDG_CONFIG_HOME on
	// Linux, and $HOME/Library/Application Support on macOS - so this test's
	// environment has to be set before that path is worked out. Writing the
	// override anywhere else is not a failure the manager reports: it simply
	// keeps the bundled manifest, which addresses a real Strata install on the
	// machine, and the test then drives that instead of the fake.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("APPDATA", cfg)
	t.Setenv("LOCALAPPDATA", cfg)
	manifestDir, _ := userPaths()
	require.NotEmpty(t, manifestDir, "this platform has no per-user manifest directory to override")
	writeStrataE2EManifest(t, manifestDir)
	// A run config whose weights were deleted: Strata still lists the id, and
	// says in the same row that the files are not there.
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".fake-strata"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(home, ".fake-strata", "models.json"),
		[]byte(`[{"name":"stale-gone-q8_0","status":"missing"}]`),
		0o644,
	))

	cmd := exec.Command(managerBin)
	// What the fake claims this machine can run. It is deliberately not the
	// pair the bundled manifest pins, so the served model below says which of
	// the two the engine actually started on.
	cmd.Env = overrideEnv(map[string]string{
		"FAKE_STRATA_PLAN_FAMILY": "inkling-2-mini",
		"FAKE_STRATA_PLAN_MODEL":  "GSQ-RCO-IQ3_S",
	})
	// Whatever the test does, a stray fake server from a failed step is
	// stopped through the same CLI the manifest uses.
	t.Cleanup(func() {
		stop := exec.Command(fakeStrataBin, "launch", "--stop")
		stop.Env = append(os.Environ(), "HOME="+home)
		_ = stop.Run()
	})
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	frames := make(chan frame, 128)
	go readFrames(t, stdout, frames)
	waitNotify(t, frames, "engine:ready", 5*time.Second)

	nextID := 1
	sendAction := func(action string, params map[string]any) string {
		t.Helper()
		p := map[string]any{"engine": "strata", "action": action}
		if params != nil {
			p["params"] = params
		}
		id := nextID
		nextID++
		send(t, stdin, id, "engine:action", p)
		return string(waitResult(t, frames, itoa(id), 20*time.Second))
	}
	actionEventuallyContains := func(action string, params map[string]any, want string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		var last string
		for time.Now().Before(deadline) {
			last = sendAction(action, params)
			if strings.Contains(last, want) {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("action %q never reported %q; last result: %s", action, want, last)
	}

	send(t, stdin, nextID, "engine:get-installed", nil)
	installed := string(waitResult(t, frames, itoa(nextID), 5*time.Second))
	nextID++
	require.Contains(t, installed, `"strata"`, "the fake strata CLI was not detected")

	// A download runs with no engine up; the fake records it as an
	// installed run config, visible to list_models.
	sendAction("pull_model", map[string]any{"model": "unsloth/Q8_0"})
	actionEventuallyContains("list_models", nil, "unsloth-q8_0")

	// Start: the manifest's launch argv brings the fake server up detached,
	// and readiness is its /health endpoint.
	id := nextID
	nextID++
	send(t, stdin, id, "engine:start", map[string]any{"engine": "strata"})
	require.Contains(t, string(waitResult(t, frames, itoa(id), 30*time.Second)),
		`"running":true`, "start did not reach a ready strata server")

	// Nobody chose a model, so the start is on the one the engine says fits this
	// machine, not on the pair the manifest pins: the manifest's model is sized
	// for no machine in particular, and on a small one it is a download of tens
	// of gigabytes rather than a start.
	require.Contains(t, sendAction("loaded_models", nil), "inkling-2-mini-gsq-rco-iq3_s",
		"a first start did not take the model the engine picked for this computer")

	// PAIR's inventory names only the models the engine vouches for. The stale
	// run config stays on disk, so a request routed to it would re-download
	// weights instead of serving them.
	modelsID := nextID
	nextID++
	send(t, stdin, modelsID, "engine:models", nil)
	inventory := string(waitResult(t, frames, itoa(modelsID), 20*time.Second))
	require.Contains(t, inventory, "unsloth-q8_0",
		"a model the engine reports present is missing from the inventory")
	require.NotContains(t, inventory, "stale-gone-q8_0",
		"a model the engine reports incomplete is offered as downloadable")

	// engine:action stays the engine's own bytes: anything reading the raw
	// command result sees what the CLI said, filtered or not.
	require.Contains(t, sendAction("list_models", nil), "stale-gone-q8_0",
		"engine:action must not quietly become a filtered view")

	// A model switch writes both halves of the family/quant id into the
	// saved launch text and restarts on them.
	sendAction("load_model", map[string]any{"model": "coder/IQ1_M"})
	actionEventuallyContains("loaded_models", nil, "coder-iq1_m")

	// Stopping and starting again keeps what the person loaded. Re-asking the
	// engine here would silently move their engine to another model.
	id = nextID
	nextID++
	send(t, stdin, id, "engine:stop", map[string]any{"engine": "strata"})
	require.Contains(t, string(waitResult(t, frames, itoa(id), 30*time.Second)), `"running":false`)
	id = nextID
	nextID++
	send(t, stdin, id, "engine:start", map[string]any{"engine": "strata"})
	require.Contains(t, string(waitResult(t, frames, itoa(id), 30*time.Second)), `"running":true`)
	actionEventuallyContains("loaded_models", nil, "coder-iq1_m")

	// A second instance the person started themselves, on its own preset and
	// port. `strata launch --stop` with no preset stops every launch on the
	// machine, so this is the difference between stopping PAIR's Strata and
	// stopping whatever Strata was up.
	foreignPort := reservePort(t)
	foreign := exec.Command(fakeStrataBin, "launch", "--save-preset", "my-work",
		"--family", "gyro", "--model", "fp8", "--port", itoa(foreignPort))
	foreign.Env = append(os.Environ(), "HOME="+home)
	require.NoError(t, foreign.Run(), "the second launch did not come up")
	require.Eventually(t, func() bool { return serving(foreignPort) }, 15*time.Second, 250*time.Millisecond,
		"the second launch never served on port %d", foreignPort)

	id = nextID
	nextID++
	send(t, stdin, id, "engine:stop", map[string]any{"engine": "strata"})
	require.Contains(t, string(waitResult(t, frames, itoa(id), 30*time.Second)),
		`"running":false`, "stop through `strata launch --stop` did not take the server down")
	require.True(t, serving(foreignPort),
		"stopping PAIR's Strata also stopped a launch the person started themselves")

	send(t, stdin, nextID, "shutdown", nil)
	waitResult(t, frames, itoa(nextID), 5*time.Second)
}

// TestStrataGatewayAdoption_RoutesAdoptedInstanceThroughTheHostPort is the
// cross-process proof of GUI adoption: an instance nobody started through
// PAIR serves on its own random port behind a key PAIR never sees, and the
// fake desktop app host answers a keyless gateway that forwards to it. PAIR
// must discover that host by its argv marker, tie the instance to it through
// the process tree, prove the port with the manifest probe, and publish the
// gateway as the engine's port — while a keyed gateway, an instance the host
// did not launch, and a quit app each keep the plain engine port. A person
// reloading the model through the app expects the instance to come back on
// the very port already being probed, and must be re-routed through the
// gateway just like a first adoption. Like the lifecycle suite it drives the
// real manager binary over stdio, so adoption, discovery and snapshots run
// exactly as they do under the broker.
func TestStrataGatewayAdoption_RoutesAdoptedInstanceThroughTheHostPort(t *testing.T) {
	bundledHostPlatform(t, "strata")

	cfg := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("APPDATA", cfg)
	t.Setenv("LOCALAPPDATA", cfg)
	manifestDir, _ := userPaths()
	require.NotEmpty(t, manifestDir, "this platform has no per-user manifest directory to override")

	// A marker only the fake host carries, so a real Strata app running on
	// the test machine can never satisfy this manifest, and the fake host's
	// argv is what findAppHostPID matches.
	const marker = "fake-strata-gui-host.mjs"
	scriptPath := filepath.Join(home, "FakeStrata.app", "Contents", "Resources", "host", "server", marker)
	writeStrataGatewayE2EManifest(t, manifestDir, marker, home)

	cmd := exec.Command(managerBin)
	cmd.Env = overrideEnv(nil)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	frames := make(chan frame, 128)
	go readFrames(t, stdout, frames)
	waitNotify(t, frames, "engine:ready", 5*time.Second)

	t.Cleanup(func() {
		stop := exec.Command(fakeStrataBin, "launch", "--stop")
		stop.Env = append(os.Environ(), "HOME="+home)
		_ = stop.Run()
	})

	// The Eventually conditions poll from their own goroutine, so ids come
	// from an atomic counter and nothing in them calls t.Fatal.
	var nextID atomic.Int32
	request := func(method string, params any) (result json.RawMessage, replyError string, ok bool) {
		id := int(nextID.Add(1))
		msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
		if params != nil {
			msg["params"] = params
		}
		data, err := json.Marshal(msg)
		if err != nil {
			return nil, "", false
		}
		if _, err := stdin.Write(append(data, '\n')); err != nil {
			return nil, "", false
		}
		deadline := time.After(8 * time.Second)
		for {
			select {
			case f := <-frames:
				if string(f.ID) != itoa(id) {
					continue
				}
				if len(f.Error) > 0 && string(f.Error) != "null" {
					return nil, string(f.Error), true
				}
				return f.Result, "", true
			case <-deadline:
				return nil, "", false
			}
		}
	}
	pollStatus := func() (port int, running bool, ok bool) {
		res, _, ok := request("engine:status", map[string]any{"engine": "strata"})
		if !ok {
			return 0, false, false
		}
		var s struct {
			Port    int  `json:"port"`
			Running bool `json:"running"`
		}
		if json.Unmarshal(res, &s) != nil {
			return 0, false, false
		}
		return s.Port, s.Running, true
	}
	// awaitStatus polls until the engine reports running on wantPort. The
	// poll runs on the calling goroutine so a failure names the port it last
	// actually saw — testify formats failure messages with values captured
	// when the wait starts, which would be zeros here.
	awaitStatus := func(tb *testing.T, wantPort int, note string) {
		tb.Helper()
		var port int
		var running bool
		var ok bool
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			port, running, ok = pollStatus()
			if ok && running && port == wantPort {
				return
			}
			time.Sleep(time.Second)
		}
		tb.Fatalf("%s: want running engine on port %d, last saw port %d running %v (reply ok=%v)",
			note, wantPort, port, running, ok)
	}

	// startHost runs the fake desktop app. It returns once the host has
	// announced its gateway port; a positive servePort makes the host also
	// launch its own keyed instance on that port, detached so this host pid
	// is the instance's parent chain.
	startHost := func(tb *testing.T, servePort int, extra ...string) (*exec.Cmd, int) {
		tb.Helper()
		args := append([]string{"host", "--script", scriptPath, "--save-preset", "gui"}, extra...)
		if servePort > 0 {
			args = append(args, "--serve-port", strconv.Itoa(servePort))
		}
		hostCmd := exec.Command(fakeStrataBin, args...)
		hostCmd.Env = append(os.Environ(), "HOME="+home)
		pipe, err := hostCmd.StdoutPipe()
		require.NoError(tb, err)
		require.NoError(tb, hostCmd.Start())
		tb.Cleanup(func() {
			_ = hostCmd.Process.Kill()
			_ = hostCmd.Wait()
		})
		announced := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(pipe)
			if sc.Scan() {
				announced <- sc.Text()
			} else {
				announced <- ""
			}
		}()
		var line string
		select {
		case line = <-announced:
		case <-time.After(10 * time.Second):
			tb.Fatal("the fake host never announced GATEWAY <port>")
		}
		var gatewayPort int
		n, err := fmt.Sscanf(line, "GATEWAY %d", &gatewayPort)
		require.Equal(tb, 1, n, "unexpected host announcement %q", line)
		return hostCmd, gatewayPort
	}
	launchInstance := func(tb *testing.T, port int, preset string) {
		tb.Helper()
		run := exec.Command(fakeStrataBin, "launch", "--save-preset", preset,
			"--family", "gui", "--model", "adopted", "--port", strconv.Itoa(port))
		run.Env = append(os.Environ(), "HOME="+home)
		require.NoError(tb, run.Run())
		require.Eventually(tb, func() bool { return serving(port) }, 15*time.Second, 250*time.Millisecond,
			"the launch never served on port %d", port)
	}
	stopAll := func(tb *testing.T) {
		tb.Helper()
		stop := exec.Command(fakeStrataBin, "launch", "--stop")
		stop.Env = append(os.Environ(), "HOME="+home)
		_ = stop.Run()
	}

	t.Run("gui adoption publishes the gateway port", func(t *testing.T) {
		bound := reservePort(t)
		const advertised = "gateway-forwarded-q1_0"
		hostCmd, gatewayPort := startHost(t, bound, "--family", "gui", "--model", "adopted", "--advertise", advertised)
		t.Cleanup(func() { stopAll(t) })

		awaitStatus(t, gatewayPort, "a GUI-adopted instance was never published on the app gateway port")

		// engine:action keeps talking to the instance itself, and the instance
		// keeps refusing it: the gateway never leaks into engine actions.
		_, errText, ok := request("engine:action", map[string]any{"engine": "strata", "action": "loaded_models"})
		require.True(t, ok, "engine:action never answered")
		require.Contains(t, errText, "HTTP 401",
			"engine actions must still reach the keyed instance port, not the gateway")

		// The inventory still names the model: the refused query falls back to
		// the ready record matched on the engine's own port. If the fallback
		// had followed the published (gateway) port, no record would match it,
		// and if it had asked the gateway, the forwarded id would show instead.
		res, _, ok := request("engine:models", nil)
		require.True(t, ok, "engine:models never answered")
		var models ModelsResult
		require.NoError(t, json.Unmarshal(res, &models))
		require.Contains(t, models.LoadedByEngine["strata"], "gui-adopted",
			"a keyed GUI instance's model was not recovered from its ready record")
		require.NotContains(t, string(res), advertised,
			"the gateway's forwarding answer must never be reported as the engine's own")
		require.NoError(t, hostCmd.Process.Kill())
		stopAll(t)
	})

	t.Run("keyed gateway is refused", func(t *testing.T) {
		// A person who set a Serving-page key gets exactly the pre-gateway
		// behaviour back: the refusal is a reason not to reroute, never a
		// licence to guess.
		bound := reservePort(t)
		_, gatewayPort := startHost(t, bound, "--family", "gui", "--model", "adopted", "--key", "persons-serving-key")
		t.Cleanup(func() { stopAll(t) })

		awaitStatus(t, bound, "a keyed gateway must not be adopted; the instance should stay published on its own port")
		require.NotEqual(t, gatewayPort, bound)
	})

	t.Run("instance not spawned by the host keeps the engine port", func(t *testing.T) {
		// The app is up and its gateway answers, but this instance came from
		// a terminal — the app's gateway forwards to nothing it owns, so
		// rerouting would send inference into a listener that ignores the
		// instance. The parent-chain tie is what refuses.
		bound := reservePort(t)
		_, gatewayPort := startHost(t, 0, "--advertise", "idle-app-gateway-q1_0")
		t.Cleanup(func() { stopAll(t) })
		launchInstance(t, bound, "terminal-started")

		awaitStatus(t, bound, "an instance the host did not launch must stay on its own port")
		require.NotEqual(t, gatewayPort, bound)
	})

	t.Run("killing the host reverts the port", func(t *testing.T) {
		bound := reservePort(t)
		hostCmd, gatewayPort := startHost(t, bound, "--family", "gui", "--model", "adopted", "--advertise", "gateway-forwarded-q1_0")
		t.Cleanup(func() { stopAll(t) })

		awaitStatus(t, gatewayPort, "the gateway was never adopted before the kill")

		require.NoError(t, hostCmd.Process.Kill())
		_ = hostCmd.Wait()

		awaitStatus(t, bound, "quitting the app must move the published port back to the engine port")
		require.True(t, serving(bound), "the instance outlives its app and must still be reported serving")
	})

	t.Run("an app reload on the probed port re-routes through the gateway", func(t *testing.T) {
		// The live failure this reproduces: the person unloads the model and
		// immediately reloads it. The returning instance listens on the very
		// port the manager probes, so the manager re-adopts it by probe rather
		// than through a ready-record scan — and it must still find the app's
		// gateway again, because the returning instance keeps a key PAIR
		// never sees.
		bound := reservePort(t)
		hostCmd, gatewayPort := startHost(t, bound, "--family", "gui", "--model", "adopted", "--advertise", "gateway-forwarded-q1_0")
		t.Cleanup(func() { stopAll(t) })

		awaitStatus(t, gatewayPort, "the gateway was never adopted before the reload")

		// Unload: only the instance stops; the app stays open and its gateway
		// keeps answering. The manager must first see the engine stopped —
		// that observed stop is what makes the reload a fresh adoption.
		stop := exec.Command(fakeStrataBin, "launch", "--stop", "--preset", "gui")
		stop.Env = append(os.Environ(), "HOME="+home)
		require.NoError(t, stop.Run())
		stoppedDeadline := time.Now().Add(60 * time.Second)
		for {
			_, running, ok := pollStatus()
			if ok && !running {
				break
			}
			if time.Now().After(stoppedDeadline) {
				t.Fatal("the unload was never reported as a stopped engine")
			}
			time.Sleep(time.Second)
		}

		// Reload: the same model on the same port, a new process carrying the
		// --die-with-pid flag the real control runtime decorates itself with.
		reloaded := exec.Command(fakeStrataBin, "serve",
			"--port", strconv.Itoa(bound), "--name", "gui-adopted", "--preset", "gui-reloaded",
			"--keyed", "--die-with-pid", strconv.Itoa(hostCmd.Process.Pid))
		reloaded.Env = append(os.Environ(), "HOME="+home)
		require.NoError(t, reloaded.Start())
		t.Cleanup(func() {
			_ = reloaded.Process.Kill()
			_ = reloaded.Wait()
		})
		require.Eventually(t, func() bool { return serving(bound) }, 15*time.Second, 250*time.Millisecond,
			"the reloaded instance never served on port %d", bound)

		awaitStatus(t, gatewayPort, "a reloaded instance was never routed back through the app gateway")
	})

	shutdownID := int(nextID.Add(1))
	send(t, stdin, shutdownID, "shutdown", nil)
	waitResult(t, frames, itoa(shutdownID), 5*time.Second)
}

// reservePort returns a loopback port nothing is holding: the manifest's fixed
// engine port is replaced by one of these so the suite cannot collide with an
// engine or a parallel test on the same machine.
func reservePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

// serving reports whether a Strata-shaped server answers its health endpoint.
func serving(port int) bool {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// writeStrataE2EManifest drops a rewritten copy of the bundled strata manifest
// into the user-manifest directory, where the registry lets it override the
// bundled one by name. The copy keeps every lifecycle field the bundled
// manifest declares and changes where the engine lives: one platform entry for
// the host running the test, addressed only at the fake CLI, with the fixed
// engine port 17832 replaced by a free loopback port this test just reserved and
// both state-file probes pinned empty. The port stays a real fixed port because
// launch settings (model switches) validate and persist it; only process-mode
// fake engines use the port 0 auto-assign path.
func writeStrataE2EManifest(t *testing.T, dir string) {
	t.Helper()
	port := reservePort(t)
	raw, err := bundledManifests.ReadFile("manifests/strata.json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc), "the bundled strata manifest is not valid JSON")

	// Replace the whole platform map with the one entry the host this test runs
	// on would select, addressed only at the fake CLI. Editing the bundled map
	// in place instead would let a real Strata install on the test machine
	// satisfy a detect path and then be driven by the test.
	host := runtime.GOOS + "/" + runtime.GOARCH
	pinned := map[string]any{
		"detect":  []any{fakeStrataBin},
		"runtime": map[string]any{"cli": fakeStrataBin, "port": float64(port)},
	}
	// The ready-file port probe belongs to the machine, not the scenario: a
	// real Strata instance's ready file would nominate its port and this
	// test's engine would adopt it. The double-serve markers are the same
	// story in reverse - the fake owns only the reserved port above, so both
	// file probes are pinned empty rather than deleted.
	pinnedRuntime := pinned["runtime"].(map[string]any)
	pinnedRuntime["adopt_port_files"] = map[string]any{"globs": []any{}}
	// The served-model records read the same list of files for a different
	// answer, so they are pinned empty too: a real instance's record would
	// otherwise be reported as this test engine's loaded model.
	pinnedRuntime["block_start_files"] = map[string]any{"globs": []any{}}
	pinnedRuntime["loaded_model_files"] = map[string]any{"globs": []any{}}
	doc["platforms"] = map[string]any{host: pinned}

	// Shared defaults still merge into every platform block, so the top-level
	// paths must move to the fake too or a platform that omits a key inherits
	// the developer's own install.
	for _, key := range []string{"detect", "runtime"} {
		if _, ok := doc[key]; !ok {
			continue
		}
		if _, isList := doc[key].([]any); isList {
			doc[key] = []any{fakeStrataBin}
			continue
		}
		if shared, isObj := doc[key].(map[string]any); isObj {
			shared["cli"] = fakeStrataBin
			shared["adopt_port_files"] = map[string]any{"globs": []any{}}
			shared["block_start_files"] = map[string]any{"globs": []any{}}
			shared["loaded_model_files"] = map[string]any{"globs": []any{}}
			// The stock port only ever appears in a fixed-port launch; the
			// reserved loopback port keeps this off any real engine's listener.
			shared["port"] = float64(port)
		}
	}

	edited, err := json.Marshal(doc)
	require.NoError(t, err, "rewriting the test manifest")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "strata.json"), edited, 0o644))
}

// writeStrataGatewayE2EManifest writes the gateway-adoption scenario's copy
// of the bundled strata manifest. Unlike the lifecycle copy, this one must
// actually enable adoption: it points adopt_port_files and
// loaded_model_files at the fake's ready records under the test HOME, gives
// the runtime the readiness identity probe adoption validation requires, and
// declares the fake host's argv marker and gateway probe as app_host. Every
// path is pinned under the test's HOME, so a real Strata install on the
// machine contributes nothing to the scenario.
func writeStrataGatewayE2EManifest(t *testing.T, dir, marker, home string) {
	t.Helper()
	enginePort := reservePort(t)
	raw, err := bundledManifests.ReadFile("manifests/strata.json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc), "the bundled strata manifest is not valid JSON")

	identity := map[string]any{"field": "service", "value": "strata"}
	healthSpec := map[string]any{"http": "http://127.0.0.1:{port}/health", "status": 200, "json_match": identity}
	readySpec := map[string]any{"http": "http://127.0.0.1:{port}/health", "status": 200, "timeout_s": 60, "json_match": identity}
	globs := []any{filepath.Join(home, ".fake-strata", "ready-*.json")}
	runtimeBlock := map[string]any{
		"cli":                fakeStrataBin,
		"port":               enginePort,
		"ready":              readySpec,
		"health":             healthSpec,
		"adopt_port_files":   map[string]any{"globs": globs, "port_field": "bound_port"},
		"loaded_model_files": map[string]any{"globs": globs, "port_field": "bound_port", "field": "model_id"},
		"block_start_files":  map[string]any{"globs": []any{}},
		"app_host": map[string]any{
			"argv_marker": marker,
			"probe": map[string]any{
				"http": "http://127.0.0.1:{port}/v1/models", "status": 200,
				"json_match": map[string]any{"field": "object", "value": "list"},
			},
		},
	}
	host := runtime.GOOS + "/" + runtime.GOARCH
	doc["platforms"] = map[string]any{host: map[string]any{
		"detect":  []any{fakeStrataBin},
		"runtime": runtimeBlock,
	}}
	// Shared defaults merge into every platform block, so they carry the same
	// fake paths — otherwise a real instance's records merge in and the test
	// would adopt the developer's own Strata.
	doc["detect"] = []any{fakeStrataBin}
	doc["runtime"] = runtimeBlock

	edited, err := json.Marshal(doc)
	require.NoError(t, err, "rewriting the gateway test manifest")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "strata.json"), edited, 0o644))
}

func itoa(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}
