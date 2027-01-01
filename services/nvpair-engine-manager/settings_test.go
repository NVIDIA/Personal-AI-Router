// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	settings "nvpair-shared/enginesettings"
)

// graftPlatform points the fake engine at a bundled platform's runtime.
//
// Both fields move together: a runtime referencing {models_dir} — llama.cpp's
// LLAMA_CACHE does — needs the store that goes with it, and an unset models_dir
// is deliberately not published as a placeholder, so grafting the runtime alone
// leaves a launch that cannot resolve.
func graftPlatform(t *testing.T, e *Executor, platform Platform) {
	t.Helper()
	state := settingsState(t, e)
	state.plat.Runtime = platform.Runtime
	state.modelsDir = expandPath(platform.ModelsDir)
}

func settingsExecutor(t *testing.T, command bool) *Executor {
	t.Helper()
	m := testEngineManifest(fakeEngineBin)
	key := runtime.GOOS + "/" + runtime.GOARCH
	p := m.Platforms[key]
	port, err := freePort()
	require.NoError(t, err)
	p.Runtime.Port = port
	p.Runtime.Args = []string{"serve"}
	p.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{"serve"}, Controls: []LaunchControl{{Value: "{server.host}:{server.port}", Env: []string{"OLLAMA_HOST"}}, {Value: "{cors.origins}", Env: []string{"OLLAMA_ORIGINS"}}}}
	if command {
		p.Runtime.Mode = "command"
		p.Runtime.CLI = fakeEngineBin
		p.Runtime.Start = [][]string{{"{cli}", "server", "start", "--port", "{port}", "--bind", "{host}"}}
		p.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{"server", "start"}, Controls: []LaunchControl{{Value: "{server.port}", Flags: []string{"--port", "-p"}}, {Value: "{server.host}", Flags: []string{"--bind"}, Env: []string{"LMS_SERVER_HOST"}}, {Value: "{cors.enabled}", Implicit: implicitLaunchValue("true"), Flags: []string{"--cors"}}}}
	}
	m.Platforms[key] = p
	e := newTestExecutor(t, m)
	e.overrideDir = t.TempDir()
	_, err = e.Detect("fake")
	require.NoError(t, err)
	t.Cleanup(func() { _ = e.Stop("fake") })
	return e
}

func settingsRequest(t *testing.T, e *Executor) settings.Request {
	t.Helper()
	s, err := e.LaunchSettings("fake")
	require.NoError(t, err)
	return settings.Request{Engine: "fake", Settings: settings.Config{ServerPort: s.ServerPort, ProxyPort: 54301, LaunchText: s.LaunchText}}
}

// eachEngineMode runs test against both Runtime.Mode lifecycles: "process",
// where this service spawns the engine and its managed controls bind to
// environment variables, and "command", where a control CLI brings the engine
// up and the same controls bind to flags. The launch settings path must behave
// identically either way, so every mode-independent test here runs twice.
func eachEngineMode(t *testing.T, test func(*testing.T, *Executor)) {
	t.Helper()
	t.Run("process mode", func(t *testing.T) { test(t, settingsExecutor(t, false)) })
	t.Run("command mode", func(t *testing.T) { test(t, settingsExecutor(t, true)) })
}

func previewSettings(t *testing.T, e *Executor, request settings.Request) settings.Preview {
	t.Helper()
	preview, err := e.PreviewLaunch(request)
	require.NoError(t, err, "PreviewLaunch")
	return preview
}

func settingsState(t *testing.T, e *Executor) *engineState {
	t.Helper()
	state, err := e.state("fake")
	require.NoError(t, err)
	return state
}

func assertNoSettingsOverride(t *testing.T, e *Executor) {
	t.Helper()
	entries, err := os.ReadDir(e.overrideDir)
	require.NoError(t, err)
	require.Empty(t, entries, "rejected operation wrote configuration")
}

func TestSettingsPreview_PreservesLiteralArguments(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		request := settingsRequest(t, e)
		request.Settings.LaunchText += ` --parallel 3 "two words" "" "{port}" "$HOME"`
		preview := previewSettings(t, e, request)
		require.Empty(t, preview.Errors, "valid preview (%v)", preview)
		require.Nil(t, preview.Conflict, "valid preview (%v)", preview)
		require.Equal(t, []string{"--parallel", "3", "two words", "", "{port}", "$HOME"}, preview.Args, "literal args")
		assertNoSettingsOverride(t, e)
	})
}

func TestSettingsPreview_ReportsPortConflict(t *testing.T) {
	test := func(name, resolution string) {
		t.Run(name, func(t *testing.T) {
			eachEngineMode(t, func(t *testing.T, e *Executor) {
				request := settingsRequest(t, e)
				launchPort := request.Settings.ServerPort
				request.Settings.ServerPort++
				request.Resolution = resolution
				preview := previewSettings(t, e, request)
				require.Empty(t, preview.Errors, "unexpected errors")
				if resolution == "" {
					require.NotNil(t, preview.Conflict, "missing port conflict (%v)", preview)
					require.Equal(t, request.Settings.ServerPort, preview.Conflict.ServerPort, "missing port conflict (%v)", preview)
					require.Equal(t, launchPort, preview.Conflict.LaunchPort, "missing port conflict (%v)", preview)
					return
				}
				want := request.Settings.ServerPort
				if resolution == "launch" {
					want = launchPort
				}
				require.Nil(t, preview.Conflict, "resolution (%v, %v, %v)", resolution, preview, want)
				require.Equal(t, want, preview.Settings.ServerPort, "resolution (%v, %v)", resolution, preview)
			})
		})
	}
	test("requires explicit resolution", "")
	test("uses server field", "server")
	test("uses launch port", "launch")
}

func TestSettingsPreview_ChecksOnlyDeclaredControls(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		test := func(name, suffix string) {
			t.Run(name, func(t *testing.T) {
				p := settingsRequest(t, e)
				p.Settings.LaunchText += suffix
				require.NotEmpty(t, previewSettings(t, e, p).Errors["launchText"], "invalid launch syntax accepted")
			})
		}
		test("shell pipe", " | other")
		test("shell conjunction", " && other")
		policy := settingsState(t, e).plat.Runtime.EditableLaunch
		if policy.Controls[0].Value == "{server.port}" {
			test("external bind", " --bind 0.0.0.0")
			test("zero port", " --port 0")
			test("external bind after terminator", " -- --bind 0.0.0.0")
		} else {
			p := settingsRequest(t, e)
			p.Settings.LaunchText = "OLLAMA_HOST=0.0.0.0:12345"
			require.NotEqual(t, "", previewSettings(t, e, p).Errors["launchText"], "accepted invalid managed host")
		}
		assertNoSettingsOverride(t, e)
	})
}

func TestSettings_DoesNotGuessNetworkOptionSemantics(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		p := settingsRequest(t, e)
		want := []string{"--bind-address", "0.0.0.0", "--set", "host=0.0.0.0", "--set=port=22", "--set=--bind=0.0.0.0", "--hostname=anything", "--listen=anything"}
		text, err := formatLaunchText(want)
		require.NoError(t, err)
		p.Settings.LaunchText += " " + text
		result := previewSettings(t, e, p)
		require.Empty(t, result.Errors, "opaque options changed or rejected (%v)", result)
		require.Equal(t, want, result.Args, "opaque options changed or rejected (%v)", result)
	})
}

func TestSettingsPreview_AcceptsUnrelatedOptions(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		request := settingsRequest(t, e)
		want := []string{"--transport", "grpc", "-v", "--max-tokens", "not-a-number",
			"--future-engine-option", "unknown-value", "-batch", "-ctx-size", "4096",
			"--config", "custom.json", "--config-file=custom.json", "--api-key", "test-value",
			"--token=test-value", "--password=test-value", "--secret=test-value",
			"--set=transport=grpc", "--label=host", "--set=api-key=test-value", "--set=token=test-value"}
		text, err := formatLaunchText(want)
		require.NoError(t, err)
		request.Settings.LaunchText += " " + text
		preview := previewSettings(t, e, request)
		require.Empty(t, preview.Errors, "safe options rejected (%v)", preview)
		require.Nil(t, preview.Conflict, "safe options rejected (%v)", preview)
		require.Equal(t, want, preview.Args, "args")
	})
}

func TestSettingsArguments_DoNotIncludeExecutableOrSubcommand(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		p := settingsRequest(t, e)
		require.NotContains(t, p.Settings.LaunchText, fakeEngineBin, "manifest command leaked into editor")
		require.NotContains(t, p.Settings.LaunchText, "server start", "manifest command leaked into editor")
		require.NotContains(t, p.Settings.LaunchText, "serve", "manifest command leaked into editor")
		p.Settings.LaunchText = "different serve"
		result := previewSettings(t, e, p)
		require.Empty(t, result.Errors, "positional arguments rejected (%v)", result)
		st := settingsState(t, e)
		rt := st.plat.Runtime
		rt.LaunchArgs = result.Args
		rt.LaunchEnv = result.Env
		launch, err := launchForState(st, p.Settings.ServerPort, false)
		require.NoError(t, err)
		actual, err := applyLiteralLaunch(rt, launch, map[string]string{"host": "127.0.0.1", "port": fmt.Sprint(p.Settings.ServerPort)}, false)
		require.NoError(t, err, "apply literal launch")
		fixed := rt.EditableLaunch.FixedArgs
		require.Equal(t, fakeEngineBin, actual.Bin, "arguments changed the executable")
		require.GreaterOrEqual(t, len(actual.Args), len(fixed), "fixed arguments missing")
		assert.Equal(t, fixed, actual.Args[:len(fixed)], "subcommand changed")
		require.GreaterOrEqual(t, len(actual.Args), len(result.Args), "user arguments missing")
		assert.Equal(t, result.Args, actual.Args[len(actual.Args)-len(result.Args):], "user arguments changed")
	})
}

// TestApplyLiteralLaunchHonorsLanBindOptIn: the engine:start gate and the
// launch path must agree. With the node setting off, a non-loopback bind
// that passed the gate is impossible — and the launch still refuses it.
// With the setting on, the gate's decision travels through startOpts and
// the same launch resolves. An unparseable host fails either way.
func TestApplyLiteralLaunchHonorsLanBindOptIn(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		p := settingsRequest(t, e)
		st := settingsState(t, e)
		rt := st.plat.Runtime
		rt.LaunchArgs = []string{}
		rt.LaunchEnv = []string{}
		launch, err := launchForState(st, p.Settings.ServerPort, false)
		if err != nil {
			t.Fatal(err)
		}
		vars := map[string]string{"host": "192.168.1.5", "port": fmt.Sprint(p.Settings.ServerPort)}
		if _, err := applyLiteralLaunch(rt, launch, vars, false); err == nil || !strings.Contains(err.Error(), "configured engines must bind to loopback") {
			t.Fatalf("non-loopback host without opt-in: error %v, want loopback refusal", err)
		}
		resolved, err := applyLiteralLaunch(rt, launch, vars, true)
		if err != nil {
			t.Fatalf("non-loopback host with opt-in refused: %v", err)
		}
		text, err := resolved.text()
		if err != nil || !strings.Contains(text, "192.168.1.5") {
			t.Fatalf("opted-in launch lost the LAN bind: %q, %v", text, err)
		}
		if _, err := applyLiteralLaunch(rt, launch, map[string]string{"host": "not-an-ip", "port": fmt.Sprint(p.Settings.ServerPort)}, true); err == nil {
			t.Fatal("unparseable host must fail even with the opt-in")
		}

		// launchForState threads the same flag: a manifest bind off
		// loopback resolves only when the opt-in is carried.
		st.plat.Runtime.Bind = "192.168.1.5"
		if _, err := launchForState(st, p.Settings.ServerPort, false); err == nil {
			t.Fatal("manifest LAN bind without opt-in must fail")
		}
		if _, err := launchForState(st, p.Settings.ServerPort, true); err != nil {
			t.Fatalf("manifest LAN bind with opt-in refused: %v", err)
		}
	})
}

func TestSettings_MigratesFullCommandWithoutChangingArguments(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		p := settingsRequest(t, e)
		launch, err := launchForState(settingsState(t, e), p.Settings.ServerPort, false)
		require.NoError(t, err)
		p.Settings.LaunchText, err = launch.text()
		require.NoError(t, err)
		p.Settings.LaunchText += ` --future-option "two words"`
		p.Format = "pair-launch-v1"
		result := previewSettings(t, e, p)
		require.Empty(t, result.Errors, "migration changed arguments (%v)", result)
		require.Equal(t, []string{"--future-option", "two words"}, result.Args, "migration changed arguments (%v)", result)
		require.NotContains(t, result.Settings.LaunchText, fakeEngineBin, "migration changed arguments (%v)", result)
	})
}

func TestSettings_RestoresManagedDefaultsForEmptyArguments(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		p := settingsRequest(t, e)
		p.Settings.LaunchText = ""
		result := previewSettings(t, e, p)
		require.Empty(t, result.Errors, "empty arguments did not restore defaults (%v)", result)
		require.Empty(t, result.Args, "empty arguments did not restore defaults (%v)", result)
		require.Empty(t, result.Env, "empty arguments did not restore defaults (%v)", result)
		require.Equal(t, p.Settings.ServerPort, result.Settings.ServerPort, "empty arguments did not restore defaults (%v)", result)
	})
}

func readSettingsOverride(t *testing.T, e *Executor) Runtime {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.overrideDir, "fake.json"))
	require.NoError(t, err)
	var override struct {
		Platforms map[string]struct {
			Runtime Runtime `json:"runtime"`
		} `json:"platforms"`
	}
	require.NoError(t, json.Unmarshal(data, &override), "decode override")
	require.Contains(t, override.Platforms, runtime.GOOS+"/"+runtime.GOARCH, "host platform missing from override")
	return override.Platforms[runtime.GOOS+"/"+runtime.GOARCH].Runtime
}

// lifecycle is what applying settings should do to the engine process.
type lifecycle int

const (
	staysStopped lifecycle = iota
	preservesProcess
	restartsProcess
)

// Changing only the proxy port must preserve a running engine, while engine
// launch changes require a restart. Editing stopped engines must not start them.
func TestConfigureLaunch_AppliesSettingsForEachEngineLifecycleState(t *testing.T) {
	test := func(name string, want lifecycle, edit func(*testing.T, *settings.Request)) {
		t.Run(name, func(t *testing.T) {
			e := settingsExecutor(t, false)
			st := settingsState(t, e)
			startLog := filepath.Join(t.TempDir(), "starts.jsonl")
			st.plat.Runtime.Env["FAKE_START_LOG"] = startLog
			if want != staysStopped {
				require.NoError(t, e.Start(context.Background(), "fake"))
			}
			pid := func() int {
				st.mu.Lock()
				defer st.mu.Unlock()
				if st.proc == nil {
					return 0
				}
				return st.proc.cmd.Process.Pid
			}
			before := pid()
			request := settingsRequest(t, e)
			edit(t, &request)
			preview := previewSettings(t, e, request)
			require.Empty(t, preview.Errors, "preview (%v)", preview)
			require.Nil(t, preview.Conflict, "preview (%v)", preview)
			rebinds := 0
			result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: preview.Settings}, func() error { rebinds++; return nil })
			require.NoError(t, err)
			got := staysStopped
			if result.Running {
				got = preservesProcess
			}
			if pid() != before {
				got = restartsProcess
			}
			require.Equal(t, want, got, "result (%v, %v, %v)", result, before, rebinds)
			require.Equal(t, 1, rebinds, "result (%v, %v, %v)", result, before, rebinds)
			require.Equal(t, preview.Settings.ServerPort, result.ServerPort, "port")
			override := readSettingsOverride(t, e)
			require.NotNil(t, override.LaunchArgs, "persisted arguments")
			require.Equal(t, preview.Args, override.LaunchArgs, "persisted arguments")
			if want != staysStopped {
				data, err := os.ReadFile(startLog)
				require.NoError(t, err)
				launches := 1
				if want == restartsProcess {
					launches++
				}
				require.Equal(t, launches, bytes.Count(data, []byte("\n")), "launch count")
			} else {
				_, err := os.Stat(startLog)
				require.ErrorIs(t, err, os.ErrNotExist, "stopped engine launched")
			}
		})
	}
	test("no-op preserves process", preservesProcess, func(*testing.T, *settings.Request) {})
	test("proxy port preserves process", preservesProcess, func(t *testing.T, request *settings.Request) {
		request.Settings.ProxyPort++
	})
	test("literal arguments restart process", restartsProcess, func(t *testing.T, request *settings.Request) {
		request.Settings.LaunchText += ` --parallel 4 "{port}"`
	})
	test("server port restarts process", restartsProcess, func(t *testing.T, request *settings.Request) {
		port, err := freePort()
		require.NoError(t, err)
		request.Settings.ServerPort = port
		request.Resolution = "server"
	})
	test("stopped engine stays stopped", staysStopped, func(t *testing.T, request *settings.Request) {
		request.Settings.LaunchText += " --another-option"
	})
}

// A no-op Apply still persists an empty launch_env; log capture must survive.

func TestSettingsNoOpApply_KeepsEngineLogCapture(t *testing.T) {
	e := settingsExecutor(t, false)
	st := settingsState(t, e)
	require.NoError(t, e.Start(context.Background(), "fake"))
	require.NotEmpty(t, st.logs.snapshot(), "no engine output captured before Apply")
	request := settingsRequest(t, e)
	preview, err := e.PreviewLaunch(request)
	require.NoError(t, err, "preview (%v, %v)", preview, err)
	require.Empty(t, preview.Errors, "preview (%v, %v)", preview, err)
	_, err = e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: preview.Settings}, func() error { return nil })
	require.NoError(t, err)
	st.mu.Lock()
	persisted := st.plat.Runtime.LaunchEnv
	st.mu.Unlock()
	require.NotNil(t, persisted, "expected a no-op Apply to leave an empty launch_env")
	require.Empty(t, persisted, "expected a no-op Apply to leave an empty launch_env")
	require.NoError(t, e.Stop("fake"))
	before := len(st.logs.snapshot())
	require.NoError(t, e.Start(context.Background(), "fake"))
	require.NotEqual(t, before, len(st.logs.snapshot()), "engine log capture stopped after a no-op Apply persisted an empty launch_env")
}

func TestSettingsEarlyLaunchFailure_RetainsDesiredOptions(t *testing.T) {
	e := settingsExecutor(t, false)
	require.NoError(t, e.Start(context.Background(), "fake"))
	p := settingsRequest(t, e)
	p.Settings.LaunchText += " --fail-launch private-value"
	started := time.Now()
	result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: p.Settings}, func() error { return nil })
	require.Error(t, err, "early failure misreported (%v, %v)", result, err)
	require.False(t, result.Running, "early failure misreported (%v, %v)", result, err)
	require.ErrorContains(t, err, "exited before readiness", "early failure misreported (%v)", result)
	require.LessOrEqual(t, time.Since(started), 5*time.Second, "early exit waited through readiness timeout")
	require.Contains(t, result.LaunchText, "--fail-launch", "failed desired arguments lost")
	require.ErrorContains(t, err, "invalid launch", "vendor echo escaped into error")
	require.NotContains(t, err.Error(), "private-value", "vendor echo escaped into error")
	errors := e.Errors()
	require.False(t, hasErr(errors, startFailedID("fake")), "settings failure was also reported through the global dialog (%v)", errors)
	require.False(t, hasErr(errors, exitedID("fake")), "settings failure was also reported through the global dialog (%v)", errors)
}

func TestEarlyExit_HasOneStartError(t *testing.T) {
	e := settingsExecutor(t, false)
	p := settingsRequest(t, e)
	p.Settings.LaunchText += " --fail-launch"
	_, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: p.Settings}, func() error { return nil })
	require.NoError(t, err)
	require.Error(t, e.Start(context.Background(), "fake"), "expected failed start")
	errors := e.Errors()
	require.Len(t, errors, 1, "expected one start failure")
	require.True(t, hasErr(errors, startFailedID("fake")), "expected one start failure (%v)", errors)
	require.False(t, hasErr(errors, exitedID("fake")), "expected one start failure (%v)", errors)
}

func TestSettings_ValidatesAndNormalizesCORSOrigins(t *testing.T) {
	preview := func(t *testing.T, origins string) (*Executor, settings.Preview) {
		t.Helper()
		e := settingsExecutor(t, false)
		request := settingsRequest(t, e)
		request.Settings.LaunchText = `OLLAMA_ORIGINS="` + origins + `" ` + request.Settings.LaunchText
		return e, previewSettings(t, e, request)
	}
	accept := func(name, origins string) {
		t.Run(name, func(t *testing.T) {
			e, result := preview(t, origins)
			require.Empty(t, result.Errors, "valid origins rejected")
			env, err := literalEnvironment(result.Env)
			require.NoError(t, err)
			require.Contains(t, env, "OLLAMA_ORIGINS")
			assert.Equal(t, origins, env["OLLAMA_ORIGINS"])
			assertNoSettingsOverride(t, e)
		})
	}
	reject := func(name, origins, wantMessage string) {
		t.Run(name, func(t *testing.T) {
			e, result := preview(t, origins)
			assert.Contains(t, result.Errors["launchText"], wantMessage)
			assertNoSettingsOverride(t, e)
		})
	}

	accept("localhost URL", "http://localhost")
	accept("explicit origin list", "https://example.test,http://localhost")
	accept("wildcard subdomain", "https://*.example.test")
	accept("empty origins", "")

	reject("origin without scheme", "localhost", `"http://localhost"`)
	reject("mixed valid and invalid origins", "http://localhost,invalid", `"http://localhost"`)
	reject("bare wildcard", "*", "every origin")
	reject("wildcard host", "http://*", "every origin")
	reject("wildcard scheme and host", "*://*", "every origin")
	reject("wildcard in origin list", "http://localhost,*", "every origin")
}

// Only controls declared by the manifest carry CORS meaning. Treating arbitrary
// engine flags as CORS settings could reject valid options or bypass declared checks.
func TestSettingsCORS_IsOptionalAndIndependentOfEngine(t *testing.T) {
	setup := func(t *testing.T, corsEnv, corsFlag, prefix, suffix string) (*Executor, settings.Request, settings.Preview) {
		t.Helper()
		e := settingsExecutor(t, false)
		rt := &settingsState(t, e).plat.Runtime
		rt.Env = map[string]string{"FUTURE_BIND": "{host}:{port}"}
		rt.EditableLaunch = &EditableLaunch{FixedArgs: []string{"serve"}, Controls: []LaunchControl{{Value: "{server.host}:{server.port}", Env: []string{"FUTURE_BIND"}}}}
		if corsEnv != "" {
			rt.EditableLaunch.Controls = append(rt.EditableLaunch.Controls, LaunchControl{Value: "{cors.origins}", Env: []string{corsEnv}})
		}
		if corsFlag != "" {
			rt.EditableLaunch.Controls = append(rt.EditableLaunch.Controls, LaunchControl{Value: "{cors.origins}", Flags: []string{corsFlag}})
		}

		request := settingsRequest(t, e)
		request.Settings.LaunchText = prefix + request.Settings.LaunchText + suffix
		return e, request, previewSettings(t, e, request)
	}
	accept := func(name, corsEnv, corsFlag, prefix, suffix string) {
		t.Run(name, func(t *testing.T) {
			e, request, preview := setup(t, corsEnv, corsFlag, prefix, suffix)
			require.Empty(t, preview.Errors, "valid launch settings rejected")
			_, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error { return nil })
			require.NoError(t, err)
		})
	}
	reject := func(name, corsEnv, corsFlag, prefix, suffix, wantMessage string) {
		t.Run(name, func(t *testing.T) {
			e, request, preview := setup(t, corsEnv, corsFlag, prefix, suffix)
			assert.Contains(t, preview.Errors["launchText"], wantMessage)
			_, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error {
				require.FailNow(t, "invalid settings reached the rebind callback")
				return nil
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "authoritative validation")
			assertNoSettingsOverride(t, e)
		})
	}

	accept("no CORS option required", "", "", "", " --future-option arbitrary")
	accept("undeclared CORS configuration stays opaque", "", "", "FUTURE_ORIGINS=* ", " --cors")
	accept("declared environment accepts origins", "FUTURE_ORIGINS", "", "FUTURE_ORIGINS=https://example.test ", "")
	accept("declared flag accepts origins", "", "--browser-origins", "", " --browser-origins https://example.test")
	accept("declared flag accepts equals form", "", "--browser-origins", "", " --browser-origins=https://example.test")

	reject("declared environment rejects wildcard", "FUTURE_ORIGINS", "", "FUTURE_ORIGINS=* ", "", "every origin")
	reject("declared flag rejects wildcard", "", "--browser-origins", "", " --browser-origins=*", "every origin")
	reject("declared flag rejects missing value", "", "--browser-origins", "", " --browser-origins", "missing its value")
}

func TestSettings_PassesUnknownEnvironmentNamesAndValues(t *testing.T) {
	eachEngineMode(t, func(t *testing.T, e *Executor) {
		request := settingsRequest(t, e)
		want := []string{"FUTURE_ENGINE_SETTING=unknown-value", "OLLAMA_CONTEXT_LENGTH=not-a-number",
			"OLLAMA_HOSTNAME=example.test", "PATH=/custom", "LD_LIBRARY_PATH=/custom/lib"}
		text, err := formatLaunchText(want)
		require.NoError(t, err)
		request.Settings.LaunchText = text + " " + request.Settings.LaunchText
		preview := previewSettings(t, e, request)
		require.Empty(t, preview.Errors, "opaque environment rejected (%v)", preview)
		require.Nil(t, preview.Conflict, "opaque environment rejected (%v)", preview)
		require.Equal(t, want, preview.Env, "environment")
		assertNoSettingsOverride(t, e)
	})
}

func manifestSettingsRequest(t *testing.T, platform string) (*Executor, settings.Request, []string) {
	t.Helper()
	reg := loadWithOverrides(t, t.TempDir())
	manifest, ok := reg.Get("ollama")
	require.True(t, ok, "Ollama manifest missing")
	require.Contains(t, manifest.Platforms, platform)
	e := settingsExecutor(t, false)
	graftPlatform(t, e, manifest.Platforms[platform])
	request := settingsRequest(t, e)
	tokens, err := parseLaunchText(request.Settings.LaunchText)
	require.NoError(t, err)
	require.NotEmpty(t, tokens, "missing manifest library path (%v)", tokens)
	require.True(t, strings.HasPrefix(tokens[0], "LD_LIBRARY_PATH="), "missing manifest library path (%v)", tokens)
	return e, request, tokens
}

func TestSettingsManifestEnvironment_CanBeOverridden(t *testing.T) {
	test := func(name, platform, replacement string) {
		t.Run(name, func(t *testing.T) {
			e, request, tokens := manifestSettingsRequest(t, platform)
			tokens[0] = "LD_LIBRARY_PATH=" + replacement
			var err error
			request.Settings.LaunchText, err = formatLaunchText(tokens)
			require.NoError(t, err)
			preview := previewSettings(t, e, request)
			require.Empty(t, preview.Errors, "rejected replacement library path (%v, %v)", replacement, preview)
			_, err = e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error { return nil })
			require.NoError(t, err)
			override := readSettingsOverride(t, e)
			env, err := literalEnvironment(override.LaunchEnv)
			require.NoError(t, err, "saved environment")
			require.Equal(t, replacement, env["LD_LIBRARY_PATH"], "saved environment")
		})
	}
	test("amd64 custom directory", "linux/amd64", "/custom/libraries")
	test("amd64 empty directory", "linux/amd64", "")
	test("amd64 literal template", "linux/amd64", "{install_dir}/other")
	test("arm64 custom directory", "linux/arm64", "/custom/libraries")
	test("arm64 empty directory", "linux/arm64", "")
	test("arm64 literal template", "linux/arm64", "{install_dir}/other")
}

func TestSettingsSafeEdit_PreservesManifestEnvironment(t *testing.T) {
	test := func(name, platform string, omitFixed bool) {
		t.Run(name, func(t *testing.T) {
			e, request, tokens := manifestSettingsRequest(t, platform)
			if omitFixed {
				var err error
				request.Settings.LaunchText, err = formatLaunchText(tokens[1:])
				require.NoError(t, err)
			}
			request.Settings.LaunchText = "OLLAMA_NUM_PARALLEL=3 " + request.Settings.LaunchText
			preview := previewSettings(t, e, request)
			require.Empty(t, preview.Errors, "safe edit rejected (%v)", preview)
			actual, err := parseLaunchText(preview.Settings.LaunchText)
			require.NoError(t, err)
			require.NotEmpty(t, actual, "safe edit lost fixed library path (%v)", actual)
			require.Equal(t, tokens[0], actual[0], "safe edit lost fixed library path (%v)", actual)
			_, err = e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error { return nil })
			require.NoError(t, err)
			state := settingsState(t, e)
			state.installDir = "/updated-install"
			launch, err := launchForState(state, request.Settings.ServerPort, false)
			require.NoError(t, err, "default environment stopped following the manifest")
			require.Equal(t, "/updated-install/lib/ollama", launch.Env["LD_LIBRARY_PATH"], "default environment stopped following the manifest (%v)", err)
		})
	}
	test("amd64 retains fixed assignment", "linux/amd64", false)
	test("amd64 restores omitted assignment", "linux/amd64", true)
	test("arm64 retains fixed assignment", "linux/arm64", false)
	test("arm64 restores omitted assignment", "linux/arm64", true)
}

func TestSettingsBudget_CoversBundledReadiness(t *testing.T) {
	reg := loadWithOverrides(t, t.TempDir())
	for _, name := range reg.Names() {
		manifest, ok := reg.Get(name)
		require.True(t, ok, "manifest (%v)", name)
		for platform, config := range manifest.Platforms {
			rt := config.Runtime
			if rt.EditableLaunch == nil || rt.Ready == nil {
				continue
			}
			required := time.Duration(rt.Ready.TimeoutS) * time.Second
			if rt.Stop != nil {
				required += time.Duration(rt.Stop.GraceS) * time.Second
			}
			assert.Greater(t, settings.ConfigureBudget, required, " (%v, %v, %v)", name, platform, required)
		}
	}
	require.Greater(t, settings.OperationBudget, settings.ConfigureBudget, "settings callers must leave headroom above the operation they await")
	require.Greater(t, settings.CallBudget, settings.OperationBudget, "settings callers must leave headroom above the operation they await")
	require.Greater(t, settings.RelayBudget, settings.CallBudget, "settings callers must leave headroom above the operation they await")
}

func TestSavedLaunch_OverridesManifestEnvironmentLiterally(t *testing.T) {
	rt := Runtime{
		EditableLaunch: &EditableLaunch{FixedArgs: []string{"serve"}},
		Env:            map[string]string{"LD_LIBRARY_PATH": "{install_dir}/lib"},
	}
	args := []string{}
	rt.LaunchArgs = args
	test := func(name, value string) {
		t.Run(name, func(t *testing.T) {
			env := []string{"LD_LIBRARY_PATH=" + value}
			rt.LaunchEnv = env
			launch, err := resolveProcessLaunch(rt, "engine", map[string]string{"install_dir": "/default", "host": "127.0.0.1", "port": "12345"}, false)
			require.NoError(t, err, "saved launch environment")
			assert.Equal(t, value, launch.Env["LD_LIBRARY_PATH"], "saved launch environment")
		})
	}
	test("custom directory", "/custom")
	test("empty value", "")
	test("template remains literal", "{install_dir}/other")
}

func TestSettings_SwapsLiveServerAndProxyPorts(t *testing.T) {
	e := settingsExecutor(t, false)
	require.NoError(t, e.Start(context.Background(), "fake"))
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	p := settingsRequest(t, e)
	oldServer := p.Settings.ServerPort
	p.Settings.ServerPort = proxy.Addr().(*net.TCPAddr).Port
	p.Settings.ProxyPort = oldServer
	p.Resolution = "server"
	preview, err := e.PreviewLaunch(p)
	require.NoError(t, err, "swap preview (%v, %v)", preview, err)
	require.Empty(t, preview.Errors, "swap preview (%v, %v)", preview, err)
	require.Nil(t, preview.Conflict, "swap preview (%v, %v)", preview, err)
	rebinds := 0
	result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: preview.Settings}, func() error {
		rebinds++
		// The old engine must release its port before the proxy moves, and
		// the new engine must wait until the old proxy listener is closed.
		next, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", oldServer))
		if err != nil {
			return err
		}
		require.NoError(t, proxy.Close())
		proxy = next
		return nil
	})
	require.NoError(t, err, "live swap (%v, %v, %v)", result, rebinds, err)
	require.True(t, result.Running, "live swap (%v, %v, %v)", result, rebinds, err)
	require.Equal(t, p.Settings.ServerPort, result.EffectivePort, "live swap (%v, %v, %v)", result, rebinds, err)
	require.Equal(t, 1, rebinds, "live swap (%v, %v, %v)", result, rebinds, err)
}

func TestSettingsCommandLaunch_PreservesLiteralsAndCleansFailedStart(t *testing.T) {
	e := settingsExecutor(t, true)
	st := settingsState(t, e)
	capture := filepath.Join(t.TempDir(), "argv.json")
	stopped := filepath.Join(t.TempDir(), "stopped")
	rt := &st.plat.Runtime
	rt.Start = [][]string{{fakeEngineBin, "captureargs", capture, "--port", "{port}", "--bind", "{host}"}}
	rt.EditableLaunch.FixedArgs = []string{"captureargs", capture}
	rt.Ready = nil
	rt.Health = nil
	rt.Stop = &StopSpec{Cmd: []string{fakeEngineBin, "touch", stopped}}
	p := settingsRequest(t, e)
	p.Settings.LaunchText += ` "{port}" "$HOME" "two words" ""`
	_, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: p.Settings}, func() error { return nil })
	require.NoError(t, err)
	require.NoError(t, e.Start(context.Background(), "fake"))
	data, err := os.ReadFile(capture)
	var args []string
	require.NoError(t, err, "command mode expanded literal options (%v, %v)", data, err)
	require.NoError(t, json.Unmarshal(data, &args), "command mode expanded literal options (%v, %v)", data, err)
	require.GreaterOrEqual(t, len(args), 4, "command mode expanded literal options (%v, %v)", data, err)
	require.Equal(t, []string{"{port}", "$HOME", "two words", ""}, args[len(args)-4:], "command mode expanded literal options (%v, %v)", data, err)
	require.NoError(t, e.Stop("fake"))
	require.NoError(t, os.Remove(stopped))
	p = settingsRequest(t, e)
	p.Settings.LaunchText += " --fail-launch private-value"
	_, err = e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: p.Settings}, func() error { return nil })
	require.NoError(t, err)
	err = e.Start(context.Background(), "fake")
	require.ErrorContains(t, err, "invalid launch", "failed command output was not classified safely")
	require.NotContains(t, err.Error(), "private-value", "failed command output was not classified safely (%v)", err)
	require.FileExists(t, stopped, "failed first command did not run official cleanup")
}

func TestSettingsEnvironment_ReachesEngineAndCanBeEditedAndRemoved(t *testing.T) {
	test := func(name string, command bool) {
		t.Run(name, func(t *testing.T) {
			e := settingsExecutor(t, command)
			st := settingsState(t, e)
			if command {
				capture := filepath.Join(t.TempDir(), "args.json")
				rt := &st.plat.Runtime
				rt.Start = [][]string{{fakeEngineBin, "captureargs", capture, "--port", "{port}", "--bind", "{host}"}}
				rt.EditableLaunch.FixedArgs = []string{"captureargs", capture}
				rt.Ready, rt.Health = nil, nil
				rt.Stop = &StopSpec{Cmd: []string{fakeEngineBin, "touch", filepath.Join(t.TempDir(), "stopped")}}
			}
			captureEnv := filepath.Join(t.TempDir(), "env.json")
			prefix, err := formatLaunchText([]string{"PAIR_TEST_ENV_FILE=" + captureEnv, "OLLAMA_ORIGINS=http://localhost", `PAIR_TEST_LITERAL=$HOME {port} C:\new\tools`, "PAIR_TEST_EMPTY="})
			require.NoError(t, err)
			p := settingsRequest(t, e)
			p.Settings.LaunchText = prefix + " " + p.Settings.LaunchText
			configure := func() settings.LaunchState {
				result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: p.Settings}, func() error { return nil })
				require.NoError(t, err)
				return result
			}
			require.False(t, configure().Running, "environment edit started stopped engine")
			require.NoError(t, e.Start(context.Background(), "fake"))
			readEnv := func() map[string]string {
				data, err := os.ReadFile(captureEnv)
				require.NoError(t, err)
				var env map[string]string
				require.NoError(t, json.Unmarshal(data, &env))
				return env
			}
			env := readEnv()
			require.Equal(t, "http://localhost", env["OLLAMA_ORIGINS"], "environment not passed literally (%v)", env)
			require.Equal(t, `$HOME {port} C:\new\tools`, env["PAIR_TEST_LITERAL"], "environment not passed literally (%v)", env)
			require.Equal(t, "", env["PAIR_TEST_EMPTY"], "environment not passed literally (%v)", env)
			p = settingsRequest(t, e)
			p.Settings.LaunchText = strings.Replace(p.Settings.LaunchText, `OLLAMA_ORIGINS="http://localhost"`, `OLLAMA_ORIGINS="http://example.test"`, 1)
			require.True(t, configure().Running, "environment-only edit did not restart with new value")
			require.Equal(t, "http://example.test", readEnv()["OLLAMA_ORIGINS"], "environment-only edit did not restart with new value")
			p = settingsRequest(t, e)
			p.Settings.LaunchText = strings.Replace(p.Settings.LaunchText, `OLLAMA_ORIGINS="http://example.test" `, "", 1)
			configure()
			require.Equal(t, "", readEnv()["OLLAMA_ORIGINS"], "removed environment variable survived")
			override := readSettingsOverride(t, e)
			require.NotNil(t, override.LaunchEnv, "launch environment missing from override")
			env, err = literalEnvironment(override.LaunchEnv)
			require.NoError(t, err)
			require.NotContains(t, env, "OLLAMA_ORIGINS", "removed environment variable remains in override")
			require.Equal(t, captureEnv, env["PAIR_TEST_ENV_FILE"], "unrelated environment values lost (%v)", env)
			require.Equal(t, `$HOME {port} C:\new\tools`, env["PAIR_TEST_LITERAL"], "unrelated environment values lost (%v)", env)
		})
	}
	test("process", false)
	test("command", true)
}

func TestSettings_RejectsInvalidEnvironmentAssignments(t *testing.T) {
	e := settingsExecutor(t, false)
	test := func(name, prefix string) {
		t.Run(name, func(t *testing.T) {
			p := settingsRequest(t, e)
			p.Settings.LaunchText = prefix + " " + p.Settings.LaunchText
			result, err := e.PreviewLaunch(p)
			require.NoError(t, err)
			require.NotEmpty(t, result.Errors, "invalid assignment accepted")
		})
	}
	test("leading digit", "9BAD=value")
	test("hyphenated name", "BAD-NAME=value")
	test("duplicate assignment", "PAIR_TEST=x PAIR_TEST=y")
}

// A stop that fails has to leave the saved configuration alone. Persisting
// first would put the new launch on disk while the live process kept the old
// one, and the next start would adopt settings the user was told had failed.
func TestSettingsFailedStop_LeavesSavedConfigurationIntact(t *testing.T) {
	e := settingsExecutor(t, true)
	st := settingsState(t, e)
	capture := filepath.Join(t.TempDir(), "argv.json")
	rt := &st.plat.Runtime
	rt.Start = [][]string{{fakeEngineBin, "captureargs", capture, "--port", "{port}", "--bind", "{host}"}}
	rt.EditableLaunch.FixedArgs = []string{"captureargs", capture}
	rt.Ready, rt.Health = nil, nil
	rt.Stop = &StopSpec{Cmd: []string{fakeEngineBin, "failmark", filepath.Join(t.TempDir(), "stop-attempts")}}
	require.NoError(t, e.Start(context.Background(), "fake"))
	override := filepath.Join(e.overrideDir, "fake.json")
	before, err := os.ReadFile(override)
	require.False(t, err != nil && !os.IsNotExist(err))
	request := settingsRequest(t, e)
	request.Settings.LaunchText += " --parallel 7"
	result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error {
		assert.Fail(t, "rebound an engine that could not be stopped")
		return nil
	})
	require.Error(t, err, "failed stop reported success (%v)", result)
	after, readErr := os.ReadFile(override)
	require.False(t, readErr != nil && !os.IsNotExist(readErr))
	assert.Equal(t, before, after, "stop failure still rewrote saved configuration")
	live := e.launchStateLocked("fake", st)
	require.NotContains(t, live.LaunchText, "--parallel 7", "in-memory launch adopted the rejected change")
}

func TestSettings_RejectsInvalidChangesBeforeMutationAndRetainsAcceptedFailure(t *testing.T) {
	e := settingsExecutor(t, false)
	request := settingsRequest(t, e)
	st := settingsState(t, e)
	st.mu.Lock()
	st.running = true
	st.adopted = true
	st.mu.Unlock()
	request.Settings.LaunchText += " --new"
	_, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error { assert.Fail(t, "rebound adopted engine"); return nil })
	require.Error(t, err, "adopted process accepted")
	assertNoSettingsOverride(t, e)
	st.mu.Lock()
	st.running = false
	st.adopted = false
	st.mu.Unlock()
	result, err := e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "fake", Settings: request.Settings}, func() error { return fmt.Errorf("bind failed") })
	require.Error(t, err, "accepted desired config not retained (%v, %v)", result, err)
	require.False(t, result.Running, "accepted desired config not retained (%v, %v)", result, err)
	require.Contains(t, result.LaunchText, "--new", "accepted desired config not retained (%v, %v)", result, err)
}

func TestSettings_SupportsEngineWithoutStartupSubcommand(t *testing.T) {
	e := settingsExecutor(t, false)
	st := settingsState(t, e)
	st.plat.Runtime.Args = nil
	st.plat.Runtime.EditableLaunch.FixedArgs = nil
	require.NoError(t, st.plat.validate(runtime.GOOS+"/"+runtime.GOARCH))
	p := settingsRequest(t, e)
	p.Settings.LaunchText += " --future-option=opaque"
	preview := previewSettings(t, e, p)
	require.Empty(t, preview.Errors, "engine without subcommand rejected (%v)", preview)
	require.Equal(t, []string{"--future-option=opaque"}, preview.Args, "engine without subcommand rejected (%v)", preview)
}

// Reading or validating settings must leave an earlier status check usable,
// including when validation rejects the proposed settings.
func TestSettingsReads_PreservePendingStatusCheck(t *testing.T) {
	test := func(name string, read func(*testing.T, *Executor, settings.Request)) {
		t.Run(name, func(t *testing.T) {
			fixture := newEditableStatusFixture(t)
			ex := fixture.executor
			request := settingsRequest(t, ex)
			// Hold the status result until the settings read has completed.
			finished := make(chan statusResult, 1)
			go func() {
				status, err := ex.Status("fake")
				finished <- statusResult{status, err}
			}()
			awaitProbeStart(t, fixture.probeStarted)

			read(t, ex, request)
			fixture.releaseProbe()
			got := awaitResult(t, finished)
			require.NoError(t, got.err)
			require.True(t, got.status.Running, "a settings read discarded the successful status check")
			require.True(t, got.status.Healthy)
			require.Equal(t, int32(1), fixture.requests.Load(), "a settings read caused another engine check")
		})
	}
	test("read launch settings", func(t *testing.T, ex *Executor, request settings.Request) {
		launch, err := ex.LaunchSettings(request.Engine)
		require.NoError(t, err)
		require.Equal(t, request.Settings.ServerPort, launch.ServerPort)
	})
	test("preview launch settings", func(t *testing.T, ex *Executor, request settings.Request) {
		preview, err := ex.PreviewLaunch(request)
		require.NoError(t, err)
		require.Empty(t, preview.Errors)
		require.Nil(t, preview.Conflict)
	})
	test("validate unchanged browser access", func(t *testing.T, ex *Executor, request settings.Request) {
		require.NoError(t, ex.RejectRemoteCORSChange(request))
	})
	test("reject a browser access change", func(t *testing.T, ex *Executor, request settings.Request) {
		request.Settings.LaunchText = "OLLAMA_ORIGINS=https://example.test " + request.Settings.LaunchText
		require.ErrorContains(t, ex.RejectRemoteCORSChange(request), "CORS changes are local-only")
	})
}

// Applying settings must still invalidate the old observation so its reply
// cannot restore the former port or adopt the old listener.
func TestConfigureLaunch_PreservesPortChangeAfterPendingStatusCheck(t *testing.T) {
	fixture := newEditableStatusFixture(t)
	ex := fixture.executor
	request := settingsRequest(t, ex)
	newPort, err := freePort()
	require.NoError(t, err)
	for newPort == fixture.port {
		newPort, err = freePort()
		require.NoError(t, err)
	}
	request.Settings.ServerPort = newPort
	request.Settings.LaunchText = fmt.Sprintf(`OLLAMA_HOST="127.0.0.1:%d"`, newPort)
	// Collect the old-port status reply after the configuration change finishes.
	finished := make(chan statusResult, 1)
	go func() {
		status, err := ex.Status("fake")
		finished <- statusResult{status, err}
	}()
	awaitProbeStart(t, fixture.probeStarted)
	launch, err := ex.ConfigureLaunch(context.Background(), settings.Configure{
		Engine: request.Engine, Settings: request.Settings,
	}, func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, newPort, launch.ServerPort)
	fixture.releaseProbe()
	got := awaitResult(t, finished)
	require.NoError(t, got.err)
	require.Equal(t, newPort, got.status.Port)
	require.False(t, got.status.Running, "an old status reply adopted the former listener")
}

// Use an editable configuration without a local executable, so the pending
// status request observes the external test listener without starting an engine.
func newEditableStatusFixture(t *testing.T) blockedReadinessFixture {
	t.Helper()
	fixture := newBlockedReadinessFixture(t)
	ex := fixture.executor
	st := settingsState(t, ex)
	st.plat.Runtime.Args = []string{"serve"}
	st.plat.Runtime.Bind = "127.0.0.1"
	st.plat.Runtime.EditableLaunch = &EditableLaunch{
		FixedArgs: []string{"serve"},
		Controls: []LaunchControl{
			{Value: "{server.host}:{server.port}", Env: []string{"OLLAMA_HOST"}},
			{Value: "{cors.origins}", Env: []string{"OLLAMA_ORIGINS"}},
		},
	}
	ex.overrideDir = t.TempDir()
	return fixture
}

// TestLaunchSettings_ExternalInstanceFromEngineStateFiles: an instance
// adopted from the engine's own ready file also reports what the engine's
// own launch config recorded for it - linked by name through strip_prefix
// and the trailing hex token - so the settings page can show the real port
// and arguments without PAIR ever having started the process.
func TestLaunchSettings_ExternalInstanceFromEngineStateFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"status":"ok","service":"strata"}`))
	}))
	defer srv.Close()
	anyPort := portOf(t, srv.URL)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	primaryPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	state := t.TempDir()
	emptyRoot := t.TempDir()
	launchDir := t.TempDir()
	// The Strata naming convention: launch-<preset>-<hash>.ready.json pairs
	// with <config_dir>/<preset>.json; a stale file for a dead pid is skipped.
	require.NoError(t, os.WriteFile(filepath.Join(state, "launch-dead-"+strings.Repeat("a", 32)+".ready.json"),
		[]byte(`{"bound_port": `+itoa(anyPort)+`, "pid": 2147483647}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(state, "launch-demo-"+strings.Repeat("b", 32)+".ready.json"),
		[]byte(`{"bound_port": `+itoa(anyPort)+`, "pid": `+itoa(os.Getpid())+`, "bound_host": "127.0.0.1", "model_id": "model-x"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(launchDir, "demo.json"),
		[]byte(`{"host": "127.0.0.1", "model_name": "model-x", "args_written": ["--model", "m", "--port", "`+itoa(anyPort)+`"]}`), 0o644))

	key := runtime.GOOS + "/" + runtime.GOARCH
	m := &Manifest{
		Engine: "extinst", DisplayName: "Ext Inst", ManifestVersion: 1,
		Platforms: map[string]Platform{
			key: {
				Detect: []string{filepath.Join(t.TempDir(), "missing"+exeExt())},
				Runtime: Runtime{
					Bin:  filepath.Join(t.TempDir(), "does-not-exist"+exeExt()),
					Port: primaryPort,
					AdoptPortFiles: &AdoptPortFiles{
						Globs:     []string{filepath.Join(state, "*.ready.json")},
						PortField: "bound_port",
						InstanceInfo: &InstanceInfo{
							// Two roots, the way an engine with an optional
							// state-root variable has them: the first holds
							// nothing for this instance and must fall through.
							ConfigDirs:  []string{emptyRoot, launchDir},
							StripPrefix: "launch-",
							ArgsField:   "args_written",
							ModelField:  "model_name",
						},
					},
					Ready: &Probe{HTTP: "http://127.0.0.1:{port}/health", Status: 200, TimeoutS: 5,
						JSONMatch: &ProbeJSONMatch{Field: "service", Value: "strata"}},
				},
			},
		},
	}
	ex := newTestExecutor(t, m)
	st, err := ex.Status("extinst")
	require.NoError(t, err)
	require.True(t, st.Running && st.Port == anyPort)

	launch, err := ex.LaunchSettings("extinst")
	require.NoError(t, err)
	require.NotNil(t, launch.External, "an adopted instance with instance_info must report its engine-recorded launch")
	assert.Equal(t, anyPort, launch.External.Port)
	assert.Equal(t, "demo", launch.External.Preset, "ready-file name minus prefix and hex token names the config")
	assert.Equal(t, "127.0.0.1", launch.External.Host)
	assert.Equal(t, "model-x", launch.External.Model)
	assert.Equal(t, []string{"--model", "m", "--port", itoa(anyPort)}, launch.External.Args)
	assert.NotEmpty(t, launch.External.ReadyFile)
	assert.NotEmpty(t, launch.External.ConfigFile)
	assert.Equal(t, launchDir, filepath.Dir(launch.External.ConfigFile),
		"the config is read from the first declared root that actually holds it")

	// An instance the engine's own desktop app started has no Terminal launch
	// config anywhere. It is still an instance the user can see running, so the
	// row stays and only the arguments are missing.
	m.Platforms[key].Runtime.AdoptPortFiles.InstanceInfo.ConfigDirs = []string{emptyRoot}
	ex3 := newTestExecutor(t, m)
	st3, err := ex3.Status("extinst")
	require.NoError(t, err)
	require.True(t, st3.Running)
	launch3, err := ex3.LaunchSettings("extinst")
	require.NoError(t, err)
	require.NotNil(t, launch3.External, "an instance with no launch config is still an instance")
	assert.Equal(t, anyPort, launch3.External.Port)
	assert.Equal(t, "127.0.0.1", launch3.External.Host, "the ready file's own bound host")
	assert.Equal(t, "model-x", launch3.External.Model, "the ready file's own model id")
	assert.Empty(t, launch3.External.Args, "arguments nobody recorded are not invented")
	assert.Empty(t, launch3.External.ConfigFile)

	// No instance_info: the block disappears without touching discovery.
	m.Platforms[key].Runtime.AdoptPortFiles.InstanceInfo = nil
	ex2 := newTestExecutor(t, m)
	st2, err := ex2.Status("extinst")
	require.NoError(t, err)
	require.True(t, st2.Running)
	launch2, err := ex2.LaunchSettings("extinst")
	require.NoError(t, err)
	assert.Nil(t, launch2.External)
}
