// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clustertrust

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// genLeaf mints an Ed25519 self-signed leaf carrying the node UUID in both the
// CN and the urn:nvpair:node: URI SAN, mirroring nvpair-cluster-manager's
// generateLeaf so the test exercises the real principal-extraction path.
func genLeaf(t *testing.T, uuid string) (certPEM, keyPEM, der []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "genkey")
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err, "generate certificate serial")
	uri, err := url.Parse(nodeURISANPrefix + uuid)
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
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	require.NoError(t, err, "create cert")
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err, "marshal private key")
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, der
}

func writePin(t *testing.T, clusterDir, uuid, certPEM string) {
	t.Helper()
	dir := filepath.Join(clusterDir, "trusted")
	require.NoError(t, os.MkdirAll(dir, 0o700), "mkdir trusted")
	body, err := json.Marshal(map[string]string{"nodeUuid": uuid, "certPem": certPEM})
	require.NoError(t, err, "marshal peer pin")
	require.NoError(t, os.WriteFile(filepath.Join(dir, uuid+".json"), body, 0o600), "write pin")
}

func TestLoadIdentity_ExtractsCertificateAndNodeUUID(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := genLeaf(t, "22222222-2222-4222-8222-222222222222")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.crt"), certPEM, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.key"), keyPEM, 0o600))

	id, err := LoadIdentity(dir)
	require.NoError(t, err, "LoadIdentity")
	assert.Equal(t, "22222222-2222-4222-8222-222222222222", id.NodeUUID)
	assert.NotEmpty(t, id.Cert.Certificate, "identity cert not loaded")

	// Missing keypair is an error (caller falls back to plain HTTP).
	_, err = LoadIdentity(t.TempDir())
	require.Error(t, err, "expected error loading identity from an empty dir")
}

func TestTrustPin_AuthorizesOnlyMatchingCertificate(t *testing.T) {
	dir := t.TempDir()
	selfCert, selfKey, _ := genLeaf(t, "22222222-2222-4222-8222-222222222222")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.crt"), selfCert, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node.key"), selfKey, 0o600))
	id, err := LoadIdentity(dir)
	require.NoError(t, err, "LoadIdentity")

	peerCertPEM, _, peerDER := genLeaf(t, "11111111-1111-4111-8111-111111111111")
	writePin(t, dir, "11111111-1111-4111-8111-111111111111", string(peerCertPEM))

	tr := newTrust(dir)
	tr.Reload()
	assert.Equal(t, 1, tr.Count(), "trust count")
	assert.True(t, tr.MatchDER("11111111-1111-4111-8111-111111111111", peerDER), "pinned peer DER should match")
	assert.False(t, tr.MatchDER("11111111-1111-4111-8111-111111111111", []byte("nope")), "wrong DER must not match")
	assert.False(t, tr.MatchDER("77777777-7777-4777-8777-777777777777", peerDER), "unknown uuid must not match")

	// The cluster gate is the pin lookup: a pinned peer resolves a DER (so the
	// caller can build a pinned client), an unknown peer does not.
	der, okDER := tr.DER("11111111-1111-4111-8111-111111111111")
	require.True(t, okDER, "pinned peer DER should resolve")
	cfg := ClientTLSConfig(id.Cert, der)
	require.NotNil(t, cfg, "ClientTLSConfig should present our leaf")
	require.Len(t, cfg.Certificates, 1, "ClientTLSConfig should present our leaf")
	_, ok := tr.DER("77777777-7777-4777-8777-777777777777")
	require.False(t, ok, "an unpinned peer must not resolve a DER (cluster gate)")

	// Server config presents our leaf and requires a client cert.
	sc := ServerTLSConfig(id.Cert)
	assert.Equal(t, tls.RequireAnyClientCert, sc.ClientAuth, "server config: ClientAuth")
	require.Len(t, sc.Certificates, 1, "server config: ClientAuth")
}

func TestTrustDER_ReturnsIndependentCertificateBytes(t *testing.T) {
	clusterDir := t.TempDir()
	certPEM, _, expected := genLeaf(t, "11111111-1111-4111-8111-111111111111")
	writePin(t, clusterDir, "11111111-1111-4111-8111-111111111111", string(certPEM))
	trust := newTrust(clusterDir)
	trust.Reload()
	der, ok := trust.DER("11111111-1111-4111-8111-111111111111")
	require.True(t, ok)
	require.Equal(t, expected, der)

	// A caller changing its returned bytes must not change the saved pin or
	// the certificate another caller receives.
	der[0] ^= 0xff
	assert.True(t, trust.MatchDER("11111111-1111-4111-8111-111111111111", expected))
	next, ok := trust.DER("11111111-1111-4111-8111-111111111111")
	require.True(t, ok)
	assert.Equal(t, expected, next)
}

func TestVerifyClientPin_AcceptsPinnedCertificateAndRejectsUnpinnedClient(t *testing.T) {
	dir := t.TempDir()
	peerCertPEM, _, _ := genLeaf(t, "11111111-1111-4111-8111-111111111111")
	writePin(t, dir, "11111111-1111-4111-8111-111111111111", string(peerCertPEM))
	otherCertPEM, _, _ := genLeaf(t, "33333333-3333-4333-8333-333333333333")
	tr := newTrust(dir)
	tr.Reload()

	parse := func(pemBytes []byte) *x509.Certificate {
		block, _ := pem.Decode(pemBytes)
		c, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err, "parse")
		return c
	}
	reqWith := func(cert *x509.Certificate) *http.Request {
		r := &http.Request{}
		if cert != nil {
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		}
		return r
	}

	uuid, ok := VerifyClientPin(reqWith(parse(peerCertPEM)), tr.MatchDER)
	require.True(t, ok, "pinned client should verify")
	assert.Equal(t, "11111111-1111-4111-8111-111111111111", uuid, "pinned client should verify")
	_, ok = VerifyClientPin(reqWith(parse(otherCertPEM)), tr.MatchDER)
	require.False(t, ok, "an unpinned client must be rejected")
	_, ok = VerifyClientPin(reqWith(nil), tr.MatchDER)
	require.False(t, ok, "a request with no client cert must be rejected")
}

// TestMeshClusterOfOneTrustsOnlyItself covers the "identity, zero peers" state
// (the scanner annotates a browsed peer trusted via mesh.HasPin): a node that
// minted its own cluster identity but paired with nobody must not mark any
// browsed peer trusted. Self-trust still holds for a live member, so
// DirectoryNode.Trusted stays false for real peers while the node can still
// reach its own gated endpoints.
func TestMeshClusterOfOne_TrustsOnlyItself(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := genLeaf(t, "66666666-6666-4666-8666-666666666666")
	writeIdentity(t, dir, certPEM, keyPEM)
	writeAdmission(t, dir, "cluster-abc", 1)

	m := Open(dir)
	assert.True(t, m.Clustered(), "an active admission must make the node clustered")
	assert.Equal(t, 0, m.PeerCount())
	assert.False(t, m.HasPin("dddddddd-dddd-4ddd-8ddd-dddddddddddd"), "a node with an identity but no pins must not trust a browsed peer")
	assert.True(t, m.HasPin("66666666-6666-4666-8666-666666666666"), "self-trust: the node must trust its own principal")

	// Membership is what opens the gate, not the keypair: with the admission torn
	// down the same loaded identity trusts nobody, including itself, so no
	// cluster-scoped surface can be served or dialed.
	writeAdmission(t, dir, "", 0)
	m.Refresh()
	assert.False(t, m.HasPin("66666666-6666-4666-8666-666666666666"), "a non-member must not resolve any principal, including its own")
}

func TestTrustReload_SkipsTamperedPins(t *testing.T) {
	dir := t.TempDir()
	aPEM, _, _ := genLeaf(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	writePin(t, dir, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", string(aPEM))
	tr := newTrust(dir)
	tr.Reload()
	assert.Equal(t, 1, tr.Count())

	// A newly-paired peer appears; Reload picks it up.
	bPEM, _, _ := genLeaf(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	writePin(t, dir, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", string(bPEM))
	tr.Reload()
	assert.Equal(t, 2, tr.Count(), "after reload count")

	// A tampered file (filename UUID != cert principal) is skipped.
	cPEM, _, _ := genLeaf(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	body, err := json.Marshal(map[string]string{"nodeUuid": "99999999-9999-4999-8999-999999999999", "certPem": string(cPEM)})
	require.NoError(t, err, "marshal mismatched peer pin")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "trusted", "99999999-9999-4999-8999-999999999999.json"), body, 0o600))
	tr.Reload()
	assert.Equal(t, 2, tr.Count(), "tampered pin must be skipped, count")
}

func TestIsCanonicalUUID_RejectsNonCanonicalForms(t *testing.T) {
	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"lowercase v4", "11111111-1111-4111-8111-111111111111", true},
		{"uppercase hex", "AAAAAAAA-1111-4111-8111-111111111111", false},
		{"safe opaque name", "peer.name-1", false},
		{"empty", "", false},
		{"missing hyphens", "11111111111141118111111111111111", false},
		{"braced", "{11111111-1111-4111-8111-111111111111}", false},
		{"trailing newline", "11111111-1111-4111-8111-111111111111\n", false},
		{"traversal", "../11111111-1111-4111-8111-1111111111", false},
		{"non-hex digit", "g1111111-1111-4111-8111-111111111111", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsCanonicalUUID(tc.id))
		})
	}
}

// TestTrustReload_SkipsNonCanonicalPrincipalPins covers a pin the cluster
// manager refuses to load: its filename, inner nodeUuid and certificate
// principal all agree, but the principal is not a canonical UUID. Every reader of
// the trusted/ directory must reject it the same way.
func TestTrustReload_SkipsNonCanonicalPrincipalPins(t *testing.T) {
	test := func(name, principal string) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			pem, _, _ := genLeaf(t, principal)
			writePin(t, dir, principal, string(pem))
			tr := newTrust(dir)
			tr.Reload()
			assert.Equal(t, 0, tr.Count(), "non-canonical pin was trusted")
			_, ok := tr.DER(principal)
			assert.False(t, ok, "non-canonical pin has a certificate")
		})
	}
	test("safe opaque name", "peer.name-1")
	test("uppercase hex", "AAAAAAAA-1111-4111-8111-111111111111")
}
