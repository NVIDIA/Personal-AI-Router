// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clocktest"
	"nvpair-shared/clustertrust"
)

// These pin the shutdown waits that let the mDNS responder's goodbye
// retraction (RFC 6762 §10.1) leave the machine before the process exits:
// Scanner.Run joins the daemon, and daemon.run joins responder.Run. A join is
// only observable while the responder is held inside its goodbye, because the
// real responder sends it in microseconds and returns as fast whether or not
// anyone waited. TestScannerRun_DoesNotReturnBeforeTheDaemonHasShutDownWhenStdinEOFs
// holds it there to prove the Scanner.Run join, and the TestDaemonRun_ cases
// in daemon_test.go do the same for the daemon.run join. The per-interface
// send both joins wait for is pinned in the shared mdns package's goodbye
// tests.

func TestWaitForShutdown_ReturnsImmediatelyWhenNothingToJoin(t *testing.T) {
	// A daemon built without an mDNS responder hands down a nil done
	// channel: there is no retraction waiting to be sent, so shutdown must
	// not pay the join timeout for it.
	logs := captureLogs(t)
	start := time.Now()
	waitForShutdown(nil, 5*time.Second, "_nvpair-node mDNS responder")
	assert.Less(t, time.Since(start), time.Second,
		"a nil done channel means nothing to wait for, so the wait must not block")
	assert.NotContains(t, logs.String(), "gave up",
		"joining nothing is not a failed shutdown and must not log a give-up warning")
}

func TestWaitForShutdown_ReturnsAsSoonAsDoneCloses(t *testing.T) {
	logs := captureLogs(t)
	done := make(chan struct{})
	go func() {
		time.Sleep(10 * time.Millisecond)
		close(done)
	}()
	start := time.Now()
	waitForShutdown(done, 5*time.Second, "_nvpair-node mDNS responder")
	assert.Less(t, time.Since(start), time.Second,
		"the wait must end on done closing, not on the timeout expiring")
	assert.NotContains(t, logs.String(), "gave up",
		"a shutdown that finished inside its budget must not be reported as timed out")
}

func TestWaitForShutdown_WarnsNamingTheComponentWhenTheWaitExpires(t *testing.T) {
	// Giving up can leave other mDNS caches on the network, such as Bonjour
	// or Avahi, holding our dead node's records until the record TTL
	// expires, so the wait that expired has to be visible at the warn
	// level the desktop configures by default, and name the component that
	// never came back — without the name, a give-up line says only that
	// some anonymous join lost, not which retraction was lost.
	logs := captureLogs(t)
	start := time.Now()
	waitForShutdown(make(chan struct{}), 50*time.Millisecond, "_nvpair-node mDNS responder")
	// time.Since can read the wait up to one clock tick short on Windows; the
	// timeout is long enough that the bound still catches an early return.
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond-clocktest.Tick(),
		"the wait must honor the timeout it was given, not return early")

	gotLogs := logs.String()
	assert.Contains(t, gotLogs, "level=WARN",
		"a shutdown wait that timed out is retraction loss and must not hide below the desktop's default log level")
	assert.Contains(t, gotLogs, `component="_nvpair-node mDNS responder"`,
		"the give-up line must name which component never returned, i.e. whose retraction was lost")
}

// TestScannerRun_CancelsTheDaemonWhenStdinEOFs pins the deadlock trap on the
// real daemon, with its real responder and browser: broker gone means stdin
// EOFs while ctx is still live, so Scanner.Run must cancel the daemon's
// context itself before joining it. Forget that cancel and the daemon sits in
// its ctx.Done select until the join times out — Run still returns, but two
// seconds late and with a give-up warning, which is what this test fails on.
// (A permanent hang cannot survive the test binary's own timeout, and the 5s
// wait here is far below go test's default 10m.) It cannot show that Run
// waits for the daemon at all: the real responder finishes its goodbye in
// microseconds, so a Run that skipped the join would pass here too.
func TestScannerRun_CancelsTheDaemonWhenStdinEOFs(t *testing.T) {
	logs := captureLogs(t)
	clusterDir := t.TempDir()
	sc := NewScanner(
		NewCodec(&stdioTransport{Reader: strings.NewReader(""), Writer: io.Discard}),
		clustertrust.Open(clusterDir), clusterDir)

	returned := make(chan error, 1)
	go func() { returned <- sc.Run(context.Background()) }()

	select {
	case err := <-returned:
		require.NoError(t, err, "stdin EOF is a clean broker departure, not an error to report to the broker")
	case <-time.After(5 * time.Second):
		t.Fatal("Scanner.Run never returned after stdin EOF: shutdown deadlocked")
	}

	assert.NotContains(t, logs.String(), "gave up",
		"Scanner.Run reached its daemon join only through its own cancel; if the daemon had to wait out the join timeout the explicit cancel before the wait is missing")
}

// TestScannerRun_DoesNotReturnBeforeTheDaemonHasShutDownWhenStdinEOFs proves
// the join itself. The daemon's responder begins its goodbye only once stdin
// EOF has made Run cancel the daemon, as the real responder does, and is held
// there until the test releases it, so a Run that returned in that window
// would let main exit with the goodbye unsent. Once released, Run must come
// back on its own, and only after the responder has finished: a give-up
// warning would mean Run stopped waiting while the daemon was still shutting
// down.
func TestScannerRun_DoesNotReturnBeforeTheDaemonHasShutDownWhenStdinEOFs(t *testing.T) {
	logs := captureLogs(t)
	responder := newStalledResponder(t)
	d := newSelfTestDaemon("self-uuid", "192.0.2.1")
	d.responder = goodbyeOnCancelResponder{responder}
	d.browser = neverClosesEventsBrowser{}
	sc := &Scanner{
		codec:  NewCodec(&stdioTransport{Reader: strings.NewReader(""), Writer: io.Discard}),
		daemon: d,
	}

	var runErr error
	var responderFinishedFirst bool
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		runErr = sc.Run(t.Context())
		select {
		case <-responder.finished:
			responderFinishedFirst = true
		default:
		}
	}()
	waitUntilSendingGoodbye(t, responder)

	select {
	case <-runDone:
		require.FailNow(t, "Scanner.Run returned while the daemon's responder was still sending its goodbye",
			"main could then exit before the goodbye leaves the machine")
	case <-time.After(100 * time.Millisecond):
	}

	responder.release()

	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scanner.Run never returned after the responder finished its goodbye")
	}
	require.NoError(t, runErr, "stdin EOF is a clean broker departure, not an error to report to the broker")
	assert.True(t, responderFinishedFirst,
		"Scanner.Run returned before the daemon's responder finished its goodbye")
	assert.NotContains(t, logs.String(), "gave up",
		"the responder finished well inside the join budget, so Run must have returned because the daemon shut down, not because a join timed out")
}

// goodbyeOnCancelResponder is a stalledResponder that, like the real
// responder, begins its goodbye only once its context is cancelled. Scanner.Run
// cancels the daemon when stdin EOFs, so a wait for the goodbye ends only after
// that shutdown has begun.
type goodbyeOnCancelResponder struct{ *stalledResponder }

func (r goodbyeOnCancelResponder) Run(ctx context.Context) error {
	<-ctx.Done()
	return r.stalledResponder.Run(ctx)
}
