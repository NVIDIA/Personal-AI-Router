// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHandleRoster_RejectsPathLikeEndorsedPeer drives the real mTLS roster
// endpoint as an already pinned member that endorses a synthetic peer. The
// synthetic peer's certificate carries a path-like Common Name and a matching
// nodeUuid, so every identity-equality check passes. The server must refuse to
// pin it and must not create or overwrite any file outside the trusted/ directory.
func TestHandleRoster_RejectsPathLikeEndorsedPeer(t *testing.T) {
	test := func(name, principal, victimName string) {
		t.Run(name, func(t *testing.T) {
			server := newTestManagerPort(t, 15081)
			attacker := newTestManagerPort(t, 15082)
			startTestHTTP(t, server, t.Context())
			time.Sleep(400 * time.Millisecond)
			pinTrusted(t, server, attacker.identity.NodeUUID, string(attacker.identity.CertPEM), attacker.identity.CertFingerprint)

			clusterDir := filepath.Dir(server.trust.dir)
			victim := filepath.Join(clusterDir, victimName)
			_, statErr := os.Stat(victim)
			existed := statErr == nil
			var before []byte
			if existed {
				var err error
				before, err = os.ReadFile(victim)
				require.NoError(t, err, "read victim before request")
			}

			crafted := pinWithCommonName(t, principal)
			fingerprint, err := certFingerprintFromPEM([]byte(crafted.CertPem))
			require.NoError(t, err, "fingerprint crafted certificate")
			endorsement := signEndorsement(attacker.identity.Signer, attacker.identity.NodeUUID, crafted.NodeUUID,
				fingerprint, "cluster-1", time.Now().UnixMilli(), 1, 1)
			body, err := json.Marshal(&Roster{
				ClusterID: "cluster-1",
				Members: []RosterEntry{{
					NodeUUID: crafted.NodeUUID, CertPem: crafted.CertPem, CertFingerprint: fingerprint,
					AdmissionEpoch: 1, Endorsements: []Endorsement{endorsement},
				}},
			})
			require.NoError(t, err, "marshal roster")

			client := &http.Client{
				Timeout: 5 * time.Second,
				Transport: &http.Transport{TLSClientConfig: &tls.Config{
					Certificates:       []tls.Certificate{attacker.identity.Cert},
					InsecureSkipVerify: true, // the server's self-signed leaf is not under test
				}},
			}
			url := "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(15081)) + rosterPath
			resp, err := client.Post(url, "application/json", bytes.NewReader(body))
			require.NoError(t, err, "post roster as pinned member")
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode, "pinned member must be authenticated so the roster is actually merged")

			_, pinned := server.trust.Get(crafted.NodeUUID)
			assert.False(t, pinned, "path-like principal was pinned")
			_, member := server.memberByNodeID(crafted.NodeUUID)
			assert.False(t, member, "path-like principal became a member")
			after, statErr := os.ReadFile(victim)
			if existed {
				require.NoError(t, statErr, "read victim after request")
				assert.Equal(t, before, after, "roster request overwrote a file outside trusted/")
			} else {
				assert.True(t, os.IsNotExist(statErr), "roster request created a file outside trusted/")
			}
		})
	}
	test("parent directory file", "../x", "x.json")
	test("existing identity file", "../identity", "identity.json")
}
