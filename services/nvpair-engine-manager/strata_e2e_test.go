// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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

func itoa(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}
