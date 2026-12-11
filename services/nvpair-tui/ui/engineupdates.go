// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"nvpair-tui/rpc"

	tea "github.com/charmbracelet/bubbletea"
)

type engineUpdateOffer struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	InstallType    string `json:"installType"`
	DownloadURL    string `json:"downloadUrl"`
}

type engineUpdateCheckFailure struct {
	Reason        string `json:"reason"`
	LastSuccessAt int64  `json:"lastSuccessAt"`
	NextRetryAt   int64  `json:"nextRetryAt"`
}

// On a short screen keep the reason first, then the next retry, then history.
func (failure *engineUpdateCheckFailure) details(width, rows int) string {
	reason := "Update check failed."
	if failure.Reason == "github-rate-limit" {
		reason = "Update check hit GitHub rate limit."
	}
	lines := []string{reason}
	const localTime = "2006-01-02 15:04 MST"
	if failure.NextRetryAt > 0 {
		lines = append(lines, "Next retry around "+time.UnixMilli(failure.NextRetryAt).Format(localTime))
	}
	if failure.LastSuccessAt > 0 {
		lines = append(lines, "Last successful check "+time.UnixMilli(failure.LastSuccessAt).Format(localTime))
	} else {
		lines = append(lines, "No successful check this session.")
	}
	var visible []string
	for _, line := range lines {
		wrapped := indentWrap(line, width)
		rows -= countLines(wrapped)
		if rows < 0 {
			break
		}
		visible = append(visible, wrapped)
	}
	return strings.Join(visible, "\n")
}

// The engine manager decides when to ask the vendor and reports the result in
// each engine's status. This screen only remembers an apply it started. A new
// screen or installation gets a new state, and an outstanding apply reply
// carries that pointer so it can only change the original row.
type engineUpdateState struct {
	apply *engineUpdateOperation
}

// The terminal progress frame and the RPC reply can arrive in either order.
type engineUpdateOperation struct {
	terminal string
	detached bool
}

func (offer *engineUpdateOffer) valid() bool {
	// These values will be written to a terminal, including on a peer's behalf.
	printable := func(s string, limit int) bool {
		return s != "" && len(s) <= limit && strings.IndexFunc(s, func(r rune) bool { return r < '!' || r > '~' }) < 0
	}
	if !printable(offer.CurrentVersion, 128) || !printable(offer.LatestVersion, 128) {
		return false
	}
	if offer.InstallType == "managed" {
		return true
	}
	if offer.InstallType != "external" || !printable(offer.DownloadURL, 2048) {
		return false
	}
	u, err := url.Parse(offer.DownloadURL)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func (d *nodeDetail) engineUpdateOffer(engine string) *engineUpdateOffer {
	if entry := d.engineUpdates[engine]; entry != nil && entry.apply != nil {
		return nil
	}
	if d.enginesStale || !d.enginesQueryable() {
		return nil
	}
	for _, e := range d.engines {
		if e.Engine == engine && e.Installed && e.Update != nil && e.Update.valid() {
			return e.Update
		}
	}
	return nil
}

// An engine that is gone from the inventory takes its pending apply with it, so
// a replacement installation starts clean. The entry-pointer guard still stops
// a late result for the old installation from touching the new one.
func (d *nodeDetail) dropRemovedEngineUpdates() {
	for id := range d.engineUpdates {
		if !slices.ContainsFunc(d.engines, func(e engineStatus) bool { return e.Engine == id && e.Installed }) {
			delete(d.engineUpdates, id)
		}
	}
}

// The applied release is no longer an offer. The engine manager's next status
// confirms it; until then the screen must not offer the same update again.
func (d *nodeDetail) dropEngineOffer(engine string) {
	for i := range d.engines {
		if d.engines[i].Engine == engine {
			d.engines[i].Update = nil
		}
	}
}

type engineUpdateAppliedMsg struct {
	engineOpMsg
	entry *engineUpdateState
}

func (d *nodeDetail) applyEngineUpdate(e *engineStatus) tea.Cmd {
	if e == nil || !e.Installed {
		return nil
	}
	offer := d.engineUpdateOffer(e.Engine)
	if offer == nil || offer.InstallType != "managed" {
		return nil
	}
	entry := d.engineUpdates[e.Engine]
	if entry == nil {
		entry = &engineUpdateState{}
		d.engineUpdates[e.Engine] = entry
	}
	entry.apply = &engineUpdateOperation{}
	d.refreshEngines()
	d.status.busy("updating %s on %s...", e.label(), d.node.name)
	// Match the desktop's remote transfer budget for a full engine download.
	const updateBudget = 6 * time.Hour
	engine := e.Engine
	op := engineOps["update"]
	return d.own(callEngine(d.client, d.nodeArg(), engine, op.method, updateBudget, func(_ *rpc.Message, err error) tea.Msg {
		return engineUpdateAppliedMsg{classifyOpResult(op.what, engine, "update", err), entry}
	}))
}

func (d *nodeDetail) finishEngineUpdate(msg engineUpdateAppliedMsg) tea.Cmd {
	entry := d.engineUpdates[msg.engine]
	if entry != msg.entry || entry.apply == nil {
		return nil
	}
	if msg.detached && entry.apply.terminal == "" {
		entry.apply.detached = true
		if !d.promptArmed() {
			d.status.info("update %s on %s is continuing in the background", d.engineLabel(msg.engine), d.node.name)
		}
		return nil
	}
	switch {
	case msg.detached:
		// The terminal frame already reported the outcome.
		if entry.apply.terminal == "done" {
			d.dropEngineOffer(msg.engine)
		}
	case msg.err != nil:
		if !d.promptArmed() {
			d.status.error("update %s on %s failed: %s", d.engineLabel(msg.engine), d.node.name, msg.err)
		}
	default:
		d.dropEngineOffer(msg.engine)
		if !d.promptArmed() {
			d.status.ok("updated %s on %s", d.engineLabel(msg.engine), d.node.name)
		}
	}
	entry.apply = nil
	d.refreshEngines()
	return nil
}

func (d *nodeDetail) showEngineUpdateProgress(engine, stage string, percent *int, failure string) tea.Cmd {
	if !d.promptArmed() {
		switch stage {
		case "done":
			d.status.ok("updated %s on %s", d.engineLabel(engine), d.node.name)
		case "failed":
			d.status.error("update %s on %s failed: %s", d.engineLabel(engine), d.node.name, failure)
		default:
			d.status.busy("update %s on %s: %s%s", d.engineLabel(engine), d.node.name, stage, progressPercent(percent))
		}
	}
	entry := d.engineUpdates[engine]
	if entry == nil || entry.apply == nil || (stage != "done" && stage != "failed") {
		return nil
	}
	entry.apply.terminal = stage
	if entry.apply.detached {
		return d.finishEngineUpdate(engineUpdateAppliedMsg{engineOpMsg{engine: engine, detached: true}, entry})
	}
	return nil
}
