// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"nvpair-shared/enginesettings"
	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// detailPane is which half of the node detail screen has the keyboard.
type detailPane int

const (
	detailEngines detailPane = iota
	detailModels
)

// detailInputMode is which text field, if any, is capturing keys.
type detailInputMode int

const (
	detailInputNone detailInputMode = iota
	detailInputModelName
	detailInputEnginePort
	detailInputProxyPort
	// detailInputLaunchArgs edits the arguments and environment an engine is
	// started with, in the notation LAUNCH_TEXT.md describes.
	detailInputLaunchArgs
	// detailInputCustomPort edits the Custom facade's listen port. It is not one
	// of the three engine settings: Custom fronts endpoints rather than a process
	// this node starts, so it has no launch, no launch arguments, and no revision
	// to write against - a port on its own plane, with a field of its own.
	detailInputCustomPort
)

// nodeDetail is the drill-down for one machine: its engines and the models each
// engine holds, with the operations that apply to them.
//
// It is a full-screen screen rather than a split pane under the table. Engines
// and models are both lists needing their own selection and their own verbs, and
// six rows at the bottom of a table cannot carry that without becoming a
// puzzle. It is also why the model list finally exists at all: the operations
// were always available on the broker, but there was nowhere to put them.
//
// Local and remote nodes differ in what they permit. The engine manager has
// remote install, start, stop, the four model operations, and download
// cancellation, but no remote restart, uninstall, or port change — those need
// process ownership on the target host — so those verbs are hidden rather than
// offered and then failed.
type nodeDetail struct {
	client *rpc.Client
	node   nodeRow

	engines               []engineStatus
	engineUpdates         map[string]*engineUpdateState
	nextEngineUpdateCheck time.Time
	engineTable           table.Model
	models                modelsResult
	modelTable            table.Model
	modelRows             []detailModelRow
	pane                  detailPane
	// proxy carries the client-facing endpoint ports for this machine, so the
	// port a client connects to sits beside the engine it reaches. Left nil for
	// a peer, whose proxies we do not configure.
	proxy *proxyTracker

	// custom is this node's custom-endpoint configuration, read once when
	// the screen opens through custom/list. Read-only on purpose: an
	// endpoint is configuration, edited on the node that owns it, not while
	// browsing engines - and none of the four model operations means
	// anything on a Custom endpoint (see modelCmd's unmanaged refusal).
	custom customSection

	// catalog is the open download browser, nil when it is closed. It replaces
	// the whole detail screen while up: it is a list needing its own search and
	// selection, which does not fit alongside two other tables.
	catalog *catalogBrowser

	// pending is a destructive action waiting for confirmation. Deleting a model
	// throws away gigabytes that have to be downloaded again; uninstalling an
	// engine keeps its models but still costs a reinstall. Both keys sit among
	// the harmless ones — d beside enter, u beside s and x — so a slip is easy.
	//
	// The target is captured here at arm time rather than re-read on confirm,
	// because this list re-sorts underneath the cursor whenever a download
	// finishes or a peer republishes its inventory.
	pending *pendingDestructive

	// downloads is every model download known to be in flight on this node,
	// oldest first: the ones this screen started and any other its progress
	// feed reports. It is what the cancel key chooses from, and it holds the
	// model as well as the engine because an engine queues downloads rather
	// than refusing them.
	downloads []detailDownload
	// latestAttempts is the attempt each model's newest download on this
	// screen was given, keyed by its engine and model alone, and kept once
	// that download ends: a reply carrying any other attempt is about a
	// download of the model that was started before it.
	latestAttempts map[detailDownload]int

	// settings is the last settings snapshot seen per engine, keyed by engine
	// name. Fetched when the operator asks to edit rather than for every engine
	// on open, and refreshed by engine:settings-changed.
	//
	// Every write carries the revision from here, which is what makes a
	// concurrent edit fail loudly instead of overwriting silently.
	settings map[string]enginesettings.Snapshot
	// settingsWanted is the edit the operator asked for while its snapshot was
	// still being fetched, so the right field opens once it arrives.
	settingsWanted *pendingSettingsEdit
	// settingsConfirm is an applied change waiting on "y" because the backend
	// said it would restart the engine.
	settingsConfirm *enginesettings.Request
	// settingsAwaited is the write whose outcome this screen is waiting to see,
	// so the outcome reported is this screen's and not another client's.
	settingsAwaited *awaitedSettings
	// settingsEngine is the engine the open settings field was opened for. The
	// write goes to it rather than to wherever the cursor now sits, which is
	// not necessarily the same row.
	settingsEngine string

	// refreshGen retires remote engine ticks from previous detail screens.
	refreshGen int
	// enginesStale marks the engine list as last-known rather than current,
	// because the most recent read of it failed. Held as state rather than
	// announced, since the read repeats on a timer.
	enginesStale bool
	// enginesHidden and modelsHidden record that the last frame had no room
	// for that list. Its keys are refused while it is off screen, or they act
	// on a row the operator cannot see.
	enginesHidden bool
	modelsHidden  bool

	input  textinput.Model
	mode   detailInputMode
	status toast

	width, height int
}

// awaitedSettings identifies one write, by engine and by the request id it
// carried.
//
// The engine alone is not enough. Snapshots for an engine arrive whenever
// anyone changes it — the desktop app, another operator — and one of those
// arriving mid-apply would otherwise be reported as this screen's result. The
// broker stamps every snapshot with the request that produced it, so the pair
// picks out this screen's write and nobody else's.
type awaitedSettings struct {
	engine    string
	requestID string
}

// pendingSettingsEdit is an edit waiting for the snapshot it needs.
//
// Opening a field requires the current value and the revision to write against,
// and both arrive with the snapshot. Rather than block the interface on the
// round trip, the request is remembered and the field opens when it lands.
type pendingSettingsEdit struct {
	engine string
	mode   detailInputMode
}

// detailModelRow is one row of the model list: a model and the engine serving it.
type detailModelRow struct {
	engine string
	model  string
	loaded bool
	// loadKnown is whether the engine reports what it has in memory at all.
	// One with no way to say leaves loaded meaningless, not false.
	loadKnown bool
}

// detailDownload is one model download in flight, named the way a cancel
// names it, and numbered when a screen first saw it.
//
// A cancel names a download by engine and model alone, so only that number
// tells a retry of a model from the attempt before it. A reply to a pull or a
// cancel carries the attempt it was sent for, and one that arrives after that
// attempt has ended and the model has been started again leaves the retry
// alone, running or ended.
//
// A download a screen starts is also sent with an opId, which the engine
// manager names on its frames, so they are told apart by attempt too; see
// followDownload. One picked up from the feed is kept with none: the opIds a
// frame names are the requests running as the download, which change as
// requests join and leave it. Its frames are matched by engine and model, so
// the window that leaves stays open for it: a progress frame of one this
// screen cancelled, arriving after the cancel's acknowledgement, tracks it
// again until its last frame, and on a peer's screen, whose frames for two
// downloads are relayed independently, a stopped download's last frame can
// arrive after a retry an earlier visit started was picked up, and retire the
// retry until its next frame.
type detailDownload struct {
	engine  string
	model   string
	attempt int
	// opID is the opId the download was sent with, set only on one this
	// screen started.
	opID string
}

// sameModel reports whether two downloads are of the same model on the same
// engine, whichever attempts they are.
func (dl detailDownload) sameModel(other detailDownload) bool {
	return dl.engine == other.engine && dl.model == other.model
}

type detailEnginesMsg struct {
	engines []engineStatus
	err     error
}

type detailModelsMsg struct {
	models modelsResult
	err    error
}

var (
	detailBackKey    = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back"))
	detailPaneKey    = key.NewBinding(key.WithKeys("left", "right", "h", "l"), key.WithHelp("h/l", "pane"))
	detailInstallKey = key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "install"))
	detailUpdateKey  = key.NewBinding(key.WithKeys("U"), key.WithHelp("U", "update"))
	detailStartKey   = key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "start"))
	detailStopKey    = key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "stop"))
	detailRestartKey = key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "restart"))
	detailUninstKey  = key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "uninstall"))
	detailConfirmKey = key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "confirm"))
	// In the engines pane only, so these do not collide with the models pane's
	// p (browse) or e (eject). Each is mnemonic where it applies: e for the
	// engine's own port, p for the proxy fronting it.
	detailPortKey  = key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "engine port"))
	detailProxyKey = key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "proxy port"))
	// The Custom facade's port is not one of those three fields: it fronts a class
	// of external endpoints rather than a process, so there is no engine under the
	// cursor to hold it and no revision to write it against. c for "custom" -
	// unused in the engines pane; the catalog browser's c is a different screen.
	detailCustomPortKey = key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "custom port"))

	// a for arguments, the word the backend's own notation uses. Free in this
	// screen: the letter is taken on the Nodes list and the Jobs tab, but those
	// are other views, and this one is full-screen.
	detailArgsKey       = key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "arguments"))
	detailPullKey       = key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "browse models"))
	detailPullByNameKey = key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "download by name"))
	detailLoadKey       = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "load"))
	detailEjectKey      = key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "eject"))
	detailDeleteKey     = key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "delete"))
	// Beside the keys that start a download. The catalog browser's own c
	// never collides with it: the browser holds every key while it is open.
	detailCancelPullKey = key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "cancel download"))
)

// detailRefreshes numbers engine polling chains so a screen continues its own.
// Package-level rather than per-screen because each detail screen is a new value
// and the point is to differ from every previous one.
var detailRefreshes int

// downloadAttempts numbers the downloads every detail screen tracks, for the
// same reason: a screen's replies outlive it and reach the next screen of its
// node, which must not give a download of its own a number one of them
// carries.
var downloadAttempts int

// endedDownloads holds the opId of every download a screen started that has
// since ended, by its outcome frame or by a reply that says so, so that a late
// frame naming it changes nothing while no download of its model is in flight
// on the screen; see followDownload. Package-level for the same reason: the
// replies and frames of a screen's downloads outlive it. A late frame trails
// its download's end by moments, so only the latest endedDownloadsKept are
// held, endedOrder listing them oldest first.
var (
	endedDownloads = map[string]bool{}
	endedOrder     []string
)

// endedDownloadsKept is far more downloads than can end in the moments a late
// frame trails its download's end by.
const endedDownloadsKept = 256

func newNodeDetail(client *rpc.Client, node nodeRow) *nodeDetail {
	ti := textinput.New()
	detailRefreshes++
	d := &nodeDetail{
		client:                client,
		node:                  node,
		engineTable:           newTable(detailEngineColumns(defaultTableWidth, !node.self)),
		modelTable:            newTable(detailModelColumns(defaultTableWidth)),
		input:                 ti,
		refreshGen:            detailRefreshes,
		engineUpdates:         make(map[string]*engineUpdateState),
		nextEngineUpdateCheck: time.Now().Add(updateCheckInterval),
	}
	if node.self {
		d.proxy = newProxyTracker()
	}
	// A remote node's models are already in the discovery snapshot the broker
	// enriched, so the list is populated before any request completes.
	d.models = modelsResult{
		Models:             node.models,
		ModelsByEngine:     node.modelsByEngine,
		LoadedByEngine:     node.loadedByEngine,
		DownloadedByEngine: node.downloadedByEngine,
	}
	d.refreshModels()
	return d
}

// detailEngineColumns is the engine table's layout.
//
// On this machine it carries both ports side by side. They are easy to confuse —
// ENGINE PORT is where the engine itself listens, PROXY PORT is where the proxy
// fronting that engine listens, which is the one clients connect to — and having
// them in two different places was exactly what made the distinction unclear.
// A peer's proxies are not ours to configure, so the column is local-only.
func detailEngineColumns(w int, remote bool) []table.Column {
	cols := []column{
		flexCol("ENGINE", 10, 1),
		fixedCol("INSTALLED", 9),
		fixedCol("RUNNING", 8), // fits "starting"
		fixedCol("HEALTHY", 7),
		fixedCol("ENGINE PORT", 11),
	}
	if !remote {
		cols = append(cols, fixedCol("PROXY PORT", 10))
	}
	return layoutColumns(w, cols)
}

func detailModelColumns(w int) []table.Column {
	return layoutColumns(w, []column{
		flexCol("MODEL", 12, 2),
		fixedCol("ENGINE", 10),
		fixedCol("LOADED", 6),
	})
}

// remote reports whether this detail screen targets another machine, which
// decides both the RPC variants used and the verbs offered.
func (d *nodeDetail) remote() bool { return !d.node.self }

// nodeArg is the node parameter the remote engine methods take, empty for this
// machine so the local methods are used.
func (d *nodeDetail) nodeArg() string {
	if d.remote() {
		return d.node.key
	}
	return ""
}

func (d *nodeDetail) Init() tea.Cmd {
	cmds := []tea.Cmd{d.enginesCmd(), d.modelsCmd()}
	// The endpoint read joins the open-time batch: configuration a peer
	// keeps, like the engine list, is asked once on opening and never
	// subscribed to, and it is skipped entirely where no answer exists
	// (customQueryable).
	if cmd := d.customCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// The facade port is a second call rather than a second field of the same
	// reply because the two questions have different authorities - persisted
	// configuration versus a live listener - and a node can answer one and refuse
	// the other. Asked on the same one-shot terms, and skipped on the same
	// conditions (customQueryable).
	if cmd := d.customPortCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if d.proxy != nil {
		cmds = append(cmds, d.proxy.init(d.client))
	}
	if d.remote() {
		cmds = append(cmds, detailEnginesTickCmd(d.refreshGen))
	}
	return tea.Batch(cmds...)
}

// remoteEngineRefresh is how often an open remote detail re-reads the peer's
// engines. Each read crosses the cluster to another machine, and engine
// lifecycle changes in seconds, not milliseconds.
const remoteEngineRefresh = 5 * time.Second

// detailEnginesTickMsg re-reads a remote node's engines. gen scopes it to one
// screen, so reopening the same node cannot extend a previous screen's chain.
type detailEnginesTickMsg struct{ gen int }

func detailEnginesTickCmd(gen int) tea.Cmd {
	return tea.Tick(remoteEngineRefresh, func(time.Time) tea.Msg {
		return detailEnginesTickMsg{gen: gen}
	})
}

func (d *nodeDetail) enginesCmd() tea.Cmd {
	if !d.enginesQueryable() {
		// Asking would fail every time, and the failure is indistinguishable
		// from the node being down — which is how an unpaired machine came to
		// be reported as "not answering" while its hardware readout, which
		// needs no pairing, updated beside it.
		return nil
	}
	method, params := "engine:get-installed", map[string]any{}
	if d.remote() {
		method = "engine:remote-get-installed"
		params["node"] = d.node.key
	}
	return d.own(call(d.client, method, params, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return detailEnginesMsg{err: err}
		}
		var r struct {
			Engines []engineStatus `json:"engines"`
		}
		decodeOrLog(method, msg.Result, &r)
		return detailEnginesMsg{engines: r.Engines}
	}))
}

// detailReply is the reply to a command a detail screen sent, addressed to the
// node that screen shows. Every broker call the screen makes goes out through
// own, so a reply that outlives its screen is recognised in one place rather
// than by a check on each kind of message.
type detailReply struct {
	node string
	msg  tea.Msg
}

// own addresses the reply of a single broker call to this screen's node.
//
// For one call only, not a batch or a sequence: those return a message Bubble
// Tea itself has to unpack, and wrapped they would never run.
func (d *nodeDetail) own(cmd tea.Cmd) tea.Cmd {
	if cmd == nil {
		return nil
	}
	node := d.node.key
	return func() tea.Msg {
		msg := cmd()
		if msg == nil {
			return nil
		}
		return detailReply{node: node, msg: msg}
	}
}

// followNode brings the screen's copy of its node up to date with the Nodes
// list's latest merge; found is false once the node has dropped out of every
// feed.
//
// The row is copied when the screen opens, and presence and membership come
// from feeds this screen does not read itself — the cluster roster among them.
// Without this a peer that went away or left the cluster went on reading
// "Online" and "Member" here until the screen was reopened.
func (d *nodeDetail) followNode(row nodeRow, found bool) {
	was := d.node.membership
	oldKey := d.node.key
	hardwareHeight := d.hardwareHeight()
	if found {
		// Manual association can arrive after opening the detail, and its key
		// can change after authentication. Keep the full merged row so later
		// updates follow that same entry through promotion or proof withdrawal.
		d.node = row
		if d.remote() {
			d.models = modelsResult{
				Models: row.models, ModelsByEngine: row.modelsByEngine,
				LoadedByEngine:     row.loadedByEngine,
				DownloadedByEngine: row.downloadedByEngine,
			}
			d.refreshModels()
		}
	} else {
		d.node.presence = presenceOffline
		d.node.membership = membershipNone
		d.node.info = nil
	}
	if d.hardwareHeight() != hardwareHeight {
		d.sizeEngineTable()
	}
	// Leaving the cluster puts the engines out of reach, so the list read while
	// it was a member offers controls that can no longer do anything. It goes,
	// and the empty-list hint says why. Rejoining needs nothing here: the
	// engine poll asks again once the node is queryable.
	if d.remote() && (oldKey != d.node.key || was == membershipMember && d.node.membership != membershipMember) {
		d.engines = nil
		clear(d.engineUpdates)
		d.enginesStale = false
		d.refreshEngines()
		// The endpoint list rode the same trusted channel as the engine
		// list, so leaving the cluster strands it the same way. Dropping it
		// before the re-size takes the section out with it.
		d.custom = customSection{}
		d.sizeEngineTable()
	}
}

// enginesQueryable reports whether this node's engine list can be fetched at
// all.
//
// A peer answers engine:remote-* over pin-based mTLS, and a pin only exists
// for a machine in this cluster — so for anything else the question cannot be
// asked, rather than being asked and going unanswered. The two look identical
// from here once the call fails, which is why this is decided before the call
// rather than read out of its error.
//
// The broker can independently supply public hardware previews for unpaired
// nodes, while their engine controls remain out of reach.
func (d *nodeDetail) enginesQueryable() bool {
	return !d.remote() || d.node.membership == membershipMember
}

// modelsCmd asks the engine manager for this machine's inventory. A remote
// node's models come from discovery instead, so there is nothing to request.
func (d *nodeDetail) modelsCmd() tea.Cmd {
	if d.remote() {
		return nil
	}
	return d.own(call(d.client, "engine:models", nil, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return detailModelsMsg{err: err}
		}
		var r modelsResult
		decodeOrLog("engine:models", msg.Result, &r)
		return detailModelsMsg{models: r}
	}))
}

func (d *nodeDetail) SetSize(w, h int) {
	d.width, d.height = w, h
	d.engineTable.SetColumns(detailEngineColumns(w, d.remote()))
	d.engineTable.SetWidth(w)
	d.modelTable.SetColumns(detailModelColumns(w))
	d.modelTable.SetWidth(w)
	// The browser replaces this whole screen, so it has to follow a resize too;
	// sizing it only when it opens left it at its original dimensions.
	if d.catalog != nil {
		d.catalog.SetSize(w, h)
	}

	d.sizeEngineTable()
}

// maxEngineRows caps the engine list. There are two engines today, so this is
// headroom rather than a limit; the models list is what should grow.
const maxEngineRows = 6

// sizeEngineTable gives the engine list what it needs, bounded by the cap and
// by leaving the models list a usable minimum.
//
// It is budget-aware, not just content-aware. Sized purely from the engine count
// it was not chrome the models table could shrink against, so on a short
// terminal the two tables together overran the frame and the shell deleted the
// status line — the exact failure the render-time sizing was introduced to make
// impossible.
func (d *nodeDetail) sizeEngineTable() {
	want := min(max(len(d.engines)+tableHeaderRows, 1+tableHeaderRows), maxEngineRows)
	// Everything the engine table must not crowd out: the fixed furniture,
	// the hardware block, the custom-endpoint section, and a minimal models
	// table.
	reserved := detailChromeRows + d.hardwareHeight() + d.customHeight() + (1 + tableHeaderRows)
	if room := d.height - reserved; room < want {
		want = max(room, 1+tableHeaderRows)
	}
	d.engineTable.SetHeight(want)
}

// detailChromeRows is the fixed furniture on the detail screen: the identity
// line, the two section headings, and the blank line between the sections. The
// editor and status line come and go, so View measures those directly rather
// than reserving for them here.
const detailChromeRows = 4

// hardwareHeight is the rows the hardware block occupies, so the model table can
// be sized without rendering it first.
func (d *nodeDetail) hardwareHeight() int {
	// Must agree with hardwareBlock, including its cap — a height that ignored
	// the cap would over-reserve, and one that ignored the truncation line would
	// under-reserve by exactly the row that says devices were dropped.
	lines := max(len(d.hardwareLines()), 1)
	if max := d.hardwareBudget(); lines > max {
		return max
	}
	return lines
}

func (d *nodeDetail) CapturingInput() bool {
	if d.catalog != nil {
		// The browser owns every key while open, not only while its filter is
		// focused: it has its own navigation, so the shell must not act on any
		// of it. This is deliberately unconditional rather than delegated —
		// "is the filter focused" is a weaker question than the one being asked.
		return true
	}
	if d.pending != nil {
		// An armed destructive action answers the next key, whatever it is.
		// Without this the shell's own bindings still fired, so tab or a digit
		// switched away and left the action armed behind an off-screen prompt —
		// to be confirmed by whatever the operator pressed on returning.
		return true
	}
	if d.settingsConfirm != nil {
		// The same, for a settings change that restarts the engine: q would
		// quit instead of answering, and tab would leave the restart armed
		// behind a prompt no longer on screen.
		return true
	}
	if d.settingsWanted != nil {
		// A settings read is in flight and will open a field for the engine it
		// was asked about. Letting the cursor move meanwhile is how a value
		// typed for one engine came to be written to the next row down.
		return true
	}
	return d.mode != detailInputNone
}

// update handles a message, returning a command and whether the detail screen
// should stay open.
func (d *nodeDetail) update(msg tea.Msg) (tea.Cmd, bool) {
	// The open browser owns the keyboard and its own load reply. Everything else
	// still reaches the panes underneath so their state is current on return.
	if d.catalog != nil {
		_, isKey := msg.(tea.KeyMsg)
		_, isLoad := msg.(catalogLoadedMsg)
		if isKey || isLoad {
			cmd, picked, stayOpen := d.catalog.update(msg)
			if !stayOpen {
				engine := d.catalog.engine
				d.catalog = nil
				d.SetSize(d.width, d.height)
				if picked != "" {
					return d.downloadFromCatalog(engine, picked), true
				}
			}
			return cmd, true
		}
	}

	switch msg := msg.(type) {
	case detailReply:
		// Replies are not cancelled when a screen closes, so one sent from
		// another node's screen can land here. Taken, a late engine list or
		// outcome was reported as this machine's, and a late settings read
		// opened this machine's field with the other's value and revision.
		if msg.node != d.node.key {
			return nil, true
		}
		return d.update(msg.msg)

	case detailEnginesMsg:
		if msg.err != nil {
			// Said once, not once every five seconds. A peer that has gone away
			// fails this poll on every tick, and re-firing the toast pinned a
			// raw Go error to the status line and buried every other message
			// behind it. Recorded instead, and rendered as a note beside the
			// engine list, the way an unreachable node's telemetry already is.
			d.enginesStale = true
			d.refreshEngines()
			return nil, true
		}
		d.enginesStale = false
		d.engines = msg.engines
		cmd := d.syncEngineUpdates(false)
		d.refreshEngines()
		d.SetSize(d.width, d.height)
		return cmd, true

	case engineUpdateCheckedMsg:
		return d.receiveEngineUpdateCheck(msg), true

	case engineUpdateAppliedMsg:
		return d.finishEngineUpdate(msg), true

	case TickMsg:
		if !msg.Now.Before(d.nextEngineUpdateCheck) {
			d.nextEngineUpdateCheck = msg.Now.Add(updateCheckInterval)
			return d.syncEngineUpdates(true), true
		}
		return nil, true

	case detailModelsMsg:
		if msg.err != nil {
			d.status.error("load models failed: %s", msg.err)
			return nil, true
		}
		d.models = msg.models
		d.refreshModels()
		return nil, true

	case detailCustomMsg:
		// Recorded, not toasted: the section speaks in its own place, the
		// way an unreachable node's hardware readout does, and the answer
		// arrives verbatim - the unified unavailable message already names
		// the trouble and the fix.
		//
		// The facade port survives the swap. Both Custom reads go out in the
		// open-time batch, so either can land second, and rebuilding the whole
		// section here would drop a port that had already arrived.
		was := d.customHeight()
		if msg.note != "" {
			d.custom = customSection{note: msg.note, port: d.custom.port}
		} else {
			d.custom = customSection{endpoints: msg.endpoints, port: d.custom.port}
		}
		if d.customHeight() != was {
			d.sizeEngineTable()
		}
		return nil, true

	case detailCustomPortMsg:
		// Recorded the same way, and merged into the section rather than
		// replacing it. A port the node did not name (Port 0) is not recorded:
		// this machine's own default says nothing about the node on screen, and a
		// number of that kind gets read as a fact.
		if d.custom.port != msg.port {
			was := d.customHeight()
			d.custom.port = msg.port
			if d.customHeight() != was {
				d.sizeEngineTable()
			}
		}
		return nil, true

	case customPortApplyMsg:
		// The one Custom answer that belongs in the status line, because it
		// replies to a keystroke. No re-measuring: the field only opens with a
		// port line already on the frame, and that line is one row either way.
		d.applyCustomPort(msg)
		return nil, true

	case engineOpMsg:
		// The engine is named in the outcome as well as in the request. On a
		// host running two, "start failed" alone does not say which one.
		what := msg.what
		if label := d.engineLabel(msg.engine); label != "" {
			what += " (" + label + ")"
		}
		switch {
		case msg.err != nil:
			d.status.error("%s failed: %s", what, msg.err)
		case msg.detached:
			d.status.info("%s is continuing in the background - watch for progress", what)
		case msg.stopped:
			d.status.info("%s was stopped before it finished", what)
		default:
			d.status.ok("%s requested", what)
		}
		return nil, true

	case pullDoneMsg:
		d.settlePull(msg)
		return nil, true

	case cancelPullMsg:
		d.settleCancel(msg)
		return nil, true

	case engineSettingsMsg:
		if msg.err != nil {
			d.settingsWanted = nil
			d.status.error("read engine settings failed: %s", msg.err)
			return nil, true
		}
		if d.settings == nil {
			d.settings = map[string]enginesettings.Snapshot{}
		}
		d.settings[msg.snapshot.Engine] = msg.snapshot
		d.reportSettingsOutcome(msg.snapshot)
		// A snapshot arrives either because a field was asked for or because
		// the backend pushed a change. Only the first opens an editor, and only
		// for the engine that was asked about — a push for another engine while
		// the operator waits must not hijack the field.
		if w := d.settingsWanted; w != nil && w.engine == msg.snapshot.Engine {
			d.settingsWanted = nil
			// The "reading settings..." note is sticky, so it has to be
			// replaced rather than left to expire behind the open field.
			d.status.info("editing %s", d.engineLabel(msg.snapshot.Engine))
			return d.openSettingsField(msg.snapshot, w.mode), true
		}
		return nil, true

	case enginePreviewMsg:
		return d.applySettingsPreview(msg), true

	case engineSettingsAppliedMsg:
		if errors.Is(msg.err, context.DeadlineExceeded) {
			// Not a rejection. Accepted work is target-owned — the broker does
			// not abandon a half-finished port swap because this screen stopped
			// listening — so the verdict will still arrive, as a snapshot.
			// Stay armed for it, and keep the cached snapshot: unlike a
			// revision mismatch, it is still exactly the basis the in-flight
			// write was made against.
			d.status.busy("%s settings are still applying...", d.engineLabel(msg.engine))
			return nil, true
		}
		if msg.err != nil {
			d.settingsAwaited = nil
			// The snapshot this write was based on is no longer one the
			// backend will accept, whoever moved it on. Drop it and re-read,
			// or every later attempt fails identically against the same stale
			// revision and the only way out is to leave the screen.
			delete(d.settings, msg.engine)
			d.status.error("%s settings: %s", d.engineLabel(msg.engine), settingsFailure(msg.err))
			return d.own(getEngineSettingsCmd(d.client, d.nodeArg(), msg.engine)), true
		}
		// Deliberately silent on success. This reply says the write was
		// accepted, not what the engine ended up with, and the difference is
		// the whole point: the snapshot that follows carries the effective
		// ports, and reportSettingsOutcome speaks then. Announcing "saved"
		// here would be the claim that outran the facts.
		return nil, true

	case proxyStatusMsg:
		if d.proxy != nil {
			d.proxy.apply(msg)
			d.refreshEngines()
		}
		return nil, true

	case detailEnginesTickMsg:
		// A peer's engine state has no push: engine:state-changed carries a
		// local snapshot with no node on it, so it cannot be attributed to
		// another machine and is correctly ignored below. Polling is the only
		// way an open remote detail reflects an engine starting or stopping
		// over there; without it the screen showed whatever was true when it
		// was opened, including right after an action taken from this screen.
		if msg.gen != d.refreshGen || !d.remote() {
			return nil, true
		}
		return tea.Batch(d.enginesCmd(), detailEnginesTickCmd(d.refreshGen)), true

	case NotificationMsg:
		return d.handleNotification(msg.Msg), true

	case tea.KeyMsg:
		return d.handleKey(msg)
	}
	return nil, true
}

func (d *nodeDetail) handleNotification(msg *rpc.Message) tea.Cmd {
	switch msg.Method {
	case "engine:state-changed":
		var e engineStatus
		decodeOrLog(msg.Method, msg.Params, &e)
		if e.Engine == "" || d.remote() {
			return nil
		}
		for i, existing := range d.engines {
			if existing.Engine == e.Engine {
				d.engines[i] = e
				cmd := d.syncEngineUpdates(false)
				d.refreshEngines()
				return cmd
			}
		}
		d.engines = append(d.engines, e)
		cmd := d.syncEngineUpdates(false)
		d.refreshEngines()
		// A new engine row changes the split between the two tables.
		d.sizeEngineTable()
		return cmd

	case "engine:settings-changed":
		// The saved state, from whoever changed it — this screen, the desktop
		// app, or another operator. Kept current so the next edit writes
		// against a revision the backend will still accept, and so a field
		// opened afterwards shows what is actually saved.
		var snap enginesettings.Snapshot
		decodeOrLog(msg.Method, msg.Params, &snap)
		// Matched on the row's key, which is the node's UUID, not on nodeArg:
		// that is empty for this machine because the local RPCs take no node,
		// while the broker stamps every snapshot with the real UUID. Comparing
		// against it dropped every local push, so the cached revision stopped
		// advancing and the next save was rejected as stale — by which point
		// only leaving the screen could clear it.
		if snap.Engine == "" || snap.NodeID != d.node.key {
			return nil
		}
		if d.settings == nil {
			d.settings = map[string]enginesettings.Snapshot{}
		}
		d.settings[snap.Engine] = snap
		d.reportSettingsOutcome(snap)

	case "engine:settings-disconnected":
		// The settings worker behind a peer went away, so every revision held
		// for it is now unverifiable. Dropping the cache makes the next edit
		// re-fetch rather than write against a number nobody will honour.
		clear(d.settings)

	case "engine:models-changed":
		// The manager polls each engine's model lists and pushes this on any
		// change — explicit load/unload, LM Studio's JIT auto-load, idle
		// eviction, and a pull or delete alike. Re-reading is cheaper than
		// merging the delta.
		if !d.remote() {
			return d.modelsCmd()
		}

	case "engine:install-progress":
		// Local installs only, for the reason given for engine:pull-progress
		// below: the payload carries no node.
		if d.remote() {
			return nil
		}
		var p struct {
			Engine  string `json:"engine"`
			Stage   string `json:"stage"`
			Percent *int   `json:"percent"`
			Error   string `json:"error"`
		}
		decodeOrLog(msg.Method, msg.Params, &p)
		if entry := d.engineUpdates[p.Engine]; entry != nil && entry.apply != nil {
			return d.showEngineUpdateProgress(p.Engine, p.Stage, p.Percent, p.Error)
		}
		if d.promptArmed() {
			return nil
		}
		if p.Stage == "failed" {
			// An outcome, so it expires like one. An install that outlived its
			// reply deadline has no other way to report that it failed.
			detail := p.Error
			if detail == "" {
				detail = "no reason given"
			}
			d.status.error("install %s failed: %s", d.engineLabel(p.Engine), detail)
			return nil
		}
		// Sticky for the same reason the pull feed is: an engine install is a
		// multi-hundred-megabyte download, and between two frames more than six
		// seconds apart an expiring line leaves the screen looking idle.
		d.status.busy("install %s: %s%s", d.engineLabel(p.Engine), p.Stage, progressPercent(p.Percent))
		if entry := d.engineUpdates[p.Engine]; p.Stage == "done" && entry != nil && entry.offer != nil {
			return d.checkEngineUpdate(p.Engine, entry)
		}

	case "engine:pull-progress":
		// Local pulls only. The engine manager emits this for its own downloads
		// and the payload carries no node, so a peer's screen would attribute
		// this machine's download to that peer — and now that the note is
		// sticky, it would sit there for the life of the pull. A peer's
		// downloads arrive on engine:remote-progress, which does carry a node.
		if d.remote() {
			return nil
		}
		var p pullFrame
		decodeOrLog(msg.Method, msg.Params, &p)
		if d.followDownload(p) {
			d.showPullProgress(p)
		}
		// engine:models-changed follows the loaded set, not the inventory, so a
		// finished download is announced only here, whichever download the
		// frame turns out to be. A peer's inventory arrives with discovery
		// instead.
		if p.Stage == "success" {
			return d.modelsCmd()
		}

	case "engine:remote-progress":
		var p struct {
			pullFrame
			Node string `json:"node"`
			Op   string `json:"op"`
		}
		decodeOrLog(msg.Method, msg.Params, &p)
		if p.Node != d.node.key {
			return nil
		}
		if p.Op == "update" {
			if d.remote() && d.enginesQueryable() {
				return d.showEngineUpdateProgress(p.Engine, p.Stage, p.Percent, p.Message)
			}
			return nil
		}
		// A peer's pull reports on the same frames as this machine's, model
		// and all, and a download that outlasted its reply has no other way
		// to say how it went.
		if p.Op == "pull" {
			if d.followDownload(p.pullFrame) {
				d.showPullProgress(p.pullFrame)
			}
			return nil
		}
		if d.promptArmed() {
			return nil
		}
		d.status.busy("%s %s: %s%s", p.Op, d.engineLabel(p.Engine), p.Stage, progressPercent(p.Percent))

	default:
		// A proxy rebinding its listener changes the proxy port shown against
		// the engine it fronts.
		if d.proxy != nil {
			d.proxy.handleNotification(msg)
			d.refreshEngines()
		}
	}
	return nil
}

// pullFrame is a model download's progress, this machine's or a peer's.
type pullFrame struct {
	Engine  string `json:"engine"`
	Model   string `json:"model"`
	Stage   string `json:"stage"`
	Percent *int   `json:"percent"`
	Message string `json:"message"`
	// OpID is the opId a peer's download was sent with, on
	// engine:remote-progress.
	OpID string `json:"opId"`
	// OpIDs are the opIds of the requests running as this machine's download,
	// on engine:pull-progress: the one that started it and any that joined it.
	// On the engine:remote-progress frame a peer's download ends on, they are
	// this machine's other pulls of it that ended first.
	OpIDs []string `json:"opIds"`
}

// named returns every opId the frame names, from either feed.
func (p pullFrame) named() []string {
	if p.OpID == "" {
		return p.OpIDs
	}
	return append([]string{p.OpID}, p.OpIDs...)
}

// ended reports whether the frame is the outcome its pull ended on. Every pull
// ends on exactly one, whichever engine ran it.
func (p pullFrame) ended() bool {
	switch p.Stage {
	case "success", "cancelled", "error":
		return true
	}
	return false
}

// showPullProgress puts a pull's frame on the status line. An in-progress frame
// keeps the note sticky, so a download that stalls leaves its last reported
// percentage on screen instead of the line quietly expiring and making a stuck
// pull look like nothing happened. The outcome a pull ends on expires like any
// other, and reads as one rather than as "success (100%)" or "error". A late
// outcome, arriving after the synchronous call timed out, still surfaces here.
//
// The model is named because an engine queues downloads: frames for two of
// them interleave, and one's percent would otherwise read as the other's.
func (d *nodeDetail) showPullProgress(p pullFrame) {
	if d.promptArmed() {
		return
	}
	what := d.downloadLabel(p.Engine, p.Model)
	switch p.Stage {
	case "success":
		d.status.ok("download %s: done", what)
	case "cancelled":
		d.status.ok("download %s: cancelled", what)
	case "error":
		detail := p.Message
		if detail == "" {
			detail = "failed"
		}
		d.status.error("download %s failed: %s", what, detail)
	default:
		d.status.busy("download %s: %s%s", what, p.Stage, progressPercent(p.Percent))
	}
}

// downloadLabel names a download for the status line: the model, and the
// engine it is going into.
func (d *nodeDetail) downloadLabel(engine, model string) string {
	label := d.engineLabel(engine)
	if model == "" {
		return label
	}
	return fmt.Sprintf("%s (%s)", model, label)
}

// promptArmed reports whether the status line holds a question the next key
// answers. Progress keeps arriving underneath one — for a cancellation, from
// the very download it asks about — and replacing the prompt would leave that
// key answering a question no longer on screen.
func (d *nodeDetail) promptArmed() bool {
	return d.pending != nil || d.settingsConfirm != nil
}

// followDownload keeps downloads current from a progress frame, and reports
// whether the frame should be shown. A frame naming no model cannot be told
// apart from another download on its engine, so it is shown but not followed.
//
// A frame naming the opId of a download this screen started is that
// download's, and its outcome retires it. No other frame retires such a
// download: while one is in flight, a frame of its model that does not name
// it is an earlier attempt's, and changes nothing and is not shown. A frame
// naming an attempt that has ended, while nothing of its model is in flight,
// is dropped the same way, or it would bring that attempt back as one to
// cancel, or report its outcome over a later attempt's. Any other frame is
// matched by engine and model against a download picked up from the feed:
// progress, queued included, tracks one when the model has none in flight,
// and an outcome retires it. That includes a frame of an ended attempt while
// a picked-up download of its model is in flight, which may be that very
// attempt as a later screen picked it up, where no other frame retires it.
func (d *nodeDetail) followDownload(p pullFrame) bool {
	if p.Engine == "" || p.Model == "" {
		return true
	}
	named := p.named()
	own := slices.IndexFunc(d.downloads, func(dl detailDownload) bool {
		return dl.opID != "" && slices.Contains(named, dl.opID)
	})
	if own >= 0 {
		if p.ended() {
			d.retireDownload(d.downloads[own])
		}
		return true
	}
	dl, tracked := d.trackedDownload(p.Engine, p.Model)
	switch {
	case tracked && dl.opID != "":
		return false
	case !tracked && slices.ContainsFunc(named, func(opID string) bool { return endedDownloads[opID] }):
		return false
	case p.ended():
		if tracked {
			d.retireDownload(dl)
		}
	default:
		d.trackDownload(p.Engine, p.Model)
	}
	return true
}

// trackedDownload returns the download of model on engine in flight, if any.
func (d *nodeDetail) trackedDownload(engine, model string) (detailDownload, bool) {
	want := detailDownload{engine: engine, model: model}
	i := slices.IndexFunc(d.downloads, want.sameModel)
	if i < 0 {
		return detailDownload{}, false
	}
	return d.downloads[i], true
}

// trackDownload records a download as in flight, keeping the order downloads
// were first seen in, and returns it. A download first seen now is given the
// next attempt number; one already in flight keeps its own.
func (d *nodeDetail) trackDownload(engine, model string) detailDownload {
	if dl, ok := d.trackedDownload(engine, model); ok {
		return dl
	}
	downloadAttempts++
	dl := detailDownload{engine: engine, model: model, attempt: downloadAttempts}
	d.downloads = append(d.downloads, dl)
	if d.latestAttempts == nil {
		d.latestAttempts = make(map[detailDownload]int)
	}
	d.latestAttempts[detailDownload{engine: engine, model: model}] = dl.attempt
	return dl
}

// trackOwnDownload is trackDownload for a download this screen is starting,
// which it names by the opId it sends the download with. startDownload has
// refused a model already in flight, so the download is always a new one.
func (d *nodeDetail) trackOwnDownload(engine, model string) detailDownload {
	dl := d.trackDownload(engine, model)
	i := slices.Index(d.downloads, dl)
	dl.opID = downloadOpID(dl.attempt)
	d.downloads[i] = dl
	return dl
}

// retireDownload forgets a download that has ended, and marks it ended if
// this screen started it. A cancellation armed against that attempt is
// withdrawn too: confirming it would stop nothing, and the outcome is the
// thing to show.
func (d *nodeDetail) retireDownload(dl detailDownload) {
	markDownloadEnded(dl)
	d.downloads = slices.DeleteFunc(d.downloads, func(x detailDownload) bool { return x == dl })
	if p := d.pending; p != nil && p.download != nil && *p.download == dl {
		d.pending = nil
	}
}

// markDownloadEnded records that a download a screen started has ended, so a
// frame naming it that arrives afterwards changes nothing on a screen with no
// download of its model in flight; see followDownload. A download picked up
// from the feed has no opId to record.
func markDownloadEnded(dl detailDownload) {
	if dl.opID == "" || endedDownloads[dl.opID] {
		return
	}
	endedDownloads[dl.opID] = true
	endedOrder = append(endedOrder, dl.opID)
	if len(endedOrder) > endedDownloadsKept {
		delete(endedDownloads, endedOrder[0])
		endedOrder = endedOrder[1:]
	}
}

// retried reports whether a reply sent for dl comes from an attempt that has
// ended since, with the model started again: the newest download of its
// engine and model this screen has seen is another attempt, which the reply
// must neither act on nor report over, whether it is still in flight or has
// ended too. The reply can be this screen's or an earlier screen's of the
// same node.
func (d *nodeDetail) retried(dl detailDownload) bool {
	latest, ok := d.latestAttempts[detailDownload{engine: dl.engine, model: dl.model}]
	return ok && latest != dl.attempt
}

// downloadToCancel is the download the cancel key stops: the newest on the
// highlighted engine, else the newest on the node. The confirmation names it,
// so the choice is never made silently.
func (d *nodeDetail) downloadToCancel() (detailDownload, bool) {
	if len(d.downloads) == 0 {
		return detailDownload{}, false
	}
	if e := d.selectedEngine(); e != nil {
		for i := len(d.downloads) - 1; i >= 0; i-- {
			if d.downloads[i].engine == e.Engine {
				return d.downloads[i], true
			}
		}
	}
	return d.downloads[len(d.downloads)-1], true
}

// cancelDownload arms the cancellation of a download in flight on this node.
//
// Confirmed like a delete, because for Ollama and LM Studio it is one: the
// engine manager removes the partial files the download wrote, which for a
// large model is gigabytes to fetch again.
func (d *nodeDetail) cancelDownload() tea.Cmd {
	target, ok := d.downloadToCancel()
	if !ok {
		d.status.error("no download in progress on %s", d.node.name)
		return nil
	}
	what := d.downloadLabel(target.engine, target.model)
	d.pending = &pendingDestructive{
		download: &target,
		// "cancelled" would say the opposite of what happened.
		dismissed: "still downloading " + what,
		run: func() tea.Cmd {
			d.status.busy("cancelling download %s...", what)
			return d.own(cancelPullCmd(d.client, d.nodeArg(), target.engine, target.model, target.attempt, target.opID))
		},
	}
	d.status.arm("stop downloading %s into %s? press y to stop it, any other key to keep it",
		target.model, d.engineLabel(target.engine))
	return nil
}

// settlePull reports how a download this screen started settled. A reply for
// an attempt that ended, with the model started again since, says nothing
// about the retry and is dropped. One that says the download is over marks it
// ended first, so its late frames change nothing even on a later screen of
// the node, which never saw it.
func (d *nodeDetail) settlePull(msg pullDoneMsg) {
	dl := detailDownload{engine: msg.engine, model: msg.model, attempt: msg.attempt, opID: msg.opID}
	if !msg.detached {
		markDownloadEnded(dl)
	}
	if d.retried(dl) {
		return
	}
	what := d.downloadLabel(msg.engine, msg.model)
	if msg.detached {
		// Still running, so still cancellable; its frames report the end. One
		// whose end a frame has reported already has nothing to add to it.
		if slices.Contains(d.downloads, dl) && !d.promptArmed() {
			d.status.info("download %s is continuing in the background - watch for progress", what)
		}
		return
	}
	d.retireDownload(dl)
	if d.promptArmed() {
		return
	}
	switch {
	case msg.err != nil:
		d.status.error("download %s failed: %s", what, msg.err)
	case msg.cancelled:
		d.status.ok("download %s: cancelled", what)
	default:
		d.status.ok("download %s: done", what)
	}
}

// settleCancel reports how a cancellation settled. Only an acknowledged one
// retires the download. One still being carried out, or one that never reached
// the download — a peer that could not be asked — leaves it in flight, so the
// cancel key can try again. A cancel that reached the download and failed, such
// as llama.cpp's router not confirming the stop, has ended it already: the
// pull's error frame retires it, and the engine manager stops tracking a
// download it could not confirm stopped.
//
// An acknowledgement says the download settled, not how. One that finished, or
// failed, just as the cancel arrived is acknowledged too, after its outcome
// frame has retired it and said what happened; that outcome stays on screen,
// as it does when the cancel's reply deadline passes after it. By then the
// model may have been started again, and the reply, which is about the attempt
// it stopped, leaves the retry alone. It still marks that attempt ended, as a
// pull's reply does, wherever it lands.
func (d *nodeDetail) settleCancel(msg cancelPullMsg) {
	dl := detailDownload{engine: msg.engine, model: msg.model, attempt: msg.attempt, opID: msg.opID}
	acknowledged := msg.err == nil && !msg.detached
	if acknowledged {
		markDownloadEnded(dl)
	}
	if d.retried(dl) {
		return
	}
	what := d.downloadLabel(msg.engine, msg.model)
	inFlight := slices.Contains(d.downloads, dl)
	if acknowledged {
		d.retireDownload(dl)
	}
	if d.promptArmed() {
		return
	}
	switch {
	case msg.detached && inFlight:
		d.status.info("download %s is still being cancelled - watch for progress", what)
	case msg.err != nil:
		d.status.error("cancel download %s failed: %s", what, msg.err)
	case inFlight:
		d.status.ok("download %s: cancelled", what)
	}
}

// progressPercent renders a progress frame's percentage, or nothing when the
// frame has none. The engine manager leaves it out while progress is
// indeterminate and sends a negative one on failure, and printed as a number
// either read as a download stuck at 0% or at -1%.
func progressPercent(pct *int) string {
	if pct == nil || *pct < 0 {
		return ""
	}
	return fmt.Sprintf(" (%d%%)", *pct)
}

func (d *nodeDetail) handleKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	if d.mode != detailInputNone {
		switch msg.String() {
		case "enter":
			return d.submitInput(), true
		case "esc":
			d.mode = detailInputNone
			d.settingsEngine = ""
			d.input.Blur()
			return nil, true
		}
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(msg)
		return cmd, true
	}

	// An armed destructive action answers the next key, whatever it is, so the
	// confirmation cannot be skipped past by a navigation key.
	if d.pending != nil {
		return d.resolvePending(msg), true
	}

	// Same rule for a settings change the backend says will restart the engine.
	// It is not destructive in the way deleting a model is, but it interrupts
	// whatever the engine is serving, and an operator who meant to move the
	// cursor should not discover that by watching requests fail.
	if d.settingsConfirm != nil {
		return d.resolveSettingsConfirm(msg), true
	}

	if key.Matches(msg, detailBackKey) {
		return nil, false
	}
	if key.Matches(msg, detailPaneKey) {
		if d.pane == detailEngines {
			d.pane = detailModels
		} else {
			d.pane = detailEngines
		}
		return nil, true
	}

	if d.pane == detailEngines {
		if d.enginesHidden {
			d.status.error("too little room to show the engines - make the terminal taller")
			return nil, true
		}
		return d.handleEngineKey(msg), true
	}
	if d.modelsHidden {
		d.status.error("too little room to show the models - make the terminal taller")
		return nil, true
	}
	return d.handleModelKey(msg), true
}

func (d *nodeDetail) handleEngineKey(msg tea.KeyMsg) tea.Cmd {
	engine := d.selectedEngine()
	switch {
	case key.Matches(msg, detailInstallKey):
		return d.lifecycle(engine, "install")
	case key.Matches(msg, detailUpdateKey):
		return d.applyEngineUpdate(engine)
	case key.Matches(msg, detailStartKey):
		return d.lifecycle(engine, "start")
	case key.Matches(msg, detailStopKey):
		return d.lifecycle(engine, "stop")
	case key.Matches(msg, detailRestartKey):
		return d.lifecycle(engine, "restart")
	case key.Matches(msg, detailUninstKey):
		if d.remote() {
			// Refused before arming, not after. The footer hides this key on a
			// peer, but the handler still matched it — so pressing it staged a
			// destructive confirmation that could only ever answer that the
			// operation is unavailable. Its siblings all check first.
			d.status.error("uninstalling an engine is only available on the machine running it")
			return nil
		}
		return d.uninstallEngine(engine)
	case key.Matches(msg, detailPortKey):
		return d.editSetting(engine, detailInputEnginePort)
	case key.Matches(msg, detailProxyKey):
		return d.editSetting(engine, detailInputProxyPort)
	case key.Matches(msg, detailArgsKey):
		return d.editSetting(engine, detailInputLaunchArgs)
	// Not about the selected engine: the Custom facade fronts a class of external
	// endpoints, not the process under the cursor, so the key is answered whatever
	// row is selected - including none.
	case key.Matches(msg, detailCustomPortKey):
		return d.editCustomPort()
	}
	var cmd tea.Cmd
	d.engineTable, cmd = d.engineTable.Update(msg)
	return cmd
}

// editSetting opens one of the three settings fields for an engine.
//
// All three are one backend operation — the server port, the client-facing
// proxy port, and the launch arguments are written together against a revision
// — so they share a path rather than each having its own RPC. Ports used to go
// through engine:set-port and the proxy's set-port, which meant two writers to
// the state with no common revision: the last one to finish won, and neither
// could tell it had lost.
//
// Whether an engine can be configured at all is the backend's answer, not a
// guess from here. It reports Editable with a reason, which covers cases this
// screen cannot see — an engine PAIR adopted rather than started, a settings
// worker that is not reachable on a peer — and it covers them without this
// screen having to keep a second list of when to refuse.
func (d *nodeDetail) editSetting(engine *engineStatus, mode detailInputMode) tea.Cmd {
	if engine == nil {
		d.status.error("no engine selected")
		return nil
	}
	if w := d.settingsAwaited; w != nil {
		// One change at a time. The screen follows a single outstanding
		// write, so a second one took its place and the first's verdict was
		// never reported.
		d.status.error("wait for the %s settings change to finish", d.engineLabel(w.engine))
		return nil
	}
	snap, ok := d.settings[engine.Engine]
	if !ok {
		// Ask, then open the field when the answer lands. The alternative is
		// opening it against a guessed value and a revision we do not have,
		// which is how an edit silently overwrites someone else's.
		d.settingsWanted = &pendingSettingsEdit{engine: engine.Engine, mode: mode}
		d.status.busy("reading %s settings...", engine.label())
		return d.own(getEngineSettingsCmd(d.client, d.nodeArg(), engine.Engine))
	}
	return d.openSettingsField(snap, mode)
}

// openSettingsField focuses the field for mode, prefilled from the snapshot.
func (d *nodeDetail) openSettingsField(snap enginesettings.Snapshot, mode detailInputMode) tea.Cmd {
	if reason := settingsUnavailableReason(snap); reason != "" {
		d.status.error("%s", reason)
		return nil
	}
	d.mode = mode
	d.settingsEngine = snap.Engine
	switch mode {
	case detailInputEnginePort:
		d.input.Placeholder = "port"
		d.input.CharLimit = 5
		d.input.SetValue(strconv.Itoa(snap.Settings.ServerPort))
	case detailInputProxyPort:
		d.input.Placeholder = "port"
		d.input.CharLimit = 5
		d.input.SetValue(strconv.Itoa(snap.Settings.ProxyPort))
	case detailInputLaunchArgs:
		// No character limit that this screen invents: the backend bounds the
		// text at 16 KiB and says so in its own words if that is exceeded.
		d.input.Placeholder = "NAME=value --flag ..."
		d.input.CharLimit = 0
		d.input.SetValue(snap.Settings.LaunchText)
	default:
		d.mode = detailInputNone
		return nil
	}
	d.input.Focus()
	d.input.CursorEnd()
	return textinput.Blink
}

// settingsRequest builds a write for one field against the snapshot's revision.
//
// The resolution names which side wins when the numeric server port and the
// port written inside the command text disagree. They are two views of one
// number, and the answer is simply whichever the operator just edited: a
// changed port field rewrites the command, and changed command text updates the
// field. Sending no resolution makes the backend report a conflict instead,
// which is right for an API and useless to someone who has just typed a value.
func (d *nodeDetail) settingsRequest(
	snap enginesettings.Snapshot,
	mode detailInputMode,
	value string,
) (enginesettings.Request, bool) {
	cfg := snap.Settings
	resolution := resolutionLaunch
	switch mode {
	case detailInputEnginePort:
		port, ok := parsePort(value)
		if !ok {
			d.status.error("invalid port: enter a number between 1 and 65535")
			return enginesettings.Request{}, false
		}
		cfg.ServerPort = port
		resolution = resolutionServer
	case detailInputProxyPort:
		port, ok := parsePort(value)
		if !ok {
			d.status.error("invalid port: enter a number between 1 and 65535")
			return enginesettings.Request{}, false
		}
		cfg.ProxyPort = port
	case detailInputLaunchArgs:
		// Not trimmed, not rewritten. The notation has its own rules about
		// quoting and whitespace and the backend normalizes to them; tidying
		// the text here would only disagree with it.
		cfg.LaunchText = value
	default:
		return enginesettings.Request{}, false
	}
	return enginesettings.Request{
		NodeID:           d.nodeArg(),
		Engine:           snap.Engine,
		ExpectedRevision: snap.Revision,
		Settings:         cfg,
		Resolution:       resolution,
	}, true
}

func (d *nodeDetail) handleModelKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case key.Matches(msg, detailPullKey):
		return d.openCatalog()
	case key.Matches(msg, detailPullByNameKey):
		engine := d.pullTargetEngine()
		if engine == "" {
			d.status.error("no engine available to download into")
			return nil
		}
		d.mode = detailInputModelName
		d.input.Placeholder = downloadPrompt(engine, d.engineLabel(engine))
		d.input.CharLimit = 0
		d.input.SetValue("")
		d.input.Focus()
		return textinput.Blink
	case key.Matches(msg, detailLoadKey):
		return d.modelOp("load")
	case key.Matches(msg, detailEjectKey):
		return d.modelOp("unload")
	case key.Matches(msg, detailDeleteKey):
		return d.deleteSelectedModel()
	case key.Matches(msg, detailCancelPullKey):
		return d.cancelDownload()
	}
	var cmd tea.Cmd
	d.modelTable, cmd = d.modelTable.Update(msg)
	return cmd
}

func (d *nodeDetail) submitInput() tea.Cmd {
	val := strings.TrimSpace(d.input.Value())
	mode := d.mode
	d.mode = detailInputNone
	d.input.Blur()

	switch mode {
	case detailInputModelName:
		if val == "" {
			d.status.error("model name required")
			return nil
		}
		engine := d.pullTargetEngine()
		if engine == "" {
			d.status.error("no engine available to download into")
			return nil
		}
		return d.startDownload(engine, val)

	case detailInputEnginePort, detailInputProxyPort, detailInputLaunchArgs:
		return d.submitSettings(mode, d.input.Value(), val)

	// Not through submitSettings: that path is one backend operation over a
	// revision, and the Custom plane has neither. The port goes straight to the
	// proxy's own rebind, and the node's answer is the verdict.
	case detailInputCustomPort:
		return d.submitCustomPort(val)
	}
	return nil
}

// submitSettings validates a settings edit before committing it.
//
// Nothing is saved by this: it sends the draft to engine:preview-settings,
// which normalizes the text, reports per-field errors, and says whether
// applying would restart the engine. The commit happens in the reply handler,
// against the settings the preview returned rather than the text that was
// typed, so what lands is exactly what was validated.
//
// raw is the field's text as typed and trimmed is the same with surrounding
// whitespace removed. The ports want the trimmed form; the launch text does
// not, because whitespace is significant to a tokenizer and normalizing it is
// the backend's job.
func (d *nodeDetail) submitSettings(mode detailInputMode, raw, trimmed string) tea.Cmd {
	// The engine the field was opened for, not the one under the cursor. A
	// field can open after a settings read, and the cursor is free to move
	// while that read is in flight — so reading the selection here wrote a
	// value typed for Ollama into LM Studio's settings when the operator had
	// pressed down in the meantime.
	engine := d.settingsEngine
	d.settingsEngine = ""
	label := d.engineLabel(engine)
	if engine == "" {
		return nil
	}
	snap, ok := d.settings[engine]
	if !ok {
		d.status.error("settings for %s are no longer loaded; press the key again", label)
		return nil
	}
	value := trimmed
	if mode == detailInputLaunchArgs {
		value = raw
	}
	req, ok := d.settingsRequest(snap, mode, value)
	if !ok {
		return nil
	}
	d.status.busy("checking %s settings...", label)
	return d.own(previewEngineSettingsCmd(d.client, req))
}

// settingsVerdict is what a preview reply decided about a draft.
type settingsVerdict int

const (
	// settingsRefuse: nothing will be written, and problem says why.
	settingsRefuse settingsVerdict = iota
	// settingsConfirmFirst: writable, but it restarts the engine.
	settingsConfirmFirst
	// settingsWrite: writable as it stands.
	settingsWrite
)

// judgeSettingsPreview decides what to do with a preview reply.
//
// Separated from the screen so the decision can be tested without a broker:
// what gets written after a preview is the part worth pinning down, and it is
// three branches of "no" around one "yes".
//
// The returned request carries the *normalized* settings rather than the draft
// that was sent, and no resolution. Both matter. Applying the raw draft would
// save text the preview never approved, and re-sending a resolution against
// settled text invites the backend to rewrite what the operator just confirmed.
//
// It also gains the request identifier the commit is required to carry. Minted
// here, once, rather than at send time: a change held for a restart
// confirmation keeps the id it was judged with, so confirming twice is a
// replay the backend recognizes instead of a second write.
func judgeSettingsPreview(msg enginePreviewMsg) (settingsVerdict, enginesettings.Request, string) {
	if msg.err != nil {
		return settingsRefuse, enginesettings.Request{}, msg.err.Error()
	}
	// A conflict is the one outcome a resolution was supposed to prevent, so
	// reaching here means the two ports disagree in a way the backend will not
	// settle on its own. Name both numbers: the operator is the only one who
	// knows which was intended.
	if c := msg.preview.Conflict; c != nil {
		return settingsRefuse, enginesettings.Request{}, fmt.Sprintf(
			"the port field says %d and the arguments say %d - make them agree",
			c.ServerPort, c.LaunchPort)
	}
	if len(msg.preview.Errors) != 0 {
		return settingsRefuse, enginesettings.Request{}, joinSettingsErrors(msg.preview.Errors)
	}
	req := msg.request
	req.Settings = msg.preview.Settings
	req.Resolution = ""
	req.RequestID = newSettingsRequestID()
	if msg.preview.Restart {
		return settingsConfirmFirst, req, ""
	}
	return settingsWrite, req, ""
}

// applySettingsPreview commits a validated draft, or explains why it cannot.
func (d *nodeDetail) applySettingsPreview(msg enginePreviewMsg) tea.Cmd {
	label := d.engineLabel(msg.request.Engine)
	verdict, req, problem := judgeSettingsPreview(msg)
	switch verdict {
	case settingsRefuse:
		d.status.error("%s: %s", label, problem)
		return nil
	case settingsConfirmFirst:
		// Restarting drops whatever the engine is serving, so it is asked
		// rather than assumed — the same arm-and-confirm the destructive keys
		// use, for the same reason.
		d.settingsConfirm = &req
		d.status.arm("applying this restarts %s - press y to confirm", label)
		return nil
	}
	d.settingsAwaited = &awaitedSettings{engine: req.Engine, requestID: req.RequestID}
	d.status.busy("applying %s settings...", label)
	return d.own(applyEngineSettingsCmd(d.client, req))
}

// settingsFailure puts a failed save in terms of what the operator should do.
//
// The backend's own wording for a revision mismatch — "settings changed on
// this device; reload before applying" — describes a step this screen has
// already taken by the time it is shown, so on its own it reads as an
// instruction with nothing to act on.
func settingsFailure(err error) string {
	text := err.Error()
	if strings.Contains(text, "reload before applying") {
		return "changed somewhere else while you were editing - reloaded, try again"
	}
	return text
}

// joinSettingsErrors renders the backend's per-field errors as one line.
//
// Sorted by field so the same failure reads the same way twice; a map's order
// would otherwise reshuffle the message between attempts.
func joinSettingsErrors(errs map[string]string) string {
	fields := make([]string, 0, len(errs))
	for field := range errs {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		parts = append(parts, errs[field])
	}
	return strings.Join(parts, "; ")
}

// parsePort validates a typed TCP port.
func parsePort(val string) (int, bool) {
	port, err := strconv.Atoi(val)
	if err != nil || port <= 0 || port > 65535 {
		return 0, false
	}
	return port, true
}

func (d *nodeDetail) lifecycle(engine *engineStatus, op string) tea.Cmd {
	if engine == nil {
		// Say so. A key that ignores a press is indistinguishable from one the
		// terminal dropped, and this is reachable whenever a peer's engine read
		// has failed — exactly when the operator is trying to fix something.
		d.status.error("no engine selected")
		return nil
	}
	spec, ok := engineOps[op]
	if !ok {
		return nil
	}
	if spec.localOnly && d.remote() {
		d.status.error("%s is only available on the machine running the engine", spec.what)
		return nil
	}
	d.status.busy("%s %s...", spec.what, engine.label())
	return d.own(engineCmd(d.client, d.nodeArg(), engine.Engine, spec.method, op, spec.what))
}

// openCatalog opens the download browser for the engine a download would go
// into. A stopped engine cannot download, so that is reported here rather than
// after the operator has chosen a model.
func (d *nodeDetail) openCatalog() tea.Cmd {
	engine := d.pullTargetEngine()
	if engine == "" {
		d.status.error("start an engine before downloading a model")
		return nil
	}
	label := engine
	for _, e := range d.engines {
		if e.Engine == engine {
			label = e.label()
			break
		}
	}
	d.catalog = newCatalogBrowser(d.client, engine, label, d.node.name, d.remote())
	d.catalog.nodeID = d.nodeArg()
	d.catalog.SetSize(d.width, d.height)
	return d.catalog.Init()
}

// downloadFromCatalog starts the download the operator picked in the browser.
func (d *nodeDetail) downloadFromCatalog(engine, model string) tea.Cmd {
	return d.startDownload(engine, model)
}

// startDownload sends a download and marks it in flight at once, so it can be
// cancelled before its first progress frame arrives.
//
// A model already in flight is refused, as the desktop app refuses it. The
// second request would share the first's entry and attempt, so the replies of
// the first, or of a cancel stopping it, would retire the second too, leaving
// it running with nothing on screen to cancel. Once the first has ended, the
// model starts again as a new attempt, under an opId of its own, which the
// first's replies and frames leave alone.
func (d *nodeDetail) startDownload(engine, model string) tea.Cmd {
	if _, ok := d.trackedDownload(engine, model); ok {
		d.status.error("download %s is already in progress", d.downloadLabel(engine, model))
		return nil
	}
	dl := d.trackOwnDownload(engine, model)
	d.status.busy("download %s: %s...", d.engineLabel(engine), model)
	return d.own(pullCmd(d.client, d.nodeArg(), engine, model, dl.attempt, dl.opID))
}

func (d *nodeDetail) modelOp(op string) tea.Cmd {
	act, ok := modelActions[op]
	if !ok {
		return nil
	}
	row := d.selectedModel()
	if row == nil {
		d.status.error("no model selected")
		return nil
	}
	if row.engine == "" {
		// Every model operation is addressed to an engine, and this node did not
		// say which one serves this model. Guessing would act on the wrong one.
		d.status.error("%s did not report which engine serves %s", d.node.name, row.model)
		return nil
	}
	d.status.busy("%s %s...", act.what, row.model)
	return d.own(modelCmd(d.client, d.nodeArg(), row.engine, act, row.model))
}

// pendingDestructive is an armed action bound to the exact target it was armed
// against, so a list that re-sorts before the confirmation cannot redirect it.
type pendingDestructive struct {
	run func() tea.Cmd
	// download is the download a cancellation was armed against, so the
	// prompt is withdrawn if that download ends first.
	download *detailDownload
	// dismissed replaces "cancelled" as the answer to any other key, for a
	// prompt whose own subject is a cancellation.
	dismissed string
}

// arm holds a destructive action until the operator confirms it.
//
// The prompt is pinned rather than left to expire: an armed action outliving
// the message that explains it turns the next keystroke into a confirmation the
// operator has no reason to expect.
func (d *nodeDetail) arm(prompt string, run func() tea.Cmd) tea.Cmd {
	d.pending = &pendingDestructive{run: run}
	d.status.arm("%s press y to confirm, any other key to cancel", prompt)
	return nil
}

// resolvePending answers an armed action. Anything but the confirmation key
// cancels, so a stray keystroke never destroys anything.
// reportSettingsOutcome says what an engine actually got, once, after a change
// this screen asked for.
//
// The verdict is the backend's, carried in the snapshot as a phase and, when it
// failed, a reason. It is not inferred from comparing the saved ports against
// the effective ones: the effective engine port is observed at the moment the
// apply replies, and an engine that restarts onto its new port — LM Studio's
// server re-launches detached, so the manager loses sight of it — finishes
// after that. The reading then lags a change behind, and reading failure into
// it reported a move that had plainly happened as one that had not, naming a
// port nothing was listening on.
//
// The proxy port is compared, because that one is read live from the proxy
// process rather than observed in passing. A proxy that could not take the
// port it was given binds elsewhere and says so, and reporting the requested
// value as though it had been honoured is the lie this exists to prevent.
//
// Only after this screen's own write, and only once. These snapshots also
// arrive unprompted whenever anyone else changes settings, and a note firing on
// each would be noise about something the operator did not do.
//
// Only a terminal phase is an answer. The broker publishes a snapshot the
// moment it accepts a write — phase "applying", with the new settings saved and
// the old port still in force — and only then stops the engine and does the
// work. Treating that first snapshot as the outcome reported "saved" before
// anything had been applied, and on a proxy port change reported a healthy
// move as a failure, because an accepted-but-unapplied port differs from the
// effective one by definition. It also spent the await, so the real verdict
// that followed was ignored and a genuine failure was never reported.
func (d *nodeDetail) reportSettingsOutcome(snap enginesettings.Snapshot) {
	awaited := d.settingsAwaited
	if awaited == nil || snap.Engine != awaited.engine {
		return
	}
	// The broker stamps each snapshot with the request that produced it, so
	// somebody else's change to this same engine is distinguishable rather
	// than being consumed as this screen's result.
	if snap.RequestID != awaited.requestID {
		return
	}
	// Matched positively rather than by excluding "applying", so a phase added
	// later cannot be read as a verdict — and nor can the empty phase an engine
	// that was never configured reports.
	if snap.Phase != settingsPhaseSucceeded && snap.Phase != settingsPhaseFailed {
		return
	}
	d.settingsAwaited = nil
	label := d.engineLabel(snap.Engine)

	if snap.Phase == settingsPhaseFailed {
		// The backend's own words. It knows why; this screen would be guessing.
		if snap.Error != "" {
			d.status.error("%s settings: %s", label, snap.Error)
			return
		}
		d.status.error("%s settings were not applied", label)
		return
	}
	// Only now is the effective port a reading of where the proxy landed,
	// rather than of where it still was when the write was accepted.
	if snap.EffectiveProxyPort != 0 && snap.EffectiveProxyPort != snap.Settings.ProxyPort {
		d.status.error("%s endpoint is on :%d, not the :%d you asked for",
			label, snap.EffectiveProxyPort, snap.Settings.ProxyPort)
		return
	}
	d.status.ok("%s settings saved", label)
}

// The snapshot phases the broker reports for a write. Only the last two are a
// verdict; "applying" means accepted and still being carried out.
const (
	settingsPhaseApplying  = "applying"
	settingsPhaseSucceeded = "succeeded"
	settingsPhaseFailed    = "failed"
)

// resolveSettingsConfirm answers the restart prompt raised by a settings
// change, applying it on "y" and discarding it on anything else.
func (d *nodeDetail) resolveSettingsConfirm(msg tea.KeyMsg) tea.Cmd {
	req := d.settingsConfirm
	d.settingsConfirm = nil
	if key.Matches(msg, detailConfirmKey) {
		d.settingsAwaited = &awaitedSettings{engine: req.Engine, requestID: req.RequestID}
		d.status.busy("applying %s settings...", d.engineLabel(req.Engine))
		return d.own(applyEngineSettingsCmd(d.client, *req))
	}
	d.status.info("cancelled")
	return nil
}

func (d *nodeDetail) resolvePending(msg tea.KeyMsg) tea.Cmd {
	act := d.pending
	d.pending = nil
	if key.Matches(msg, detailConfirmKey) {
		return act.run()
	}
	// Replaces the pinned prompt, which would otherwise stay on screen.
	if act.dismissed != "" {
		d.status.info("%s", act.dismissed)
		return nil
	}
	d.status.info("cancelled")
	return nil
}

// deleteSelectedModel arms the delete against the model highlighted right now.
func (d *nodeDetail) deleteSelectedModel() tea.Cmd {
	row := d.selectedModel()
	if row == nil {
		d.status.error("no model selected")
		return nil
	}
	if row.engine == "" {
		d.status.error("%s did not report which engine serves %s", d.node.name, row.model)
		return nil
	}
	target := *row
	return d.arm(fmt.Sprintf("delete %s from %s?", target.model, d.engineLabel(target.engine)), func() tea.Cmd {
		d.status.busy("delete %s...", target.model)
		return d.own(modelCmd(d.client, d.nodeArg(), target.engine, modelActions["delete"], target.model))
	})
}

// uninstallEngine arms the uninstall against the engine highlighted right now.
func (d *nodeDetail) uninstallEngine(engine *engineStatus) tea.Cmd {
	if engine == nil {
		d.status.error("no engine selected")
		return nil
	}
	name, label := engine.Engine, engine.label()
	return d.arm(fmt.Sprintf("uninstall %s? Downloaded models are kept.", label), func() tea.Cmd {
		return d.lifecycle(&engineStatus{Engine: name, DisplayName: label}, "uninstall")
	})
}

// pullTargetEngine is the engine a download goes into: the one highlighted in
// the engine pane when it can download, else the only running engine. Most
// engines download through their running server, so a stopped one is never
// chosen silently. An engine that downloads without its server (vLLM, into the
// Hugging Face cache) can be chosen stopped when it is highlighted, as the
// desktop app allows.
func (d *nodeDetail) pullTargetEngine() string {
	if e := d.selectedEngine(); e != nil && (e.Running || e.Installed && pullsWhileStopped[e.Engine]) {
		return e.Engine
	}
	for _, e := range d.engines {
		if e.Running {
			return e.Engine
		}
	}
	return ""
}

func (d *nodeDetail) selectedEngine() *engineStatus {
	idx := d.engineTable.Cursor()
	if idx < 0 || idx >= len(d.engines) {
		return nil
	}
	return &d.engines[idx]
}

func (d *nodeDetail) selectedModel() *detailModelRow {
	idx := d.modelTable.Cursor()
	if idx < 0 || idx >= len(d.modelRows) {
		return nil
	}
	return &d.modelRows[idx]
}

func (d *nodeDetail) refreshEngines() {
	rows := make([]table.Row, 0, len(d.engines))
	for _, e := range d.engines {
		port := "-"
		if e.Port != 0 {
			port = strconv.Itoa(e.Port)
		}
		running := yesNo(e.Running)
		if e.Starting {
			running = "starting"
		} else if e.AwaitingModel {
			running = "no model"
		}
		installed := yesNo(e.Installed)
		if d.engineUpdateOffer(e.Engine) != nil {
			installed = "update"
		}
		row := table.Row{e.label(), installed, running, yesNo(e.Healthy), port}
		if d.proxy != nil {
			row = append(row, d.proxyPortCell(e.Engine))
		}
		rows = append(rows, row)
	}
	d.engineTable.SetRows(rows)
	// The engine list is briefly empty on a peer whose first read fails, and a
	// cursor left at -1 disables install, start, stop, and the port editors for
	// the life of the screen.
	restoreCursor(&d.engineTable, len(rows))
}

// proxyPortCell renders the endpoint clients use for an engine. A port with the
// proxy down is not usable, so that reads differently from a live one, and an
// engine no proxy fronts says so rather than showing a blank.
func (d *nodeDetail) proxyPortCell(engine string) string {
	port, ready := d.proxy.portForEngine(engine)
	switch {
	case d.proxy.indexForEngine(engine) < 0:
		return "-"
	case port == 0:
		return "?"
	case !ready:
		return strconv.Itoa(port) + " down"
	default:
		return strconv.Itoa(port)
	}
}

// refreshModels flattens the per-engine inventory into one sorted list, marking
// those resident in memory.
func (d *nodeDetail) refreshModels() {
	// Captured before the rows are rebuilt. Reading it afterwards returns
	// whatever now sits at the old index — that is, exactly the row the cursor
	// slid onto — so restoring it would be a no-op that puts the cursor back
	// where it already was.
	selected := d.selectedModelKey()

	engines := make([]string, 0, len(d.models.ModelsByEngine)+len(d.models.DownloadedByEngine))
	for name := range d.models.ModelsByEngine {
		engines = append(engines, name)
	}
	for name := range d.models.DownloadedByEngine {
		if _, listed := d.models.ModelsByEngine[name]; !listed {
			engines = append(engines, name)
		}
	}
	slices.Sort(engines)

	d.modelRows = d.modelRows[:0]
	for _, engine := range engines {
		// An engine with no loaded endpoint is left out of LoadedByEngine
		// altogether, where an empty entry means nothing is in memory.
		residents, known := d.models.LoadedByEngine[engine]
		loaded := make(map[string]bool, len(residents))
		for _, m := range residents {
			loaded[m] = true
		}
		models := managedModels(d.models, engine)
		slices.Sort(models)
		for _, m := range models {
			d.modelRows = append(d.modelRows,
				detailModelRow{engine: engine, model: m, loaded: loaded[m], loadKnown: known})
		}
	}

	// A node can report models without saying which engine serves each one —
	// noderec documents the unattributed case as live, for a peer that predates
	// attribution or is running a different version. Building rows only from the
	// per-engine map showed those nodes as having no models at all, and the
	// empty-state hint then blamed a stopped engine for what is a data-shape
	// difference. Fall back to the flat union rather than regressing to nothing.
	if len(d.modelRows) == 0 && len(d.models.Models) > 0 {
		models := append([]string(nil), d.models.Models...)
		slices.Sort(models)
		for _, m := range models {
			d.modelRows = append(d.modelRows, detailModelRow{model: m})
		}
	}

	rows := make([]table.Row, 0, len(d.modelRows))
	for _, r := range d.modelRows {
		engine := d.engineLabel(r.engine)
		if r.engine == "" {
			// The node reported the model but not which engine serves it.
			engine = "unknown"
		}
		loaded := "?"
		if r.loadKnown {
			loaded = yesNo(r.loaded)
		}
		rows = append(rows, table.Row{r.model, engine, loaded})
	}
	// Put the cursor back on whatever was highlighted. This list is sorted and
	// rebuilt wholesale on every engine:models-changed and every discovery
	// snapshot, so a download finishing elsewhere inserts a row and shifts
	// everything below it. bubbles only clamps a cursor that has run off the end
	// — it does not track what the cursor was pointing at — so without this the
	// selection silently slides onto a different model, and the next d or enter
	// acts on that one.
	d.modelTable.SetRows(rows)
	d.restoreModelSelection(selected)
	restoreCursor(&d.modelTable, len(rows))
}

// engineLabel is an engine key in the vocabulary the rest of the screen uses.
//
// The engines table shows the display name, so a prompt or a message quoting
// the wire id names the same thing twice over on one screen — worst on a
// confirmation, which is the last place to introduce a word the operator has
// not seen. Falls back to the key for an engine not in the list, which is what
// a stale selection would produce.
func (d *nodeDetail) engineLabel(key string) string {
	for _, e := range d.engines {
		if e.Engine == key {
			return e.label()
		}
	}
	// The engine list is not always there to answer. It is fetched per screen
	// and a peer's can be empty — the manager not running, the read failing, or
	// a reply that genuinely lists nothing — while the models table still has
	// rows, because a remote node's models come from discovery instead. Falling
	// back to the raw wire id made the same engine read "Ollama" on one machine
	// and "ollama" on another, purely from whether that fetch had landed.
	//
	// engineDisplayName answers from the static proxy inventory, so it does not
	// depend on any fetch. Only a genuinely unknown engine reaches the key.
	return engineDisplayName(key)
}

// selectedModelKey identifies the highlighted model across a rebuild. Engine
// and name together, because the same model can be present under both engines.
func (d *nodeDetail) selectedModelKey() (key detailModelRow) {
	if r := d.selectedModel(); r != nil {
		key = *r
	}
	return key
}

// restoreModelSelection puts the cursor back on a model after the rows changed.
// A model that is gone — just deleted, or evicted from the peer's inventory —
// leaves the cursor where bubbles clamped it.
func (d *nodeDetail) restoreModelSelection(want detailModelRow) {
	if want.model == "" {
		return
	}
	for i, r := range d.modelRows {
		if r.engine == want.engine && r.model == want.model {
			d.modelTable.SetCursor(i)
			return
		}
	}
}

func (d *nodeDetail) View() string {
	if d.catalog != nil {
		return d.catalog.View()
	}

	scope := "this machine"
	if d.remote() {
		scope = "remote node"
	}
	identity := titleStyle.Render(d.node.name) + footerStyle.Render(fmt.Sprintf(
		"   %s:%d   %s   %s   %s",
		d.node.address, d.node.port, d.node.presence, d.node.membership, scope))

	editor := ""
	if d.mode != detailInputNone {
		editor = d.inputLabel() + d.input.View()
	}
	enginesBody := d.engineTable.View()
	switch {
	case len(d.engines) == 0 && d.enginesStale:
		enginesBody = footerStyle.Render(fmt.Sprintf(
			"  %s is not answering - no engine list available.", d.node.name))
	case len(d.engines) == 0:
		// The manager answered, and its answer was nothing. That is a different
		// fact from the branch above, where it did not answer at all, and the
		// two must not read alike: this one means the engine list itself is
		// empty, which on this machine is a broken engine manager rather than
		// anything the operator did. Bare, "No engines reported" invited the
		// reading that PAIR had lost track of an engine that was plainly there.
		enginesBody = footerStyle.Render(d.emptyEnginesHint())
	case d.enginesStale:
		enginesBody += "\n" + footerStyle.Render(fmt.Sprintf(
			"  %s is not answering - this list may be out of date.", d.node.name))
	}
	if engine := d.selectedEngine(); engine != nil {
		if offer := d.engineUpdateOffer(engine.Engine); offer != nil {
			note := fmt.Sprintf("%s %s is available (%s installed).", engine.label(), offer.LatestVersion, offer.CurrentVersion)
			if offer.InstallType == "external" {
				note += fmt.Sprintf(" To update it on %s, visit %s", d.node.name, offer.DownloadURL)
			} else if d.pane == detailEngines {
				note += " Press U to update."
			}
			enginesBody += "\n" + footerStyle.Render(indentWrap(note, d.width))
		}
	}
	modelsEmpty := ""
	if len(d.modelRows) == 0 {
		modelsEmpty = footerStyle.Render(d.emptyModelsHint())
	}

	// A blank line between the sections: two tables stacked flush read as one
	// table with a stray header in the middle. It is a real row, so it is
	// measured as one.
	const separator = " "
	status := d.status.render()
	hardware := d.hardwareBlock()
	custom := d.customBlock()
	enginesHeading := d.paneHeading("Engines", detailEngines)
	modelsHeading := d.paneHeading("Models", detailModels)

	// The engine table's height comes from the engine count, not the budget, so
	// on a very short screen it is the piece that will not shrink. Replaced by a
	// line when there is no room, the same way the models table is — otherwise
	// it holds three rows it cannot afford and the status line pays for them.
	if len(d.engines) > 0 {
		engineRoom := d.height - countLines(identity) - countLines(hardware) -
			countLines(custom) - countLines(enginesHeading) -
			countLines(editor) - countLines(status)
		// Against what will actually be rendered, not against the table's
		// minimum. The section is a row taller than the table whenever the list
		// is stale — the "not answering" note — which is the ordinary state for
		// a peer that has gone away, so comparing to the minimum let the section
		// through at exactly the sizes where it did not fit.
		if engineRoom < countLines(enginesBody) {
			d.enginesHidden, d.modelsHidden = true, true
			return joinLines(identity, hardware, custom, enginesHeading,
				footerStyle.Render(fmt.Sprintf(
					"  (too little room to list %d engine(s))", len(d.engines))),
				editor, status)
		}
	}

	// Everything above the models section is either fixed or already sized, so
	// what is left decides how much of that section can appear. Measuring the
	// real strings — including the editor and status line, which come and go —
	// is what keeps the frame exact whichever of them are on screen.
	above := countLines(identity) + countLines(hardware) + countLines(custom) +
		countLines(enginesHeading) + countLines(enginesBody) +
		countLines(editor) + countLines(status)
	room := d.height - above

	// The section costs a separator and a heading before it shows anything, so
	// below that it is dropped whole rather than rendered as a heading over
	// nothing. The engine list and the status line are the better use of the
	// last rows.
	const sectionChrome = 2
	d.enginesHidden = false
	if room < sectionChrome+1 {
		d.modelsHidden = true
		return joinLines(identity, hardware, custom, enginesHeading, enginesBody, editor, status)
	}

	d.modelsHidden = false
	modelsBody := modelsEmpty
	if modelsEmpty == "" {
		if fitTable(&d.modelTable, room-sectionChrome) {
			modelsBody = d.modelTable.View()
		} else {
			d.modelsHidden = true
			modelsBody = footerStyle.Render("  (too little room to list models)")
		}
	}

	return joinLines(
		identity,
		hardware,
		custom,
		enginesHeading,
		enginesBody,
		separator,
		modelsHeading,
		modelsBody,
		editor,
		status,
	)
}

// hardwareBlock renders the node's own GPU, CPU, and memory readings.
func (d *nodeDetail) hardwareBlock() string {
	if d.node.info == nil {
		if d.node.presence != presenceOnline {
			return footerStyle.Render("  hardware: unavailable (node is not reachable)")
		}
		return footerStyle.Render("  hardware: unavailable")
	}
	lines := d.hardwareLines()
	if len(lines) == 0 {
		return footerStyle.Render("  hardware: no GPU, CPU, or memory reported")
	}
	// Capped, because this is the one block whose height comes from the machine
	// rather than from the layout: a host reports a line per GPU, and an
	// eight-GPU box produced ten lines that nothing could shrink. Everything
	// below it — the engine table, the models list, the status line — was then
	// pushed off the frame, so the screen showed a hardware readout and nothing
	// else, with no sign anything was missing.
	if max := d.hardwareBudget(); len(lines) > max {
		hidden := len(lines) - (max - 1)
		lines = append(lines[:max-1],
			footerStyle.Render(fmt.Sprintf("  ...and %d more device(s)", hidden)))
	}
	return strings.Join(lines, "\n")
}

// hardwareLines includes time spent in this client without mutating the source
// snapshot. Rebuilding the view must not make an older sample appear fresh.
func (d *nodeDetail) hardwareLines() []string {
	if d.node.info == nil {
		return nil
	}
	return hardwareSummary(d.node.info.Aged(time.Since(d.node.infoReceivedAt)))
}

// hardwareBudget is the most rows the hardware block may take.
//
// Half the screen, floored at one line so there is always something. The engine
// list, the models list, and the status row all sit below it and matter more
// than an exhaustive device inventory — the operator came here to act on an
// engine, not to audit GPUs.
func (d *nodeDetail) hardwareBudget() int {
	return max(d.height/2, 1)
}

// managedModels is the list of models to manage for one engine. An engine that
// reports a downloaded inventory (vLLM, which advertises only the model it is
// serving) is listed from that inventory, which is read even while it is
// stopped, plus anything loaded that is not in it, such as a model served from
// a local path. Every other engine's advertised list is its inventory.
func managedModels(res modelsResult, engine string) []string {
	downloaded, ok := res.DownloadedByEngine[engine]
	if !ok {
		return slices.Clone(res.ModelsByEngine[engine])
	}
	models := slices.Clone(downloaded)
	for _, m := range res.LoadedByEngine[engine] {
		if !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	return models
}

// emptyModelsHint explains an empty list in terms of the thing to fix, since
// "no models" has several quite different causes.
// emptyEnginesHint explains an engine list that came back empty.
//
// Every supported engine is meant to appear here whether or not it is
// installed — that is how you install one — so an empty list is not "nothing is
// installed", it is the engine manager failing to enumerate. Saying where to
// look beats a flat statement the operator cannot act on.
func (d *nodeDetail) emptyEnginesHint() string {
	if !d.enginesQueryable() {
		return "  " + d.unpairedEnginesHint()
	}
	if d.remote() {
		return "  No engines reported by this node - its engine manager may not be running."
	}
	// Named rather than numbered: a hardcoded tab number is the same drift that
	// left the footer advertising "1-9" against five tabs.
	return "  No engines reported. Every supported engine should be listed here even when not installed, so this points at the engine manager rather than at what you have installed - check the Logs tab."
}

// unpairedEnginesHint says why a node's engines are out of reach, and what
// would bring them into it.
//
// Each membership needs its own sentence because the next move differs: an
// unrelated machine can be paired with from the Nodes list, one in another
// cluster has to leave that cluster first, and one part-way through pairing
// only needs the handshake to finish.
//
// Where the node advertises models, the engines serving them are named. Saying
// its engines cannot be seen, directly above a model list with an ENGINE
// column filled in, claims less than the screen is already showing: discovery
// carries which engine serves each model, and needs no pairing to do it. What
// pairing buys is their state and their controls, so that is what the sentence
// promises.
func (d *nodeDetail) unpairedEnginesHint() string {
	var advertised string
	if names := d.advertisedEngines(); len(names) > 0 {
		advertised = fmt.Sprintf(" It advertises models for %s, listed below.",
			strings.Join(names, " and "))
	}
	switch d.node.membership {
	case membershipForeign:
		return fmt.Sprintf(
			"%s is in another cluster, so its engines cannot be managed from here.%s",
			d.node.name, advertised)
	case membershipPending:
		return fmt.Sprintf(
			"%s is still pairing - its engines appear once that finishes.%s",
			d.node.name, advertised)
	default:
		return fmt.Sprintf(
			"%s is not in this cluster.%s Pair with it on the Nodes tab to manage its engines.",
			d.node.name, advertised)
	}
}

// advertisedEngines are the engines this node attributes models to, by display
// name, in a stable order.
//
// Discovery carries the attribution, so this is known for any node on the
// network whether or not it is a peer. It is what the node says it serves, not
// what is installed on it: an engine holding no models is not represented.
func (d *nodeDetail) advertisedEngines() []string {
	names := make([]string, 0, len(d.models.ModelsByEngine))
	for engine, models := range d.models.ModelsByEngine {
		if len(models) == 0 {
			continue
		}
		names = append(names, d.engineLabel(engine))
	}
	slices.Sort(names)
	return names
}

func (d *nodeDetail) emptyModelsHint() string {
	switch {
	case d.node.presence != presenceOnline:
		return "  No models reported - this node is not reachable."
	case !d.enginesQueryable():
		// Its models come from what it advertises over discovery, which needs
		// no pairing — so silence here means it is advertising none, not that
		// something needs starting. Whether an engine is running is exactly
		// what cannot be seen from outside the cluster.
		return "  No models advertised by this node."
	case len(d.models.DownloadedByEngine) > 0 && d.remote():
		// An engine read its downloaded models and found none, which is known
		// with the engine stopped. One that could not be read has no entry.
		return "  No models downloaded on this node's engines."
	case len(d.models.DownloadedByEngine) > 0:
		return "  No models installed. Press p to download one."
	case !d.anyEngineEnabled():
		return "  No models reported - start an engine to see its models."
	case d.remote():
		return "  No models reported by this node's engines."
	default:
		return "  No models installed. Press p to download one."
	}
}

func (d *nodeDetail) anyEngineEnabled() bool {
	for _, e := range d.engines {
		if e.Running || e.AwaitingModel {
			return true
		}
	}
	return false
}

func (d *nodeDetail) paneHeading(label string, pane detailPane) string {
	if d.pane == pane {
		return titleStyle.Render("▸ " + label)
	}
	return footerStyle.Render("  " + label)
}

func (d *nodeDetail) inputLabel() string {
	switch d.mode {
	case detailInputEnginePort:
		return "engine port: "
	case detailInputProxyPort:
		return "proxy port: "
	// Named in full, and named "Custom": three engine proxy ports and one Custom
	// facade port can be open on the same screen within seconds of each other,
	// and "proxy port: " twice says nothing about which one a typed number moves.
	case detailInputCustomPort:
		return "custom proxy port: "
	case detailInputLaunchArgs:
		return "arguments: "
	default:
		return "download model: "
	}
}

// Help lists the verbs for the focused pane, filtered to what this node
// actually permits, so a remote node never advertises an operation the engine
// manager cannot perform on it.
func (d *nodeDetail) Help() []key.Binding {
	if d.catalog != nil {
		return d.catalog.Help()
	}
	if d.mode != detailInputNone {
		switch d.mode {
		case detailInputModelName:
			return inputHelp("download")
		case detailInputLaunchArgs:
			return inputHelp("check and save")
		}
		return inputHelp("set port")
	}
	if d.pending != nil || d.settingsConfirm != nil {
		return []key.Binding{detailConfirmKey}
	}
	bindings := []key.Binding{detailBackKey, detailPaneKey}
	if d.pane == detailEngines {
		if engine := d.selectedEngine(); engine != nil {
			if offer := d.engineUpdateOffer(engine.Engine); offer != nil && offer.InstallType == "managed" {
				bindings = append(bindings, detailUpdateKey)
			}
		}
		bindings = append(bindings, detailInstallKey, detailStartKey, detailStopKey)
		// The settings keys are offered on a peer too: the engine manager
		// relays them, and whether a particular engine will accept the write
		// is the snapshot's answer, given when the key is pressed.
		bindings = append(bindings, detailPortKey, detailProxyKey, detailArgsKey)
		// Offered only where it can open. The three above ask the backend whether
		// the engine is configurable and let it refuse; this one's availability is
		// settled here, so gating it keeps the footer from advertising a key whose
		// only possible answer is a refusal. The handler still answers a blind
		// press, because a peer's port really is displayed and someone reading
		// this footer a screen earlier has every reason to try.
		if d.customPortEditable() {
			bindings = append(bindings, detailCustomPortKey)
		}
		if !d.remote() {
			bindings = append(bindings, detailRestartKey, detailUninstKey)
		}
		return bindings
	}
	bindings = append(bindings,
		detailPullKey, detailPullByNameKey, detailLoadKey, detailEjectKey, detailDeleteKey)
	if len(d.downloads) > 0 {
		bindings = append(bindings, detailCancelPullKey)
	}
	return bindings
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
