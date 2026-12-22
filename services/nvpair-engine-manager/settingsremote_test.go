// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
)

func settingsMesh(t *testing.T, id string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	uri, err := url.Parse("urn:nvpair:node:" + id)
	require.NoError(t, err)
	require.NotNil(t, uri)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: id}, URIs: []*url.URL{uri}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	for name, data := range map[string][]byte{"node.crt": certPEM, "node.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0600))
	}
	return dir, certPEM
}
func settingsPin(t *testing.T, dir, id string, cert []byte) {
	t.Helper()
	path := filepath.Join(dir, "trusted")
	require.NoError(t, os.MkdirAll(path, 0700))
	data, err := json.Marshal(map[string]string{"nodeUuid": id, "certPem": string(cert)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(path, id+".json"), data, 0600))
}

func TestPeerSettingsStream_RefreshesUpdateNoticesOnConnectAndDismissal(t *testing.T) {
	ownerDir, observerDir := t.TempDir(), t.TempDir()
	clustertrusttest.Join(t, ownerDir, "cluster", "5088aeab-21ea-4eec-8df5-75e2f4fa017b")
	clustertrusttest.Join(t, observerDir, "cluster", "6a1f0c52-3d7e-4b9a-8c14-2f9d7e0b1a33")
	writePinFromCert(t, ownerDir, "6a1f0c52-3d7e-4b9a-8c14-2f9d7e0b1a33", filepath.Join(observerDir, "node.crt"))
	writePinFromCert(t, observerDir, "5088aeab-21ea-4eec-8df5-75e2f4fa017b", filepath.Join(ownerDir, "node.crt"))

	owner, _ := ollamaUpdateFixture(t, "1.1.0", false)
	offer, err := owner.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	require.NotNil(t, offer)
	ownerMesh := clustertrust.Open(ownerDir)
	NewManager(NewCodec(new(bytes.Buffer)), owner, ownerMesh)
	server := httptest.NewUnstartedServer((&controlServer{exec: owner, mesh: ownerMesh}).mux())
	server.TLS = ownerMesh.ServerTLSConfig()
	server.StartTLS()
	defer server.Close()

	events := make(chan map[string]string, 4)
	observer := &Executor{emit: func(method string, params any) {
		if method == "engine:remote-update-notices-changed" {
			events <- params.(map[string]string)
		}
	}}
	manager := NewManager(NewCodec(new(bytes.Buffer)), observer, clustertrust.Open(observerDir))
	defer manager.remoteHTTP.CloseIdle()
	defer manager.readyHTTP.CloseIdle()
	addr, err := net.ResolveTCPAddr("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	peer := ecPeer{nodeID: "owner-host", clusterUUID: "5088aeab-21ea-4eec-8df5-75e2f4fa017b", addresses: []string{addr.IP.String()}, port: addr.Port}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.consumeSettingsStream(ctx, peer)
	}()
	defer func() { cancel(); <-done }()
	expectRefresh := func() {
		t.Helper()
		select {
		case event := <-events:
			require.Equal(t, map[string]string{"nodeId": "owner-host"}, event)
		case <-time.After(3 * time.Second):
			t.Fatal("observer did not receive the owner's refresh signal")
		}
	}
	expectRefresh()
	require.NoError(t, owner.DismissUpdateNotice("ollama", offer.LatestVersion))
	expectRefresh()
	status, err := owner.Status("ollama")
	require.NoError(t, err)
	assert.True(t, status.UpdateNoticeDismissed)
	assert.Equal(t, offer, status.Update)
}

func TestNotifyPeerSettings_ForwardsEverySupportedEngine(t *testing.T) {
	emitted := []settings.Snapshot{}
	exec := &Executor{emit: func(method string, value any) {
		require.Equal(t, "engine:settings-changed", method)
		data, err := json.Marshal(value)
		require.NoError(t, err, "marshal notification")
		var snapshot settings.Snapshot
		require.NoError(t, json.Unmarshal(data, &snapshot), "decode notification")
		emitted = append(emitted, snapshot)
	}}
	manager := &Manager{exec: exec}
	manager.notifyPeerSettings("peer-node", []settings.Snapshot{
		{NodeID: "untrusted-node", Engine: "ollama"},
		{NodeID: "untrusted-node", Engine: "lmstudio"},
		{NodeID: "untrusted-node", Engine: "llamacpp"},
		{NodeID: "untrusted-node", Engine: "unsupported"},
	})

	wantEngines := []string{"ollama", "lmstudio", "llamacpp"}
	require.Len(t, emitted, len(wantEngines))
	for i, wantEngine := range wantEngines {
		assert.Equal(t, wantEngine, emitted[i].Engine, "snapshot %d engine", i)
		assert.Equal(t, "peer-node", emitted[i].NodeID, "snapshot %d nodeId", i)
	}
}

// Two pinned peers observe the same mutation, then one loses its pin. Revocation
// must close its existing stream as well as reject new unauthenticated requests.
func TestPairedSettings_PushesChangesAndRevokesObservers(t *testing.T) {
	a, certA := settingsMesh(t, "4140221c-aea8-4e64-85e4-5958b0fc89fe")
	b, certB := settingsMesh(t, "27326dc1-39af-4275-8d8b-2bdd80114175")
	c, certC := settingsMesh(t, "26a51f62-0c5f-417e-8961-0a44e9ed3458")
	stranger, _ := settingsMesh(t, "7fbf8a8b-90bc-4b2b-8650-cc8b0714b739")
	settingsPin(t, a, "27326dc1-39af-4275-8d8b-2bdd80114175", certB)
	settingsPin(t, a, "26a51f62-0c5f-417e-8961-0a44e9ed3458", certC)
	for _, dir := range []string{b, c, stranger} {
		settingsPin(t, dir, "4140221c-aea8-4e64-85e4-5958b0fc89fe", certA)
	}
	mesh := clustertrust.Open(a)
	exec := settingsExecutor(t, false)
	snapshot := settings.Snapshot{NodeID: "a-host", Engine: "ollama", Revision: 1, Epoch: "epoch-a", Sequence: 1, Phase: "idle", Settings: settings.Config{ServerPort: 12000, ProxyPort: 12001, LaunchText: "managed serve"}}
	exec.settingsHub.Publish([]settings.Snapshot{snapshot})
	var mu sync.Mutex
	callerSeen := ""
	exec.settingsParent = func(ctx context.Context, method string, p settings.Request, caller string) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		callerSeen = caller
		assert.Equal(t, "", p.NodeID, "forwarded another target through settings HTTP")
		if method == "apply" {
			snapshot.Revision++
			snapshot.Sequence++
			snapshot.Settings = p.Settings
			exec.settingsHub.Publish([]settings.Snapshot{snapshot})
		}
		data, err := json.Marshal(snapshot)
		assert.NoError(t, err)
		return data, err
	}
	server := httptest.NewUnstartedServer((&controlServer{exec: exec, mesh: mesh}).mux())
	server.TLS = mesh.ServerTLSConfig()
	server.StartTLS()
	defer server.Close()
	client := func(dir string) *http.Client {
		m := clustertrust.Open(dir)
		config, ok := m.ClientTLSConfig("4140221c-aea8-4e64-85e4-5958b0fc89fe")
		require.True(t, ok, "pin unavailable")
		tr := &http.Transport{TLSClientConfig: config}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr}
	}
	clientB, clientC := client(b), client(c)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	open := func(cl *http.Client) (*http.Response, *bufio.Scanner) {
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+settingsPath+"events", nil)
		require.NoError(t, err)
		require.NotNil(t, req)
		res, err := cl.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Body.Close() })
		return res, bufio.NewScanner(res.Body)
	}
	_, scanB := open(clientB)
	resC, scanC := open(clientC)
	read := func(scan *bufio.Scanner, want uint64) {
		t.Helper()
		for scan.Scan() {
			var rows []settings.Snapshot
			require.NoError(t, json.Unmarshal(scan.Bytes(), &rows), "invalid stream")
			if len(rows) > 0 {
				require.Equal(t, want, rows[0].Revision, "revision")
				return
			}
		}
		require.FailNowf(t, "stream ended", "%v", scan.Err())
	}
	read(scanB, 1)
	read(scanC, 1)
	config := settings.Config{ServerPort: 12002, ProxyPort: 12003, LaunchText: "managed serve --parallel 2"}
	body, err := json.Marshal(settings.Request{NodeID: "forwarding-forbidden", Engine: "ollama", Settings: config})
	require.NoError(t, err)
	response, err := clientB.Post(server.URL+settingsPath+"apply", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, 200, response.StatusCode, "paired mutation rejected")
	read(scanB, 2)
	read(scanC, 2)
	mu.Lock()
	seen := callerSeen
	mu.Unlock()
	require.Equal(t, "27326dc1-39af-4275-8d8b-2bdd80114175", seen, "caller not authenticated")
	response, err = client(stranger).Post(server.URL+settingsPath+"apply", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, 403, response.StatusCode, "unpinned mutation accepted")
	require.NoError(t, os.Remove(filepath.Join(a, "trusted", "26a51f62-0c5f-417e-8961-0a44e9ed3458.json")))
	mesh.Refresh()
	ended := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, resC.Body); ended <- err }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "revoked peer stream did not close")
	}
	// A reconnected remaining peer atomically receives the latest full state.
	_, again := open(clientB)
	read(again, 2)
}

// Ordinary environment options pass through for pinned peers. Only changes
// to the engine's CORS environment require an edit on the owning device.
func TestSettingsRemoteOnlyCORS_IsLocalOnly(t *testing.T) {
	a, certA := settingsMesh(t, "4140221c-aea8-4e64-85e4-5958b0fc89fe")
	b, certB := settingsMesh(t, "27326dc1-39af-4275-8d8b-2bdd80114175")
	settingsPin(t, a, "27326dc1-39af-4275-8d8b-2bdd80114175", certB)
	settingsPin(t, b, "4140221c-aea8-4e64-85e4-5958b0fc89fe", certA)
	mesh := clustertrust.Open(a)
	exec := settingsExecutor(t, false)
	exec.settingsParent = func(context.Context, string, settings.Request, string) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}
	server := httptest.NewUnstartedServer((&controlServer{exec: exec, mesh: mesh}).mux())
	server.TLS = mesh.ServerTLSConfig()
	server.StartTLS()
	defer server.Close()
	config, ok := clustertrust.Open(b).ClientTLSConfig("4140221c-aea8-4e64-85e4-5958b0fc89fe")
	require.True(t, ok, "pin unavailable")
	transport := &http.Transport{TLSClientConfig: config}
	t.Cleanup(transport.CloseIdleConnections)
	peer := &http.Client{Transport: transport}
	post := func(request settings.Request) int {
		body, err := json.Marshal(request)
		require.NoError(t, err)
		response, err := peer.Post(server.URL+settingsPath+"apply", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response.StatusCode
	}
	arguments := settingsRequest(t, exec)
	arguments.Settings.LaunchText += " --parallel 3"
	require.Equal(t, 200, post(arguments), "peer argument change refused")
	ports := settingsRequest(t, exec)
	next := ports.Settings.ServerPort + 1
	ports.Settings.LaunchText = strings.Replace(ports.Settings.LaunchText,
		strconv.Itoa(ports.Settings.ServerPort), strconv.Itoa(next), 1)
	ports.Settings.ServerPort = next
	require.Equal(t, 200, post(ports), "peer port change refused")
	environment := settingsRequest(t, exec)
	environment.Settings.LaunchText = `FUTURE_ENGINE_SETTING="unknown-value" ` + environment.Settings.LaunchText
	require.Equal(t, 200, post(environment), "peer opaque environment change refused")
	environment = settingsRequest(t, exec)
	environment.Settings.LaunchText = `OLLAMA_ORIGINS="http://localhost" ` + environment.Settings.LaunchText
	require.Equal(t, 403, post(environment), "peer CORS environment change accepted")
	// Exercise switch-based policy on the same authenticated route.
	state := settingsState(t, exec)
	state.plat.Runtime.EditableLaunch.Controls[1] = LaunchControl{Value: "{cors.enabled}", Implicit: implicitLaunchValue("true"), Flags: []string{"--cors", "-c"}}
	for _, text := range []string{"--cors", "-c", "--cors=false", "-- --cors", "-vc"} {
		request := settingsRequest(t, exec)
		request.Settings.LaunchText += " " + text
		require.Equal(t, 403, post(request), "peer CORS switch (%v)", text)
	}
}

// Replies arrive in reverse request order to expose accidental FIFO matching.
// Cancellation must also remove its waiter so a later reply cannot retain it.
func TestSettingsRelay_CorrelatesResponsesAndCleansUpCancelledRequests(t *testing.T) {
	sent := make(chan settings.Relay, 2)
	canceled := make(chan string, 1)
	relay := &settingsRelay{send: func(method string, value any) error {
		data, err := json.Marshal(value)
		assert.NoError(t, err)
		if method == "engine:settings-request" {
			var p settings.Relay
			assert.NoError(t, json.Unmarshal(data, &p))
			sent <- p
		} else {
			var p struct {
				ID string `json:"id"`
			}
			assert.NoError(t, json.Unmarshal(data, &p))
			canceled <- p.ID
		}
		return nil
	}}
	results := make(chan string, 2)
	for _, name := range []string{"one", "two"} {
		go func(name string) {
			result, err := relay.call(context.Background(), "preview", settings.Request{Engine: name}, "")
			if err != nil {
				results <- "error"
			} else {
				results <- string(result)
			}
		}(name)
	}
	first, second := <-sent, <-sent
	for _, request := range []settings.Relay{second, first} {
		data, err := json.Marshal(settingsReply{ID: request.ID, Result: json.RawMessage(`"` + request.Request.Engine + `"`)})
		require.NoError(t, err)
		relay.reply(data)
	}
	got := map[string]bool{<-results: true, <-results: true}
	require.Contains(t, got, `"one"`, "responses were not correlated")
	require.Contains(t, got, `"two"`, "responses were not correlated")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := relay.call(ctx, "apply", settings.Request{}, ""); done <- err }()
	request := <-sent
	cancel()
	require.Error(t, <-done, "cancellation ignored")
	require.Equal(t, request.ID, <-canceled, "wrong canceled correlation")
	relay.mu.Lock()
	assert.Empty(t, relay.pending, "relay leaked requests")
	relay.mu.Unlock()
}
