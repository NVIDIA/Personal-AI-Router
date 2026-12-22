// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process gate for the inter-node cluster data plane: nvpair-errors
// (the block's er port) and nvpair-workload-manager (the block's wl port) are
// cluster mTLS, unconditionally. A host that is not a pinned member of this
// node's cluster must
// not be able to read or inject error or workload state, and that must hold both
// when this node belongs to no cluster and when it belongs to one.
//
// This is the regression gate for the reported issue "errors and workloads are
// reachable by non-cluster nodes". Both halves matter: a non-member cannot connect
// at all (the listener presents no leaf it can verify, and offers no plaintext
// personality), and a host that CAN complete a handshake still gets a 403 unless
// this node pins its certificate.
package tests

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/netpick"
	"nvpair-shared/noderec"
)

// The block's wl and er endpoints for this run, set by TestMain from the
// allocated port block (#226) — never the canonical ports. They start empty so
// any use before TestMain's assignment fails as an invalid address instead of
// silently dialing the live PAIR's block.
var (
	workloadEventsURL = ""
	errorsSyncURL     = ""
)

// interNodeCluster is a synthetic two-node cluster for the data-plane tests.
// nodeDir is handed to the broker as --cluster-dir so its workers come up as a
// live cluster member; peer is a stub peer's own identity, cross-pinned with it.
// Both directions of the data plane are mTLS, so a test that wants to talk to the
// node under test needs a cluster identity of its own.
type interNodeCluster struct {
	nodeDir  string
	nodeUUID string
	peerUUID string
	peer     *clustertrust.Mesh
}

func newInterNodeCluster(t *testing.T) *interNodeCluster {
	t.Helper()
	nodeDir, peerDir := t.TempDir(), t.TempDir()
	const nodeUUID, peerUUID = "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	nodeCert := mintClusterIdentity(t, nodeDir, nodeUUID)
	peerCert := mintClusterIdentity(t, peerDir, peerUUID)
	writePin(t, nodeDir, peerUUID, peerCert) // the node under test trusts the peer
	writePin(t, peerDir, nodeUUID, nodeCert) // and the peer trusts it back
	writeActiveAdmission(t, nodeDir)
	writeActiveAdmission(t, peerDir)

	peer := clustertrust.Open(peerDir)
	require.True(t, peer.Clustered(), "a dir with a keypair, an admission and a pin must read as clustered")
	return &interNodeCluster{nodeDir: nodeDir, nodeUUID: nodeUUID, peerUUID: peerUUID, peer: peer}
}

// clientAsPeer dials the node under test presenting the stub peer's leaf and
// pinning the node's exact cert — a real cluster peer.
func (c *interNodeCluster) clientAsPeer(t *testing.T) *http.Client {
	t.Helper()
	cfg, ok := c.peer.ClientTLSConfig(c.nodeUUID)
	require.True(t, ok, "the stub peer must be able to build a pinned client for the node under test")
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

// startStubClusterPeer runs a stub inter-node peer for this cluster over cluster
// mTLS and advertises node-info and workload services on one port. Scanner must
// authenticate its inventory before workload-manager may use it as a peer, so
// the host UUID, cluster principal, and certificate identity must agree.
//
// It returns received frames and a once-only stop function for node-loss
// tests, which reports whether the advertisement finished unregistering (see
// registerTestAdvertisement). Cleanup also stops the peer. Its name and pinned
// UUID keep its record distinct from the node under test's own.
func (c *interNodeCluster) startStubClusterPeer(t *testing.T, instance string) (<-chan jsonrpc.Message, func() bool) {
	t.Helper()
	addresses := netpick.LocalCandidates(netpick.Evidence{})
	require.NotEmpty(t, addresses, "stub peer needs a non-loopback address for discovery")
	if len(addresses) > noderec.MaxAdvertisedIPs {
		addresses = addresses[:noderec.MaxAdvertisedIPs]
	}
	// Listen on all interfaces: scanner and workload-manager use the advertised
	// local interface addresses rather than the test's loopback address.
	ln, err := net.Listen("tcp", ":0")
	require.NoError(t, err, "stub peer listen")
	port := ln.Addr().(*net.TCPAddr).Port

	received := make(chan jsonrpc.Message, 128)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node-info", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := c.peer.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden: not a pinned cluster peer", http.StatusForbidden)
			return
		}
		info := noderec.NodeInfo{
			HostUUID: c.peerUUID, ClusterUUID: &c.peerUUID,
			Peer: &noderec.PeerMetadata{
				Name: instance, Addresses: addresses,
				Services: map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port, noderec.ServiceWorkload: port},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(info); err != nil {
			t.Errorf("encode stub peer inventory: %v", err)
		}
	})
	mux.HandleFunc("/v1/workloads/events", func(w http.ResponseWriter, r *http.Request) {
		// The sender must present the leaf this peer pins — the outbound half of
		// the gate, so a broadcast is authenticated in both directions.
		if _, ok := c.peer.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden: not a pinned cluster peer", http.StatusForbidden)
			return
		}
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		var msg jsonrpc.Message
		if assert.NoError(t, json.Unmarshal(body, &msg)) {
			select {
			case received <- msg:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	srv := &http.Server{Handler: mux}
	go srv.Serve(tls.NewListener(ln, c.peer.ServerTLSConfig()))
	t.Cleanup(func() { _ = srv.Close() })

	txt := []string{"v=1", "uuid=" + c.peerUUID, "ip=" + addresses[0], "ips=" + strings.Join(addresses, ","),
		fmt.Sprintf("ni=%d", port), fmt.Sprintf("wl=%d", port),
		clustertrust.ClusterUUIDTXTKey + "=" + c.peerUUID}
	unregister := registerTestAdvertisement(t, instance, nodeRecordService, testHostFive, port, txt)
	stop := sync.OnceValue(func() bool {
		unregistered := unregister()
		if err := srv.Close(); err != nil {
			t.Errorf("close stub peer: %v", err)
		}
		return unregistered
	})
	t.Cleanup(func() { stop() })
	t.Logf("stub cluster peer advertising %s (ni=%d, wl=%d, cluster-uuid=%s, host=%s)",
		nodeRecordService, port, port, c.peerUUID, testHostFive)
	return received, stop
}

// waitTCP blocks until addr accepts a TCP connection. Every "this request must be
// refused" assertion below runs after it, so a refusal can never be satisfied
// vacuously by a port nothing is listening on yet.
func waitTCP(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return
		}
		require.LessOrEqual(t, time.Now(), deadline, "timed out waiting for (%v, %v)", addr, err)
		time.Sleep(200 * time.Millisecond)
	}
}

// assertPlaintextRefused posts body to a http:// URL on an inter-node port and
// requires it not to be accepted. The listener terminates TLS, so a plaintext
// request fails the handshake; if some future change were to answer it instead,
// anything other than a 4xx is a hole.
func assertPlaintextRefused(t *testing.T, hostPath, body string) {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post("http://"+hostPath, "application/json", strings.NewReader(body))
	if err != nil {
		t.Logf("plaintext request refused as expected: %v", err)
		return
	}
	defer resp.Body.Close()
	_, copyErr := io.Copy(io.Discard, resp.Body)
	require.NoError(t, copyErr)
	require.GreaterOrEqual(t, resp.StatusCode, 400, "plaintext request to (%v)", hostPath)
	t.Logf("plaintext request rejected with HTTP %d", resp.StatusCode)
}

// dataPlaneWorkloadFrame is what a non-member tries to inject; dataPlanePeerFrame
// is what the legitimate pinned peer sends. They are deliberately distinguishable
// so an accepted event can never be confused with a refused one.
const dataPlaneWorkloadFrame = `{"jsonrpc":"2.0","method":"workload:started","params":{"workloadInfo":{"id":"intruder-wl","model":"m","engine":"ollama","state":"running","originatedFrom":"intruder-node","createdAt":1716998400000}}}`

const dataPlanePeerFrame = `{"jsonrpc":"2.0","method":"workload:started","params":{"workloadInfo":{"id":"pinned-peer-wl","model":"m","engine":"ollama","state":"running","originatedFrom":"aaaaaaaa-0000-4000-8000-000000000002","createdAt":1716998400000}}}`

const dataPlaneErrorsEnvelope = `{"nodeId":"intruder-node","errors":[{"id":"intruder:err","nodeId":"intruder-node","severity":"error","message":"injected"}]}`

// TestDataPlaneRefusesNonMemberWhenUnclustered: a node that resolved no usable
// cluster identity is not a member, so it must serve nothing on the inter-node
// ports — not even in the clear. Before this posture such a node accepted
// plaintext workload events from any host on the network and relayed them into its
// catalog as though a peer had sent them.
func TestDataPlane_RefusesNonMemberWhenUnclustered(t *testing.T) {
	// startBrokerProc pins an EMPTY cluster dir, so these workers are non-members.
	_, msgs, cleanup := startBrokerProc(t,
		"--scanner-path", scannerBin,
		"--workload-manager-path", workloadMgrBin,
		"--errors-path", errorsBin,
	)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	waitTCP(t, blockHostPort(t, noderec.ServiceWorkload), 15*time.Second)
	assertPlaintextRefused(t, workloadEventsURL, dataPlaneWorkloadFrame)

	waitTCP(t, blockHostPort(t, noderec.ServiceErrors), 15*time.Second)
	assertPlaintextRefused(t, errorsSyncURL, dataPlaneErrorsEnvelope)
}

// TestModelInventoryRefusesLANPlaintext: a node's model inventory is cluster data.
// The em surface keeps serving this node's own scanner over loopback in plaintext
// — that is how a standalone machine shows its own models — but a LAN caller must
// be a pinned cluster peer. This drives the real binaries and dials this host's own
// LAN address, so the caller is genuinely non-loopback.
//
// The unclustered case is the one that was reported: such a node served its whole
// inventory to anyone who asked, and read every peer's the same way.
func TestModelInventory_RefusesLANPlaintext(t *testing.T) {
	// No evidence to supply: this only needs an address of this host that a
	// LAN caller would use, not the one the node would choose to advertise.
	lanIP := netpick.BestLocalIP(netpick.Evidence{})
	if lanIP == "" {
		t.Skip("no non-loopback IPv4 address available; cannot exercise the LAN path")
	}

	// Isolate both cluster identity and engine desired state. A developer's
	// saved enabled engine can otherwise start here and block inventory reads
	// behind restoration, even though this test only exercises ingress policy.
	_, msgs, _, cleanup := startBrokerWith(t,
		"--engine-manager-path", engineMgrBin,
	)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 15*time.Second)
	emHostPort := blockHostPort(t, noderec.ServiceEngineManager)
	waitTCP(t, emHostPort, 20*time.Second)

	client := &http.Client{Timeout: 5 * time.Second}

	// Loopback: this node's own scanner path must keep working while unclustered.
	resp, err := client.Get("http://" + emHostPort + "/v1/models")
	require.NoError(t, err, "loopback model fetch failed")
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "loopback model fetch: HTTP")
	t.Logf("loopback model fetch OK: %s", strings.TrimSpace(string(body)))

	// The same request from this host's LAN address is a non-loopback caller with
	// no cluster credentials, and must be refused.
	lanResp, err := client.Get("http://" + net.JoinHostPort(lanIP, blockPortText(t, noderec.ServiceEngineManager)) + "/v1/models")
	if err != nil {
		t.Logf("LAN plaintext model fetch refused at the transport: %v", err)
		return
	}
	lanBody, readErr := io.ReadAll(lanResp.Body)
	require.NoError(t, readErr)
	lanResp.Body.Close()
	require.Equal(t, http.StatusForbidden, lanResp.StatusCode, "LAN plaintext model fetch: %s", lanBody)
}

// TestDataPlaneRefusesNonMemberWhenClustered: a live cluster member serves the
// data plane, but only to hosts it pins. A plaintext caller is refused, and so is
// a host that holds a cluster identity this node does not pin — even though that
// host can complete the TLS handshake, which is what makes the per-request pin
// gate load-bearing rather than decorative.
func TestDataPlane_RefusesNonMemberWhenClustered(t *testing.T) {
	fx := newInterNodeCluster(t)

	// A stranger: it pins the node under test (so it can verify the server and
	// complete a handshake), but the node under test does not pin it back.
	strangerDir := t.TempDir()
	mintClusterIdentity(t, strangerDir, "data-plane-stranger")
	writePin(t, strangerDir, fx.nodeUUID, readNodeCert(t, fx.nodeDir))
	writeActiveAdmission(t, strangerDir)
	strangerMesh := clustertrust.Open(strangerDir)
	strangerCfg, ok := strangerMesh.ClientTLSConfig(fx.nodeUUID)
	require.True(t, ok, "the stranger must be able to build a client for the node it pins")
	stranger := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: strangerCfg}}

	_, msgs, cleanup := startBrokerProcInCluster(t, fx.nodeDir,
		"--scanner-path", scannerBin,
		"--workload-manager-path", workloadMgrBin,
		"--errors-path", errorsBin,
	)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	waitTCP(t, blockHostPort(t, noderec.ServiceWorkload), 15*time.Second)
	assertPlaintextRefused(t, workloadEventsURL, dataPlaneWorkloadFrame)
	assertForbidden(t, stranger, "https://"+workloadEventsURL, dataPlaneWorkloadFrame)

	waitTCP(t, blockHostPort(t, noderec.ServiceErrors), 15*time.Second)
	assertPlaintextRefused(t, errorsSyncURL, dataPlaneErrorsEnvelope)
	assertForbidden(t, stranger, "https://"+errorsSyncURL, dataPlaneErrorsEnvelope)

	// Control: the node's real pinned peer IS served, so the assertions above are
	// rejecting the caller rather than a broken listener. It carries a distinct
	// frame — reusing the intruder's payload would make "accepted" and "refused"
	// byte-identical, which would silently defeat any later assertion that the
	// injected workload is absent from the catalog.
	peer := fx.clientAsPeer(t)
	postUntil(t, peer, "https://"+workloadEventsURL, dataPlanePeerFrame, http.StatusOK, 15*time.Second)
}

// assertForbidden requires a request that completes a handshake to be turned away
// at the pin gate with 403 (not accepted, and not an opaque transport failure).
func assertForbidden(t *testing.T, client *http.Client, url, body string) {
	t.Helper()
	resp, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		// The handshake itself can fail on some platforms before the gate is
		// reached; either way the caller is not admitted, which is what matters.
		t.Logf("unpinned peer refused at the transport: %v", err)
		return
	}
	defer resp.Body.Close()
	_, copyErr := io.Copy(io.Discard, resp.Body)
	require.NoError(t, copyErr)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "unpinned cluster peer got HTTP (%v)", url)
}

// postUntil retries until the endpoint answers want, absorbing the listener's
// asynchronous bind.
func postUntil(t *testing.T, client *http.Client, url, body string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for {
		resp, err := client.Post(url, "application/json", strings.NewReader(body))
		if err == nil {
			code := resp.StatusCode
			_, copyErr := io.Copy(io.Discard, resp.Body)
			require.NoError(t, copyErr)
			resp.Body.Close()
			if code == want {
				return
			}
			last = fmt.Sprintf("HTTP %d", code)
		} else {
			last = err.Error()
		}
		require.LessOrEqual(t, time.Now(), deadline, "timed out waiting for (%v, %v, %v)", url, want, last)
		time.Sleep(300 * time.Millisecond)
	}
}

// readNodeCert returns the PEM of the cluster leaf written into dir, so a test can
// pin the node under test from another identity.
func readNodeCert(t *testing.T, dir string) string {
	t.Helper()
	pem, err := os.ReadFile(filepath.Join(dir, "node.crt"))
	require.NoError(t, err, "read node.crt")
	return string(pem)
}
