// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

func TestRunRemote_RejectsMissingNode(t *testing.T) {
	var out bytes.Buffer
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, nil)
	id := json.RawMessage("1")
	m.runRemote(context.Background(), &Message{JSONRPC: "2.0", ID: &id,
		Method: "engine:remote-install", Params: json.RawMessage(`{"engine":"ollama"}`)}, remoteOrder{})
	mustContain(t, out.String(), "node is required")
}

func TestRunRemote_RejectsUnknownPeer(t *testing.T) {
	var out bytes.Buffer
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, nil)
	id := json.RawMessage("1")
	m.runRemote(context.Background(), &Message{JSONRPC: "2.0", ID: &id,
		Method: "engine:remote-install", Params: json.RawMessage(`{"node":"ghost","engine":"ollama"}`)}, remoteOrder{})
	mustContain(t, out.String(), "not a discovered ec peer")
}

func TestRunRemote_RejectsRequestsOutsideCluster(t *testing.T) {
	var out bytes.Buffer
	// Peer is discovered, but this node has no mesh (not clustered), so the
	// pinned dial can't be built.
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, nil)
	m.peers.set([]noderec.DirectoryNode{{
		IdentityVerification: noderec.IdentityPinned,
		Trusted:              true,
		HostUUID:             "59c1d4b3-d293-4def-8dde-e5e32d1a3151",
		Name:                 "nodeB",
		IP:                   "192.168.1.42",
		ClusterUUID:          "cuuid-b",
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{
			noderec.ServiceEngineControl: {Port: 14323},
		},
	}})
	id := json.RawMessage("1")
	m.runRemote(context.Background(), &Message{JSONRPC: "2.0", ID: &id,
		Method: "engine:remote-install", Params: json.RawMessage(`{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama"}`)}, remoteOrder{})
	mustContain(t, out.String(), "not clustered")
}

var demoOnNodeB = remotePullKey{node: "59c1d4b3-d293-4def-8dde-e5e32d1a3151", engine: "ollama", model: "demo"}

// placed puts a request naming demoOnNodeB's download in the gate, as the read
// loop does.
func placed(t *testing.T, gate *remotePullGate, method string) remoteOrder {
	t.Helper()
	params, err := json.Marshal(remoteParam{Node: demoOnNodeB.node, Engine: demoOnNodeB.engine, Model: demoOnNodeB.model})
	require.NoError(t, err, "encode params")
	return gate.place(method, params)
}

func placePull(t *testing.T, gate *remotePullGate) remoteOrder {
	t.Helper()
	return placed(t, gate, "engine:remote-pull-model")
}

func placeCancel(t *testing.T, gate *remotePullGate) remoteOrder {
	t.Helper()
	return placed(t, gate, "engine:remote-cancel-pull")
}

// awaitInBackground starts a request waiting on the ones the gate holds it
// behind — a cancel's awaitAhead, or a pull's awaitCancelsAhead — and returns a
// channel that closes once the gate lets it through.
func awaitInBackground(t *testing.T, wait func(context.Context)) <-chan struct{} {
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		wait(t.Context())
	}()
	return waited
}

func assertHeld(t *testing.T, waited <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-waited:
		assert.Fail(t, "the request was let through early", why)
	case <-time.After(50 * time.Millisecond):
	}
}

func assertReleased(t *testing.T, waited <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		assert.Fail(t, "the request was never let through", why)
	}
}

// A pull and the cancel chasing it have to name the same download — including
// when the pull's model arrived inside params rather than as a top-level field.
func TestRemotePullKeyFrom_KeysAPullAndItsCancelByNodeEngineAndModel(t *testing.T) {
	accept := func(name, method, params string) {
		t.Run(name, func(t *testing.T) {
			key, ok := remotePullKeyFrom(method, json.RawMessage(params))

			assert.True(t, ok)
			assert.Equal(t, demoOnNodeB, key)
		})
	}
	reject := func(name, method, params string) {
		t.Run(name, func(t *testing.T) {
			key, ok := remotePullKeyFrom(method, json.RawMessage(params))

			assert.False(t, ok)
			assert.Equal(t, remotePullKey{}, key)
		})
	}
	accept("pull with a top-level model", "engine:remote-pull-model", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","model":"demo"}`)
	accept("pull naming its model in params", "engine:remote-pull-model", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","params":{"name":"demo"}}`)
	accept("pull its client named", "engine:remote-pull-model", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","model":"demo","opId":"t41"}`)
	accept("cancel", "engine:remote-cancel-pull", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","model":"demo"}`)
	reject("install", "engine:remote-install", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama"}`)
	reject("pull without a model", "engine:remote-pull-model", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama"}`)
	// pullRemote refuses a pull with an invalid opId, so no cancel waits for it
	// and it never counts among its download's pulls.
	reject("pull with an invalid opId", "engine:remote-pull-model", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","model":"demo","opId":"t 41"}`)
	// runRemote refuses a cancel without a top-level model, so it chases nothing.
	reject("cancel naming its model only in params", "engine:remote-cancel-pull", `{"node":"59c1d4b3-d293-4def-8dde-e5e32d1a3151","engine":"ollama","params":{"name":"demo"}}`)
	reject("malformed params", "engine:remote-pull-model", `{`)
}

// A cancel that reached the peer before its pull would find no download
// registered and nothing claimed, be answered as a cancel for nothing, and
// leave the transfer running under a row stuck on "Canceling".
func TestRemotePullGate_HoldsACancelUntilThePeerHasThePull(t *testing.T) {
	var gate remotePullGate
	pull := placePull(t, &gate)
	defer pull.end()

	waited := awaitInBackground(t, placeCancel(t, &gate).awaitAhead)
	assertHeld(t, waited, "the peer does not have the pull yet")

	pull.accepted()()
	assertReleased(t, waited, "the peer has accepted the pull")
}

// The pull can also never reach the peer — an unreachable node, a rejected
// request. Its end has to let the cancel go rather than hold it for the whole
// window chasing a download that no longer exists.
func TestRemotePullGate_ReleasesACancelWhenThePullNeverLands(t *testing.T) {
	var gate remotePullGate
	pull := placePull(t, &gate)

	waited := awaitInBackground(t, placeCancel(t, &gate).awaitAhead)
	assertHeld(t, waited, "the pull is still in flight")

	pull.end()
	assertReleased(t, waited, "the pull has ended")
	// The pull is gone, so a later cancel for the same model has nothing to
	// wait for and must not be held by the entry the first one used.
	assertReleased(t, awaitInBackground(t, placeCancel(t, &gate).awaitAhead), "a later cancel has no pull to chase")
}

// The peer joins a duplicate onto the download in flight only once the
// duplicate reaches it. Let go when the first request landed, a cancel could
// overtake a second still on its way, stop the download, and leave the second
// to start it over, so the cancel waits on each request it was sent after.
func TestRemotePullGate_HoldsACancelUntilEveryDuplicateHasLanded(t *testing.T) {
	test := func(name string, settleSecond func(second remoteOrder)) {
		t.Run(name, func(t *testing.T) {
			var gate remotePullGate
			first := placePull(t, &gate)
			second := placePull(t, &gate)
			defer first.end()
			defer second.end()

			waited := awaitInBackground(t, placeCancel(t, &gate).awaitAhead)
			first.accepted()()
			assertHeld(t, waited, "the second request has not reached the peer")

			settleSecond(second)
			assertReleased(t, waited, "no request the cancel was sent after is still on its way")
		})
	}
	test("the second reaches the peer", func(second remoteOrder) { second.accepted()() })
	test("the second ends without reaching it", func(second remoteOrder) { second.end() })
}

// A pull sent after the cancel, such as a retry, is not one it was sent to
// stop. Held for it, the cancel would reach the peer behind the retry and stop
// that too.
func TestRemotePullGate_DoesNotHoldACancelForAPullSentAfterIt(t *testing.T) {
	var gate remotePullGate
	cancel := placeCancel(t, &gate)
	defer cancel.end()
	retry := placePull(t, &gate)
	defer retry.end()

	assertReleased(t, awaitInBackground(t, cancel.awaitAhead), "the only pull was sent after the cancel")
}

// A cancel for a download nobody requested has nothing to chase, so it goes
// straight through rather than spending the whole window.
func TestRemotePullGate_PassesACancelWithNoPullRegistered(t *testing.T) {
	var gate remotePullGate

	assertReleased(t, awaitInBackground(t, placeCancel(t, &gate).awaitAhead), "no pull was ever registered")
}

// The peer's cancel stops every request for the download it holds when it
// lands. A retry that got there first — the cancel still held here, or slower
// on its own connection — would be stopped along with the download it was sent
// to replace, so the retry waits for every cancel sent before it to end.
func TestRemotePullGate_HoldsARetryUntilTheCancelBeforeItEnds(t *testing.T) {
	var gate remotePullGate
	cancel := placeCancel(t, &gate)
	retry := placePull(t, &gate)
	defer retry.end()

	waited := awaitInBackground(t, retry.awaitCancelsAhead)
	assertHeld(t, waited, "the cancel sent before the retry has not ended")

	cancel.end()
	assertReleased(t, waited, "the cancel has ended")
	// The cancel is gone, so a later pull for the same model has nothing to
	// wait for and must not be held by the entry the first one used.
	later := placePull(t, &gate)
	defer later.end()
	assertReleased(t, awaitInBackground(t, later.awaitCancelsAhead), "a later pull has no cancel ahead of it")
}

// A cancel sent after a pull is chasing that pull, not standing in its way.
func TestRemotePullGate_DoesNotHoldAPullForACancelSentAfterIt(t *testing.T) {
	var gate remotePullGate
	pull := placePull(t, &gate)
	defer pull.end()
	cancel := placeCancel(t, &gate)
	defer cancel.end()

	assertReleased(t, awaitInBackground(t, pull.awaitCancelsAhead), "the only cancel was sent after the pull")
}

// Whether a pull was the last of its download outstanding decides which one
// reports how the download ended, so exactly one may say so.
func TestRemotePullGate_EndsEachPullOnceAndNamesTheLast(t *testing.T) {
	var gate remotePullGate
	first := placePull(t, &gate)
	second := placePull(t, &gate)

	assert.False(t, first.end(), "another pull of the download is still outstanding")
	assert.True(t, second.end(), "no other pull of the download is outstanding")
	assert.False(t, second.end(), "a pull ended twice")
	assert.False(t, placed(t, &gate, "engine:remote-install").end(), "a request that is not a pull ended one")
	placeCancel(t, &gate).end()

	gate.mu.Lock()
	defer gate.mu.Unlock()
	assert.Empty(t, gate.pulls, "the gate should forget a download once every pull of it has ended")
	assert.Empty(t, gate.generations, "the gate should forget a download's cancels once no request for it is outstanding")
}

// A retry sent after a cancel is held until the cancel has ended, and on the
// peer it waits for the cancelled download to stop before it runs as a
// download of its own. Counted as another pull of the cancelled download, it
// withheld that download's outcome, and the row stayed on "Canceling" for as
// long as the retry ran.
func TestRemotePullGate_NamesACancelledPullLastWhileOnlyItsRetryIsOutstanding(t *testing.T) {
	var gate remotePullGate
	pull := placePull(t, &gate)
	duplicate := placePull(t, &gate)
	cancel := placeCancel(t, &gate)
	retry := placePull(t, &gate)
	defer retry.end()
	cancel.end()

	assert.False(t, pull.end(), "a duplicate sent before the cancel shares the download")
	assert.True(t, duplicate.end(), "only the retry, sent after the cancel, is outstanding")
}

// The peer names the download each pull runs as, and that settles which pulls
// share one: a retry the peer joined onto the download a failed cancel left
// running shares it, and a duplicate the peer ran as a download of its own,
// because the first had finished by the time it arrived, does not.
func TestRemotePullGate_GoesByTheDownloadsThePeerNamed(t *testing.T) {
	t.Run("a retry joined onto the download it was sent to replace", func(t *testing.T) {
		var gate remotePullGate
		pull := placePull(t, &gate)
		cancel := placeCancel(t, &gate)
		retry := placePull(t, &gate)
		cancel.end()
		pull.runsAs(1)
		retry.runsAs(1)

		assert.False(t, pull.end(), "the retry is reporting on the same download")
		assert.True(t, retry.end())
	})
	t.Run("a duplicate run as a download of its own", func(t *testing.T) {
		var gate remotePullGate
		first := placePull(t, &gate)
		second := placePull(t, &gate)
		defer second.end()
		first.runsAs(1)
		second.runsAs(2)

		assert.True(t, first.end(), "the second pull is reporting on another download")
	})
}

// A pull that ends while another of its download is outstanding sends no frame
// saying how the download ended, so it leaves its opId, and those it was left,
// to the pulls still outstanding, for the last of them to name. A retry sent
// after a cancel runs as a download of its own and is left none.
func TestRemotePullGate_LeavesTheLastPullTheOpIDsOfThoseThatEndedFirst(t *testing.T) {
	var gate remotePullGate
	first := placePull(t, &gate)
	first.named("t41")
	second := placePull(t, &gate)
	second.named("t42")
	require.False(t, first.end())
	third := placePull(t, &gate)
	third.named("t43")
	cancel := placeCancel(t, &gate)
	retry := placePull(t, &gate)
	retry.named("t44")
	cancel.end()

	require.False(t, second.end())
	require.True(t, third.end())
	assert.Equal(t, []string{"t41", "t42"}, third.endedBefore(), "the last pull of the download")
	require.True(t, retry.end())
	assert.Empty(t, retry.endedBefore(), "the retry")
}

// sentUp is what a remote pull sent this node's UI: its engine:remote-progress
// frames, in order, and the reply that settled it.
type sentUp struct {
	progress []remoteProgress
	reply    *Message
}

func (s sentUp) stages() []string {
	stages := make([]string, 0, len(s.progress))
	for _, p := range s.progress {
		stages = append(stages, p.Stage)
	}
	return stages
}

// pullRemoteOver runs order's pull of demoOnNodeB against a peer whose stream
// is frames, and decodes what it sent up.
func pullRemoteOver(t *testing.T, order remoteOrder, frames ...streamFrame) sentUp {
	t.Helper()
	sent, _ := pullRemoteNamed(t, "", order, frames...)
	return sent
}

// peerTransport is the peer's side of a remote client's requests.
type peerTransport func(*http.Request) (*http.Response, error)

func (f peerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pullRemoteNamed is pullRemoteOver for a pull its client named opID, or named
// nothing when it is empty. It also reports the opId of the pull request the
// peer was sent, which is empty when the peer was sent none.
func pullRemoteNamed(t *testing.T, opID string, order remoteOrder, frames ...streamFrame) (sentUp, string) {
	t.Helper()
	client := newRemoteStreamTestClient(t, frames...)
	peer := client.http.Transport
	var toPeer pullRequest
	client.http.Transport = peerTransport(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&toPeer); err != nil {
			return nil, err
		}
		return peer.RoundTrip(r)
	})
	var out bytes.Buffer
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, nil)
	id := json.RawMessage("1")
	params := remoteParam{Node: demoOnNodeB.node, Engine: demoOnNodeB.engine, Model: demoOnNodeB.model, OpID: opID}
	m.pullRemote(t.Context(), &Message{JSONRPC: "2.0", ID: &id, Method: "engine:remote-pull-model"},
		client, demoOnNodeB.node, params, order)

	var sent sentUp
	codec := NewCodec(&out)
	for {
		msg, err := codec.Read()
		if errors.Is(err, io.EOF) {
			return sent, toPeer.OpID
		}
		require.NoError(t, err, "decode what the pull sent up")
		require.Nil(t, sent.reply, "the pull sent %s after its reply", msg.Method)
		if msg.Method != "engine:remote-progress" {
			sent.reply = msg
			continue
		}
		var p remoteProgress
		require.NoError(t, json.Unmarshal(msg.Params, &p), "decode engine:remote-progress")
		sent.progress = append(sent.progress, p)
	}
}

func pullFrame(stage string) streamFrame {
	return streamFrame{Type: "progress", Engine: demoOnNodeB.engine, Model: demoOnNodeB.model, Op: "pull", Stage: stage}
}

func pullResult(result string) streamFrame {
	return streamFrame{Type: "result", Engine: demoOnNodeB.engine, Op: "pull", Result: json.RawMessage(result)}
}

// The frame a download ends on is all a UI that stopped waiting for the reply
// has to go on, and the peer's progress hub drops it along with any other frame
// a slow stream has no room for. The result still arrives, so a stream without
// that frame gets one built from the result, ahead of the reply like the rest.
func TestRemotePull_SendsTheOutcomeItsStreamDidNotCarry(t *testing.T) {
	test := func(name string, end streamFrame, want remoteProgress) {
		t.Run(name, func(t *testing.T) {
			var gate remotePullGate

			sent := pullRemoteOver(t, placePull(t, &gate), pullFrame("downloading"), end)

			require.Len(t, sent.progress, 2, "stages %v", sent.stages())
			got := sent.progress[1]
			assert.Equal(t, sent.progress[0].OpID, got.OpID, "the outcome is stamped with another operation's id")
			got.OpID = ""
			assert.Equal(t, want, got)
			require.NotNil(t, sent.reply, "the pull was never answered")
		})
	}
	test("completed", pullResult(`{"status":"success"}`),
		remoteProgress{Model: "demo", Node: "59c1d4b3-d293-4def-8dde-e5e32d1a3151", Engine: "ollama", Op: "pull", Stage: "success", Percent: 100, Message: "demo"})
	test("cancelled", pullResult(`{"status":"cancelled"}`),
		remoteProgress{Model: "demo", Node: "59c1d4b3-d293-4def-8dde-e5e32d1a3151", Engine: "ollama", Op: "pull", Stage: "cancelled", Message: "demo"})
	test("failed", streamFrame{Type: "error", Message: "disk full"},
		remoteProgress{Model: "demo", Node: "59c1d4b3-d293-4def-8dde-e5e32d1a3151", Engine: "ollama", Op: "pull", Stage: "error", Percent: -1, Message: "disk full"})
}

// A stream that carried its outcome needs no other: a second would tell the UI
// the download ended twice.
func TestRemotePull_AddsNoOutcomeToAStreamThatCarriedOne(t *testing.T) {
	var gate remotePullGate

	sent := pullRemoteOver(t, placePull(t, &gate), pullFrame("downloading"), pullFrame("success"), pullResult(`{"status":"success"}`))

	assert.Equal(t, []string{"downloading", "success"}, sent.stages())
}

// A UI can know a download's frames by node, engine and model alone, as the
// desktop app does, so while another pull of the same download is
// outstanding, its frames speak for this one too. Sending an outcome for the
// first of two to end would tell the UI a download had ended that the second
// is still reporting on.
func TestRemotePull_LeavesTheOutcomeToTheLastPullOfTheDownload(t *testing.T) {
	var gate remotePullGate
	first := placePull(t, &gate)
	second := placePull(t, &gate)

	sent := pullRemoteOver(t, first, pullFrame("downloading"), pullResult(`{"status":"cancelled"}`))
	assert.Equal(t, []string{"downloading"}, sent.stages(), "the first pull to end")

	sent = pullRemoteOver(t, second, pullFrame("downloading"), pullResult(`{"status":"success"}`))
	assert.Equal(t, []string{"downloading", "success"}, sent.stages(), "the last pull to end")
}

// Every pull's stream carries the peer's outcome frame for the download they
// share, so passing each copy on would tell the UI the download ended once per
// pull. Only the last pull to end sends one, whether its own stream carried it
// or the hub dropped it there.
func TestRemotePull_SendsOneOutcomeForADownloadItsDuplicatesShare(t *testing.T) {
	test := func(name string, firstStream, lastStream []streamFrame) {
		t.Run(name, func(t *testing.T) {
			var gate remotePullGate
			first := placePull(t, &gate)
			last := placePull(t, &gate)

			sentByFirst := pullRemoteOver(t, first, firstStream...)
			sentByLast := pullRemoteOver(t, last, lastStream...)

			assert.Equal(t, []string{"downloading"}, sentByFirst.stages(), "the first pull to end")
			assert.Equal(t, []string{"downloading", "success"}, sentByLast.stages(), "the last pull to end")
		})
	}
	carried := []streamFrame{pullFrame("downloading"), pullFrame("success"), pullResult(`{"status":"success"}`)}
	dropped := []streamFrame{pullFrame("downloading"), pullResult(`{"status":"success"}`)}
	test("both streams carry the outcome", carried, carried)
	test("only the first stream carries it", carried, dropped)
}

// downloadFrame is a frame of the peer's download with the given ID.
func downloadFrame(f streamFrame, download uint64) streamFrame {
	f.Download = download
	return f
}

// A cancelled pull's retry, still waiting to set off, will report on a download
// of its own, so the cancelled pull sends its outcome rather than leave it to
// the retry.
func TestRemotePull_SendsTheCancelledOutcomeWhileItsRetryWaits(t *testing.T) {
	var gate remotePullGate
	pull := placePull(t, &gate)
	cancel := placeCancel(t, &gate)
	retry := placePull(t, &gate)
	defer retry.end()
	cancel.end()

	sent := pullRemoteOver(t, pull, pullFrame("downloading"), pullFrame("cancelled"), pullResult(`{"status":"cancelled"}`))

	assert.Equal(t, []string{"downloading", "cancelled"}, sent.stages())
}

// A pull learns from its stream which of the peer's downloads it runs as, so
// a duplicate the peer ran as another download leaves it the last of its own.
func TestRemotePull_SendsTheOutcomeOfADownloadNoOtherPullRunsAs(t *testing.T) {
	var gate remotePullGate
	first := placePull(t, &gate)
	second := placePull(t, &gate)
	defer second.end()
	second.runsAs(2)

	sent := pullRemoteOver(t, first, downloadFrame(pullFrame("downloading"), 1), downloadFrame(pullFrame("success"), 1),
		downloadFrame(pullResult(`{"status":"success"}`), 1))

	assert.Equal(t, []string{"downloading", "success"}, sent.stages())
}

// The frame a pull ends on says what its result says. The result is the
// authority, so a copy held from the stream that disagrees with it is not
// passed on.
func TestRemotePull_EndsOnTheOutcomeItsResultReports(t *testing.T) {
	var gate remotePullGate

	sent := pullRemoteOver(t, placePull(t, &gate), pullFrame("cancelled"), pullFrame("downloading"), pullResult(`{"status":"success"}`))

	assert.Equal(t, []string{"downloading", "success"}, sent.stages())
}

// A client names its remote pull with an opId so that it can tell the pull's
// frames from those of a retry of the same model. The pull's progress, the
// frame it ends on, whether its stream carried that frame or it was built from
// the result, and its reply carry that opId, and so does the request sent to
// the peer, whose own frames of the download then name it too.
func TestRemotePull_CarriesTheOpIDItsClientNamedIt(t *testing.T) {
	test := func(name string, frames ...streamFrame) {
		t.Run(name, func(t *testing.T) {
			var gate remotePullGate

			sent, toPeer := pullRemoteNamed(t, "t41", placePull(t, &gate), frames...)

			assert.Equal(t, "t41", toPeer, "the pull request sent to the peer")
			require.Equal(t, []string{"downloading", "cancelled"}, sent.stages())
			for _, p := range sent.progress {
				assert.Equal(t, "t41", p.OpID, "the %s frame", p.Stage)
			}
			require.NotNil(t, sent.reply, "the pull was never answered")
			require.Nil(t, sent.reply.Error, "the pull failed")
			var reply struct {
				OpID string `json:"opId"`
			}
			require.NoError(t, json.Unmarshal(sent.reply.Result, &reply), "decode the reply %s", sent.reply.Result)
			assert.Equal(t, "t41", reply.OpID, "the reply")
		})
	}
	test("an outcome its stream carried", pullFrame("downloading"), pullFrame("cancelled"), pullResult(`{"status":"cancelled"}`))
	test("an outcome built from its result", pullFrame("downloading"), pullResult(`{"status":"cancelled"}`))
}

// A UI that knows its pull's frames by opId, as the terminal UI does, never
// heard how the pull's download ended when another pull of the download here
// ended after it and sent the only frame saying so. That frame names the
// pulls that ended before it in opIds; the progress before it names none.
func TestRemotePull_NamesThePullsThatEndedFirstOnTheOutcome(t *testing.T) {
	test := func(name string, lastStream ...streamFrame) {
		t.Run(name, func(t *testing.T) {
			var gate remotePullGate
			first := placePull(t, &gate)
			last := placePull(t, &gate)

			sentByFirst, _ := pullRemoteNamed(t, "t41", first, pullFrame("downloading"), pullResult(`{"status":"success"}`))
			sentByLast, _ := pullRemoteNamed(t, "t42", last, lastStream...)

			assert.Equal(t, []string{"downloading"}, sentByFirst.stages(), "the first pull to end")
			require.Equal(t, []string{"downloading", "success"}, sentByLast.stages(), "the last pull to end")
			assert.Empty(t, sentByLast.progress[0].OpIDs, "the progress named other pulls")
			assert.Equal(t, "t42", sentByLast.progress[1].OpID)
			assert.Equal(t, []string{"t41"}, sentByLast.progress[1].OpIDs, "the outcome")
		})
	}
	test("an outcome its stream carried", pullFrame("downloading"), pullFrame("success"), pullResult(`{"status":"success"}`))
	test("an outcome built from its result", pullFrame("downloading"), pullResult(`{"status":"success"}`))
}

// An opId the client could never find on the pull's frames is refused as
// invalid params before the pull sets off for the peer. The read loop gives
// such a pull no place in the gate, so it runs on an order that does nothing.
func TestRemotePull_RefusesAnInvalidOpID(t *testing.T) {
	sent, toPeer := pullRemoteNamed(t, "t 41", remoteOrder{}, pullFrame("downloading"), pullResult(`{"status":"success"}`))

	assert.Empty(t, toPeer, "the refused pull reached the peer")
	assert.Empty(t, sent.progress, "the refused pull sent progress")
	require.NotNil(t, sent.reply, "the pull was never answered")
	require.NotNil(t, sent.reply.Error, "the pull was not refused: %s", sent.reply.Result)
	assert.Equal(t, -32602, sent.reply.Error.Code)
	assert.Equal(t, invalidOpIDMessage, sent.reply.Error.Message)
}
