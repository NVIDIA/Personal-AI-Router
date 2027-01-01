// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The transcripts below are the strings a real strata install printed, with the
// families and quantizations cut down to what a test needs to read. They are
// pinned here because the lookup reads prose the vendor owns: if that wording
// changes, these tests say so in the place that has to change, rather than the
// model picker quietly going empty.
const (
	strataFamiliesTranscript = `usage: setup.py install [-h] --family {...}
setup.py: error: argument --family: invalid choice: '__pair_probe__' (choose from qwen, swift, inkling-2-mini)`

	strataAllTagsTranscript = `strata: There is no model called 'inkling-2-mini-gsq-rco-iq3_s'. Did you mean 'GSQ-RCO-IQ3_S'? Models: Q2_0, IQ3_S, GSQ-RCO-IQ3_S, UD-Q4_K_XL.`

	strataPlanTranscript = `Plan for 'Q2_0 32K':
  model     Qwen3.8-Flash-Next Q2_0, 66 GB
  download  Nothing to download: the model is already on this computer.
Nothing was changed.`
)

// strataProbeAnswers is a stand-in strata CLI for the lookup. Each answer is
// keyed "family|model" for a family probe; the two catalogue-wide probes have
// fixed keys. A family answers with its list only for a name it does not own,
// which is how the real CLI behaves.
type strataProbeAnswers struct {
	calls   []string
	answers map[string]string
}

func (f *strataProbeAnswers) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch {
	case args[0] == "install":
		return f.key(familiesAnswer), errors.New("exit status 2")
	case len(args) > 3 && args[3] == strataProbeToken:
		return f.key(allTagsAnswer), errors.New("exit status 2")
	}
	family, model := args[3], args[5]
	if answer, ok := f.answers[family+"|"+model]; ok {
		if strings.Contains(answer, "It offers:") {
			return answer, errors.New("exit status 2")
		}
		return answer, nil
	}
	return "strata: There is no model called '" + model + "'.", errors.New("exit status 2")
}

func (f *strataProbeAnswers) key(name string) string {
	if answer, ok := f.answers[name]; ok {
		return answer
	}
	return ""
}

const (
	familiesAnswer = "|families"
	allTagsAnswer  = "|tags"
)

func strataFixture(answers map[string]string) *strataProbeAnswers {
	filled := map[string]string{
		familiesAnswer: strataFamiliesTranscript,
		allTagsAnswer:  strataAllTagsTranscript,
	}
	for key, answer := range answers {
		filled[key] = answer
	}
	return &strataProbeAnswers{answers: filled}
}

// TestStrataModelLookup_ListsWhatTheInstalledEngineNames is the point of the
// whole lookup: rows come from the engine's own answers, in the id form its
// install and launch commands take, and PAIR invents nothing to fill the gaps.
func TestStrataModelLookup_ListsWhatTheInstalledEngineNames(t *testing.T) {
	cli := strataFixture(map[string]string{
		"qwen|GSQ-RCO-IQ3_S":           "strata: Qwen3.8-Flash-Next has no size GSQ-RCO-IQ3_S. It offers: Q2_0, IQ3_S.",
		"swift|GSQ-RCO-IQ3_S":          "strata: Swift 1.5 has no size GSQ-RCO-IQ3_S. It offers: IQ3_S.",
		"inkling-2-mini|Q2_0":          "strata: Inkling-2-Mini has no size Q2_0. It offers: GSQ-RCO-IQ3_S, UD-Q4_K_XL.",
		"inkling-2-mini|IQ3_S":         strataPlanTranscript,
		"inkling-2-mini|UD-Q4_K_XL":    strataPlanTranscript,
		"inkling-2-mini|GSQ-RCO-IQ3_S": strataPlanTranscript,
	})

	rows, err := strataModelLookup{run: cli.run}.models(t.Context())

	require.NoError(t, err, "the lookup reads the engine's own lists")
	assert.Equal(t, []string{
		"qwen/Q2_0", "qwen/IQ3_S", "swift/IQ3_S",
		"inkling-2-mini/GSQ-RCO-IQ3_S", "inkling-2-mini/UD-Q4_K_XL",
	}, strataRowIDs(rows))
	for _, row := range rows {
		family, quant, ok := strings.Cut(row.ID, "/")
		require.Truef(t, ok, "id %q is not the pair the install command takes", row.ID)
		assert.Equal(t, row.Family, family, "family field agrees with the id")
		assert.Equal(t, row.Name, row.ID, "name stays pull-ready, as every catalog source does")
		assert.NotZero(t, quant, "id %q has no quantization", row.ID)
		// The vendor gives no size for a family's whole list, and a guessed size
		// on a row that offers a 60 GB download is worse than no size at all.
		assert.Zero(t, row.Size, "no size is invented")
		assert.Empty(t, row.URL, "no Hugging Face page is invented for an engine-hosted model")
	}
	assert.Equal(t, []string{"Qwen3.8-Flash-Next", "Q2_0"}, rows[0].Tags,
		"a row is searchable by the model's own title and by its quantization")
	assert.NotContains(t, rows[0].Tags[0], "strata:", "the CLI's message prefix is not part of the title")
}

// TestStrataModelLookup_ProbesAgainWhenAFamilyAcceptsTheNameItWasGiven covers
// the one probe shape that would silently drop a family: naming a quantization
// the family itself carries makes the CLI answer with a plan instead of its
// list, and a lookup that read that as "nothing to say" would lose the family.
// qwen is the case as it occurs: its first quantization is the first probe the
// lookup tries.
func TestStrataModelLookup_ProbesAgainWhenAFamilyAcceptsTheNameItWasGiven(t *testing.T) {
	cli := strataFixture(map[string]string{
		"qwen|Q2_0":  strataPlanTranscript,
		"qwen|IQ3_S": "strata: Qwen3.8-Flash-Next has no size IQ3_S. It offers: Q2_0, IQ3_S.",

		"swift|GSQ-RCO-IQ3_S": "strata: Swift 1.5 has no size GSQ-RCO-IQ3_S. It offers: IQ3_S.",

		"inkling-2-mini|Q2_0": "strata: Inkling-2-Mini has no size Q2_0. It offers: GSQ-RCO-IQ3_S.",
	})

	rows, err := strataModelLookup{run: cli.run}.models(t.Context())

	require.NoError(t, err, "a family that owns the first probe name is still listed")
	assert.Contains(t, strataRowIDs(rows), "qwen/Q2_0")
	probed := 0
	for _, call := range cli.calls {
		if strings.Contains(call, "--family qwen ") {
			probed++
		}
	}
	assert.Equal(t, 2, probed, "the family was probed again rather than read as empty")
}

// TestStrataModelLookup_RefusesAListItCannotAccountFor is the guard against the
// failure that actually happened to PAIR once: a list that quietly loses
// families or quantizations and is served as though it were complete.
func TestStrataModelLookup_RefusesAListItCannotAccountFor(t *testing.T) {
	cli := strataFixture(map[string]string{
		"qwen|GSQ-RCO-IQ3_S":  "strata: Qwen3.8-Flash-Next has no size GSQ-RCO-IQ3_S. It offers: Q2_0.",
		"swift|GSQ-RCO-IQ3_S": "strata: Swift 1.5 has no size GSQ-RCO-IQ3_S. It offers: IQ3_S.",
		// inkling-2-mini answers every probe with a plan: nothing here says
		// whether the wording changed or this family really carries nothing.
		"inkling-2-mini|Q2_0":          strataPlanTranscript,
		"inkling-2-mini|IQ3_S":         strataPlanTranscript,
		"inkling-2-mini|UD-Q4_K_XL":    strataPlanTranscript,
		"inkling-2-mini|GSQ-RCO-IQ3_S": strataPlanTranscript,
	})

	rows, err := strataModelLookup{run: cli.run}.models(t.Context())

	require.Error(t, err, "an unanswered family is a failure, not an empty family")
	assert.Contains(t, err.Error(), "inkling-2-mini", "the error names the family that could not be read")
	assert.Empty(t, rows, "a list that cannot be accounted for is not served at all")
}

func TestStrataProbeParsers_ReadWhatEachProbeAnswers(t *testing.T) {
	t.Run("families come from the parser that will validate them", func(t *testing.T) {
		assert.Equal(t, []string{"qwen", "swift", "inkling-2-mini"},
			strataFamilyChoices(strataFamiliesTranscript))
		assert.Empty(t, strataFamilyChoices("strata: some other failure"),
			"unrelated text is not read as a family list")
	})

	t.Run("every quantization the CLI knows", func(t *testing.T) {
		assert.Equal(t, []string{"Q2_0", "IQ3_S", "GSQ-RCO-IQ3_S", "UD-Q4_K_XL"},
			strataGlobalTags(strataAllTagsTranscript))
	})

	t.Run("a family's own list, with its title", func(t *testing.T) {
		title, tags, ok := strataOffers("strata: Qwen3.8-Flash-Next has no size GSQ-RCO-IQ3_S. It offers: Q2_0, IQ3_S.")
		require.True(t, ok)
		assert.Equal(t, "Qwen3.8-Flash-Next", title)
		assert.Equal(t, []string{"Q2_0", "IQ3_S"}, tags)
	})

	t.Run("a plan is not a family list", func(t *testing.T) {
		_, _, ok := strataOffers(strataPlanTranscript)
		assert.False(t, ok, "a plan answers a probe, it does not enumerate a family")
	})
}

func strataRowIDs(rows []CatalogModel) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// strataPlanJSONTranscript is what `launch --plan --output json` printed on a
// real install, with the parts of each entry trimmed to what a reader of this
// file needs and no key renamed. It is pinned because the family and quantization in it decide which
// model a person's first Start downloads, and the shape is the vendor's.
const strataPlanJSONTranscript = `{"schema_version": 1, "ok": true, "plan": {"profile": "launch-q2_0-32k", "model": {"title": "Qwen3.8-Flash-Next Q2_0", "family": "qwen", "model": "Q2_0", "model_gb": 66.4}, "settings": {"schema": "strata.launch/1", "name": "Q2_0 32K", "family": "qwen", "model": "Q2_0", "context": 32768, "vision": "gpu", "tune": "skip", "access": "local", "port": 8080}, "download": {"gb": 68.5, "parts": [{"kind": "weights", "label": "the model", "gb": 66.4}, {"kind": "mmproj", "label": "the picture reader", "gb": 0.9}, {"kind": "dflash2", "label": "the DFlash2 drafter", "gb": 1.2}]}, "warnings": ["No model was named, so Strata picked Qwen3.8-Flash-Next Q2_0 for this computer (64 GB of unified memory: no size fits whole, so Q2_0's experts are read from the SSD as it answers)."]}}`

func TestParseStrataPlan_ReadsTheModelTheEnginePickedForThisComputer(t *testing.T) {
	t.Run("the pair, and nothing else from the plan", func(t *testing.T) {
		family, model, downloadGB, err := parseStrataPlan(strataPlanJSONTranscript)
		require.NoError(t, err)
		assert.Equal(t, "qwen", family)
		assert.Equal(t, "Q2_0", model,
			"the plan's own spelling is what --model takes, so it is what is kept")
		assert.InDelta(t, 68.5, downloadGB, 0.01,
			"a first Start can spend this many gigabytes, so the log has to say so")
	})

	// The plan also names a port, an access kind and a context length. Those are
	// PAIR's to set, and a plan that omits them is still a usable answer.
	t.Run("a plan without the settings PAIR does not read", func(t *testing.T) {
		family, model, downloadGB, err := parseStrataPlan(`{"ok": true, "plan": {"settings": {"family": "inkling-2-mini", "model": "GSQ-RCO-IQ3_S"}}}`)
		require.NoError(t, err)
		assert.Equal(t, "inkling-2-mini", family)
		assert.Equal(t, "GSQ-RCO-IQ3_S", model)
		assert.Zero(t, downloadGB, "a plan that gives no size is still a usable answer")
	})

	t.Run("a plan that names nothing is not a model", func(t *testing.T) {
		_, _, _, err := parseStrataPlan(`{"ok": true, "plan": {"settings": {}}}`)
		require.Error(t, err, "an empty answer must not become an empty launch argument")
	})

	t.Run("prose where JSON was expected", func(t *testing.T) {
		_, _, _, err := parseStrataPlan("Plan for 'Q2_0 32K':\nNothing was changed.")
		require.Error(t, err, "a CLI that answers in prose is not read as a plan")
	})
}

// strataPlanExecutor writes the bundled Strata manifest to a registry the test
// owns, addressed at a stand-in CLI, and returns the executor and its strata
// state. The manifest is the real one because the point of these tests is that
// the seed writes the same pair the manifest pins - a fixture that spelled the
// flags differently would prove nothing.
func strataPlanExecutor(t *testing.T, cli string) (*Executor, *engineState) {
	t.Helper()
	// These tests seed a launch from the bundled manifest, and the manager only
	// has a strata state to seed where Strata ships: it does not, on an Intel Mac
	// or Windows on ARM, so the honest outcome there is a skip. The shared guard
	// words it as the other engines' host checks do.
	bundledHostPlatform(t, "strata")

	home := t.TempDir()
	t.Setenv("HOME", home)

	raw, err := bundledManifests.ReadFile("manifests/strata.json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	pin := func(rt map[string]any) {
		rt["cli"] = cli
		// Nothing here may read the developer's own Strata records, and the
		// stock port must not appear in a launch this test could start.
		for _, key := range []string{"adopt_port_files", "block_start_files", "loaded_model_files"} {
			rt[key] = map[string]any{"globs": []any{}}
		}
		delete(rt, "cli_component")
	}
	if shared, ok := doc["runtime"].(map[string]any); ok {
		pin(shared)
	}
	for _, plat := range doc["platforms"].(map[string]any) {
		if rt, ok := plat.(map[string]any)["runtime"].(map[string]any); ok {
			pin(rt)
		}
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "strata.json"), mustJSON(t, doc), 0o644))

	reg, err := LoadRegistry(dir)
	require.NoError(t, err, "the rewritten strata manifest must still load")
	e := NewExecutor(reg, NewReporter(nil), func(string, any) {}, t.TempDir())
	e.overrideDir = t.TempDir()
	st, err := e.state("strata")
	require.NoError(t, err)
	return e, st
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

// TestSeedStrataLaunchModel_StartsAFirstStrataOnTheEnginesOwnPick is the
// behavior: with no choice ever made, the model that fits this machine wins over
// the one compiled into the manifest, and it is saved where a choice is saved so
// the Settings page shows what runs.
func TestSeedStrataLaunchModel_StartsAFirstStrataOnTheEnginesOwnPick(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this stand-in CLI is a POSIX shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	cli := filepath.Join(dir, "strata")
	writeStrataPlanScript(t, cli, calls,
		`{"ok": true, "plan": {"settings": {"family": "inkling-2-mini", "model": "GSQ-RCO-IQ3_S"}}}`)

	e, st := strataPlanExecutor(t, cli)
	st.lockOperation()
	defer st.unlockOperation()

	require.NoError(t, e.seedStrataLaunchModel(t.Context(), st, "strata"))

	st.mu.Lock()
	args := append([]string{}, st.plat.Runtime.LaunchArgs...)
	st.mu.Unlock()
	text := strings.Join(args, " ")
	assert.Contains(t, text, "--family inkling-2-mini --model GSQ-RCO-IQ3_S",
		"a first start should run the model the engine picked: %s", text)
	assert.NotContains(t, text, "q2_0", "the manifest's default should not survive it: %s", text)

	// What PAIR owns still surrounds the model it did not choose: the engine's
	// preset name, its access kind, and the port PAIR assigns. The stored
	// arguments hold only the editable part, so this reads the assembled
	// command rather than the file.
	launch, err := launchForState(st, 17832, false)
	require.NoError(t, err, "the seeded launch text must still assemble")
	assembled := strings.Join(append([]string{launch.Bin}, launch.Args...), " ")
	assert.Contains(t, assembled, "--save-preset pair",
		"the preset PAIR stops by name is not the model choice's to drop: %s", assembled)
	assert.Contains(t, assembled, "--access local",
		"the access kind is not the model choice's to change: %s", assembled)
	assert.Contains(t, assembled, "--port 17832", "the port stays PAIR's: %s", assembled)

	// Asking the engine is what happened, in the form that cannot change anything.
	body, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Contains(t, string(body), "launch --plan --output json")
}

// TestSeedStrataLaunchModel_LeavesAChosenModelAlone is the guard that matters
// most: a person who loaded a model, edited their launch text, or uses a manifest
// of their own must never find PAIR has moved their engine to another model.
func TestSeedStrataLaunchModel_LeavesAChosenModelAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this stand-in CLI is a POSIX shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	cli := filepath.Join(dir, "strata")
	writeStrataPlanScript(t, cli, calls, `{"ok": true, "plan": {"settings": {"family": "x", "model": "y"}}}`)

	e, st := strataPlanExecutor(t, cli)
	st.mu.Lock()
	st.plat.Runtime.LaunchArgs = []string{"launch", "--family", "gyro", "--model", "fp8", "--port", "17832"}
	st.mu.Unlock()

	st.lockOperation()
	err := e.seedStrataLaunchModel(t.Context(), st, "strata")
	st.unlockOperation()

	require.NoError(t, err)
	st.mu.Lock()
	text := strings.Join(st.plat.Runtime.LaunchArgs, " ")
	st.mu.Unlock()
	assert.Contains(t, text, "--family gyro --model fp8", "the chosen model must survive: %s", text)
	_, statErr := os.ReadFile(calls)
	require.ErrorIs(t, statErr, os.ErrNotExist,
		"asking the engine at all is wrong once a model has been chosen")
}

// TestSeedStrataLaunchModel_KeepsTheManifestsModelWhenTheEngineCannotAnswer is
// the failure path: an engine that does not reply is a reason to log, not a
// reason to refuse to start.
func TestSeedStrataLaunchModel_KeepsTheManifestsModelWhenTheEngineCannotAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this stand-in CLI is a POSIX shell script")
	}
	dir := t.TempDir()
	cli := filepath.Join(dir, "strata")
	// A CLI that cannot plan: it refuses, as Strata's does for a machine it
	// cannot size.
	writeStrataPlanScript(t, cli, filepath.Join(dir, "calls.log"), "")

	e, st := strataPlanExecutor(t, cli)
	st.lockOperation()
	err := e.seedStrataLaunchModel(t.Context(), st, "strata")
	st.unlockOperation()

	require.Error(t, err, "the reason belongs in the log the Warn line carries")
	st.mu.Lock()
	args := append([]string{}, st.plat.Runtime.LaunchArgs...)
	st.mu.Unlock()
	assert.Empty(t, args, "a refusal must not write launch arguments")
}

// writeStrataPlanScript writes a stand-in strata CLI that answers the plan call
// with body (empty answers with a refusal, as a CLI that cannot size the machine
// does) and records every invocation it is given.
func writeStrataPlanScript(t *testing.T, path, calls, body string) {
	t.Helper()
	answer := "printf '%s\\n' " + shellQuote(body)
	if body == "" {
		answer = "printf 'cannot plan a launch: no model fits\\n' >&2; exit 2"
	}
	script := "#!/bin/sh\necho \"$*\" >> " + shellQuote(calls) + "\n" + answer + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
