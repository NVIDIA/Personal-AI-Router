// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"encoding/json"
	"net"
	"testing"
	"time"

	"nvpair-tui/rpc"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The engine manager reports its newest-release finding in each engine's status.
var managedOffer = &engineUpdateOffer{
	CurrentVersion: "0.9.5", LatestVersion: "0.10.0", InstallType: "managed",
}

func TestEngineUpdates_ShowCheckFailureAlongsideConfirmedOffer(t *testing.T) {
	d := localDetail()
	nodes := newNodesView(nil)
	nodes.detail = d
	terminal := newTestModel(nodes)
	last := time.Date(2026, 12, 10, 9, 15, 0, 0, time.Local)
	retry := last.Add(30 * time.Minute)
	push := func(status map[string]any) {
		d.update(progressPush(t, "engine:state-changed", status))
	}
	status := map[string]any{"engine": "ollama", "installed": true, "update": managedOffer,
		"updateCheckFailure": map[string]any{"reason": "github-rate-limit", "lastSuccessAt": last.UnixMilli(), "nextRetryAt": retry.UnixMilli()}}
	push(status)
	frame := terminal.View()
	assert.Contains(t, frame, "GitHub rate limit")
	assert.Contains(t, frame, "09:15")
	assert.Contains(t, frame, "09:45")
	assert.Contains(t, frame, "0.10.0 is available")

	delete(status, "updateCheckFailure")
	push(status)
	assert.NotContains(t, terminal.View(), "GitHub rate limit")
	assert.Contains(t, terminal.View(), "0.10.0 is available")
}

func TestEngineUpdates_ShowPeerCheckFailureAtMinimumTerminalSize(t *testing.T) {
	client, broker := engineUpdateBroker(t)
	d := remoteDetail()
	d.client, d.node.membership = client, membershipMember
	result := rpc.Message{Result: json.RawMessage(`{"engines":[{"engine":"ollama","installed":true,"updateCheckFailure":{"reason":"check-failed"}}]}`)}
	d.update(answerUpdateCall(t, d.enginesCmd(), broker, "engine:remote-get-installed", map[string]string{"node": d.node.key}, result))

	nodes := newNodesView(nil)
	nodes.detail = d
	terminal := newTestModel(nodes)
	terminal.width, terminal.height = minTerminalWidth, minTerminalHeight
	frame := terminal.View()
	assert.Contains(t, frame, "yes !")
	assert.Contains(t, frame, "Update check failed.")
	assert.NotContains(t, frame, "Next retry")
}

func ollamaWithOffer(offer *engineUpdateOffer) detailEnginesMsg {
	return detailEnginesMsg{engines: []engineStatus{{Engine: "ollama", DisplayName: "Ollama", Installed: true, Update: offer}}}
}

// Each test answers the broker calls made by the detail screen, without running
// a service or fetching any vendor release.
func engineUpdateBroker(t *testing.T) (*rpc.Client, *rpc.Codec) {
	t.Helper()
	controller, broker := net.Pipe()
	t.Cleanup(func() {
		assert.NoError(t, broker.Close())
		assert.NoError(t, controller.Close())
	})
	require.NoError(t, broker.SetDeadline(time.Now().Add(5*time.Second)))
	client := rpc.NewClient(controller, controller)
	go client.Run(t.Context())
	return client, rpc.NewCodec(broker, broker)
}

func answerUpdateCall(t *testing.T, cmd tea.Cmd, broker *rpc.Codec, method string, params map[string]string, response rpc.Message) tea.Msg {
	t.Helper()
	require.NotNil(t, cmd)
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	request, err := broker.Read()
	require.NoError(t, err)
	require.Equal(t, method, request.Method)
	var got map[string]string
	require.NoError(t, json.Unmarshal(request.Params, &got))
	assert.Equal(t, params, got)
	response.JSONRPC, response.ID = "2.0", request.ID
	require.NoError(t, broker.Write(&response))
	select {
	case result := <-done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("the detail screen did not receive the broker reply")
		return nil
	}
}

func engineUpdateClient(t *testing.T) *rpc.Client {
	t.Helper()
	client, _ := engineUpdateBroker(t)
	return client
}

func TestEngineUpdates_ApplyManagedReleaseOnSelectedNode(t *testing.T) {
	test := func(name string, node nodeRow, updateMethod string, wantParams map[string]string, updateResult string) {
		t.Run(name, func(t *testing.T) {
			client, broker := engineUpdateBroker(t)
			d := newNodeDetail(client, node)
			d.SetSize(120, 30)
			d.update(ollamaWithOffer(managedOffer))

			assert.Contains(t, d.View(), "0.9.5")
			assert.Contains(t, d.View(), "0.10.0")
			apply := d.handleKeyForTest(t, "U")
			assert.Nil(t, d.handleKeyForTest(t, "U"), "repeated key presses must issue only one update")
			reply := answerUpdateCall(t, apply, broker, updateMethod, wantParams, rpc.Message{Result: json.RawMessage(updateResult)})
			d.update(reply)
			d.update(ollamaWithOffer(nil))
			assert.NotContains(t, d.View(), "0.10.0", "the applied update should leave the engine row")
		})
	}
	test("this machine", nodeRow{key: "self", name: "my-node", self: true, presence: presenceOnline}, "engine:update",
		map[string]string{"engine": "ollama"}, `{"engine":"ollama","installed":true}`)
	test("paired peer", nodeRow{key: "peer-id", name: "peer-host", membership: membershipMember, presence: presenceOnline},
		"engine:remote-update", map[string]string{"engine": "ollama", "node": "peer-id"},
		`{"opId":"test-update","status":{"engine":"ollama","installed":true}}`)
}

func TestEngineUpdates_ShowExternalInstructionsForThePairedNode(t *testing.T) {
	d := remoteDetail()
	d.client, d.node.membership = engineUpdateClient(t), membershipMember
	d.update(detailEnginesMsg{engines: []engineStatus{{Engine: "lmstudio", Installed: true, Update: &engineUpdateOffer{
		CurrentVersion: "0.0.17-4", LatestVersion: "0.1.1-2", InstallType: "external",
		DownloadURL: "https://lmstudio.ai/docs/cli/daemon/daemon-update",
	}}}})

	assert.Contains(t, d.View(), "https://lmstudio.ai/docs/cli/daemon/daemon-update")
	assert.Nil(t, d.handleKeyForTest(t, "U"), "an external installation must stay under its owner's control")
}

func TestEngineUpdates_KeepThePeersOutcomeWhenTheRequestTimesOut(t *testing.T) {
	start := func(t *testing.T) (*nodeDetail, engineUpdateAppliedMsg) {
		t.Helper()
		d := remoteDetail()
		d.client, d.node.membership = engineUpdateClient(t), membershipMember
		d.update(ollamaWithOffer(managedOffer))
		require.NotNil(t, d.handleKeyForTest(t, "U"))
		return d, engineUpdateAppliedMsg{engineOpMsg{engine: "ollama", detached: true}, d.engineUpdates["ollama"]}
	}
	t.Run("timeout waits for the peer to report failure before allowing retry", func(t *testing.T) {
		d, timeout := start(t)
		d.update(timeout)
		assert.Nil(t, d.handleKeyForTest(t, "U"))
		d.update(progressPush(t, "engine:remote-progress", map[string]any{
			"node": "peer", "op": "update", "engine": "ollama", "stage": "failed", "message": "disk full",
		}))
		assert.Contains(t, d.View(), "disk full")
		assert.NotNil(t, d.handleKeyForTest(t, "U"))
	})
	t.Run("success before timeout remains visible", func(t *testing.T) {
		d, timeout := start(t)
		d.update(progressPush(t, "engine:remote-progress", map[string]any{
			"node": "peer", "op": "update", "engine": "ollama", "stage": "done",
		}))
		d.update(timeout)
		assert.Contains(t, d.View(), "updated Ollama on peer-host")
		assert.Nil(t, d.handleKeyForTest(t, "U"))
	})
}

func TestEngineUpdates_OfferFollowsTheLatestEngineStatus(t *testing.T) {
	d := localDetail()
	d.client = engineUpdateClient(t)

	d.update(ollamaWithOffer(managedOffer))
	assert.Contains(t, d.View(), "0.10.0")

	d.update(ollamaWithOffer(nil))
	assert.NotContains(t, d.View(), "0.10.0")
	assert.Nil(t, d.handleKeyForTest(t, "U"), "an engine without an offer has nothing to apply")
}

func TestEngineUpdates_IgnoreOffersThatCannotBeShownSafely(t *testing.T) {
	externalWithoutHTTPS := &engineUpdateOffer{CurrentVersion: "1", LatestVersion: "2", InstallType: "external", DownloadURL: "http://example.com/installer"}
	escape := &engineUpdateOffer{CurrentVersion: "1\x1b[2J", LatestVersion: "2", InstallType: "managed"}
	for name, offer := range map[string]*engineUpdateOffer{"plain http download link": externalWithoutHTTPS, "terminal escape in a version": escape} {
		t.Run(name, func(t *testing.T) {
			d := localDetail()
			d.client = engineUpdateClient(t)

			d.update(ollamaWithOffer(offer))

			assert.Nil(t, d.engineUpdateOffer("ollama"))
		})
	}
}

func TestEngineUpdates_NoOfferForAnUnpairedPeer(t *testing.T) {
	d := remoteDetail()
	d.client = engineUpdateClient(t)

	d.update(ollamaWithOffer(managedOffer))

	assert.Nil(t, d.engineUpdateOffer("ollama"))
	assert.Nil(t, d.handleKeyForTest(t, "U"))
}

func TestEngineUpdates_ReplacementInstallationIsNotHeldByAnApplyThatLostItsOutcome(t *testing.T) {
	apply := func(t *testing.T) (*nodeDetail, engineUpdateAppliedMsg) {
		t.Helper()
		d := remoteDetail()
		d.client, d.node.membership = engineUpdateClient(t), membershipMember
		d.update(ollamaWithOffer(managedOffer))
		require.NotNil(t, d.handleKeyForTest(t, "U"))
		timeout := engineUpdateAppliedMsg{engineOpMsg{engine: "ollama", detached: true}, d.engineUpdates["ollama"]}
		d.update(timeout)
		return d, timeout
	}
	t.Run("inventory that reports the uninstall", func(t *testing.T) {
		d, _ := apply(t)

		d.update(detailEnginesMsg{engines: []engineStatus{{Engine: "ollama", Installed: false}}})
		d.update(ollamaWithOffer(managedOffer))

		assert.NotNil(t, d.engineUpdateOffer("ollama"), "the replacement's offer is shown")
		assert.NotNil(t, d.handleKeyForTest(t, "U"), "the replacement can be updated")
	})
	t.Run("state notification that reports the uninstall", func(t *testing.T) {
		d := localDetail()
		d.client = engineUpdateClient(t)
		d.update(ollamaWithOffer(managedOffer))
		require.NotNil(t, d.handleKeyForTest(t, "U"))
		stale := d.engineUpdates["ollama"]

		d.handleNotification(&rpc.Message{Method: "engine:state-changed", Params: json.RawMessage(`{"engine":"ollama","installed":false}`)})
		d.handleNotification(&rpc.Message{Method: "engine:state-changed", Params: json.RawMessage(`{"engine":"ollama","installed":true,"update":{"currentVersion":"0.9.5","latestVersion":"0.10.0","installType":"managed"}}`)})

		assert.NotNil(t, d.engineUpdateOffer("ollama"))
		assert.NotSame(t, stale, d.engineUpdates["ollama"], "the old apply state is gone")
	})
	t.Run("a late result for the old installation does not touch the replacement", func(t *testing.T) {
		d, timeout := apply(t)
		d.update(detailEnginesMsg{engines: []engineStatus{{Engine: "ollama", Installed: false}}})
		d.update(ollamaWithOffer(managedOffer))

		d.update(timeout)

		assert.NotNil(t, d.engineUpdateOffer("ollama"))
	})
}
