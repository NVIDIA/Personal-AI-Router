// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/nodeid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Identifiers that earlier builds accepted, such as "peer.name-1", are no longer
// valid peer principals. The tests below cover the three places where such an
// identifier already exists on a device when it upgrades.

const legacyPeerID = "peer.name-1"

// writeLegacyPin stores a pin file the way an earlier build did: a valid
// certificate whose principal matches the opaque filename.
func writeLegacyPin(t *testing.T, trustDir, id string) string {
	t.Helper()
	body, err := json.Marshal(pinWithCommonName(t, id))
	require.NoError(t, err, "marshal legacy pin")
	require.NoError(t, os.MkdirAll(trustDir, 0o700), "create trusted dir")
	path := filepath.Join(trustDir, id+".json")
	require.NoError(t, os.WriteFile(path, body, 0o600), "write legacy pin")
	return path
}

func newQuietManager(t *testing.T, configDir string, port int) *Manager {
	t.Helper()
	codec := NewCodec(struct {
		io.Reader
		io.Writer
	}{strings.NewReader(""), io.Discard})
	m, err := NewManager(codec, configDir, port)
	require.NoError(t, err, "new manager")
	return m
}

// A pin the store cannot load is still a certificate on disk. Leaving a cluster
// must delete it, otherwise any reader of trusted/ that is more permissive than
// this store would keep trusting a peer that is no longer a member.
func TestTeardown_RemovesPinFilesTheStoreCouldNotLoad(t *testing.T) {
	configDir := t.TempDir()
	m := newQuietManager(t, configDir, 15091)
	pinPath := writeLegacyPin(t, m.trust.dir, legacyPeerID)
	tmpPath := pinPath + ".tmp"
	require.NoError(t, os.WriteFile(tmpPath, []byte("partial"), 0o600), "write interrupted pin")
	m.trust.load()
	_, loaded := m.trust.Get(legacyPeerID)
	require.False(t, loaded, "precondition: the store must skip the non-canonical pin")

	require.NoError(t, m.teardownClusterLocal(), "leave cluster")

	for _, path := range []string{pinPath, tmpPath} {
		_, err := os.Stat(path)
		assert.True(t, os.IsNotExist(err), "%s survived teardown: %v", filepath.Base(path), err)
	}

	// The next start sees nothing to trust, through both readers of the directory.
	restarted := newQuietManager(t, configDir, 15091)
	assert.Empty(t, restarted.trust.List(), "restarted store")
	assert.False(t, clustertrust.Open(filepath.Dir(restarted.trust.dir)).HasPin(legacyPeerID),
		"shared reader still trusts the former peer after leave and restart")
}

// node-id.json can hold an opaque identifier from an earlier build. The first
// start used to adopt it into identity.json, which the second start rejected.
func TestLoadOrMintIdentity_ReplacesNonCanonicalAdoptedID(t *testing.T) {
	base := t.TempDir()
	clusterDir := filepath.Join(base, "cluster")
	require.NoError(t, os.WriteFile(filepath.Join(base, "node-id.json"),
		[]byte(`{"node_uuid":"`+legacyPeerID+`"}`), 0o600), "write legacy node id")

	first, err := loadOrMintIdentity(clusterDir)
	require.NoError(t, err, "first start")
	require.True(t, nodeid.IsCanonicalUUID(first.NodeUUID), "first start adopted %q", first.NodeUUID)

	second, err := loadOrMintIdentity(clusterDir)
	require.NoError(t, err, "second start must accept the identity the first start wrote")
	assert.Equal(t, first.NodeUUID, second.NodeUUID, "identity changed between starts")
}

// A joiner that cannot pin the inviter's identifier must say so during the
// Initial Exchange. Otherwise the inviter shows a PIN for an invitation the
// joiner never prompts, and the invite stays pending until it expires.
func TestInitialExchange_JoinerRejectsNonCanonicalInviterID(t *testing.T) {
	test := func(name, inviterUUID string, wantRejected bool) {
		t.Run(name, func(t *testing.T) {
			const joinerPort = 15092
			joiner := newQuietManager(t, t.TempDir(), joinerPort)
			startTestHTTP(t, joiner, t.Context())
			time.Sleep(400 * time.Millisecond)

			inviter := newTestManagerPort(t, 15093)
			if inviterUUID != "" {
				certPEM, keyPEM, err := generateLeaf(inviterUUID, "inviter-host")
				require.NoError(t, err, "mint inviter certificate")
				identity, err := assembleIdentity(inviterUUID, "inviter-host", certPEM, keyPEM)
				require.NoError(t, err, "assemble inviter identity")
				inviter.identity = identity
			}
			inviter.addSelfMember()
			cid, _ := inviter.clusterIdentity()
			const inviteID = "inv-legacy-id"
			publishPendingInvite(t, inviter, inviteID)

			target := net.JoinHostPort("127.0.0.1", strconv.Itoa(joinerPort))
			_, pin, err := inviter.runInitialExchange(inviteID, target, cid, inviter.sessGen.Load())

			if !wantRejected {
				require.NoError(t, err, "a canonical inviter must still pair")
				require.NotEmpty(t, pin, "PIN")
				return
			}
			var rejected *pairingRejectedError
			require.True(t, errors.As(err, &rejected), "initial exchange error = %v, want a rejection", err)
			assert.Equal(t, reasonInvalidNodeID, rejected.reason)
			assert.Empty(t, pin, "a rejected invite must not carry a PIN")
			assert.Zero(t, joiner.joinerSessionCount(), "joiner kept a session for the rejected invite")
			_, prompted := joiner.getInvite(inviteID)
			assert.False(t, prompted, "joiner published an invite it cannot accept")
		})
	}
	test("canonical inviter pairs", "", false)
	test("legacy opaque inviter is rejected", legacyPeerID, true)
}
