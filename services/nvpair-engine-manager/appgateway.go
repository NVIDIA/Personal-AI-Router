// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// The Strata GUI always serves its engine instance behind a per-launch key
// the person cannot disable, so inference PAIR routes to that port is
// refused. The desktop app itself is the way around: its host process serves
// the OpenAI surface keyless by default and forwards to the keyed engine
// with the instance key it holds. This file discovers that host at runtime —
// its pid by the script its command line carries (manifest app_host.argv_marker),
// its gateway port from that pid's loopback listeners — and confirms every
// candidate by the manifest probe, an unauthenticated GET that must answer
// like the OpenAI list it is. Refusal, absence, or a process the instance
// was not started by all mean no override: the engine port stays published
// and PAIR never guesses, because a wrong published port routes inference
// into someone else's listener.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// appGatewayTTL bounds how long a validated gateway answer — acceptance or
// refusal — is reused without re-running discovery. Every sweep still
// re-probes the cached port, so a person quitting the app reverts the
// published port within a cycle; the TTL only gates the expensive full
// process scan. It is a var so tests can shorten it.
var appGatewayTTL = 60 * time.Second

// appGatewayCache is one validated discovery answer. The zero value means
// "no override"; every field is written and read under the engine's mu.
type appGatewayCache struct {
	port    int
	hostPID int
	at      time.Time
}

// routingPort is the port the published snapshot advertises: the desktop
// app's gateway while one is validated for this instance, the engine's own
// port otherwise. Callers hold st.mu.
func (st *engineState) routingPort() int {
	if st.appGW.port > 0 {
		return st.appGW.port
	}
	return st.port
}

// enginePort returns the port the engine instance itself listens on, never
// the published gateway override, for callers that must speak to (or match
// records about) the instance. 0 when the engine is unknown.
func (e *Executor) enginePort(engine string) int {
	st, err := e.state(engine)
	if err != nil {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.port
}

// hostArgCarriesMarker reports whether arg names a script at the marker's
// relative path. Windows command lines spell paths with backslashes while
// the manifest marker is slash-delimited, so the compare folds both
// spellings to slashes first. A POSIX filename that genuinely carries a
// backslash would fold too — accepted because a wrong fold still has to
// pass the pid-descent tie before anything reroutes, and the alternative
// (per-OS rules) is untestable from the one host its tests run on.
func hostArgCarriesMarker(arg, marker string) bool {
	return strings.HasSuffix(strings.ReplaceAll(arg, `\`, `/`),
		strings.ReplaceAll(marker, `\`, `/`))
}

// findAppHostPID returns the pid of a running process whose command line
// carries an argument ending in marker — the script the desktop app runs.
// The first match wins: the packaged app is one host per machine. An
// exhausted ctx stops the scan with not-found: a sweep whose probe budget is
// gone would discard this answer anyway, and a half-read table is not a fact.
func findAppHostPID(ctx context.Context, marker string) (int, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		slog.Debug("process scan for the app host failed", "err", err)
		return 0, false
	}
	self := os.Getpid()
	for _, p := range procs {
		if ctx.Err() != nil {
			return 0, false
		}
		if int(p.Pid) == self {
			continue
		}
		args, err := p.CmdlineSliceWithContext(ctx)
		if err != nil {
			continue // exited mid-scan or unreadable: nothing to match
		}
		for _, arg := range args {
			if hostArgCarriesMarker(arg, marker) {
				return int(p.Pid), true
			}
		}
	}
	return 0, false
}

// pidDescendsFrom walks the parent chain from pid, up to maxDepth hops,
// looking for ancestor. It proves the adopted instance's serving process is
// one the app host launched — the tie that keeps a terminal-started
// instance, whose gateway knows nothing about it, from being rerouted.
func pidDescendsFrom(ctx context.Context, pid, ancestor int, maxDepth int) bool {
	if pid <= 0 || ancestor <= 0 {
		return false
	}
	current := pid
	for hop := 0; hop < maxDepth; hop++ {
		if ctx.Err() != nil {
			return false
		}
		p, err := process.NewProcessWithContext(ctx, int32(current))
		if err != nil {
			return false
		}
		parent, err := p.PpidWithContext(ctx)
		if err != nil || parent <= 0 || int(parent) == current {
			return false
		}
		if int(parent) == ancestor {
			return true
		}
		if parent == 1 {
			return false
		}
		current = int(parent)
	}
	return false
}

// argvTiesLifetimeToHost reports the `--die-with-pid <pid>` lifetime flag —
// the Windows Strata control runtime decorates itself with the app host's
// exact pid, and the process dies when that host does.
func argvTiesLifetimeToHost(args []string, hostPID int) bool {
	want := strconv.Itoa(hostPID)
	for i, arg := range args {
		if arg == "--die-with-pid" {
			return i+1 < len(args) && args[i+1] == want
		}
		if strings.HasPrefix(arg, "--die-with-pid=") {
			return arg == "--die-with-pid="+want
		}
	}
	return false
}

// instanceTiedToHost is the adoption tie: the instance either descends from
// the app host (the POSIX shape, and any Windows shape a future app keeps)
// or — Windows only — hangs below a process whose argv carries the host's
// lifetime flag. Windows Strata deliberately detaches its control runtime
// from the host's tree (confirmed on a real host: the control process that
// spawned the serving instance has an unrelated parent), so ancestry alone
// would deny every Windows adoption; the flag is the tie that architecture
// actually offers, and a stronger one than ancestry — the tied process dies
// with the host it names, so a gateway answering through it cannot outlive
// the host that launched the instance. Other OSes keep the pure-descendant
// rule: their app launches children directly, and loosening the tie there
// would be a behaviour change no evidence asks for.
func instanceTiedToHost(ctx context.Context, pid, hostPID, maxDepth int) bool {
	if pidDescendsFrom(ctx, pid, hostPID, maxDepth) {
		return true
	}
	if runtime.GOOS != "windows" {
		return false
	}
	current := pid
	for hop := 0; hop < maxDepth; hop++ {
		if ctx.Err() != nil {
			return false
		}
		p, err := process.NewProcessWithContext(ctx, int32(current))
		if err != nil {
			return false
		}
		if args, err := p.CmdlineSliceWithContext(ctx); err == nil && argvTiesLifetimeToHost(args, hostPID) {
			return true
		}
		parent, err := p.PpidWithContext(ctx)
		if err != nil || parent <= 0 || int(parent) == current {
			return false
		}
		current = int(parent)
	}
	return false
}

// selectGatewayPort probes the candidate ports and returns the one that
// answers the manifest probe as the OpenAI list. With several answerers
// (the app also opens share/tunnel ports), the one serving preferModel wins;
// otherwise the lowest answering port, so the choice does not depend on
// candidate order. 0 means no candidate answered — never pick one that did
// not.
func selectGatewayPort(ctx context.Context, e *Executor, probeSpec *Probe, ports []int, preferModel string) int {
	lowest := 0
	for _, port := range ports {
		if ctx.Err() != nil {
			return 0
		}
		if !e.probe(ctx, probeSpec, port) {
			continue
		}
		if preferModel != "" && probeServesModel(ctx, e, port, preferModel) {
			return port
		}
		if lowest == 0 || port < lowest {
			lowest = port
		}
	}
	return lowest
}

// probeServesModel asks a candidate's /v1/models (already proven answerable
// by probe) whether it lists model. The body may name models, never keys or
// prompts; it is read to a small limit and never logged.
func probeServesModel(ctx context.Context, e *Executor, port int, model string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://127.0.0.1:"+strconv.Itoa(port)+"/v1/models", nil)
	if err != nil {
		return false
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The identity probe proved 200 moments ago; a refusal landing in
		// between means "not serving this model", never a body to decode.
		return false
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return false
	}
	wanted := strings.ToLower(model)
	for _, entry := range body.Data {
		if strings.ToLower(entry.ID) == wanted {
			return true
		}
	}
	return false
}

// adoptedInstancePIDAndModel re-reads the state files that nominated the
// adopted port and returns the record matching it: the serving process's pid
// and the model id it names. A record whose process is alive wins over stale
// siblings; the name reader in statefile.go is the model for reading these.
func adoptedInstancePIDAndModel(engine string, apf *AdoptPortFiles, port int) (pid int, modelID string, ok bool) {
	if apf == nil {
		return 0, "", false
	}
	field := apf.PortField
	if field == "" {
		field = "port"
	}
	for _, g := range apf.Globs {
		expanded, valid := expandProbeGlob(g)
		if !valid {
			continue
		}
		matches, err := filepath.Glob(expanded)
		if err != nil {
			continue
		}
		for _, path := range matches {
			doc := readJSON(engine, path)
			if doc == nil {
				continue
			}
			recorded, found := jsonFieldStrings(doc, field)
			if !found || len(recorded) != 1 || !samePort(recorded[0], port) {
				continue
			}
			pids, found := jsonFieldStrings(doc, "pid")
			if !found || len(pids) != 1 {
				continue
			}
			recordPID, err := strconv.Atoi(strings.TrimSpace(pids[0]))
			if err != nil || recordPID <= 0 {
				continue
			}
			model := ""
			if models, found := jsonFieldStrings(doc, "model_id"); found && len(models) == 1 {
				model = models[0]
			}
			if pidAlive(recordPID) {
				return recordPID, model, true
			}
			if !ok {
				pid, modelID, ok = recordPID, model, true // stale, kept as fallback
			}
		}
	}
	return pid, modelID, ok
}

// refreshAppGateway is the one entry point: given what the poll already
// snapshoted (the manifest's adopt files and app-host block, the engine name,
// the adopted engine port, and the previous answer), return the cache to
// keep. It touches no engineState fields, so the poll calls it unlocked
// between short mu sections. Refusals are cached too — the full scan costs a
// process enumeration with per-process argv reads, and the common case that
// finds no gateway (no app installed, or a terminal-started instance with one
// open) would otherwise pay it on every status poll forever. A cached
// refusal expires after the same TTL that gates a positive answer's rescan.
func (e *Executor) refreshAppGateway(ctx context.Context, apf *AdoptPortFiles, appHost *AppHost, engine string, port int, cached appGatewayCache) appGatewayCache {
	if appHost == nil || port <= 0 {
		return appGatewayCache{}
	}
	if cached.port == 0 && !cached.at.IsZero() && time.Since(cached.at) < appGatewayTTL {
		return cached
	}
	refused := appGatewayCache{at: time.Now()}
	if cached.port > 0 && pidAlive(cached.hostPID) && time.Since(cached.at) < appGatewayTTL &&
		e.probe(ctx, appHost.Probe, cached.port) {
		return cached
	}
	recordPID, modelID, ok := adoptedInstancePIDAndModel(engine, apf, port)
	if !ok {
		slog.Debug("gateway discovery: no state record names the adopted port", "engine", engine, "port", port)
		return refused
	}
	hostPID, found := findAppHostPID(ctx, appHost.ArgvMarker)
	if !found {
		slog.Debug("gateway discovery: no app host process", "engine", engine)
		return refused
	}
	if !instanceTiedToHost(ctx, recordPID, hostPID, 5) {
		slog.Debug("gateway discovery: instance not launched or tied to the app host", "engine", engine, "instance_pid", recordPID, "host_pid", hostPID)
		return refused
	}
	ports, ok := listenPortsForPID(hostPID)
	if !ok || len(ports) == 0 {
		// ok=false (both tools failed) and a confident "no listeners" are
		// different facts; keep both visible for diagnosis.
		slog.Debug("gateway discovery: app host has no usable listener answer", "engine", engine, "host_pid", hostPID, "table_read", ok)
		return refused
	}
	gateway := selectGatewayPort(ctx, e, appHost.Probe, ports, modelID)
	if gateway == 0 {
		slog.Debug("gateway discovery: no listener answered the gateway probe", "engine", engine, "host_pid", hostPID)
		return refused
	}
	slog.Debug("gateway discovery: routing adopted instance through the app host",
		"engine", engine, "gateway_port", gateway, "host_pid", hostPID)
	return appGatewayCache{port: gateway, hostPID: hostPID, at: time.Now()}
}
