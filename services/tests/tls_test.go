// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"

	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// generateTestPKI creates a fresh CA and a server cert + key signed
// by it, plus a client cert + key signed by the same CA. Everything
// stays in-memory until the caller writes the PEM bytes; nothing
// touches the user's keychain or the system trust store. Returns
// PEM-encoded byte slices for: CA cert, server cert, server key,
// client cert, client key.
func generateTestPKI(t *testing.T, host string) (caPEM, serverCertPEM, serverKeyPEM, clientCertPEM, clientKeyPEM []byte) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err, "ca key")
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "nvpair-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err, "create ca")
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err, "server key")
	serverTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caTmpl, &serverKey.PublicKey, caKey)
	require.NoError(t, err, "create server cert")
	serverCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER})
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	require.NoError(t, err, "marshal server key")
	serverKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER})

	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err, "client key")
	clientTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "nvpair-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTmpl, caTmpl, &clientKey.PublicKey, caKey)
	require.NoError(t, err, "create client cert")
	clientCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER})
	clientKeyDER, err := x509.MarshalECPrivateKey(clientKey)
	require.NoError(t, err, "marshal client key")
	clientKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: clientKeyDER})

	return
}

// writePEM writes the given PEM bytes to a freshly created file
// inside dir under the given name. Returns the absolute path the
// node-info subprocess can be pointed at.
func writePEM(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600), "write %s", path)
	return path
}

// startNodeInfo launches the nvpair-node-info binary built by
// TestMain, with the given extra flags. Returns a cleanup func
// that closes stdin (graceful shutdown) and waits for the process
// to exit. The test doesn't read stdout because all responses
// arrive on the wire — stderr is forwarded to the test log so
// fatal startup errors are visible if the test fails.
func startNodeInfo(t *testing.T, instanceName string, extraArgs ...string) (cleanup func()) {
	t.Helper()
	// node-info no longer advertises over mDNS (discovery consolidation), so
	// these tests connect directly to the ports they pass.
	cmd := exec.Command(nodeInfoBin, extraArgs...)
	cmd.Stderr = os.Stderr
	stdinPipe, err := cmd.StdinPipe()
	require.NoError(t, err, "node-info stdin pipe")
	require.NoError(t, cmd.Start(), "start node-info")
	t.Logf("node-info %q started: pid=%d args=%v", instanceName, cmd.Process.Pid, extraArgs)

	return func() {
		stdinPipe.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}
}

// freePort grabs an OS-allocated TCP port and immediately closes
// the listener, returning the port number. There's a tiny race
// here — between Close() and the subprocess binding — but on a
// quiet test host it's fine, and using a randomly-allocated port
// avoids stomping on whatever the developer has running locally.
func freePort(t *testing.T) int {
	t.Helper()
	return freePorts(t, 1)[0]
}

// freePorts holds every listener until all ports are allocated, so the OS
// cannot return the same port twice within a multi-listener fixture.
func freePorts(t *testing.T, count int) []int {
	t.Helper()
	ports := make([]int, count)
	for i := range ports {
		ln, err := net.Listen("tcp", ":0")
		require.NoError(t, err, "allocate fixture port")
		defer func() { assert.NoError(t, ln.Close(), "release fixture port") }()
		ports[i] = ln.Addr().(*net.TCPAddr).Port
	}
	return ports
}

func nodeInfoHTTPSClient(t *testing.T, caPEM []byte, cfg *tls.Config) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM), "CA pool: no certs parsed")
	cfg.RootCAs = pool
	transport := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Timeout: 5 * time.Second, Transport: transport}
}

// portReachable does a quick TCP connect to the given port and
// returns true if the dial succeeds. Used to check that the HTTP
// listener really did stay down when --accept-http wasn't set.
func portReachable(host string, port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// waitForPort polls TCP-connect on the given port and returns once
// it's listening. Used after launching the nvpair-node-info subprocess
// because GPU/CPU detection runs synchronously before the
// listeners bind, and on a busy host that can take 1-2 seconds.
// A fixed sleep would either be flaky (too short) or wasteful
// (too long); this returns as soon as the listener is up.
func waitForPort(t *testing.T, host string, port int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if portReachable(host, port) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.FailNow(t, fmt.Sprintf("port %s:%d did not start listening within %s", host, port, timeout))
}

func TestNodeInfoMTLS_RequiresHybridKeyExchangeAndTrustedClientCertificate(t *testing.T) {
	dir := t.TempDir()
	caPEM, scPEM, skPEM, ccPEM, ckPEM := generateTestPKI(t, "localhost")
	caPath := writePEM(t, dir, "ca.pem", caPEM)
	scPath := writePEM(t, dir, "server.crt", scPEM)
	skPath := writePEM(t, dir, "server.key", skPEM)

	ports := freePorts(t, 2)
	httpPort, tlsPort := ports[0], ports[1]
	instance := fmt.Sprintf("tls-mtls-%d", tlsPort)

	cleanup := startNodeInfo(t,
		instance,
		"--port", fmt.Sprintf("%d", httpPort),
		"--tls-port", fmt.Sprintf("%d", tlsPort),
		"--cert", scPath,
		"--key", skPath,
		"--client-ca", caPath,
		// HTTP intentionally NOT accepted: verifies that the
		// default of --accept-http=false really does shut the
		// legacy listener.
	)
	t.Cleanup(cleanup)

	waitForPort(t, "127.0.0.1", tlsPort, 10*time.Second)

	cert, err := tls.X509KeyPair(ccPEM, ckPEM)
	require.NoError(t, err, "load trusted client keypair")
	hybridConfig := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	trustedClientConfig := hybridConfig.Clone()
	trustedClientConfig.Certificates = []tls.Certificate{cert}
	client := nodeInfoHTTPSClient(t, caPEM, trustedClientConfig)
	url := fmt.Sprintf("https://localhost:%d/v1/node-info", tlsPort)
	resp, err := client.Get(url)
	require.NoError(t, err, "authenticated mTLS GET (%v)", url)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "GPUs", "response body missing GPUs key")
	require.NotNil(t, resp.TLS)
	assert.Equal(t, uint16(tls.VersionTLS13), resp.TLS.Version)
	assert.Equal(t, tls.X25519MLKEM768, resp.TLS.CurveID)

	_, _, _, untrustedPEM, untrustedKey := generateTestPKI(t, "localhost")
	untrustedCert, err := tls.X509KeyPair(untrustedPEM, untrustedKey)
	require.NoError(t, err, "load untrusted client keypair")
	untrustedConfig := hybridConfig.Clone()
	untrustedConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		// Present the untrusted certificate even though its CA wasn't requested.
		return &untrustedCert, nil
	}
	for _, rejection := range []struct {
		name   string
		config *tls.Config
	}{
		{name: "no client certificate", config: hybridConfig.Clone()},
		{name: "untrusted client CA", config: untrustedConfig},
		{name: "TLS 1.2", config: &tls.Config{
			Certificates:     []tls.Certificate{cert},
			MaxVersion:       tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{tls.X25519},
		}},
		{name: "classical-only TLS 1.3", config: &tls.Config{
			Certificates:     []tls.Certificate{cert},
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		}},
	} {
		t.Run(rejection.name, func(t *testing.T) {
			response, err := nodeInfoHTTPSClient(t, caPEM, rejection.config).Get(url)
			if response != nil {
				assert.NoError(t, response.Body.Close())
			}
			require.Error(t, err)
		})
	}
	assert.False(t, portReachable("127.0.0.1", httpPort), "HTTP port (%v)", httpPort)
}

func TestNodeInfoHTTPS_AcceptsPlainHTTPOnSharedListener(t *testing.T) {
	dir := t.TempDir()
	caPEM, scPEM, skPEM, _, _ := generateTestPKI(t, "localhost")
	scPath := writePEM(t, dir, "server.crt", scPEM)
	skPath := writePEM(t, dir, "server.key", skPEM)

	ports := freePorts(t, 2)
	httpPort, tlsPort := ports[0], ports[1]
	instance := fmt.Sprintf("tls-dual-%d", tlsPort)

	cleanup := startNodeInfo(t,
		instance,
		"--port", fmt.Sprintf("%d", httpPort),
		"--tls-port", fmt.Sprintf("%d", tlsPort),
		"--cert", scPath,
		"--key", skPath,
		"--accept-http",
	)
	t.Cleanup(cleanup)

	waitForPort(t, "127.0.0.1", httpPort, 10*time.Second)
	waitForPort(t, "127.0.0.1", tlsPort, 10*time.Second)

	// Plain HTTP still works on the legacy port.
	httpClient := &http.Client{Timeout: 5 * time.Second}
	httpURL := fmt.Sprintf("http://localhost:%d/v1/node-info", httpPort)
	resp, err := httpClient.Get(httpURL)
	require.NoError(t, err, "HTTP GET (%v)", httpURL)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "HTTP GET status")

	tlsClient := nodeInfoHTTPSClient(t, caPEM, &tls.Config{MaxVersion: tls.VersionTLS12})
	tlsURL := fmt.Sprintf("https://localhost:%d/v1/node-info", tlsPort)
	resp, err = tlsClient.Get(tlsURL)
	require.NoError(t, err, "HTTPS GET (%v)", tlsURL)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "HTTPS GET status")
	require.NotNil(t, resp.TLS)
	assert.Equal(t, uint16(tls.VersionTLS12), resp.TLS.Version)
}

func TestNodeInfo_UsesPlainHTTPByDefault(t *testing.T) {
	httpPort := freePort(t)
	instance := fmt.Sprintf("plain-%d", httpPort)

	cleanup := startNodeInfo(t,
		instance,
		"--port", fmt.Sprintf("%d", httpPort),
	)
	t.Cleanup(cleanup)

	waitForPort(t, "127.0.0.1", httpPort, 10*time.Second)

	httpClient := &http.Client{Timeout: 5 * time.Second}
	url := fmt.Sprintf("http://localhost:%d/v1/node-info", httpPort)
	resp, err := httpClient.Get(url)
	require.NoError(t, err, "HTTP GET (%v)", url)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "HTTP GET status")
}
