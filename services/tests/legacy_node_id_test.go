// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
)

// A host upgraded from a build that accepted any node identifier can start its
// first broker with a non-canonical node-id.json and no cluster identity yet.
// Every process must agree on one canonical identity from that first start: the
// broker hands its identity to the workers before the cluster manager has
// written anything, so a peer paired during that first run must still be served
// by the node-info worker without a broker restart.
func TestBroker_FirstLaunchWithLegacyNodeID_ServesPairedPeerInventory(t *testing.T) {
	const legacyNodeID = "peer.name-1"
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "node-id.json"),
		[]byte(`{"node_uuid":"`+legacyNodeID+`"}`), 0o600), "write legacy node id")
	clusterDir := filepath.Join(configDir, "cluster")

	stdin, msgs, _, cleanup := startBrokerWithDirs(t, configDir, clusterDir,
		"--node-info-path", nodeInfoBin,
		"--cluster-manager-path", clusterMgrBin,
	)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 15*time.Second)

	// Pair a second node through the broker's real cluster manager.
	joinerPort := freePort(t)
	joinerDir := t.TempDir()
	joiner := startCM(t, joinerDir, joinerPort)
	t.Cleanup(joiner.stop)
	time.Sleep(time.Second) // let the joiner's pairing listener bind

	invite := fmt.Sprintf(`{"jsonrpc":"2.0","id":700,"method":"cluster:invite-node","params":{"address":"127.0.0.1","port":%d}}`, joinerPort) + "\n"
	_, err := stdin.Write([]byte(invite))
	require.NoError(t, err, "write cluster:invite-node")
	response := waitForResponseID(t, msgs, 700, 20*time.Second)
	require.Nil(t, response.Error, "cluster:invite-node errored")
	var inv struct {
		InviteID string `json:"inviteId"`
		State    string `json:"state"`
		Pin      string `json:"pin"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &inv), "decode invite result")
	require.Equal(t, "pending", inv.State, "invite result %+v", inv)
	joiner.waitNotify("cluster:invite-received")
	accepted := decodeResult[struct {
		State string `json:"state"`
	}](t, joiner.call("cluster:respond-to-invite", map[string]any{"inviteId": inv.InviteID, "accept": true, "pin": inv.Pin}))
	require.Equal(t, "paired", accepted.State, "respond-to-invite state")

	// The host kept one canonical identity, on disk and in what it advertises.
	identity, err := os.ReadFile(filepath.Join(clusterDir, "identity.json"))
	require.NoError(t, err, "read identity.json")
	var stored struct {
		NodeUUID string `json:"node_uuid"`
	}
	require.NoError(t, json.Unmarshal(identity, &stored), "decode identity.json")
	require.True(t, nodeid.IsCanonicalUUID(stored.NodeUUID), "identity.json holds %q", stored.NodeUUID)

	// The paired node authenticates with its own certificate and must be served
	// the host's inventory on this first launch, without restarting the broker.
	cert, err := tls.LoadX509KeyPair(filepath.Join(joinerDir, "cluster", "node.crt"), filepath.Join(joinerDir, "cluster", "node.key"))
	require.NoError(t, err, "load the joiner's certificate")
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			Certificates:       []tls.Certificate{cert},
			InsecureSkipVerify: true, // the host's self-signed leaf is not under test
		}},
	}
	url := "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(blockPort(t, testPortBase, noderec.ServiceNodeInfo))) + "/v1/node-info"
	var status int
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := client.Get(url); err == nil {
			status = resp.StatusCode
			var body struct {
				HostUUID string `json:"hostUuid"`
			}
			if status == http.StatusOK {
				assert.NoError(t, json.NewDecoder(resp.Body).Decode(&body), "decode inventory")
				assert.Equal(t, stored.NodeUUID, body.HostUUID, "inventory reports a different identity than identity.json")
			}
			require.NoError(t, resp.Body.Close())
			if status == http.StatusOK {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	require.Equal(t, http.StatusOK, status, "paired node was not served the host's inventory on first launch")
}
