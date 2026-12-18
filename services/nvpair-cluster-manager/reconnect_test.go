// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSetMemberAddr covers the address-update helper: a host-only update keeps
// the stored listening port, identical updates are no-ops, an explicit port is
// honored, and unknown/empty inputs change nothing.
func TestSetMemberAddr_ReportsHostAndPortChanges(t *testing.T) {
	m := newTestManager(t)
	uuid := "11111111-1111-1111-1111-111111111111"
	m.upsertMember(&ClusterNode{NodeUUID: uuid, ID: "n", IPAddress: "10.0.0.1", Port: 14321, State: stateMember})

	update := func(id, host string, port int) bool {
		m.memMu.Lock()
		defer m.memMu.Unlock()
		return m.setMemberAddrLocked(id, host, port)
	}

	require.True(t, update(uuid, "192.168.1.50", 0), "expected a change for a new host")
	n, _ := m.memberByNodeID(uuid)
	require.Equal(t, "192.168.1.50", n.IPAddress, "host-only update wrong:")
	require.Equal(t, 14321, n.Port, "host-only update wrong:")
	require.False(t, update(uuid, "192.168.1.50", 0), "identical addr should not report a change")
	require.True(t, update(uuid, "192.168.1.50", 14999), "expected a change for a new port")
	n, _ = m.memberByNodeID(uuid)
	require.Equal(t, 14999, n.Port, "explicit port not applied:")
	require.False(t, update("does-not-exist", "1.2.3.4", 0), "unknown uuid should not report a change")
	require.False(t, update(uuid, "", 0), "empty host should not report a change")
}

func serveTestRoster(t *testing.T, m *Manager) string {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(m.handleRoster))
	server.TLS = m.buildServerTLSConfig()
	server.StartTLS()
	_, m.port = splitAddr(server.Listener.Addr().String(), 0)
	t.Cleanup(server.Close)
	t.Cleanup(m.clients.CloseIdle)
	return server.Listener.Addr().String()
}

func TestHandleRoster_LearnsSourceAddr(t *testing.T) {
	mA, mB := newTestManager(t), newTestManager(t)
	addrA := serveTestRoster(t, mA)
	hostA, portA := splitAddr(addrA, 0)
	_, portB := splitAddr(serveTestRoster(t, mB), 0)
	mB.port = 0 // An older sender omits its listening port from the roster.

	pinTrusted(t, mA, mB.identity.NodeUUID, string(mB.identity.CertPEM), mB.identity.CertFingerprint)
	pinTrusted(t, mB, mA.identity.NodeUUID, string(mA.identity.CertPEM), mA.identity.CertFingerprint)

	// mA's record for mB points at a stale IP; mB still reaches mA fine.
	mA.upsertMember(&ClusterNode{NodeUUID: mB.identity.NodeUUID, ID: "node-b", IPAddress: "10.9.9.9", Port: portB, State: stateMember})
	mB.upsertMember(&ClusterNode{NodeUUID: mA.identity.NodeUUID, ID: "node-a", IPAddress: hostA, Port: portA, State: stateMember})

	outcome, _ := mB.reconcileWith([]string{addrA}, mA.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)

	n, ok := mA.memberByNodeID(mB.identity.NodeUUID)
	require.True(t, ok, "mA lost mB membership")
	require.Equal(t, hostA, n.IPAddress)
	require.Equal(t, portB, n.Port, "the cluster manager should preserve the peer's listening port")
}

func TestHandleRoster_SlowContactCannotRestoreAnOlderAddress(t *testing.T) {
	host, peer := newTestManager(t), newTestManager(t)
	uuid := peer.identity.NodeUUID
	pinTrusted(t, host, uuid, string(peer.identity.CertPEM), peer.identity.CertFingerprint)
	host.upsertMember(&ClusterNode{NodeUUID: uuid, State: stateMember, IPAddress: "127.0.0.2", Port: 14321})
	cert, err := x509.ParseCertificate(peer.identity.Cert.Certificate[0])
	require.NoError(t, err)
	contact := func(source string, body io.Reader) {
		request := httptest.NewRequest(http.MethodPost, rosterPath, body)
		request.RemoteAddr = source
		request.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		host.handleRoster(httptest.NewRecorder(), request)
	}
	reader, writer := io.Pipe()
	t.Cleanup(func() { reader.Close(); writer.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		contact("127.0.0.3:50001", reader)
	}()
	// The first contact has authenticated and started reading its body.
	_, err = io.WriteString(writer, "{")
	require.NoError(t, err)
	contact("127.0.0.4:50002", strings.NewReader(`{"clusterId":"cluster-1"}`))
	_, err = io.WriteString(writer, `"clusterId":"cluster-1"}`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	<-done

	member, ok := host.memberByNodeID(uuid)
	require.True(t, ok)
	require.Equal(t, "127.0.0.4", member.IPAddress)
	require.Equal(t, 14321, member.Port)
}

func TestReconcile_SavesVerifiedDiscoveryAddressWhenOldListenerStalls(t *testing.T) {
	for _, byName := range []bool{false, true} {
		name := "UUID advertisement"
		if byName {
			name = "hostname advertisement"
		}
		t.Run(name, func(t *testing.T) {
			observer, peer := newTestManager(t), newTestManager(t)
			uuid := peer.identity.NodeUUID
			pinTrusted(t, observer, uuid, string(peer.identity.CertPEM), peer.identity.CertFingerprint)
			pinTrusted(t, peer, observer.identity.NodeUUID, string(observer.identity.CertPEM), observer.identity.CertFingerprint)
			// TCP connects at the former endpoint, but the listener never starts TLS.
			stalled, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, stalled.Close()) })
			old := stalled.Addr().String()
			host, oldPort := splitAddr(old, 0)
			target := serveTestRoster(t, peer)
			ip, port := splitAddr(target, 0)
			observer.upsertMember(&ClusterNode{NodeUUID: uuid, ID: "node-b", State: stateMember, IPAddress: host, Port: oldPort})
			observer.browser = newBrowser()
			key := uuid
			if byName {
				key = "node-b"
			}
			observer.browser.seed(key, ip, port)
			member, ok := observer.memberByNodeID(uuid)
			require.True(t, ok)
			addrs := observer.resolvePeerAddrs(*member)
			require.Equal(t, []string{old, target}, addrs)
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()
			outcome, _ := observer.reconcileWithin(ctx, addrs, uuid)
			require.Equal(t, reconcileAccepted, outcome)
			member, ok = observer.memberByNodeID(uuid)
			require.True(t, ok)
			require.Equal(t, port, member.Port)
		})
	}
}

func TestRecordRosterContact_DelayedContactCannotClearPendingPort(t *testing.T) {
	observer, peer := newTestManager(t), newTestManager(t)
	uuid := peer.identity.NodeUUID
	pinTrusted(t, observer, uuid, string(peer.identity.CertPEM), peer.identity.CertFingerprint)
	observer.upsertMember(&ClusterNode{NodeUUID: uuid, State: stateMember, IPAddress: "127.0.0.1", Port: 14321})
	prior, ok := observer.memberByNodeID(uuid)
	require.True(t, ok)
	cert, err := x509.ParseCertificate(peer.identity.Cert.Certificate[0])
	require.NoError(t, err)
	for _, port := range []int{15321, 14321} {
		remote := &Roster{ClusterID: "cluster-1", PairingPort: port}
		require.False(t, observer.recordRosterContact(prior, prior.IPAddress, 0, observer.clusterGen.Load(), remote, cert))
	}
	current, ok := observer.memberByNodeID(uuid)
	require.True(t, ok)
	require.Equal(t, 14321, current.Port)
	require.Equal(t, []string{"127.0.0.1:15321", "127.0.0.1:14321"}, observer.resolvePeerAddrs(*current))
}

func TestReconcile_ThirdMemberConfirmsMovedPeerBeforeSavingItsAddress(t *testing.T) {
	observer, neighbor, returning := newTestManager(t), newTestManager(t), newTestManager(t)
	neighborAddr, returningAddr := serveTestRoster(t, neighbor), serveTestRoster(t, returning)
	t.Cleanup(observer.clients.CloseIdle)
	trust := func(owner, peer *Manager, host string, port int) {
		pinTrusted(t, owner, peer.identity.NodeUUID, string(peer.identity.CertPEM), peer.identity.CertFingerprint)
		owner.upsertMember(&ClusterNode{NodeUUID: peer.identity.NodeUUID, State: stateMember,
			ClusterID: "cluster-1", AdmissionEpoch: 1, IPAddress: host, Port: port})
	}
	newHost, newPort := splitAddr(returningAddr, 0)
	const oldHost = "127.0.0.2"
	const previousPort = 1
	trust(neighbor, returning, oldHost, previousPort)
	trust(observer, returning, oldHost, previousPort)
	trust(returning, neighbor, "", 0)
	trust(returning, observer, "", 0)
	trust(neighbor, observer, "", 0)
	trust(observer, neighbor, "", 0)

	outcome, _ := returning.reconcileWith([]string{neighborAddr}, neighbor.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)
	candidate, ok := neighbor.memberByNodeID(returning.identity.NodeUUID)
	require.True(t, ok)
	require.Equal(t, previousPort, candidate.Port, "the claimed new port still needs a dial-back")
	require.Contains(t, neighbor.resolvePeerAddrs(*candidate), returningAddr)
	outcome, _ = neighbor.reconcileWith(neighbor.resolvePeerAddrs(*candidate), returning.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)
	outcome, _ = observer.reconcileWith([]string{neighborAddr}, neighbor.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)
	n, ok := observer.memberByNodeID(returning.identity.NodeUUID)
	require.True(t, ok)
	require.Equal(t, oldHost, n.IPAddress, "hearing the new address alone cannot replace the saved location")
	require.Contains(t, observer.resolvePeerAddrs(*n), returningAddr)

	outcome, _ = observer.reconcileWith(observer.resolvePeerAddrs(*n), returning.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)
	// Reload the durable membership in a fresh manager to check the restart path.
	restarted, err := NewManager(observer.codec, filepath.Dir(observer.clusterDir), observer.port)
	require.NoError(t, err)
	t.Cleanup(restarted.clients.CloseIdle)
	n, ok = restarted.memberByNodeID(returning.identity.NodeUUID)
	require.True(t, ok)
	require.Equal(t, newHost, n.IPAddress)
	require.Equal(t, newPort, n.Port)
}

func TestReconcile_ChangedListenerMustAnswerWithTheReturningMembersCertificate(t *testing.T) {
	receiver, sender, other := newTestManager(t), newTestManager(t), newTestManager(t)
	receiverAddr := serveTestRoster(t, receiver)
	otherAddr := serveTestRoster(t, other)
	_, sender.port = splitAddr(otherAddr, 0)
	id := sender.identity.NodeUUID
	pinTrusted(t, receiver, id, string(sender.identity.CertPEM), sender.identity.CertFingerprint)
	pinTrusted(t, sender, receiver.identity.NodeUUID, string(receiver.identity.CertPEM), receiver.identity.CertFingerprint)
	t.Cleanup(sender.clients.CloseIdle)
	const oldIP = "127.0.0.2"
	const oldPort = 14321
	receiver.upsertMember(&ClusterNode{NodeUUID: id, State: stateMember, IPAddress: oldIP, Port: oldPort})

	outcome, _ := sender.reconcileWith([]string{receiverAddr}, receiver.identity.NodeUUID)
	require.Equal(t, reconcileAccepted, outcome)
	peer, ok := receiver.memberByNodeID(id)
	require.True(t, ok)
	require.Contains(t, receiver.resolvePeerAddrs(*peer), otherAddr)
	outcome, _ = receiver.reconcileWith([]string{otherAddr}, id)
	require.Equal(t, reconcileUnreachable, outcome)
	peer, ok = receiver.memberByNodeID(id)
	require.True(t, ok)
	require.Equal(t, oldIP, peer.IPAddress)
	require.Equal(t, oldPort, peer.Port)
}

func TestReconcile_RelayedAddressWithWrongCertificateCannotMoveMember(t *testing.T) {
	owner, expected, wrong := newTestManager(t), newTestManager(t), newTestManager(t)
	t.Cleanup(owner.clients.CloseIdle)
	wrongAddr := serveTestRoster(t, wrong)
	uuid := expected.identity.NodeUUID
	pinTrusted(t, owner, uuid, string(expected.identity.CertPEM), expected.identity.CertFingerprint)
	owner.upsertMember(&ClusterNode{NodeUUID: uuid, State: stateMember, ClusterID: "cluster-1",
		IPAddress: "127.0.0.2", Port: 14321, AdmissionEpoch: 1})
	entry := RosterEntry{NodeUUID: uuid, CertFingerprint: expected.identity.CertFingerprint,
		AdmissionEpoch: 1, Addr: wrongAddr}
	owner.applyMembers([]RosterEntry{entry}, "cluster-1", "neighbor")
	member, ok := owner.memberByNodeID(uuid)
	require.True(t, ok)
	require.Contains(t, owner.resolvePeerAddrs(*member), entry.Addr)

	outcome, _ := owner.reconcileWith([]string{entry.Addr}, uuid)
	require.Equal(t, reconcileUnreachable, outcome)
	member, ok = owner.memberByNodeID(uuid)
	require.True(t, ok)
	require.Equal(t, "127.0.0.2", member.IPAddress)
	require.Equal(t, 14321, member.Port)
}

func TestReconcile_RetriesFailedRosterPersistenceOnHeartbeat(t *testing.T) {
	m := newTestManager(t)
	m.addSelfMember()
	path := m.membersPath()
	// A directory at the destination makes atomic replacement fail.
	require.NoError(t, os.Mkdir(path, 0o700))
	m.emitNodesChanged()
	require.NoError(t, os.Remove(path))

	m.reconcilePass()

	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	var nodes []ClusterNode
	require.NoError(t, json.Unmarshal(stored, &nodes))
	require.Len(t, nodes, 1)
	require.Equal(t, m.identity.NodeUUID, nodes[0].NodeUUID)
}

func TestReconcile_UnverifiedDiscoveryCannotMoveMember(t *testing.T) {
	m := newTestManager(t)
	peer, cert, fp, _ := makeNode(t, "peer")
	pinTrusted(t, m, peer, cert, fp)
	m.upsertMember(&ClusterNode{NodeUUID: peer, ID: "peer", IPAddress: "127.0.0.2", Port: 1, State: stateMember})
	m.addSelfMember()
	m.browser = newBrowser()
	m.browser.seed(peer, "127.0.0.3", 1)
	m.browser.seed(m.identity.NodeUUID, "127.0.0.4", 1)

	m.reconcilePass()

	member, ok := m.memberByNodeID(peer)
	require.True(t, ok)
	require.Equal(t, "127.0.0.2", member.IPAddress)
	require.Contains(t, m.resolvePeerAddrs(*member), "127.0.0.3:1")
	self, ok := m.memberByNodeID(m.identity.NodeUUID)
	require.True(t, ok)
	require.Equal(t, "127.0.0.1", self.IPAddress)
}
