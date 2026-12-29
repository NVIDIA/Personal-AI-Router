// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingListScript is a POSIX shell stand-in for a slow model-inventory CLI
// (a cold-started Python interpreter on a real machine). It records one line
// per spawn at $5, sleeps the seconds named in $6, and answers with a
// one-model inventory. Counting spawns is what pins the two dedup
// mechanisms: the correct answer is reachable even when every spawn is
// counted, so a test fails if the CLI ran more times than it should have.
const countingListScript = `#!/bin/sh
echo x >> "$5"
if [ -n "$6" ]; then sleep "$6"; fi
printf '{"models":[{"id":"counted-model"}]}'
`

// countingCLIManifest declares list_models as a cmd action through the
// counting script. sleepSeconds slows each spawn (so concurrent sweeps
// overlap), and cacheTTLSeconds opts the action into result caching.
func countingCLIManifest(t *testing.T, counter, sleepSeconds string, cacheTTLSeconds int) *Manifest {
	t.Helper()
	script := filepath.Join(t.TempDir(), "counting-cli.sh")
	require.NoError(t, os.WriteFile(script, []byte(countingListScript), 0o755))
	hostKey := runtime.GOOS + "/" + runtime.GOARCH
	return &Manifest{
		Engine:          "strata",
		DisplayName:     "Counting CLI",
		ManifestVersion: 1,
		Platforms: map[string]Platform{
			hostKey: {
				Detect:  []string{script},
				Runtime: Runtime{CLI: script},
			},
		},
		Actions: map[string]Action{
			"list_models": {
				Cmd:             []string{"{cli}", "models", "list", "--output", "json", counter, sleepSeconds},
				Result:          &ActionResult{Array: "models", Field: "id"},
				CacheTTLSeconds: cacheTTLSeconds,
			},
		},
	}
}

// runCountingSweep forces the engine running (a started engine is not what
// these tests measure) and runs one model sweep.
func runCountingSweep(t *testing.T, e *Executor) ModelsResult {
	t.Helper()
	st, err := e.state("strata")
	require.NoError(t, err)
	st.mu.Lock()
	st.running = true
	st.healthy = true
	st.mu.Unlock()
	return e.ModelsResult(t.Context())
}

// spawnCount reads the counting script's tally: one line per CLI process.
func spawnCount(t *testing.T, counter string) int {
	t.Helper()
	raw, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	if len(raw) == 0 {
		return 0
	}
	return strings.Count(string(raw), "x")
}

// TestModelsResult_ConcurrentCallersRunTheCLIOnce pins the sweep dedup that
// answers the field report of six simultaneous `strata.py models list`
// processes: the watcher tick, this node's scanner, and every peer's scanner
// all ask the same node within the same second, and they must share one CLI
// run instead of each spawning their own.
func TestModelsResult_ConcurrentCallersRunTheCLIOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counting CLI is a POSIX shell script")
	}
	counter := filepath.Join(t.TempDir(), "spawns.log")
	e := newTestExecutor(t, countingCLIManifest(t, counter, "0.4", 0))

	st, err := e.state("strata")
	require.NoError(t, err)
	st.mu.Lock()
	st.running = true
	st.healthy = true
	st.mu.Unlock()

	const callers = 6
	results := make([]ModelsResult, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() { results[i] = e.ModelsResult(t.Context()) })
	}
	wg.Wait()

	require.Equal(t, 1, spawnCount(t, counter),
		"six concurrent model sweeps must share one CLI run")
	for i, res := range results {
		require.Equal(t, map[string][]string{"strata": {"counted-model"}}, res.ByEngine,
			"caller %d must receive the shared sweep's answer", i)
	}
}

// TestModelsResult_PokeDuringASweepIsNotSatisfiedByTheStaleSweep pins the
// race sharing must respect: an action completing while a sweep is in flight
// means that sweep's answer predates the change. Letting the poke's
// out-of-cycle check join it would answer the fresh question with exactly
// the stale answer the poke was meant to look past.
func TestModelsResult_PokeDuringASweepIsNotSatisfiedByTheStaleSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counting CLI is a POSIX shell script")
	}
	counter := filepath.Join(t.TempDir(), "spawns.log")
	e := newTestExecutor(t, countingCLIManifest(t, counter, "0.4", 0))

	st, err := e.state("strata")
	require.NoError(t, err)
	st.mu.Lock()
	st.running = true
	st.healthy = true
	st.mu.Unlock()

	done := make(chan ModelsResult, 1)
	go func() { done <- e.ModelsResult(t.Context()) }()
	time.Sleep(150 * time.Millisecond) // the CLI is mid-run: the sweep predates the change
	require.Equal(t, 1, spawnCount(t, counter), "the in-flight CLI must have started")

	e.pokeLoaded()

	runCountingSweep(t, e)
	require.Equal(t, 2, spawnCount(t, counter),
		"the sweep started before the poke must not answer for the sweep after it")
	<-done
}

// TestAction_ListModelsResultReusedWithinItsCacheTTL pins the manifest-TTL'd
// CLI cache: the disk inventory only changes on pull/delete (or an app
// outside PAIR), so repeated asks within the TTL answer from the cache, and
// after it the next caller re-runs the CLI.
func TestAction_ListModelsResultReusedWithinItsCacheTTL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counting CLI is a POSIX shell script")
	}
	counter := filepath.Join(t.TempDir(), "spawns.log")
	e := newTestExecutor(t, countingCLIManifest(t, counter, "", 1))

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		raw, err := e.Action(ctx, "strata", "list_models", nil)
		require.NoError(t, err, "call %d", i)
		require.Contains(t, string(raw), "counted-model")
	}
	require.Equal(t, 1, spawnCount(t, counter),
		"repeated list_models inside the TTL must reuse one CLI run")

	time.Sleep(1200 * time.Millisecond) // past the 1s cache TTL
	_, err := e.Action(ctx, "strata", "list_models", nil)
	require.NoError(t, err)
	require.Equal(t, 2, spawnCount(t, counter),
		"past the TTL the next list_models must re-run the CLI")
}

// TestAction_PokeAfterAModelChangeRefusesTheCachedList pins that a model
// pulled or deleted through PAIR is visible to the very next question,
// however young the cached inventory is: manager.runAction pokes on every
// list-changing action, and the poke must clear the CLI cache too.
func TestAction_PokeAfterAModelChangeRefusesTheCachedList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counting CLI is a POSIX shell script")
	}
	counter := filepath.Join(t.TempDir(), "spawns.log")
	e := newTestExecutor(t, countingCLIManifest(t, counter, "", 60))

	ctx := context.Background()
	_, err := e.Action(ctx, "strata", "list_models", nil)
	require.NoError(t, err)
	require.Equal(t, 1, spawnCount(t, counter))

	e.pokeLoaded()
	_, err = e.Action(ctx, "strata", "list_models", nil)
	require.NoError(t, err)
	require.Equal(t, 2, spawnCount(t, counter),
		"a list-changing action must invalidate the cached inventory immediately")
}

// TestActionValidate_RejectsCacheTTLExceptOnReadOnlyLists pins that a cache
// TTL can only be declared on the actions whose own watcher comment vouches
// for them — they read state and can never change a model list. A TTL on
// load_model or pull_model would make the action lie about what just
// happened.
func TestActionValidate_RejectsCacheTTLExceptOnReadOnlyLists(t *testing.T) {
	good := Action{Cmd: []string{"{cli}", "models", "list"}, CacheTTLSeconds: 60}
	require.NoError(t, good.validate("list_models"))

	for _, name := range []string{"load_model", "pull_model", "delete_model", "unload_model", "run_model"} {
		bad := Action{Cmd: []string{"{cli}", "op"}, CacheTTLSeconds: 60}
		assert.ErrorContains(t, bad.validate(name), name,
			"a cache TTL on %s would serve stale answers to a state-changing action", name)
	}
}
