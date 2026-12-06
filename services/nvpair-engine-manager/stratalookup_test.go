// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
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
