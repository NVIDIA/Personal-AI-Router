// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"nvpair-shared/engines"
)

// Strata's downloadable models are the vendor's own moving target: it adds
// families and quantizations more often than PAIR releases, so any list PAIR
// keeps is wrong within days, and a wrong list is worse than none because the
// person cannot tell them apart. The CLI that will install the model is the
// only thing that knows what it accepts, and it says so when it refuses an
// argument, so the lookup asks by refusing rather than reading a table.
//
// The probes are deliberately invalid calls, and only that: `install` with a
// real family and a real quantization downloads regardless of --no-start and
// regardless of whether anything is attached to its stdin. Nothing here can
// start a transfer, because nothing here names a real model.

const (
	// strataProbeToken goes where a model or family name belongs. It matches no
	// family and no quantization, so the CLI rejects the call and prints the
	// choices it does accept.
	strataProbeToken = "__pair_probe__"

	// strataProbeTimeout bounds one probe. A healthy one takes under a second;
	// this is the wait when the CLI is starting a Python interpreter that is
	// cold, or being replaced by an update while PAIR asks.
	strataProbeTimeout = 30 * time.Second

	// strataLookupTimeout bounds the whole enumeration: one call for the
	// families, one for the quantizations, and one per family in the common
	// case, with a few retries. Measured at three seconds against a real
	// install; this is the ceiling, not the expectation.
	strataLookupTimeout = 3 * time.Minute
)

// strataProbeFunc runs the strata CLI and returns everything it printed.
// Probes are expected to exit non-zero -- that is how they answer -- so the
// runner's error is reported but the text is what matters.
type strataProbeFunc func(ctx context.Context, args ...string) (string, error)

var (
	// strataFamilyChoicesRe matches argparse refusing a family: "error: argument
	// --family: invalid choice: 'X' (choose from a, b, c)". This is the parser
	// that will validate the family PAIR later installs, so it cannot disagree
	// with itself about what exists.
	strataFamilyChoicesRe = regexp.MustCompile(`(?s)argument --family: invalid choice: '[^']*' \(choose from ([^)]+)\)`)

	// strataGlobalTagsRe matches "There is no model called 'X'. Did you mean
	// 'Y'? Models: A, B, C." -- every quantization the CLI knows, which doubles
	// as the list of probes to try against a family.
	strataGlobalTagsRe = regexp.MustCompile(`(?m)^.*Models: (.+?)\s*$`)

	// strataOffersRe matches "Qwen3.8-Flash-Next has no size GSQ-RCO-IQ3_S. It
	// offers: Q2_0, IQ2_XS, IQ3_XXS, IQ3_S." The group before it is the family's
	// own display title, which is the friendliest name the vendor publishes for
	// a row, and the list is every quantization of that family.
	strataOffersRe = regexp.MustCompile(`(?m)^(.*?) has no size \S+\. It offers: (.+?)\.?\s*$`)
)

// strataModelLookup is the enumeration of what this machine's strata CLI will
// install and serve, as rows of the model catalog.
type strataModelLookup struct {
	run strataProbeFunc
}

// models returns one row per family and quantization the engine itself offers.
// It fails rather than returning a partial list: a family that answers with
// nothing, or a quantization that appears nowhere the lookup can see it, means
// the CLI's wording changed, and the only honest answer then is no rows.
func (l strataModelLookup) models(ctx context.Context) ([]CatalogModel, error) {
	ctx, cancel := context.WithTimeout(ctx, strataLookupTimeout)
	defer cancel()

	familyOut, err := l.run(ctx, "install", "--family", strataProbeToken)
	if err != nil && familyOut == "" {
		return nil, fmt.Errorf("asking strata for its model families: %w", err)
	}
	families := strataFamilyChoices(familyOut)
	if len(families) == 0 {
		return nil, errors.New("strata did not report any model families")
	}

	tagsOut, _ := l.run(ctx, "launch", "--plan", "--model", strataProbeToken)
	everyTag := strataGlobalTags(tagsOut)
	if len(everyTag) == 0 {
		return nil, errors.New("strata did not report any model quantizations")
	}

	var rows []CatalogModel
	for _, family := range families {
		title, tags, err := l.familyModels(ctx, family, everyTag)
		if err != nil {
			return nil, err
		}
		for _, tag := range tags {
			if !slices.Contains(everyTag, tag) {
				// Worth a line and not a failure: the family named this one
				// itself, so the row is the family's own answer, but the two
				// lists are meant to agree and no longer do.
				slog.Warn("strata offered a quantization its own list does not carry",
					"family", family, "model", tag)
			}
			rows = append(rows, CatalogModel{
				// The id is what PAIR installs with and what it launches with, so
				// it is the pair the two commands take -- and it must stay a
				// pair, because one quantization name belongs to several
				// families: Q8_0 is offered by three of them.
				ID:     family + "/" + tag,
				Name:   family + "/" + tag,
				Family: family,
				Tags:   strataRowTags(title, tag),
			})
		}
	}
	if len(rows) == 0 {
		return nil, errors.New("strata reported families but no models in any of them")
	}
	slog.Info("read the strata model list from the engine",
		"families", len(families), "models", len(rows))
	return rows, nil
}

// familyModels asks one family what it carries. A probe is refused with the
// family's list only when the probe names a quantization that exists in some
// other family; name one the family owns and the CLI instead prints a plan, so
// a family is probed with several quantizations until one is refused. Every
// probe is read-only: a plan says so itself, "Nothing was changed."
func (l strataModelLookup) familyModels(ctx context.Context, family string, probes []string) (title string, tags []string, err error) {
	for _, probe := range probes {
		out, runErr := l.run(ctx, "launch", "--plan", "--family", family, "--model", probe)
		if title, tags, ok := strataOffers(out); ok {
			return title, tags, nil
		}
		if runErr != nil && out == "" {
			return "", nil, fmt.Errorf("asking strata for the models of family %q: %w", family, runErr)
		}
	}
	return "", nil, fmt.Errorf(
		"strata did not list the models of family %q; the installed CLI does not answer the way this lookup reads it", family)
}

// strataFamilyChoices reads the family names argparse accepts.
func strataFamilyChoices(out string) []string {
	return strataList(strataFirstMatch(strataFamilyChoicesRe, out))
}

// strataGlobalTags reads every quantization the CLI names.
func strataGlobalTags(out string) []string {
	return strataList(strataFirstMatch(strataGlobalTagsRe, out))
}

// strataOffers reads one family's answer: its display title and its
// quantizations, or ok=false when the text is not that answer.
func strataOffers(out string) (title string, tags []string, ok bool) {
	match := strataOffersRe.FindStringSubmatch(out)
	if match == nil {
		return "", nil, false
	}
	tags = strataList(match[2])
	if len(tags) == 0 {
		return "", nil, false
	}
	// The CLI prefixes its messages with its own name, which is not part of the
	// family's title and would read as part of the model's name.
	title = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(match[1]), "strata:"))
	return title, tags, true
}

// strataList splits a comma-separated list the CLI printed, dropping the blanks
// that argparse's own spacing leaves behind.
func strataList(list string) []string {
	if strings.TrimSpace(list) == "" {
		return nil
	}
	parts := strings.Split(list, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if item := strings.Trim(strings.TrimSpace(part), "."); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func strataFirstMatch(re *regexp.Regexp, out string) string {
	match := re.FindStringSubmatch(out)
	if match == nil {
		return ""
	}
	return match[1]
}

// strataRowTags labels a row the way the catalog's other sources do: the model
// it belongs to and the quantization, so a search for either finds it.
func strataRowTags(title, tag string) []string {
	tags := make([]string, 0, 2)
	if title != "" {
		tags = append(tags, title)
	}
	return append(tags, tag)
}

// strataCatalogModels lists what this machine's strata install can be given, by
// asking the CLI it will run. Detection supplies the executable, so the list
// always describes the install PAIR would actually download with.
func (e *Executor) strataCatalogModels(ctx context.Context) ([]CatalogModel, error) {
	st, err := e.state(engines.NameStrata)
	if err != nil {
		return nil, err
	}
	// Detection has to run here rather than be trusted from an earlier call:
	// the CLI may live where the engine's own component pointer says, which is
	// only known once detection has looked, and asking a stale or default path
	// would fail with a missing-file error instead of naming the models that
	// install does have.
	if installed, err := e.Detect(engines.NameStrata); err != nil {
		return nil, err
	} else if !installed {
		return nil, errors.New("strata is not installed, so its models cannot be listed")
	}
	cli := st.resolvedCLI(st.plat.Runtime)
	if cli == "" {
		return nil, errors.New("the strata CLI was not found, so its models cannot be listed")
	}
	lookup := strataModelLookup{run: func(ctx context.Context, args ...string) (string, error) {
		return probeStrataCLI(ctx, cli, args...)
	}}
	return lookup.models(ctx)
}

// probeStrataCLI runs one probe and returns everything it printed. The exit
// status is ignored on purpose: the probes are refused calls, and the refusal
// is the answer.
func probeStrataCLI(ctx context.Context, cli string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, strataProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, args...)
	configureSysProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), fmt.Errorf("strata probe timed out: %w", ctx.Err())
	}
	return string(out), err
}
