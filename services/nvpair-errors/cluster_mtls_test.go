// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/errors"
)

// genLeaf mints an Ed25519 self-signed leaf carrying uuid in CN + urn:nvpair:node
// URI SAN, matching nvpair-cluster-manager's generateLeaf.
func genLeaf(t *testing.T, uuid string) (certPEM, keyPEM []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "genkey")
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err, "generate certificate serial")
	uri, err := url.Parse("urn:nvpair:node:" + uuid)
	require.NoError(t, err, "parse certificate URI")
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: uuid},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		URIs:                  []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	require.NoError(t, err, "create cert")
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err, "marshal private key")
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// setupNode writes a cluster dir holding this node's identity (node.crt/key) and
// a pin (trusted/<uuid>.json) for each peer uuid -> cert PEM in pins.
func setupNode(t *testing.T, certPEM, keyPEM []byte, pins map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.crt"), certPEM, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.key"), keyPEM, 0o600))
	td := filepath.Join(dir, "trusted")
	require.NoError(t, os.MkdirAll(td, 0o700))
	for uuid, pcert := range pins {
		body, err := json.Marshal(map[string]string{"nodeUuid": uuid, "certPem": string(pcert)})
		require.NoError(t, err, "marshal peer pin")
		require.NoError(t, os.WriteFile(filepath.Join(td, uuid+".json"), body, 0o600))
	}
	return dir
}

// servePinnedErrorsMux starts mgr's /v1/errors surface behind cluster mTLS and
// returns a client that dials it as a pinned peer, plus the server's own mesh.
// The surface is mTLS unconditionally, so there is no plaintext way to reach the
// handlers — every handler test goes through here.
func servePinnedErrorsMux(t *testing.T, mgr *Manager) (*httptest.Server, *http.Client) {
	t.Helper()
	selfCert, selfKey := genLeaf(t, "eecada3c-6537-4b68-8c80-aee75d11c54b")
	peerCert, peerKey := genLeaf(t, "5088aeab-21ea-4eec-8df5-75e2f4fa017b")
	selfMesh := clustertrust.Open(setupNode(t, selfCert, selfKey, map[string][]byte{"5088aeab-21ea-4eec-8df5-75e2f4fa017b": peerCert}))
	peerMesh := clustertrust.Open(setupNode(t, peerCert, peerKey, map[string][]byte{"eecada3c-6537-4b68-8c80-aee75d11c54b": selfCert}))

	srv := httptest.NewUnstartedServer(newErrorsMux(mgr, selfMesh))
	srv.TLS = selfMesh.ServerTLSConfig()
	srv.StartTLS()
	t.Cleanup(srv.Close)

	cfg, ok := peerMesh.ClientTLSConfig("eecada3c-6537-4b68-8c80-aee75d11c54b")
	require.True(t, ok, "the pinned peer must be able to build a client for self")
	return srv, &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

// TestErrorsPeerSync_MTLSGate is the end-to-end evidence: error peer
// sync over mTLS authenticates and gates to pinned cluster members. A pinned
// member is accepted; a node that can complete the TLS handshake but is not
// pinned by the receiver is rejected at the pin gate; and pushing to a peer we
// hold no pin for can't even build a client.
func TestErrorsPeerSync_RequiresPinnedMutualTLS(t *testing.T) {
	aCert, aKey := genLeaf(t, "39d19921-e31d-4cf9-8361-266223440d30")
	bCert, bKey := genLeaf(t, "59c1d4b3-d293-4def-8dde-e5e32d1a3151")
	cCert, cKey := genLeaf(t, "52863068-aeb6-4779-8eab-90f008626796")

	// A trusts only B. B trusts A. C trusts A (so C can dial A) but A does NOT
	// trust C — the asymmetry that proves the receiver-side gate.
	dirA := setupNode(t, aCert, aKey, map[string][]byte{"59c1d4b3-d293-4def-8dde-e5e32d1a3151": bCert})
	dirB := setupNode(t, bCert, bKey, map[string][]byte{"39d19921-e31d-4cf9-8361-266223440d30": aCert})
	dirC := setupNode(t, cCert, cKey, map[string][]byte{"39d19921-e31d-4cf9-8361-266223440d30": aCert})

	mtlsA, mtlsB, mtlsC := clustertrust.Open(dirA), clustertrust.Open(dirB), clustertrust.Open(dirC)
	require.True(t, mtlsA.Clustered(), "a populated cluster dir must read as clustered")
	require.True(t, mtlsB.Clustered(), "a populated cluster dir must read as clustered")
	require.True(t, mtlsC.Clustered(), "a populated cluster dir must read as clustered")

	// A serves its errors ingest over mTLS.
	mgrA := NewManager(NewCodec(struct {
		io.Reader
		io.Writer
	}{strings.NewReader(""), io.Discard}))
	srv := httptest.NewUnstartedServer(newErrorsMux(mgrA, mtlsA))
	srv.TLS = mtlsA.ServerTLSConfig()
	srv.StartTLS()
	defer srv.Close()

	body, err := json.Marshal(errors.SyncEnvelope{NodeID: "59c1d4b3-d293-4def-8dde-e5e32d1a3151"})
	require.NoError(t, err, "marshal sync envelope")
	push := func(m *clustertrust.Mesh, peerUUID string) (int, error) {
		cfg, ok := m.ClientTLSConfig(peerUUID)
		if !ok {
			return 0, fmt.Errorf("no pin for peer %s", peerUUID)
		}
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
		resp, err := client.Post(srv.URL+"/v1/errors", "application/json", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}

	// Pinned member B -> A: accepted (204).
	code, err := push(mtlsB, "39d19921-e31d-4cf9-8361-266223440d30")
	require.NoError(t, err, "pinned member push")
	assert.Equal(t, http.StatusNoContent, code, "pinned member push")

	// C completes the handshake (it pins A) but A doesn't pin C -> 403 at the gate.
	code, err = push(mtlsC, "39d19921-e31d-4cf9-8361-266223440d30")
	require.NoError(t, err, "non-member push")
	assert.Equal(t, http.StatusForbidden, code, "non-member push")

	// Client-side gate: B holds no pin for an unknown peer, so the DER lookup
	// fails and it would never build a client to contact a non-member.
	assert.False(t, mtlsB.HasPin("00b34adc-87e4-42c4-8309-fb19ef28da6e"), "an unpinned peer must not resolve a pin (cluster gate)")
}
