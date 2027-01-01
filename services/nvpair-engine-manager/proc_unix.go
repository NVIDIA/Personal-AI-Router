// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// portLookupTimeout bounds each external port-owner lookup (lsof/ss). The
// broker no longer force-kills engine-manager on a timeout, so an unbounded
// lookup that hung would wedge StopAll (and the whole app shutdown).
const portLookupTimeout = 2 * time.Second

// configureSysProcAttr puts the child in its own process group so a
// terminate signals the whole group — engines that fork helper
// processes (model runners, etc.) get cleaned up too.
func configureSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// gracefulSignal sends SIGTERM to the process group (falling back to the
// process itself). managedProc.stop escalates to SIGKILL if the group remains
// alive after the manifest's grace period.
func gracefulSignal(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if pgid, err := syscall.Getpgid(cmd.Process.Pid); err == nil {
		return syscall.Kill(-pgid, syscall.SIGTERM)
	}
	return cmd.Process.Signal(syscall.SIGTERM)
}

// pidOnPort returns the PID listening on the given TCP port and that
// process's executable path. Best-effort on the debug-only Unix targets: it
// shells out to lsof, falling back to ss. ok is false when neither resolves
// an owner, in which case the caller fails closed (declines the stop).
func pidOnPort(port int) (pid int, image string, ok bool) {
	if p, found := lsofPID(port); found {
		return p, procImage(p), true
	}
	if p, found := ssPID(port); found {
		return p, procImage(p), true
	}
	return 0, "", false
}

// lsofPID prints just the PID(s) of the TCP listener on the port (-t = terse).
func lsofPID(port int) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), portLookupTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-tiTCP:"+strconv.Itoa(port), "-sTCP:LISTEN").Output()
	if err != nil {
		return 0, false
	}
	for field := range strings.FieldsSeq(string(out)) {
		if p, err := strconv.Atoi(field); err == nil && p > 0 {
			return p, true
		}
	}
	return 0, false
}

// ssPID parses the owning PID out of ss's users:(("proc",pid=1234,fd=7)) tail.
func ssPID(port int) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), portLookupTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ss", "-ltnp", "sport", "=", ":"+strconv.Itoa(port)).Output()
	if err != nil {
		return 0, false
	}
	s := string(out)
	_, rest, ok := strings.Cut(s, "pid=")
	if !ok {
		return 0, false
	}
	end := strings.IndexAny(rest, ",)")
	if end < 0 {
		return 0, false
	}
	if p, err := strconv.Atoi(rest[:end]); err == nil && p > 0 {
		return p, true
	}
	return 0, false
}

// listenPortsForPID returns the TCP ports pid is listening on at a loopback
// address, de-duplicated ascending — the candidates a desktop app's gateway
// port could be. It shells out to lsof (scoped to the pid), falling back to
// ss (which lists every socket; the pid filter runs in the parser). ok is
// false only when neither tool answers at all: an unknown answer must not
// look like a confident empty one.
func listenPortsForPID(pid int) (ports []int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), portLookupTimeout)
	defer cancel()
	// -a ANDs the process and socket filters; without it lsof ORs them and
	// answers every listener on the machine.
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN").Output()
	if err == nil || len(strings.TrimSpace(string(out))) > 0 {
		return sortUniquePorts(parseLsofListen(string(out))), true
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), portLookupTimeout)
	defer cancel2()
	out, err = exec.CommandContext(ctx2, "ss", "-ltnp").Output()
	if err == nil || len(strings.TrimSpace(string(out))) > 0 {
		return sortUniquePorts(parseSSListen(string(out), pid)), true
	}
	slog.Debug("neither lsof nor ss could answer listen-port lookup", "pid", pid, "err", err)
	return nil, false
}

// parseLsofListen picks the ports from lsof's default table: a TCP row is a
// listener when its state token says (LISTEN), and only loopback names
// qualify. Malformed output (tool noise, truncated tables) yields no ports
// rather than a guess.
func parseLsofListen(out string) []int {
	var ports []int
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		for i, field := range fields {
			if field != "TCP" || i+2 >= len(fields) || fields[i+2] != "(LISTEN)" {
				continue
			}
			if port, loopback := parseHostPort(fields[i+1]); loopback {
				ports = append(ports, port)
			}
			break
		}
	}
	return ports
}

// parseSSListen picks the loopback LISTEN ports owned by pid out of ss -ltnp
// output, whose Process column carries users:(("node",pid=4242,fd=18)).
func parseSSListen(out string, pid int) []int {
	var ports []int
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "LISTEN" {
			continue
		}
		owned := false
		for _, field := range fields {
			_, rest, found := strings.Cut(field, "pid=")
			if !found {
				continue
			}
			if end := strings.IndexAny(rest, ",)"); end >= 0 {
				rest = rest[:end]
			}
			if p, err := strconv.Atoi(rest); err == nil && p == pid {
				owned = true
				break
			}
		}
		if !owned {
			continue
		}
		if port, loopback := parseHostPort(fields[3]); loopback {
			ports = append(ports, port)
		}
	}
	return ports
}

// parseHostPort splits a numeric host:port (bracketed IPv6 included) and
// reports whether the host is loopback. A non-numeric name (a system running
// without -n, or the "*" ss shows for wildcard binds) is not loopback.
func parseHostPort(name string) (port int, loopback bool) {
	host, portText, err := net.SplitHostPort(name)
	if err != nil {
		return 0, false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return 0, false
	}
	p, err := strconv.Atoi(portText)
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

// procImage resolves a PID's executable path via /proc on Linux, and via
// execImage where there is no /proc (macOS). It returns "" when neither can
// tell, and the caller then declines rather than terminate an unconfirmed
// process.
func procImage(pid int) string {
	if pid <= 0 {
		return ""
	}
	if path, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil {
		return path
	}
	return execImage(pid)
}

// procRunsScript reports whether pid was started as an interpreter running the
// engine script at binPath. An engine installed as a Python package (vLLM's
// venv/bin/vllm) is a script, so the process's executable is the interpreter and
// procImage never matches binPath; what does match is the script named in the
// command line, as one of its first arguments ("python /path/venv/bin/vllm
// serve ..."). Linux only: elsewhere there is no /proc to read, and the answer
// is false, which keeps the caller failing closed.
func procRunsScript(pid int, binPath string) bool {
	if pid <= 0 || binPath == "" {
		return false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return false
	}
	want := filepath.Clean(binPath)
	if !filepath.IsAbs(want) {
		return false // an engine path is absolute; a bare word could match any argument
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	for i := 0; i < len(args) && i < 3; i++ {
		if args[i] != "" && filepath.Clean(args[i]) == want {
			return true
		}
	}
	return false
}

// signalPID sends SIGTERM (or SIGKILL when force) to the process group when
// possible. The owned-process escalation and orphan reclaim share it so forced
// stops reach forked helpers (model runners, etc.).
func signalPID(pid int, force bool) error {
	if pid <= 0 {
		return nil
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	if pgid, err := syscall.Getpgid(pid); err == nil {
		return syscall.Kill(-pgid, sig)
	}
	return syscall.Kill(pid, sig)
}

// killGroupRemnants force-kills whatever is left in the process group that
// configureSysProcAttr created for pid, which is the group's leader and so its
// id. It is called right after the leader has exited and been reaped; an empty
// group is the usual case and is not an error.
func killGroupRemnants(pid int) {
	if pid > 1 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// pidAlive reports whether the PID still exists (signal 0 probes existence
// without delivering a signal; EPERM means it exists but isn't ours).
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func retainedNativeUpdate(_ context.Context, _ *engineState, _ string, _ int) bool {
	return false
}
