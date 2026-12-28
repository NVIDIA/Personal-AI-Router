// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clocktest"
	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	"nvpair-shared/nodeid"
	"nvpair-shared/noderec"
)

// refreshTelemetryOnce waits for a complete sampling pass in synchronous tests.
func (d *daemon) refreshTelemetryOnce(ctx context.Context) {
	sem := make(chan struct{}, telemetryRefreshConcurrency)
	var workers sync.WaitGroup
	d.dispatchTelemetry(ctx, time.Now(), sem, &workers)
	workers.Wait()
}

func TestDiscovery_CandidateAliasesYieldBusyOriginToVerifiedTelemetry(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	var requests atomic.Int32
	f.respond = func(http.ResponseWriter, *http.Request) bool {
		requests.Add(1)
		return false
	}

	// Hold an existing read's permit so copied announcements cannot line up
	// ahead of the verified peer's next scheduling sample.
	release, acquired := f.daemon.nodeInfoOrigins.acquire(context.Background(), f.server.URL)
	require.True(t, acquired)
	release = sync.OnceFunc(release)
	ctx, cancel := context.WithCancel(context.Background())
	authDone := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		release()
		<-authDone
	})
	for i := range 4 {
		alias := f.raw
		alias.ID = fmt.Sprintf("copied peer %d", i)
		f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: alias})
	}
	go func() {
		f.daemon.refreshCandidatesOnce(ctx)
		close(authDone)
	}()

	select {
	case <-authDone:
	case <-time.After(time.Second):
		require.FailNow(t, "candidate aliases queued behind the busy verified endpoint")
	}
	assert.Zero(t, requests.Load())
	nodes := f.daemon.dir.snapshot("")
	require.Len(t, nodes, 5, "the verified peer and four separate aliases must remain")
	var unverified int
	for _, node := range nodes {
		if node.IdentityVerification == noderec.IdentityUnverified {
			assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", node.HostUUID)
			assert.False(t, node.Trusted)
			unverified++
		}
	}
	assert.Equal(t, 4, unverified)

	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	release()
	f.daemon.refreshTelemetryOnce(ctx)

	message, err := NewCodec(&output).Read()
	require.NoError(t, err)
	require.Equal(t, noderec.NotifyNodeTelemetry, message.Method)
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", sample.HostUUID)
	assert.Equal(t, uint32(fakePeerGPUUtilization), sample.GPUUtilizationPct)
	assert.True(t, sample.TelemetryValid)
	assert.Equal(t, int32(1), requests.Load())
}

// selfAddrs returns the test address as a list, or nil when no address is available.
func selfAddrs(ip string) []string {
	if ip == "" {
		return nil
	}
	return []string{ip}
}

// newSelfTestDaemon creates a scanner with a local UUID, address, and service
// registry. Cluster membership is disabled, caches and HTTP clients are ready,
// and no network announcements or IPC notifications are sent.
func newSelfTestDaemon(hostUUID, ip string) *daemon {
	return &daemon{
		mesh:           clustertrust.Open(""),
		reg:            newRegistry(hostUUID, "", selfAddrs(ip)),
		instance:       "myhost",
		dir:            newDirectory(),
		modelsHTTP:     &http.Client{Timeout: modelsFetchTimeout},
		nodeInfoStatus: make(map[string]peerInfoStatus),
		lastActivityAt: make(map[string]time.Time),
		authWake:       make(chan struct{}, 1),
		modelsWake:     make(chan struct{}, 1),
	}
}

// TestNewDaemon_AdvertisesASyntheticHostLabelNotTheMachineName covers the
// newDaemon wiring no test reached before: newSelfTestDaemon builds a daemon
// literal, so the responder construction that decides which host name this
// node advertises over mDNS was never exercised by anything.
func TestNewDaemon_AdvertisesASyntheticHostLabelNotTheMachineName(t *testing.T) {
	dir := t.TempDir()
	// Pin the node identity through nodeid's own file so the label is
	// UUID-derived (same trick as newDiscoveryPeerFixture), with a real UUID so
	// HostLabel takes the UUID rule and not the hostname hash.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node-id.json"),
		[]byte(`{"node_uuid":"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}`), 0o600))
	// A nil codec is safe (emit and friends check for nil), and clustertrust.Open
	// on a fresh directory yields an unclustered mesh.
	logs := captureLogs(t)

	// baseDir becomes dir, so the pinned node-id.json is what nodeid.Resolve
	// reads here.
	d := newDaemon(nil, clustertrust.Open(dir), filepath.Join(dir, "cluster"))

	instance, err := os.Hostname()
	require.NoError(t, err)
	// Assert against nodeid.Resolve(dir) rather than a literal UUID so the
	// expectation cannot drift from what the resolver hands the daemon.
	want, err := noderec.HostLabel(nodeid.Resolve(dir), instance)
	require.NoError(t, err)
	assert.Equal(t, want, d.hostLabel, "newDaemon must advertise the HostLabel of the node UUID")
	// With a usable node UUID, the label must be UUID-derived: the label
	// HostLabel would have produced from the hostname alone must NOT be what is
	// advertised. (Skips only where os.Hostname() is unusable, which is where
	// no hostname-derived label exists to begin with.)
	if fallback, fallbackErr := noderec.HostLabel("", instance); fallbackErr == nil {
		assert.NotEqual(t, fallback, d.hostLabel,
			"with a usable node UUID the label must not follow the hostname")
	}
	assert.NotContains(t, logs.String(), "hostname-derived",
		"only a hostname-derived label is worth warning about; this one came from the node UUID")

	if d.responder == nil {
		// A disabled responder is only an environment when the log names the
		// multicast precondition NewResponder documents; any other reason to
		// have no responder is the failure this test exists to catch.
		if !strings.Contains(logs.String(), "no multicast-capable IPv4 interface") {
			t.Fatalf("newDaemon left d.responder nil without naming the multicast precondition:\n%s", logs)
		}
		t.Skipf("no multicast-capable IPv4 interface on this host, so only the hostLabel wiring was asserted")
	}
	assert.Equal(t, want+".local.", d.responder.AdvertisedHost(),
		"the responder's SRV target and A owner name is the synthetic label under the domain")
	require.NotEqual(t, instance+".local.", d.responder.AdvertisedHost(),
		"the machine's hostname must never become the advertised host record")
}

// TestNewDaemon_WarnsWhenTheHostLabelIsHostnameDerived pins the operational
// warning beside that name: when the node UUID is empty or unusable the
// advertised label follows the machine's hostname and will move with it, so
// the log must say so rather than let an operator assume the name is stable.
func TestNewDaemon_WarnsWhenTheHostLabelIsHostnameDerived(t *testing.T) {
	// nodeid.Resolve now only returns canonical UUIDs, so an unusable one can no
	// longer arrive through node-id.json. Hand HostLabel one directly: "self-uuid"
	// is neither empty nor a usable UUID — fewer than twelve hex digits once
	// sanitized — so it falls back to hashing the hostname.
	realHostLabelOf := hostLabelOf
	t.Cleanup(func() { hostLabelOf = realHostLabelOf })
	hostLabelOf = func(_, instance string) (string, error) {
		return noderec.HostLabel("self-uuid", instance)
	}
	dir := t.TempDir()
	logs := captureLogs(t)

	d := newDaemon(nil, clustertrust.Open(dir), filepath.Join(dir, "cluster"))

	require.NotEmpty(t, d.hostLabel, "a hostname-derived label is still advertised, not withheld")
	assert.Contains(t, logs.String(), "advertising a hostname-derived mDNS host label",
		"the hostname-derived provenance of the label must be visible in the operational log")
	assert.Contains(t, logs.String(), "level=WARN", "the warning must be visible at default log level")
}

// TestNewDaemon_AdvertisesNothingWhenNoHostLabelCanBeDerived pins the one
// branch with no fallback by design: when HostLabel finds no entropy at all,
// newDaemon must start no responder, claim no label, and name why in the
// operational log — never fall back to the machine's hostname. hostLabelOf
// stands in for the real derivation only because os.Hostname() never fails
// in-process, so the real HostLabel can never error here; nothing else about
// newDaemon's path is faked.
//
// Tests that touch hostLabelOf must not use t.Parallel: it is package state.
func TestNewDaemon_AdvertisesNothingWhenNoHostLabelCanBeDerived(t *testing.T) {
	realHostLabelOf := hostLabelOf
	t.Cleanup(func() { hostLabelOf = realHostLabelOf })
	hostLabelOf = func(string, string) (string, error) {
		return "", errors.New("host label: no node UUID and no usable hostname to derive one from")
	}

	dir := t.TempDir()
	logs := captureLogs(t)

	d := newDaemon(nil, clustertrust.Open(dir), filepath.Join(dir, "cluster"))

	assert.Nil(t, d.responder, "without a host label the daemon must advertise nothing, not fall back to one")
	assert.Empty(t, d.hostLabel, "no label may be claimed when HostLabel found no entropy")
	assert.Contains(t, logs.String(), "no host label to advertise",
		"the operational log must name why mDNS advertising was disabled")
	assert.Contains(t, logs.String(), "level=ERROR", "the reason must be visible at default log level")
	assert.NotContains(t, logs.String(), "advertisedHost",
		"nothing was advertised, so no responder success line may have been logged")

	hostname, err := os.Hostname()
	require.NoError(t, err)
	require.NotEmpty(t, hostname, "this assertion is vacuous on a host with no hostname to leak")
	require.NotContains(t, logs.String(), hostname,
		"the machine hostname must not appear in any log line, least of all as a fallback advertised name")
}

// The scanner may create a UUID before cluster-manager writes identity.json.
// Reloading must use the UUID from that file and remove the old local record.
func TestReloadIdentity_UsesClusterIdentityUUIDAndRemovesOldRecord(t *testing.T) {
	base := t.TempDir()
	d := newSelfTestDaemon("scanner-minted-X", "127.0.0.1")
	d.baseDir = base
	_, port := startModelsStub(t, http.StatusOK, map[string]any{
		"models":         []string{"retained-model"},
		"modelsByEngine": map[string][]string{"ollama": {"retained-model"}},
		"loadedByEngine": map[string][]string{"ollama": {}},
	})
	d.reg.register(noderec.RegisterParams{Service: noderec.ServiceEngineManager, Port: port})
	d.publishSelf()
	target, present := d.dir.get("scanner-minted-X")
	require.True(t, present)
	require.True(t, d.refreshNodeModels(target))

	// cluster-manager writes the UUID to <base>/cluster/identity.json.
	idPath := filepath.Join(base, "cluster", "identity.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(idPath), 0o700), "mkdir")
	body, err := json.Marshal(map[string]any{"node_uuid": "cluster-principal-Y", "created_at": 1})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(idPath, body, 0o600), "write identity.json")

	d.reloadIdentity()

	assert.Equal(t, "cluster-principal-Y", d.reg.record().HostUUID)
	// The directory must contain the new UUID and no longer contain the old one.
	node, present := d.dir.get("cluster-principal-Y")
	require.True(t, present)
	assert.Equal(t, []string{"retained-model"}, node.Models)
	assert.Equal(t, map[string][]string{"ollama": {"retained-model"}}, node.ModelsByEngine)
	assert.Equal(t, map[string][]string{"ollama": {}}, node.LoadedByEngine)
	_, present = d.dir.get("scanner-minted-X")
	assert.False(t, present)
}

// Windows may stop receiving its own multicast announcements and report the local
// node as removed. Discovery events must preserve its local service registry record.
func TestDiscovery_BrowseEventsKeepLocalNode(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.168.1.17")
	d.reg.register(noderec.RegisterParams{Service: noderec.ServiceNodeInfo, Port: 14318})
	d.publishSelf()
	_, ok := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, ok, "publishSelf should put the local node in the directory")

	// Losing the local announcement must not remove the local directory record.
	selfTXT := []string{"v=1", "uuid=bc3b42fd-0371-4038-89ff-34eff3ef7305", "ip=192.168.1.17", "ni=14318"}
	d.onBrowse(DiscoveryEvent{Type: "removed", Node: RawNode{ID: "myhost", TXT: selfTXT}})
	_, ok = d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	assert.True(t, ok, "a removed event for our own UUID must preserve the local node")

	// Receiving the announcement again must not replace the registry's local name.
	d.onBrowse(DiscoveryEvent{Type: "discovered", Node: RawNode{ID: "myhost", TXT: selfTXT}})
	n, ok := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, ok)
	assert.Equal(t, "myhost", n.Name)
}

func TestLocalNodeInfo_UsesMeasurementsFromLocalWorker(t *testing.T) {
	// Use measurements from the local worker before joining and after leaving a
	// cluster. Registering another service must retain those hardware measurements.
	want := NodeInfoResponse{
		HostUUID:       "bc3b42fd-0371-4038-89ff-34eff3ef7305",
		GPUs:           []GPUInfo{{Name: "NVIDIA GeForce RTX 5090"}},
		CPU:            &CPUInfo{Name: "AMD Ryzen 7 9800X3D", Cores: 8},
		Memory:         &MemoryInfo{TotalBytes: 68719476736},
		TelemetryValid: true,
		MSSince:        137,
	}
	want.GPUs[0].UtilizationPercent = 61
	test := func(name string, leftCluster bool) {
		t.Run(name, func(t *testing.T) {
			d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
			if leftCluster {
				d.reg.setIdentity("bc3b42fd-0371-4038-89ff-34eff3ef7305", "former-principal", selfAddrs("192.0.2.17"))
				d.reg.setIdentity("bc3b42fd-0371-4038-89ff-34eff3ef7305", "", selfAddrs("192.0.2.17"))
			}
			d.reg.register(noderec.RegisterParams{Service: noderec.ServiceNodeInfo, Port: 14318})
			params, err := json.Marshal(noderec.LocalNodeInfoParams{Info: want, CapturedAt: time.Now().UnixMilli()})
			require.NoError(t, err)
			var output bytes.Buffer
			d.codec = NewCodec(&output)
			require.True(t, d.handle(&Message{Method: "discovery:local-node-info", Params: params}))
			node, ok := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
			require.True(t, ok)
			assert.Equal(t, noderec.IdentityLocal, node.IdentityVerification)
			assert.Equal(t, "192.0.2.17", node.IP)
			assert.Equal(t, want.GPUs, node.GPUs)
			assert.Equal(t, want.CPU, node.CPU)
			assert.Equal(t, want.Memory, node.Memory)
			// A later service registration must retain the local hardware measurements.
			d.reg.register(noderec.RegisterParams{Service: noderec.ServiceOllama, Port: 11434})
			d.publishSelf()
			node, _ = d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
			assert.Equal(t, want.GPUs, node.GPUs, "registration must retain local inventory")
			var telemetry noderec.NodeTelemetry
			decoder := json.NewDecoder(&output)
			for decoder.More() {
				var msg Message
				require.NoError(t, decoder.Decode(&msg))
				if msg.Method == noderec.NotifyNodeTelemetry {
					require.NoError(t, json.Unmarshal(msg.Params, &telemetry))
				}
			}
			assert.Equal(t, "bc3b42fd-0371-4038-89ff-34eff3ef7305", telemetry.HostUUID)
			assert.True(t, telemetry.TelemetryValid)
			assert.Equal(t, uint32(61), telemetry.GPUUtilizationPct)
			assert.GreaterOrEqual(t, telemetry.MSSince, int64(137))
		})
	}
	test("before joining", false)
	test("after leaving", true)
}

type localNodePublicationWriter struct {
	bytes.Buffer
	modelUpdateMu         *sync.Mutex
	modelUpdateCouldEnter bool
}

func (w *localNodePublicationWriter) Write(frame []byte) (int, error) {
	var message Message
	if err := json.Unmarshal(frame, &message); err != nil {
		return 0, err
	}
	// Model and hardware updates must stay serialized from mutation through
	// publication, or an older full-node event can overwrite newer models.
	// Probe the shared lock here without relying on goroutine timing. Blocking
	// this writer would serialize both notifications behind the codec's lock.
	if message.Method == noderec.NotifyNodeUpdated && w.modelUpdateMu.TryLock() {
		w.modelUpdateCouldEnter = true
		w.modelUpdateMu.Unlock()
	}
	return w.Buffer.Write(frame)
}

func TestLocalNodeInfo_SerializesHardwarePublicationWithModelUpdates(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
	// Start with a local record but no hardware so the snapshot emits a full update.
	d.publishSelf()
	output := &localNodePublicationWriter{modelUpdateMu: &d.peerMu}
	d.codec = NewCodec(output)
	info := noderec.NodeInfo{HostUUID: "bc3b42fd-0371-4038-89ff-34eff3ef7305", GPUs: []GPUInfo{{Name: "GPU"}}}

	d.acceptLocalNodeInfo(info)

	message, err := NewCodec(&output.Buffer).Read()
	require.NoError(t, err)
	require.Equal(t, noderec.NotifyNodeUpdated, message.Method)
	var event noderec.NodeEvent
	require.NoError(t, json.Unmarshal(message.Params, &event))
	assert.Equal(t, info.GPUs, event.Node.GPUs)
	assert.False(t, output.modelUpdateCouldEnter, "model updates must not overtake a hardware publication")
}

func TestLocalNodeInfo_UsageChangesEmitMeasurementsWithoutDirectoryUpdates(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
	info := noderec.NodeInfo{
		HostUUID: "bc3b42fd-0371-4038-89ff-34eff3ef7305", TelemetryValid: true,
		GPUs:   []GPUInfo{{Name: "GPU", VramBytes: 8192, VramUsedBytes: 1024, UtilizationPercent: 10}},
		CPU:    &CPUInfo{Name: "CPU", Cores: 8, UtilizationPercent: 10},
		Memory: &MemoryInfo{TotalBytes: 16384, UsedBytes: 2048},
	}
	d.acceptLocalNodeInfo(info)
	node, present := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, present)
	node.LastSeen = 1
	d.dir.upsert(node)

	info.GPUs = []GPUInfo{{Name: "GPU", VramBytes: 8192, VramUsedBytes: 4096, UtilizationPercent: 73}}
	info.CPU = &CPUInfo{Name: "CPU", Cores: 8, UtilizationPercent: 25}
	info.Memory = &MemoryInfo{TotalBytes: 16384, UsedBytes: 8192}
	var output bytes.Buffer
	d.codec = NewCodec(&output)
	d.acceptLocalNodeInfo(info)

	current, present := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, present)
	assert.Equal(t, int64(1), current.LastSeen)
	assert.Equal(t, info.GPUs, current.GPUs)
	assert.Equal(t, info.CPU, current.CPU)
	assert.Equal(t, info.Memory, current.Memory)

	var methods []string
	var snapshot noderec.NodeInfoEvent
	var telemetry noderec.NodeTelemetry
	decoder := json.NewDecoder(&output)
	for decoder.More() {
		var message Message
		require.NoError(t, decoder.Decode(&message))
		methods = append(methods, message.Method)
		switch message.Method {
		case noderec.NotifyNodeInfo:
			require.NoError(t, json.Unmarshal(message.Params, &snapshot))
		case noderec.NotifyNodeTelemetry:
			require.NoError(t, json.Unmarshal(message.Params, &telemetry))
		}
	}
	assert.ElementsMatch(t, []string{noderec.NotifyNodeInfo, noderec.NotifyNodeTelemetry}, methods)
	assert.Equal(t, info.GPUs, snapshot.Info.GPUs)
	assert.Equal(t, info.CPU, snapshot.Info.CPU)
	assert.Equal(t, info.Memory, snapshot.Info.Memory)
	assert.Equal(t, uint32(73), telemetry.GPUUtilizationPct)
}

func TestLocalNodeInfo_IncludesBrokerPipeWaitInGPUAge(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
	// A timestamp twelve seconds ago models a blocked broker-to-scanner pipe
	// without sleeping. Scheduling must see this sample as older than ten seconds.
	params, err := json.Marshal(noderec.LocalNodeInfoParams{
		Info:       noderec.NodeInfo{HostUUID: "bc3b42fd-0371-4038-89ff-34eff3ef7305", TelemetryValid: true, MSSince: 137},
		CapturedAt: time.Now().Add(-12 * time.Second).UnixMilli(),
	})
	require.NoError(t, err)
	var output bytes.Buffer
	d.codec = NewCodec(&output)

	require.True(t, d.handle(&Message{Method: noderec.MethodLocalNodeInfo, Params: params}))

	message := readTelemetryMessage(t, json.NewDecoder(&output))
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.True(t, sample.TelemetryValid)
	assert.GreaterOrEqual(t, sample.MSSince, int64(12137))
}

// Local scheduling must reflect the busiest GPU, regardless of its list position.
func TestLocalNodeInfo_ReportsHighestGPUUtilization(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
	params, err := json.Marshal(noderec.LocalNodeInfoParams{CapturedAt: time.Now().UnixMilli(), Info: noderec.NodeInfo{
		HostUUID: "bc3b42fd-0371-4038-89ff-34eff3ef7305", TelemetryValid: true,
		GPUs: []GPUInfo{
			{Name: "first GPU", UtilizationPercent: 12},
			{Name: "busiest GPU", UtilizationPercent: 84},
			{Name: "last GPU", UtilizationPercent: 20},
		},
	}})
	require.NoError(t, err)
	var output bytes.Buffer
	d.codec = NewCodec(&output)

	require.True(t, d.handle(&Message{Method: noderec.MethodLocalNodeInfo, Params: params}))

	message := readTelemetryMessage(t, json.NewDecoder(&output))
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.Equal(t, uint32(84), sample.GPUUtilizationPct)
}

func TestLocalNodeInfo_NeverPollsPublicInventory(t *testing.T) {
	// Provide a public endpoint that would answer local reads, then verify that
	// local publication and telemetry sampling issue no requests to it.
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"hostUuid":"bc3b42fd-0371-4038-89ff-34eff3ef7305","GPUs":[{"name":"unverified hardware"}]}`))
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.17")
	d.reg.register(noderec.RegisterParams{Service: noderec.ServiceNodeInfo, Port: port})
	d.publishSelf()
	d.refreshTelemetryOnce(context.Background())
	assert.Equal(t, int32(0), requests.Load())
}

// Use the loopback address when no LAN address has been selected at startup.
func TestPublishSelf_UsesLoopbackWhenNoLANAddressIsAvailable(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "") // BestLocalIP() empty
	d.publishSelf()
	n, ok := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, ok, "self missing from directory")
	assert.Equal(t, loopbackHost, n.IP, "self IP with no LAN address (%v)", loopbackHost)
}

// An unverified peer record is removed when its announcement disappears.
// With no advertised services, there is no node-info endpoint to authenticate.
func TestDiscovery_RemovesUnverifiedRecordWhenAnnouncementDisappears(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.168.1.17")
	peerTXT := []string{"v=1", "uuid=2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "ip=192.168.1.99"}
	d.onBrowse(DiscoveryEvent{Type: "discovered", Node: RawNode{ID: "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e", TXT: peerTXT}})
	_, present := d.dir.get(nodeDiscoveryRecordID(RawNode{ID: "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e", TXT: peerTXT}))
	require.True(t, present)
	d.onBrowse(DiscoveryEvent{Type: "removed", Node: RawNode{ID: "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e", TXT: peerTXT}})
	_, present = d.dir.get(nodeDiscoveryRecordID(RawNode{ID: "f8fe68b4-c4cb-4197-8fa9-c8bbd45f144e", TXT: peerTXT}))
	assert.False(t, present)
}

func TestDiscovery_RejectsAdvertisementsClaimingTheLocalHost(t *testing.T) {
	// Another announcement cannot become a candidate for the locally owned host.
	const selfUUID = "bc3b42fd-0371-4038-89ff-34eff3ef7305"
	d := newSelfTestDaemon(selfUUID, "192.0.2.1")
	d.publishSelf()
	self := RawNode{
		ID: "another machine", TXT: []string{"uuid=" + selfUUID, "ip=192.0.2.1"},
	}
	d.onBrowse(DiscoveryEvent{Type: "discovered", Node: self})
	assert.Empty(t, d.candidates)
	nodes := d.dir.snapshot("")
	require.Len(t, nodes, 1)
	assert.Equal(t, noderec.IdentityLocal, nodes[0].IdentityVerification)
}

func TestPublishSelf_LocalRecordHasLocalVerificationAndDiscoveryRecordID(t *testing.T) {
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.10")
	d.publishSelf()
	node, ok := d.dir.get("bc3b42fd-0371-4038-89ff-34eff3ef7305")
	require.True(t, ok, "local registry record must exist")
	assert.Equal(t, noderec.IdentityLocal, node.IdentityVerification)
	assert.Equal(t, "local:bc3b42fd-0371-4038-89ff-34eff3ef7305", node.DiscoveryRecordID)
}

// Remove the old local identity and inspect its removal event. Its
// local provenance and discovery record ID must survive so consumers invalidate
// the correct source instead of treating it as an unverified disappearance.
func TestDropSelf_PreservesRecordIdentityInRemoval(t *testing.T) {
	const oldUUID = "old-self"
	d := newSelfTestDaemon(oldUUID, "192.0.2.20")
	d.publishSelf()
	var output bytes.Buffer
	d.codec = NewCodec(&output)

	d.selfMu.Lock()
	d.dropSelf(oldUUID)
	d.selfMu.Unlock()

	message, err := NewCodec(&output).Read()
	require.NoError(t, err)
	var event noderec.NodeEvent
	require.NoError(t, json.Unmarshal(message.Params, &event))
	assert.Equal(t, noderec.NotifyNodeRemoved, message.Method)
	assert.Equal(t, "local:old-self", event.Node.DiscoveryRecordID)
	assert.Equal(t, noderec.IdentityLocal, event.Node.IdentityVerification)
}

type discoveryPeerFixture struct {
	daemon      *daemon
	selfDir     string
	peerDir     string
	server      *httptest.Server
	raw         RawNode
	info        NodeInfoResponse
	respond     func(http.ResponseWriter, *http.Request) bool
	connections atomic.Int32
}

const (
	fakePeerPort            = 11434
	fakePeerGPUUtilization  = 84
	fakePeerSampleAgeMillis = 137
)

// newDiscoveryPeerFixture creates an isolated scanner and TLS peer. Each saves
// the other's certificate as its expected identity (certificate pinning).
// The returned fixture exposes the server, node-info response, and announcement.
func newDiscoveryPeerFixture(t *testing.T, uuid string) *discoveryPeerFixture {
	t.Helper()
	selfDir, peerDir := t.TempDir(), t.TempDir()
	clustertrusttest.Join(t, selfDir, "test-cluster", "bc3b42fd-0371-4038-89ff-34eff3ef7305")
	clustertrusttest.Join(t, peerDir, "test-cluster", uuid)
	writePinFromCert(t, selfDir, uuid, filepath.Join(peerDir, "node.crt"))
	writePinFromCert(t, peerDir, "bc3b42fd-0371-4038-89ff-34eff3ef7305", filepath.Join(selfDir, "node.crt"))
	mesh, peerMesh := clustertrust.Open(selfDir), clustertrust.Open(peerDir)
	f := &discoveryPeerFixture{selfDir: selfDir, peerDir: peerDir}
	f.info = NodeInfoResponse{
		HostUUID: uuid, ClusterUUID: &uuid, TelemetryValid: true, MSSince: fakePeerSampleAgeMillis,
		GPUs: []GPUInfo{{Name: "verified GPU", UtilizationPercent: fakePeerGPUUtilization}},
		Peer: &noderec.PeerMetadata{Name: "owned peer", Addresses: []string{"127.0.0.1"}},
	}
	f.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerMesh.Refresh()
		if _, ok := peerMesh.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if f.respond != nil && f.respond(w, r) {
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(f.info))
	}))
	f.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			f.connections.Add(1)
		}
	}
	f.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		peerMesh.Refresh()
		return peerMesh.ServerTLSConfig().GetConfigForClient(hello)
	}}
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	port := portFromURL(t, f.server.URL)
	f.info.Peer.Services = map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port, noderec.ServiceOllama: fakePeerPort}
	f.raw = RawNode{ID: "unverified name", Host: "peer.local.", Addresses: []string{"127.0.0.1"},
		TXT: []string{"uuid=" + uuid, "cluster-uuid=" + uuid, fmt.Sprintf("ni=%d", port), "ol=1"}}
	f.daemon = newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.1")
	f.daemon.mesh = mesh
	f.daemon.clusterDir = selfDir
	// Trust reload may resolve local identity. Keep that lookup inside this
	// fixture rather than the developer's default application directory.
	f.daemon.baseDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(f.daemon.baseDir, "node-id.json"), []byte(`{"node_uuid":"bc3b42fd-0371-4038-89ff-34eff3ef7305"}`), 0o600))
	f.daemon.modelsClients = clustertrust.NewPeerClientPool(mesh, modelsFetchTimeout)
	t.Cleanup(f.daemon.modelsClients.CloseIdle)
	f.daemon.nodeInfoClients = newNodeInfoClients(mesh)
	t.Cleanup(f.daemon.nodeInfoClients.CloseIdle)
	return f
}

func TestManualPeerHints_PublishVerifiedServicesWithoutMulticast(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.Peer.Addresses = []string{"192.0.2.18"}
	f.info.Peer.Services[noderec.ServiceVLLM] = 8800
	f.info.Peer.Services[noderec.ServiceEngineControl] = 15123
	hint := f.manualPeerHint("localhost")

	f.setManualPeerHints(t, hint)
	require.Empty(t, f.daemon.dir.snapshot(""), "an endpoint hint needs its own authenticated read")
	f.daemon.refreshCandidatesOnce(context.Background())

	nodes := f.daemon.dir.snapshot(noderec.ServiceEngineControl)
	require.Len(t, nodes, 1)
	peer := nodes[0]
	assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", peer.HostUUID)
	assert.Equal(t, hint.DiscoveryRecordID, peer.DiscoveryRecordID)
	assert.Equal(t, noderec.IdentityPinned, peer.IdentityVerification)
	assert.Equal(t, []string{"127.0.0.1", "192.0.2.18"}, peer.CandidateIPs())
	assert.Equal(t, 8800, peer.Services[noderec.ServiceVLLM].Port)
	assert.Equal(t, 15123, peer.Services[noderec.ServiceEngineControl].Port)

	require.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peer.HostUUID, peer.CandidateIPs(), hint.NodeInfoPort))
	current, ok := f.daemon.dir.get(peer.HostUUID)
	require.True(t, ok)
	assert.Equal(t, peer.CandidateIPs(), current.CandidateIPs())
}

func TestManualPeerHints_ResolveConfiguredHostnameAgainAfterPeerReadFails(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	hint := f.manualPeerHint("localhost")
	configuredHost := net.JoinHostPort(hint.Address, strconv.Itoa(hint.NodeInfoPort))
	var configuredReads atomic.Int32
	var unavailable atomic.Bool
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Host == configuredHost {
			configuredReads.Add(1)
		}
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	f.setManualPeerHints(t, hint)
	f.daemon.refreshCandidatesOnce(context.Background())
	peer, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	require.Equal(t, int32(1), configuredReads.Load())

	// A canonical refresh dials the remembered IP. If it stops responding,
	// retrying the hostname can discover the peer's new address.
	unavailable.Store(true)
	assert.False(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peer.HostUUID, peer.CandidateIPs(), hint.NodeInfoPort))
	unavailable.Store(false)
	f.daemon.refreshCandidatesOnce(context.Background())

	assert.Equal(t, int32(2), configuredReads.Load())
	assert.Len(t, f.daemon.dir.snapshot(""), 1)
}

func TestManualPeerHints_RemovalPreservesMulticastPeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.Peer.Addresses = []string{"192.0.2.18"}
	f.discover(t)
	hint := f.manualPeerHint("127.0.0.1")

	f.setManualPeerHints(t, hint)
	f.daemon.refreshCandidatesOnce(context.Background())

	nodes := f.daemon.dir.snapshot("")
	require.Len(t, nodes, 1)
	assert.Equal(t, []string{"127.0.0.1", "192.0.2.18"}, nodes[0].CandidateIPs())

	f.setManualPeerHints(t)

	nodes = f.daemon.dir.snapshot("")
	require.Len(t, nodes, 1)
	assert.Equal(t, hint.DiscoveryRecordID, nodes[0].DiscoveryRecordID)
	// The independently authenticated multicast observation still supplies loopback.
	assert.Equal(t, []string{"127.0.0.1", "192.0.2.18"}, nodes[0].CandidateIPs())
}

func TestManualPeerHints_SkipRetiredProofs(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	hint := f.manualPeerHint("127.0.0.1")
	clustertrusttest.WritePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.daemon.mesh.Refresh()
	require.NotEqual(t, hint.DiscoveryRecordID, f.daemon.mesh.PeerRecordID("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"))

	f.setManualPeerHints(t, hint)
	f.daemon.refreshCandidatesOnce(context.Background())

	assert.Empty(t, f.daemon.dir.snapshot(""))
	assert.Zero(t, f.connections.Load())
}

func TestManualPeerHints_ExpireOfflineServicesAndRecoverWithTheSamePin(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	var offline atomic.Bool
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	hint := f.manualPeerHint("127.0.0.1")
	f.setManualPeerHints(t, hint)
	f.daemon.refreshCandidatesOnce(t.Context())
	peer, ok := f.daemon.dir.get(hint.HostUUID)
	require.True(t, ok)

	offline.Store(true)
	f.daemon.refreshTelemetryOnce(t.Context())
	_, ok = f.daemon.dir.get(hint.HostUUID)
	require.True(t, ok, "a brief outage preserves the verified peer")
	f.daemon.nodeInfoStatus[hint.HostUUID] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-2 * retainedPeerGrace)}
	require.False(t, f.daemon.refreshNodeTelemetryCandidates(t.Context(), hint.HostUUID, peer.CandidateIPs(), hint.NodeInfoPort))
	_, ok = f.daemon.dir.get(hint.HostUUID)
	assert.False(t, ok, "an offline peer's saved address cannot keep its services live")
	assert.Equal(t, hint.DiscoveryRecordID, f.daemon.mesh.PeerRecordID(hint.HostUUID))

	offline.Store(false)
	f.daemon.refreshCandidatesOnce(t.Context())
	recovered, ok := f.daemon.dir.get(hint.HostUUID)
	require.True(t, ok)
	assert.Equal(t, peer.DiscoveryRecordID, recovered.DiscoveryRecordID)
	assert.Equal(t, peer.Services, recovered.Services)
}

func TestManualPeerHints_ReplaceOldDialAddressAndServicePortsAfterMove(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.Peer.Addresses = []string{"192.0.2.90"}
	before := f.manualPeerHint("127.0.0.1")
	f.setManualPeerHints(t, before)
	f.daemon.refreshCandidatesOnce(t.Context())
	old, ok := f.daemon.dir.get(before.HostUUID)
	require.True(t, ok)
	require.Equal(t, before.Address, old.IP)
	f.server.Close()

	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		listener, err = net.Listen("tcp4", "127.0.0.2:0")
		require.NoError(t, err, "a second loopback endpoint is required for the address move")
	}
	server := httptest.NewUnstartedServer(f.server.Config.Handler)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.TLS = f.server.TLS.Clone()
	port := listener.Addr().(*net.TCPAddr).Port
	f.info.Peer.Services = map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port, noderec.ServiceVLLM: 39001}
	server.StartTLS()
	t.Cleanup(server.Close)
	after := f.manualPeerHint(listener.Addr().(*net.TCPAddr).IP.String())
	f.setManualPeerHints(t, before, after)
	f.daemon.refreshCandidatesOnce(t.Context())

	current, ok := f.daemon.dir.get(after.HostUUID)
	require.True(t, ok)
	assert.Equal(t, old.DiscoveryRecordID, current.DiscoveryRecordID)
	assert.Equal(t, []string{after.Address, "192.0.2.90"}, current.CandidateIPs())
	assert.Equal(t, 39001, current.Services[noderec.ServiceVLLM].Port)
	assert.False(t, current.HasService(noderec.ServiceOllama))
}

func TestPeerRefresh_DropsOldDialAddressAfterAuthenticatedFailover(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	port := portFromURL(t, f.server.URL)
	listener, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err != nil {
		listener, err = net.Listen("tcp4", net.JoinHostPort("127.0.0.2", strconv.Itoa(port)))
		require.NoError(t, err)
	}
	newIP := listener.Addr().(*net.TCPAddr).IP.String()
	other := httptest.NewUnstartedServer(f.server.Config.Handler)
	require.NoError(t, other.Listener.Close())
	other.Listener, other.TLS = listener, f.server.TLS.Clone()
	other.StartTLS()
	t.Cleanup(other.Close)
	f.info.Peer.Addresses = []string{newIP}
	f.discover(t)
	peer, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	require.Equal(t, []string{"127.0.0.1", newIP}, peer.CandidateIPs())
	f.server.Close()

	require.True(t, f.daemon.refreshNodeTelemetryCandidates(t.Context(), peer.HostUUID, peer.CandidateIPs(), port))
	current, ok := f.daemon.dir.get(peer.HostUUID)
	require.True(t, ok)
	require.Equal(t, []string{newIP}, current.CandidateIPs())
	require.Equal(t, peer.DiscoveryRecordID, current.DiscoveryRecordID)
}

func TestManualPeerHints_SlowResponseCannotRollBackNewerInventory(t *testing.T) {
	t.Run("manual response arrives after multicast refresh", func(t *testing.T) {
		checkOverlappingPeerReads(t, true)
	})
	t.Run("multicast response arrives after manual refresh", func(t *testing.T) {
		checkOverlappingPeerReads(t, false)
	})
}

func checkOverlappingPeerReads(t *testing.T, manualFirst bool) {
	t.Helper()
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	started, resume := make(chan struct{}), make(chan struct{})
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		close(started)
		select {
		case <-resume:
			return false
		case <-r.Context().Done():
			return true
		}
	}
	discover := func(manual bool, port int) {
		if manual {
			hint := f.manualPeerHint("127.0.0.1")
			hint.NodeInfoPort = port
			f.setManualPeerHints(t, hint)
			return
		}
		f.raw.TXT = []string{"uuid=" + f.info.HostUUID, "cluster-uuid=" + f.info.HostUUID, fmt.Sprintf("ni=%d", port)}
		f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: f.raw})
	}
	discover(manualFirst, f.info.Peer.Services[noderec.ServiceNodeInfo])
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.daemon.refreshCandidatesOnce(ctx)
	}()
	select {
	case <-started:
	case <-time.After(nodeInfoFetchTimeout):
		t.Fatal("first request did not reach the original endpoint")
	}

	// The same pinned peer advertises a new endpoint while the first read waits.
	next := f.info
	metadata := *f.info.Peer
	next.Peer = &metadata
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(next))
	}))
	server.TLS = f.server.TLS.Clone()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	next.Peer.Services = map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port, noderec.ServiceVLLM: 39001}
	server.StartTLS()
	t.Cleanup(server.Close)
	discover(!manualFirst, port)
	f.daemon.refreshCandidatesOnce(ctx)
	requireCurrent := func() {
		t.Helper()
		peer, ok := f.daemon.dir.get(next.HostUUID)
		require.True(t, ok)
		require.Equal(t, port, peer.Services[noderec.ServiceNodeInfo].Port)
		require.Equal(t, 39001, peer.Services[noderec.ServiceVLLM].Port)
		require.False(t, peer.HasService(noderec.ServiceOllama))
	}
	requireCurrent()
	close(resume)
	select {
	case <-done:
	case <-time.After(nodeInfoFetchTimeout):
		t.Fatal("first request did not finish")
	}
	requireCurrent()
	require.Len(t, f.daemon.dir.snapshot(""), 1, "the verified peer should replace the provisional discovery")
}

func TestManualPeerHints_IgnoreResponseAfterHintIsRemoved(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	started := make(chan struct{})
	resume := make(chan struct{})
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		close(started)
		select {
		case <-resume:
			return false
		case <-r.Context().Done():
			return true
		}
	}
	f.setManualPeerHints(t, f.manualPeerHint("127.0.0.1"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		f.daemon.refreshCandidatesOnce(ctx)
	}()
	select {
	case <-started:
	case <-time.After(nodeInfoFetchTimeout):
		t.Fatal("manual peer request never reached node-info")
	}
	f.setManualPeerHints(t)
	close(resume)
	select {
	case <-finished:
	case <-time.After(nodeInfoFetchTimeout):
		t.Fatal("manual peer request did not finish after removal")
	}

	assert.Empty(t, f.daemon.dir.snapshot(""))
}

func (f *discoveryPeerFixture) manualPeerHint(address string) noderec.ManualPeerHint {
	return noderec.ManualPeerHint{
		HostUUID:          f.info.HostUUID,
		Address:           address,
		NodeInfoPort:      f.info.Peer.Services[noderec.ServiceNodeInfo],
		DiscoveryRecordID: f.daemon.mesh.PeerRecordID(f.info.HostUUID),
	}
}

func (f *discoveryPeerFixture) setManualPeerHints(t *testing.T, hints ...noderec.ManualPeerHint) {
	t.Helper()
	params, err := json.Marshal(noderec.ManualPeerHintsParams{Hints: hints})
	require.NoError(t, err)
	require.True(t, f.daemon.handle(&Message{Method: noderec.MethodSetManualPeerHints, Params: params}))
}

func TestDiscovery_ReplacesUnverifiedDiscoveryWithVerifiedPeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, noderec.IdentityPinned, node.IdentityVerification)
	assert.True(t, node.Trusted)
	assert.NotEqual(t, nodeDiscoveryRecordID(f.raw), node.DiscoveryRecordID)
	assert.Equal(t, "owned peer", node.Name)
	assert.Equal(t, fakePeerPort, node.Services[noderec.ServiceOllama].Port)
	assert.Equal(t, f.info.GPUs, node.GPUs)
	assert.Len(t, f.daemon.dir.snapshot(""), 1)
}

// A promoted peer's record ID comes from the local certificate pin
// (Mesh.PeerRecordID), never from the observation hash, so the SRV target stays
// out of a verified identity on both sides of promotion. This test guards that
// rule rather than reproducing the defect: it passes whether or not raw.Host is
// a hash input, because nothing on the pinning path reads that field. The tests
// that do fail while the SRV target is hashed are
// TestToDirectoryNode_DoesNotHashTheSRVTarget and
// TestNodeDiscoveryRecordID_IgnoresTheSRVTarget in directory_test.go.
func TestDiscovery_PinnedPeerRecordIDIgnoresTheSRVTarget(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	pinned, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok, "the pinned peer is missing from the directory")
	require.Equal(t, noderec.IdentityPinned, pinned.IdentityVerification)
	require.Equal(t, f.daemon.mesh.PeerRecordID("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"), pinned.DiscoveryRecordID)
	assert.False(t, strings.HasPrefix(pinned.DiscoveryRecordID, "observation:"),
		"a verified record must not carry the unverified observation prefix (%q)", pinned.DiscoveryRecordID)

	// Announce the same connection candidate again, under another SRV target.
	f.raw.Host = "another-host.local."
	f.discover(t)

	again, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok, "the peer disappeared after re-announcing a different host label")
	assert.Equal(t, pinned.DiscoveryRecordID, again.DiscoveryRecordID,
		"the host label moved a verified record's ID")
	snapshot := f.daemon.dir.snapshot("")
	assert.Len(t, snapshot, 1, "the host label left a second record behind (%v)", snapshot)
}

// Authenticate a real pinned test peer and inspect the scanner's outbound
// notifications. Exactly one full hardware snapshot must carry that verified
// record's identity and the hardware supplied by its authenticated response.
func TestDiscovery_PublishesAuthenticatedHardwareSnapshots(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	f.discover(t)

	codec := NewCodec(&output)
	var snapshots int
	for {
		message, err := codec.Read()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if message.Method != "discovery:node-info" {
			continue
		}
		type hardwareSnapshot struct {
			DiscoveryRecordID    string                       `json:"discoveryRecordId"`
			IdentityVerification noderec.IdentityVerification `json:"identityVerification"`
			Info                 noderec.NodeInfo             `json:"info"`
		}
		var snapshot hardwareSnapshot
		require.NoError(t, json.Unmarshal(message.Params, &snapshot))
		assert.Equal(t, f.daemon.mesh.PeerRecordID("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"), snapshot.DiscoveryRecordID)
		assert.Equal(t, noderec.IdentityPinned, snapshot.IdentityVerification)
		assert.Equal(t, f.info.GPUs, snapshot.Info.GPUs)
		snapshots++
	}
	assert.Equal(t, 1, snapshots)
}

type delayedNodeEventsWriter struct {
	bytes.Buffer
}

func (w *delayedNodeEventsWriter) Write(frame []byte) (int, error) {
	var message Message
	if err := json.Unmarshal(frame, &message); err != nil {
		return 0, err
	}
	if message.Method == noderec.NotifyNodeDiscovered {
		time.Sleep(100 * time.Millisecond)
	}
	return w.Buffer.Write(frame)
}

// Delay the directory notification ahead of the hardware notification by
// 100 ms. The later snapshot must include that delay in its GPU sample age,
// preventing a blocked notification write from making old data look fresh.
func TestDiscovery_SnapshotAgeIncludesNotificationWait(t *testing.T) {
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	f := newDiscoveryPeerFixture(t, peerUUID)
	output := &delayedNodeEventsWriter{}
	f.daemon.codec = NewCodec(output)

	f.discover(t)

	decoder := json.NewDecoder(&output.Buffer)
	var snapshot noderec.NodeInfoEvent
	for decoder.More() {
		var message Message
		require.NoError(t, decoder.Decode(&message))
		if message.Method == noderec.NotifyNodeInfo {
			require.NoError(t, json.Unmarshal(message.Params, &snapshot))
		}
	}
	assert.Equal(t, peerUUID, snapshot.HostUUID)
	// The wait is measured with time.Now, which can read the 100 ms delay up
	// to one clock tick short on Windows.
	assert.GreaterOrEqual(t, snapshot.Info.MSSince, int64(fakePeerSampleAgeMillis+100)-clocktest.Tick().Milliseconds())
}

func TestDiscovery_FetchesModelsAfterAuthentication(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.Peer.Services[noderec.ServiceEngineManager] = portFromURL(t, f.server.URL)
	type modelResponse struct {
		Models         []string            `json:"models"`
		ModelsByEngine map[string][]string `json:"modelsByEngine"`
		LoadedByEngine map[string][]string `json:"loadedByEngine"`
	}
	response := modelResponse{
		Models:         []string{"reported-model"},
		ModelsByEngine: map[string][]string{"ollama": {"reported-model"}},
		LoadedByEngine: map[string][]string{"ollama": {"reported-model"}},
	}
	requested := make(chan struct{}, 1)
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/models" {
			return false
		}
		node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
		assert.True(t, ok, "models require an authenticated peer")
		assert.Equal(t, noderec.IdentityPinned, node.IdentityVerification)
		requested <- struct{}{}
		assert.NoError(t, json.NewEncoder(w).Encode(response))
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		f.daemon.refreshPeersLoop(ctx)
	}()
	f.discover(t)
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "authentication did not trigger model inventory before the periodic refresh")
	}
	// The refresh finishes its model update before the loop observes cancellation.
	cancel()
	<-done
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, response.Models, node.Models)
	assert.Equal(t, response.ModelsByEngine, node.ModelsByEngine)
	assert.Equal(t, response.LoadedByEngine, node.LoadedByEngine)
}

func TestDiscovery_ModelEndpointChangeSchedulesRefresh(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.Peer.Services[noderec.ServiceEngineManager] = 14322
	f.discover(t)
	require.Len(t, f.daemon.modelsWake, 1)
	<-f.daemon.modelsWake
	peer, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)

	// Routine inventory samples leave the periodic model schedule alone.
	require.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peer.HostUUID, peer.CandidateIPs(), peer.Services[noderec.ServiceNodeInfo].Port))
	require.Empty(t, f.daemon.modelsWake)
	f.info.Peer.Services[noderec.ServiceEngineManager] = 14323

	require.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peer.HostUUID, peer.CandidateIPs(), peer.Services[noderec.ServiceNodeInfo].Port))

	assert.Len(t, f.daemon.modelsWake, 1, "the new endpoint must be refreshed before the next periodic sweep")
}

func TestDiscovery_SpoofedClaimsCannotChangeVerifiedPeers(t *testing.T) {
	// clusterUuid is the peer's node UUID from its cluster identity.
	test := func(name, hostClaim, clusterUUIDClaim string) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			f.discover(t)
			before, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			require.True(t, ok, "established peer must exist")
			var publicReads atomic.Int32
			rogue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				publicReads.Add(1)
				assert.NoError(t, json.NewEncoder(w).Encode(NodeInfoResponse{HostUUID: hostClaim, ClusterUUID: &clusterUUIDClaim, TelemetryValid: true, GPUs: []GPUInfo{{Name: "forged idle GPU"}}}))
			}))
			t.Cleanup(rogue.Close)
			raw := RawNode{ID: "owned peer", Addresses: []string{"127.0.0.1"}, TXT: []string{"uuid=" + hostClaim, fmt.Sprintf("ni=%d", portFromURL(t, rogue.URL)), "ol=2"}}
			if clusterUUIDClaim != "" {
				raw.TXT = append(raw.TXT, "cluster-uuid="+clusterUUIDClaim)
			}
			f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: raw})
			f.daemon.refreshCandidatesOnce(context.Background())
			after, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			require.True(t, present)
			assert.Equal(t, before, after, "rogue discovery must preserve the established peer")
			var unverified int
			for _, node := range f.daemon.dir.snapshot("") {
				if node.DiscoveryRecordID == nodeDiscoveryRecordID(raw) {
					unverified++
					assert.False(t, node.Trusted)
					assert.Equal(t, noderec.IdentityUnverified, node.IdentityVerification)
					assert.Empty(t, node.GPUs)
				}
			}
			assert.Equal(t, 1, unverified)
			assert.Equal(t, int32(0), publicReads.Load())
			f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: raw})
			after, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			require.True(t, present)
			assert.Equal(t, before, after, "rogue removal must preserve the established peer")
		})
	}
	test("copied host and cluster UUIDs", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	test("copied host UUID without cluster UUID", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "")
	test("copied host UUID with another cluster UUID", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "other-peer")
	test("new host UUID with copied cluster UUID", "3b007899-b14d-4a9e-8b88-875c33f1a80c", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
}

// discover reports the peer's announcement and waits for authentication attempts.
func (f *discoveryPeerFixture) discover(t *testing.T) {
	t.Helper()
	f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: f.raw})
	f.daemon.refreshCandidatesOnce(context.Background())
}

// refreshCandidatesOnce starts pending authentication attempts with the normal
// concurrency limit, then waits for them to finish so tests can check the result.
func (d *daemon) refreshCandidatesOnce(ctx context.Context) {
	sem := make(chan struct{}, telemetryRefreshConcurrency)
	var workers sync.WaitGroup
	d.dispatchCandidates(ctx, sem, &workers)
	workers.Wait()
}

// rescheduleAuthenticationFailure checks that dispatch recorded its failure,
// then moves the retry deadline using the gate's explicit timestamps. Tests can
// examine pending and expired retries without relying on wall-clock delays.
func (f *discoveryPeerFixture) rescheduleAuthenticationFailure(t *testing.T, checkedAt, finishedAt time.Time) {
	t.Helper()
	id := nodeDiscoveryRecordID(f.raw)
	candidate := f.daemon.candidates[id]
	require.NotNil(t, candidate)
	node := candidate.node
	target := telemetryTargetKey(node.CandidateIPs(), node.Services[noderec.ServiceNodeInfo].Port) + node.ClusterUUID
	_, due := f.daemon.authRetries.claim(id, target, checkedAt)
	require.False(t, due, "failed authentication must establish backoff")
	token, due := f.daemon.authRetries.claim(id, target, time.Now().Add(24*time.Hour))
	require.True(t, due, "completed authentication must release its active attempt")
	f.daemon.authRetries.finish(id, token, false, finishedAt)
}

// Repeated observations of the same failing endpoint must retain its retry deadline.
func TestAuthenticationDispatch_AnnouncementUpdatesPreserveBackoff(t *testing.T) {
	test := func(name string, extraTXT []string) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			var reads atomic.Int32
			f.respond = func(w http.ResponseWriter, _ *http.Request) bool {
				reads.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			startedAt := time.Now()
			f.discover(t)
			require.Equal(t, int32(1), reads.Load())
			f.rescheduleAuthenticationFailure(t, startedAt, time.Now().Add(time.Hour))
			f.daemon.refreshCandidatesOnce(context.Background())
			require.Equal(t, int32(1), reads.Load(), "repeated dispatch must wait for the retry deadline")

			updated := f.raw
			updated.TXT = append(append([]string(nil), f.raw.TXT...), extraTXT...)
			f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})
			f.daemon.refreshCandidatesOnce(context.Background())

			assert.Equal(t, int32(1), reads.Load(), "an unchanged node-info endpoint must keep its backoff")
		})
	}
	test("same announcement", nil)
	test("unrelated service changes", []string{"er=14319"})
}

// A failed candidate must be reconsidered after backoff without another announcement.
func TestAuthenticationDispatch_RetriesCandidateAfterBackoff(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	var reads atomic.Int32
	f.respond = func(w http.ResponseWriter, _ *http.Request) bool {
		reads.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	startedAt := time.Now()
	f.discover(t)
	require.Equal(t, int32(1), reads.Load())
	f.rescheduleAuthenticationFailure(t, startedAt, time.Now().Add(time.Hour))
	f.daemon.refreshCandidatesOnce(context.Background())
	require.Equal(t, int32(1), reads.Load(), "failed candidate retried before backoff")

	f.rescheduleAuthenticationFailure(t, startedAt, time.Now().Add(-time.Hour))
	f.daemon.refreshCandidatesOnce(context.Background())
	assert.Equal(t, int32(2), reads.Load(), "candidate must retry after its deadline without another announcement")
}

// A failed old endpoint must not delay authentication of a newly announced endpoint.
func TestAuthenticationDispatch_ChangedEndpointCanAuthenticateDuringBackoff(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	oldURL, err := url.Parse(f.server.URL)
	require.NoError(t, err)
	var oldReads, newReads atomic.Int32
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Host == oldURL.Host {
			oldReads.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		newReads.Add(1)
		return false
	}
	startedAt := time.Now()
	f.discover(t)
	require.Equal(t, int32(1), oldReads.Load())
	f.rescheduleAuthenticationFailure(t, startedAt, time.Now().Add(time.Hour))

	replacement := httptest.NewUnstartedServer(f.server.Config.Handler)
	replacement.TLS = f.server.TLS
	replacement.StartTLS()
	t.Cleanup(replacement.Close)
	port := portFromURL(t, replacement.URL)
	f.info.Peer.Services[noderec.ServiceNodeInfo] = port
	updated := f.raw
	updated.TXT = append([]string(nil), f.raw.TXT...)
	for i, field := range updated.TXT {
		if strings.HasPrefix(field, "ni=") {
			updated.TXT[i] = fmt.Sprintf("ni=%d", port)
		}
	}
	f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})
	f.daemon.refreshCandidatesOnce(context.Background())

	assert.Equal(t, int32(1), oldReads.Load(), "old endpoint must remain backed off")
	assert.Equal(t, int32(1), newReads.Load())
	node, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.Equal(t, noderec.IdentityPinned, node.IdentityVerification)
	assert.Equal(t, port, node.Services[noderec.ServiceNodeInfo].Port)
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port := splitHostPort(t, ln.Addr().String())
	require.NoError(t, ln.Close())
	return port
}

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err, "address %q", addr)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err, "port %q", portStr)
	return host, port
}

func TestDiscovery_RejectsMissingOrInvalidPeerDetails(t *testing.T) {
	test := func(name string, change func(*NodeInfoResponse)) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			change(&f.info)
			f.discover(t)
			_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			assert.False(t, present)
			nodes := f.daemon.dir.snapshot("")
			require.Len(t, nodes, 1)
			assert.False(t, nodes[0].Trusted)
			assert.Empty(t, nodes[0].GPUs)
		})
	}
	test("another host UUID", func(info *NodeInfoResponse) { info.HostUUID = "other-peer" })
	test("another cluster UUID", func(info *NodeInfoResponse) { uuid := "other-peer"; info.ClusterUUID = &uuid })
	test("missing host identity", func(info *NodeInfoResponse) { info.HostUUID = "" })
	test("missing cluster UUID", func(info *NodeInfoResponse) { info.ClusterUUID = nil })
	test("missing peer metadata", func(info *NodeInfoResponse) { info.Peer = nil })
	test("invalid address", func(info *NodeInfoResponse) { info.Peer.Addresses = []string{"not-an-IP"} })
	test("missing name", func(info *NodeInfoResponse) { info.Peer.Name = "" })
	test("missing node-info port", func(info *NodeInfoResponse) { delete(info.Peer.Services, noderec.ServiceNodeInfo) })
	test("invalid service port", func(info *NodeInfoResponse) { info.Peer.Services[noderec.ServiceOllama] = 65536 })
}

func TestDiscovery_RejectsCertificatesThatDoNotMatchExpectedPeer(t *testing.T) {
	const expectedPeerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"

	test := func(name, presentedUUID string) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, expectedPeerUUID)
			wrongDir := t.TempDir()
			clustertrusttest.Join(t, wrongDir, "test-cluster", presentedUUID)
			// Keep the expected peer's original pin, even when the presented UUID
			// is also trusted. Another trusted peer cannot authenticate this one.
			writePinFromCert(t, f.selfDir, presentedUUID, filepath.Join(wrongDir, "node.crt"))
			writePinFromCert(t, f.selfDir, expectedPeerUUID, filepath.Join(f.peerDir, "node.crt"))
			wrongMesh := clustertrust.Open(wrongDir)
			f.server.TLS.GetConfigForClient = wrongMesh.ServerTLSConfig().GetConfigForClient
			f.discover(t)
			_, present := f.daemon.dir.get(expectedPeerUUID)
			assert.False(t, present)
		})
	}
	test("new certificate for same UUID does not match saved certificate", expectedPeerUUID)
	test("saved certificate belongs to another peer", "other-peer")
}

func TestDiscovery_DiscardsResultsInvalidatedDuringRead(t *testing.T) {
	test := func(name string, invalidate func(*testing.T, *discoveryPeerFixture)) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			f.invalidateDuringRead(t, invalidate, func() { f.discover(t) })
			_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			assert.False(t, present)
			key := hostKey{recordKey: nodeDiscoveryRecordID(f.raw), service: noderec.ServiceNodeInfo}
			assert.Empty(t, f.daemon.enrichHosts.get(key), "invalidated responses must not retain candidate address memory")
		})
	}
	test("saved peer certificate removed", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.RemovePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	})
	test("saved peer certificate replaced", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.WritePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	})
	test("local node leaves cluster", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.RemovePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
		require.NoError(t, os.Remove(filepath.Join(f.selfDir, "admission.json")))
	})
	test("local certificate replaced", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.WriteKeypair(t, f.selfDir, "bc3b42fd-0371-4038-89ff-34eff3ef7305")
	})
	test("local node readmitted with the same certificate", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.WriteAdmission(t, f.selfDir, "test-cluster", 2)
	})
	test("discovery removed", func(t *testing.T, f *discoveryPeerFixture) {
		f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: f.raw})
	})
}

// invalidateDuringRead holds the HTTP response while the test invalidates its result.
// File setup and its fatal assertions run on the test goroutine.
func (f *discoveryPeerFixture) invalidateDuringRead(t *testing.T, invalidate func(*testing.T, *discoveryPeerFixture), read func()) {
	t.Helper()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	f.respond = func(http.ResponseWriter, *http.Request) bool {
		close(entered)
		<-release
		return false
	}
	t.Cleanup(func() { unblock(); <-done })
	go func() {
		defer close(done)
		read()
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "inventory request did not reach the server")
	}
	invalidate(t, f)
	unblock()
	<-done
}

func TestDiscovery_PendingAnnouncementDoesNotDuplicateVerifiedPeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	peer, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	updated := f.raw
	updated.TXT = append(append([]string(nil), f.raw.TXT...), "er=14319")
	require.Equal(t, nodeDiscoveryRecordID(f.raw), nodeDiscoveryRecordID(updated))
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})

	assert.Equal(t, []noderec.DirectoryNode{peer}, f.daemon.dir.snapshot(""))
	assert.Empty(t, output.Bytes(), "pending reauthentication must not publish another row")
}

// A verified peer hides its original unverified announcement. Withdrawing that
// proof must restore the pairing candidate without waiting for the announcement's
// TXT record to change.
func TestDiscovery_TrustChangesRestoreUnverifiedObservations(t *testing.T) {
	test := func(name string, changeTrust func(*testing.T, *discoveryPeerFixture)) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			f.discover(t)
			var output bytes.Buffer
			f.daemon.codec = NewCodec(&output)
			changeTrust(t, f)

			f.daemon.reloadTrust()

			_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			assert.False(t, present, "the previous verified record must be withdrawn")
			// Restore announcement claims without carrying authenticated hardware
			// or model inventory into the unverified pairing row.
			observation, present := f.daemon.dir.get(nodeDiscoveryRecordID(f.raw))
			require.True(t, present, "the still-announced node must be available for pairing")
			assert.Equal(t, noderec.IdentityUnverified, observation.IdentityVerification)
			assert.Equal(t, f.raw.ID, observation.Name)
			assert.False(t, observation.Trusted)
			assert.Empty(t, observation.GPUs)
			assert.Empty(t, observation.Models)

			// Directory state alone is insufficient: broker subscribers need the
			// verified removal followed by the unverified discovery.
			var methods []string
			decoder := json.NewDecoder(&output)
			for decoder.More() {
				var message Message
				require.NoError(t, decoder.Decode(&message))
				var event noderec.NodeEvent
				require.NoError(t, json.Unmarshal(message.Params, &event))
				if event.Node.HostUUID == "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d" {
					methods = append(methods, message.Method)
				}
			}
			assert.Equal(t, []string{noderec.NotifyNodeRemoved, noderec.NotifyNodeDiscovered}, methods)
		})
	}
	test("peer pin removed", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.RemovePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	})
	test("local node leaves", func(t *testing.T, f *discoveryPeerFixture) {
		require.NoError(t, os.Remove(filepath.Join(f.selfDir, "admission.json")))
	})
	// Reusing certificates does not preserve proof across separate admissions.
	test("same certificates readmitted", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.WriteAdmission(t, f.selfDir, "test-cluster", 2)
	})
}

func TestDiscovery_ChangedUUIDClaimRemainsUnverified(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	updated := f.raw
	updated.TXT = append(append([]string(nil), f.raw.TXT...), "uuid=another-host")

	f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})

	observation, present := f.daemon.dir.get(nodeDiscoveryRecordID(updated))
	require.True(t, present)
	assert.Equal(t, "another-host", observation.HostUUID)
	assert.Equal(t, noderec.IdentityUnverified, observation.IdentityVerification)
	peer, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.Equal(t, noderec.IdentityPinned, peer.IdentityVerification)
}

func TestDiscovery_StaleAssociationDoesNotHideObservation(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	clustertrusttest.WriteAdmission(t, f.selfDir, "test-cluster", 2)

	// Observe the announcement before the periodic trust reconciliation runs.
	f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: f.raw})

	observation, present := f.daemon.dir.get(nodeDiscoveryRecordID(f.raw))
	require.True(t, present)
	assert.Equal(t, noderec.IdentityUnverified, observation.IdentityVerification)
}

func TestDiscovery_ObservationExpiryClearsCandidateAndRetainsAvailablePeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	// Discovery expiry is unauthenticated. Even old cached availability must
	// leave the verified peer in place until its own sampling loop checks it.
	f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-2 * retainedPeerGrace)}
	recordID := nodeDiscoveryRecordID(f.raw)
	key := hostKey{recordKey: recordID, service: noderec.ServiceNodeInfo}
	require.NotEmpty(t, f.daemon.enrichHosts.get(key))

	f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: f.raw})

	assert.Empty(t, f.daemon.enrichHosts.get(key))
	assert.Nil(t, f.daemon.candidates[recordID])
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present, "discovery expiry must not remove a verified peer")
	f.daemon.refreshTelemetryOnce(t.Context())
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.True(t, present, "a successful authenticated read keeps the peer available")
}

func TestDiscovery_ReauthenticatesAfterSavedCertificateChanges(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	previous, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	clustertrusttest.WriteKeypair(t, f.peerDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	writePinFromCert(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", filepath.Join(f.peerDir, "node.crt"))
	f.daemon.reloadTrust()
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
	f.daemon.refreshCandidatesOnce(context.Background())
	node, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.True(t, node.Trusted)
	assert.NotEqual(t, previous.DiscoveryRecordID, node.DiscoveryRecordID)
}

func TestDiscovery_LocalCertificateReplacementDiscardsVerifiedInventory(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)

	clustertrusttest.WriteKeypair(t, f.selfDir, "bc3b42fd-0371-4038-89ff-34eff3ef7305")
	f.daemon.reloadTrust()

	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
}

type heldModelResponseTransport struct {
	http.RoundTripper
	closed  chan<- struct{}
	release <-chan struct{}
}

func (transport heldModelResponseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.RoundTripper.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &heldModelResponseBody{ReadCloser: response.Body, closed: transport.closed, release: transport.release}
	return response, nil
}

type heldModelResponseBody struct {
	io.ReadCloser
	closed  chan<- struct{}
	release <-chan struct{}
}

func (body *heldModelResponseBody) Close() error {
	err := body.ReadCloser.Close()
	close(body.closed)
	<-body.release
	return err
}

func TestDiscovery_DiscardsModelResponseAfterSavedCertificateReplacement(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	port := portFromURL(t, f.server.URL)
	f.info.Peer.Services[noderec.ServiceEngineManager] = port
	type modelResponse struct {
		Models         []string            `json:"models"`
		ModelsByEngine map[string][]string `json:"modelsByEngine"`
		LoadedByEngine map[string][]string `json:"loadedByEngine"`
	}
	response := modelResponse{
		Models:         []string{"reported-model"},
		ModelsByEngine: map[string][]string{"ollama": {"reported-model"}},
		LoadedByEngine: map[string][]string{"ollama": {"reported-model"}},
	}
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/models" {
			return false
		}
		assert.NoError(t, json.NewEncoder(w).Encode(response))
		return true
	}
	f.discover(t)
	target, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	client, ok := f.daemon.modelsClients.Client("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok, "authenticated models client must be available")
	closed, release := make(chan struct{}), make(chan struct{})
	// fetchModels closes the body after its certificate check. Pause there so
	// replacement happens after that check but before the directory update.
	client.Transport = heldModelResponseTransport{RoundTripper: client.Transport, closed: closed, release: release}
	changed := make(chan bool, 1)
	done := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { unblock(); <-done })
	go func() {
		defer close(done)
		changed <- f.daemon.refreshNodeModels(target)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "model response did not reach the point before directory update")
	}
	clustertrusttest.WriteKeypair(t, f.peerDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	writePinFromCert(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", filepath.Join(f.peerDir, "node.crt"))
	f.daemon.reloadTrust()
	f.discover(t)
	before, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	require.True(t, before.Trusted)
	require.Empty(t, before.Models)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	unblock()
	<-done
	assert.False(t, <-changed, "model response from the replaced certificate must not update the new peer")
	after, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, before, after)
	assert.Empty(t, output.Bytes())
	require.True(t, f.daemon.refreshNodeModels(before))
	after, _ = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.Equal(t, response.Models, after.Models)
	assert.Equal(t, response.ModelsByEngine, after.ModelsByEngine)
	assert.Equal(t, response.LoadedByEngine, after.LoadedByEngine)
}

func TestRefreshNodeModels_AcceptsPinnedPeersWithMultipleAddresses(t *testing.T) {
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	f := newDiscoveryPeerFixture(t, peerUUID)
	port := portFromURL(t, f.server.URL)
	f.info.Peer.Services[noderec.ServiceEngineManager] = port
	f.info.Peer.Addresses = []string{"127.0.0.1", "127.0.0.2"}
	type modelResponse struct {
		Models []string `json:"models"`
	}
	response := modelResponse{Models: []string{"reported-model"}}
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/models" {
			return false
		}
		assert.NoError(t, json.NewEncoder(w).Encode(response))
		return true
	}
	f.discover(t)

	target, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	assert.True(t, f.daemon.refreshNodeModels(target))

	node, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	assert.Equal(t, response.Models, node.Models)
}

func TestDiscovery_DiscardsModelsAfterSecondaryAddressChanges(t *testing.T) {
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	const primaryAddress = "127.0.0.2"

	test := func(name, secondaryAddress string, wantAccepted bool) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, peerUUID)
			port := portFromURL(t, f.server.URL)
			f.info.Peer.Services[noderec.ServiceEngineManager] = port
			// Only the secondary address reaches this peer's server.
			f.info.Peer.Addresses = []string{primaryAddress, "127.0.0.1"}
			type modelResponse struct {
				Models []string `json:"models"`
			}
			response := modelResponse{Models: []string{"reported-model"}}
			f.respond = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/v1/models" {
					return false
				}
				assert.NoError(t, json.NewEncoder(w).Encode(response))
				return true
			}
			f.discover(t)
			original, present := f.daemon.dir.get(peerUUID)
			require.True(t, present)
			client, ok := f.daemon.modelsClients.Client(peerUUID)
			require.True(t, ok)
			closed, release := make(chan struct{}), make(chan struct{})
			client.Transport = heldModelResponseTransport{RoundTripper: client.Transport, closed: closed, release: release}
			changed := make(chan bool, 1)
			done := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(func() { unblock(); <-done })
			go func() {
				defer close(done)
				changed <- f.daemon.refreshNodeModels(original)
			}()
			select {
			case <-closed:
			case <-time.After(8 * time.Second):
				require.FailNow(t, "model response did not reach the point before directory update")
			}

			// Refresh authoritative inventory while the old model result waits to
			// be applied. The primary address, port, and pin remain unchanged.
			f.info.Peer.Addresses = []string{primaryAddress, secondaryAddress}
			require.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peerUUID, original.CandidateIPs(), original.Services[noderec.ServiceNodeInfo].Port))
			before, present := f.daemon.dir.get(peerUUID)
			require.True(t, present)
			wantAddresses := []string{primaryAddress, secondaryAddress}
			if secondaryAddress != "127.0.0.1" {
				wantAddresses = append([]string{"127.0.0.1"}, wantAddresses...)
			}
			require.Equal(t, wantAddresses, before.CandidateIPs())
			var output bytes.Buffer
			f.daemon.codec = NewCodec(&output)

			unblock()
			<-done

			assert.Equal(t, wantAccepted, <-changed)
			after, present := f.daemon.dir.get(peerUUID)
			require.True(t, present)
			if wantAccepted {
				assert.Equal(t, response.Models, after.Models)
				return
			}
			assert.Equal(t, before, after)
			assert.Empty(t, output.Bytes())
		})
	}

	test("unchanged addresses accept the model response", "127.0.0.1", true)
	test("removed secondary address discards the model response", "127.0.0.3", false)
}

func TestDiscovery_DiscardsQueuedModelsForChangedAddresses(t *testing.T) {
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	const primaryAddress = "127.0.0.2"
	f := newDiscoveryPeerFixture(t, peerUUID)
	port := portFromURL(t, f.server.URL)
	f.info.Peer.Services[noderec.ServiceEngineManager] = port
	f.info.Peer.Addresses = []string{primaryAddress, "127.0.0.1"}
	type modelResponse struct {
		Models []string `json:"models"`
	}
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/models" {
			return false
		}
		assert.NoError(t, json.NewEncoder(w).Encode(modelResponse{Models: []string{"obsolete-model"}}))
		return true
	}
	f.discover(t)
	original, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)

	// The model sweep queued the old addresses before receiving new inventory.
	f.info.Peer.Addresses = []string{primaryAddress, "127.0.0.3"}
	require.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), peerUUID, original.CandidateIPs(), original.Services[noderec.ServiceNodeInfo].Port))
	before, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	assert.False(t, f.daemon.refreshNodeModels(original))

	after, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	assert.Equal(t, before, after)
	assert.Empty(t, output.Bytes())
}

func TestDiscovery_DiscardsQueuedModelsAfterReadmission(t *testing.T) {
	const peerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	f := newDiscoveryPeerFixture(t, peerUUID)
	f.info.Peer.Services[noderec.ServiceEngineManager] = portFromURL(t, f.server.URL)
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/models" {
			return false
		}
		assert.NoError(t, json.NewEncoder(w).Encode(modelInventoryResponse{Models: []string{"reported-model"}}))
		return true
	}
	f.discover(t)
	target, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)

	// Queued work keeps its original proof even when readmission leaves the
	// peer's certificate and endpoints unchanged.
	clustertrusttest.WriteAdmission(t, f.selfDir, "test-cluster", 2)
	f.daemon.reloadTrust()
	f.discover(t)
	before, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	require.NotEqual(t, target.DiscoveryRecordID, before.DiscoveryRecordID)
	require.Equal(t, target.CandidateIPs(), before.CandidateIPs())
	require.Equal(t, target.Services, before.Services)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	assert.False(t, f.daemon.refreshNodeModels(target))
	after, present := f.daemon.dir.get(peerUUID)
	require.True(t, present)
	assert.Equal(t, before, after)
	assert.Empty(t, output.Bytes())
	assert.True(t, f.daemon.refreshNodeModels(before))
}

func TestDiscovery_RequiresReauthenticationBeforeReadmittedPeerTelemetry(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	before, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	acceptedAt := f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"].lastAcceptedAt
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	// A fresh read under a new admission must not renew a directory record
	// authenticated under the previous admission, even with the same certificate.
	clustertrusttest.WriteAdmission(t, f.selfDir, "test-cluster", 2)
	assert.False(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), before.HostUUID, before.CandidateIPs(), before.Services[noderec.ServiceNodeInfo].Port))
	after, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.Equal(t, before, after)
	assert.Equal(t, acceptedAt, f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"].lastAcceptedAt)
	assert.Empty(t, output.Bytes())

	f.daemon.reloadTrust()
	f.daemon.refreshCandidatesOnce(context.Background())
	after, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.NotEqual(t, before.DiscoveryRecordID, after.DiscoveryRecordID)
	assert.True(t, f.daemon.refreshNodeTelemetryCandidates(context.Background(), after.HostUUID, after.CandidateIPs(), after.Services[noderec.ServiceNodeInfo].Port))
}

func TestDiscovery_RefreshesOnlyAuthenticatedInventory(t *testing.T) {
	const updatedPort = 11435
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.info.Peer.Name = "updated owned name"
	f.info.Peer.Services[noderec.ServiceOllama] = updatedPort
	f.info.CPU = &CPUInfo{Name: "updated CPU"}
	f.daemon.refreshTelemetryOnce(context.Background())
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, f.info.Peer.Name, node.Name)
	assert.Equal(t, updatedPort, node.Services[noderec.ServiceOllama].Port)
	assert.Equal(t, f.info.CPU, node.CPU)
	f.server.Close()
	f.daemon.refreshTelemetryOnce(context.Background())
	after, _ := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.Equal(t, node, after, "temporary failure must preserve inventory")
}

func TestDiscovery_SlowAuthenticationDoesNotBlockVerifiedPeerTelemetry(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	slow := newDiscoveryPeerFixture(t, "470daa7c-aae1-49f8-8987-598b43ec0da3")
	writePinFromCert(t, f.selfDir, "470daa7c-aae1-49f8-8987-598b43ec0da3", filepath.Join(slow.peerDir, "node.crt"))
	writePinFromCert(t, slow.peerDir, "bc3b42fd-0371-4038-89ff-34eff3ef7305", filepath.Join(f.selfDir, "node.crt"))
	entered, release := make(chan struct{}), make(chan struct{})
	markEntered := sync.OnceFunc(func() { close(entered) })
	slow.respond = func(http.ResponseWriter, *http.Request) bool {
		markEntered()
		<-release
		return false
	}
	f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: slow.raw})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.daemon.authenticateCandidatesLoop(ctx); close(done) }()
	t.Cleanup(func() { cancel(); close(release); <-done })
	select {
	case <-entered:
	case <-time.After(time.Second):
		require.FailNow(t, "authentication request to the slow peer did not start")
	}
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	f.daemon.refreshTelemetryOnce(context.Background())
	message := readTelemetryMessage(t, json.NewDecoder(&output))
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", sample.HostUUID)
	assert.Equal(t, uint32(fakePeerGPUUtilization), sample.GPUUtilizationPct)
}

func TestDiscovery_TelemetryIncludesSampleAgeAndReusesConnection(t *testing.T) {
	const maxSampleAgeMillis = 3500
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	for range 3 {
		f.daemon.refreshTelemetryOnce(context.Background())
	}
	decoder := json.NewDecoder(&output)
	for range 3 {
		message := readTelemetryMessage(t, decoder)
		var sample noderec.NodeTelemetry
		require.NoError(t, json.Unmarshal(message.Params, &sample))
		assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", sample.HostUUID)
		assert.Equal(t, uint32(fakePeerGPUUtilization), sample.GPUUtilizationPct)
		assert.True(t, sample.TelemetryValid)
		assert.GreaterOrEqual(t, sample.MSSince, int64(fakePeerSampleAgeMillis))
		assert.LessOrEqual(t, sample.MSSince, int64(maxSampleAgeMillis))
	}
	assert.Equal(t, int32(1), f.connections.Load())
}

// Authenticated remote telemetry must report the maximum across every GPU.
func TestDiscovery_TelemetryReportsHighestGPUUtilization(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.info.GPUs = []GPUInfo{
		{Name: "first GPU", UtilizationPercent: 12},
		{Name: "busiest GPU", UtilizationPercent: 84},
		{Name: "last GPU", UtilizationPercent: 20},
	}
	f.discover(t)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)

	f.daemon.refreshTelemetryOnce(context.Background())

	message := readTelemetryMessage(t, json.NewDecoder(&output))
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.Equal(t, uint32(84), sample.GPUUtilizationPct)
}

func TestDiscovery_InvalidTelemetryStaysInvalidAndReportsNoAge(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.info.TelemetryValid, f.info.MSSince = false, 10000
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	f.daemon.refreshTelemetryOnce(context.Background())
	message := readTelemetryMessage(t, json.NewDecoder(&output))
	var sample noderec.NodeTelemetry
	require.NoError(t, json.Unmarshal(message.Params, &sample))
	assert.False(t, sample.TelemetryValid)
	assert.Zero(t, sample.MSSince)
}

func readTelemetryMessage(t *testing.T, decoder *json.Decoder) Message {
	t.Helper()
	for {
		var message Message
		require.NoError(t, decoder.Decode(&message))
		if message.Method == noderec.NotifyNodeTelemetry {
			return message
		}
	}
}

func TestDiscovery_RechecksSavedCertificatesOnReusedConnections(t *testing.T) {
	test := func(name string, invalidate func(*testing.T, *discoveryPeerFixture)) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			f.discover(t)
			var output bytes.Buffer
			f.daemon.codec = NewCodec(&output)
			f.invalidateDuringRead(t, invalidate, func() { f.daemon.refreshTelemetryOnce(context.Background()) })
			assert.Empty(t, output.Bytes(), "invalidated requests must not emit telemetry")
			assert.Equal(t, int32(1), f.connections.Load())
		})
	}
	test("saved peer certificate removed during response", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.RemovePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	})
	test("saved peer certificate replaced during response", func(t *testing.T, f *discoveryPeerFixture) {
		clustertrusttest.WritePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	})
}

func TestDiscovery_QueuedNodeInfoRequestsGetTheirOwnTimeout(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.daemon.nodeInfoClients.CloseIdle()
	f.daemon.nodeInfoClients = clustertrust.NewPeerClientPoolOpts(f.daemon.mesh, clustertrust.PeerClientOptions{
		Timeout: 300 * time.Millisecond, DialTimeout: nodeInfoDialTimeout, MaxConnsPerHost: 1,
	})
	t.Cleanup(f.daemon.nodeInfoClients.CloseIdle)
	// The requests share one connection, so the second waits for the first.
	f.connections.Store(0)
	f.respond = func(http.ResponseWriter, *http.Request) bool { time.Sleep(200 * time.Millisecond); return false }
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok, "verified node must exist")
	var workers sync.WaitGroup
	results := make(chan bool, 2)
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, ok := f.daemon.readPeerInfo(context.Background(), node, "")
			results <- ok
		}()
	}
	workers.Wait()
	close(results)
	for ok := range results {
		assert.True(t, ok, "queued healthy request must succeed")
	}
	assert.Equal(t, int32(1), f.connections.Load())
}

func TestDiscovery_TriesNextAddressWhenFirstAddressFails(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.raw.Addresses = []string{"127.0.0.2", "127.0.0.1"}
	f.discover(t)
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, noderec.IdentityPinned, node.IdentityVerification)
}

func TestDiscovery_NewSavedCertificateRequiresAuthenticationBeforeTrust(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	clustertrusttest.RemovePeerPin(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present, "verification requires a saved certificate")
	writePinFromCert(t, f.selfDir, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", filepath.Join(f.peerDir, "node.crt"))
	f.daemon.reloadTrust()
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present, "saving a certificate must not grant trust before authentication")
	f.daemon.refreshCandidatesOnce(context.Background())
	node, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.True(t, node.Trusted)
}

func (f *discoveryPeerFixture) attach(t *testing.T, d *daemon) {
	t.Helper()
	writePinFromCert(t, d.clusterDir, f.info.HostUUID, filepath.Join(f.peerDir, "node.crt"))
	writePinFromCert(t, f.peerDir, "bc3b42fd-0371-4038-89ff-34eff3ef7305", filepath.Join(d.clusterDir, "node.crt"))
	f.daemon = d
	f.discover(t)
}

func TestDiscovery_TelemetryRequestsStayWithinConcurrencyLimitAcrossRefreshes(t *testing.T) {
	first := newDiscoveryPeerFixture(t, "702f3572-9ede-4a52-863d-af5982f13bd0")
	d := first.daemon
	first.discover(t)
	fixtures := []*discoveryPeerFixture{first}
	for i := 1; i <= telemetryRefreshConcurrency; i++ {
		f := newDiscoveryPeerFixture(t, fmt.Sprintf("00000000-0000-4000-8000-%012d", i))
		f.attach(t, d)
		fixtures = append(fixtures, f)
	}
	entered := make(chan struct{}, len(fixtures))
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	for _, f := range fixtures {
		f.respond = func(w http.ResponseWriter, r *http.Request) bool {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.runTelemetryLoop(ctx, 5*time.Millisecond); close(done) }()
	t.Cleanup(func() { cancel(); unblock(); <-done })
	for range telemetryRefreshConcurrency {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			require.FailNow(t, "telemetry did not start the allowed number of simultaneous requests")
		}
	}
	select {
	case <-entered:
		require.FailNow(t, "later refreshes exceeded the limit on simultaneous telemetry requests")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case <-entered:
	case <-time.After(time.Second):
		require.FailNow(t, "queued peer did not start when capacity became available")
	}
}

func TestDiscovery_StaleAdvertisementCannotKeepUnavailablePeerRoutable(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.server.Close()
	delete(f.daemon.nodeInfoStatus, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.daemon.refreshTelemetryOnce(t.Context())
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
	require.NotNil(t, f.daemon.candidates[nodeDiscoveryRecordID(f.raw)])
	assert.True(t, f.daemon.candidates[nodeDiscoveryRecordID(f.raw)].pending)
	assert.True(t, f.daemon.mesh.HasPin("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"))
}

func TestDiscovery_RemovesUnavailablePeerAfterItsDiscoveryExpires(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.server.Close()
	delete(f.daemon.nodeInfoStatus, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: f.raw})
	f.daemon.refreshTelemetryOnce(t.Context())
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
}

func TestDiscovery_RemovesExpiredDiscoveryAfterUUIDClaimChanges(t *testing.T) {
	test := func(name, uuidClaim string, discover func(*testing.T, *discoveryPeerFixture)) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			discover(t, f)
			recordID := nodeDiscoveryRecordID(f.raw)
			require.NotNil(t, f.daemon.candidates[recordID])
			f.daemon.publishSelf()
			selfUUID := f.daemon.reg.record().HostUUID
			self, ok := f.daemon.dir.get(selfUUID)
			require.True(t, ok, "local record must exist")
			f.server.Close()
			delete(f.daemon.nodeInfoStatus, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			updatedTXT := make([]string, 0, len(f.raw.TXT))
			for _, field := range f.raw.TXT {
				if !strings.HasPrefix(field, "uuid=") {
					updatedTXT = append(updatedTXT, field)
				}
			}
			if uuidClaim != "" {
				updatedTXT = append(updatedTXT, "uuid="+uuidClaim)
			}
			f.raw.TXT = updatedTXT
			require.Equal(t, recordID, nodeDiscoveryRecordID(f.raw))
			f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: f.raw})
			f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: f.raw})
			f.daemon.refreshTelemetryOnce(t.Context())

			assert.Nil(t, f.daemon.candidates[recordID])
			_, present := f.daemon.dir.get(recordID)
			assert.False(t, present, "expired unverified discovery must be removed")
			_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
			assert.False(t, present, "expired unavailable peer must be removed")
			after, present := f.daemon.dir.get(selfUUID)
			require.True(t, present)
			assert.Equal(t, self, after, "discovery removal must preserve the local record")
		})
	}
	test("verified peer claims local UUID", "bc3b42fd-0371-4038-89ff-34eff3ef7305", func(t *testing.T, f *discoveryPeerFixture) {
		f.discover(t)
	})
	test("unverified discovery claims local UUID", "bc3b42fd-0371-4038-89ff-34eff3ef7305", func(t *testing.T, f *discoveryPeerFixture) {
		f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: f.raw})
	})
	test("verified peer drops UUID", "", func(t *testing.T, f *discoveryPeerFixture) {
		f.discover(t)
	})
	test("unverified discovery drops UUID", "", func(t *testing.T, f *discoveryPeerFixture) {
		f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: f.raw})
	})
}

func TestDiscovery_RetainedPeerExpiresAfterAvailabilityEvidenceEnds(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	refresh := func() {
		var workers sync.WaitGroup
		// Advance dispatch time past any failed attempt's retry deadline.
		f.daemon.dispatchTelemetry(context.Background(), time.Now().Add(24*time.Hour), make(chan struct{}, telemetryRefreshConcurrency), &workers)
		workers.Wait()
	}
	f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: f.raw})
	assert.Empty(t, f.daemon.candidates)
	refresh()
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present, "reachable peer must survive announcement expiry")
	f.server.Close()
	f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-15 * time.Second)}
	refresh()
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present, "temporary node-info failure must retain the peer")
	status := f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"]
	status.lastAcceptedAt = time.Now().Add(-2 * time.Minute)
	f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"] = status
	f.daemon.noteActivity("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", 0)
	refresh()
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present, "recent inference activity must retain the peer")
	f.daemon.lastActivityAt["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"] = time.Now().Add(-activityFreshness - time.Second)
	var output bytes.Buffer
	f.daemon.codec = NewCodec(&output)
	refresh()
	_, present = f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
	assert.Empty(t, f.daemon.nodeInfoStatus)
	var message Message
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(output.Bytes()), &message))
	var removed noderec.NodeEvent
	require.NoError(t, json.Unmarshal(message.Params, &removed))
	assert.Equal(t, noderec.NotifyNodeRemoved, message.Method)
	assert.Equal(t, f.daemon.mesh.PeerRecordID("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"), removed.Node.DiscoveryRecordID)
	f.daemon.mesh.Refresh()
	assert.True(t, f.daemon.mesh.Clustered())
	assert.True(t, f.daemon.mesh.HasPin("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"))
}

// A changed announcement must not keep its previously verified peer registered
// after that peer becomes unavailable. Each case changes one UUID independently
// so checking only the other UUID cannot preserve a stale association.
func TestDiscovery_ChangedIdentityClaimsDoNotRetainUnavailablePeer(t *testing.T) {
	const verifiedPeerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	const replacementHostUUID = "a09150aa-8eae-4ad6-8ce8-1c110dd0b9cf"
	const replacementPrincipalUUID = "12c07ac7-a606-4127-8ad5-16a0dd32ce49"
	const expiredInventoryAge = 2 * retainedPeerGrace

	test := func(name, hostUUID, clusterUUID string) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, verifiedPeerUUID)
			f.discover(t)
			peer, present := f.daemon.dir.get(verifiedPeerUUID)
			require.True(t, present)
			require.Equal(t, noderec.IdentityPinned, peer.IdentityVerification)

			// Keep the discovered endpoint unchanged so this updates the same
			// observation rather than adding an unrelated discovery.
			updated := f.raw
			updated.TXT = []string{
				"uuid=" + hostUUID,
				"cluster-uuid=" + clusterUUID,
				fmt.Sprintf("ni=%d", peer.Services[noderec.ServiceNodeInfo].Port),
				"ol=1",
			}
			recordID := nodeDiscoveryRecordID(f.raw)
			require.Equal(t, recordID, nodeDiscoveryRecordID(updated))
			f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})
			_, present = f.daemon.dir.get(peer.HostUUID)
			require.True(t, present, "an unauthenticated announcement must not immediately revoke a verified peer")

			// The changed announcement stays present, but the old peer stops
			// answering and has no recent activity. Its historical association
			// with this observation must not prevent normal expiry.
			f.server.Close()
			f.daemon.nodeInfoStatus[peer.HostUUID] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-expiredInventoryAge)}
			f.daemon.refreshTelemetryOnce(t.Context())

			_, present = f.daemon.dir.get(peer.HostUUID)
			assert.False(t, present, "changed identity claims must not keep an unavailable verified peer registered")
			assert.NotNil(t, f.daemon.candidates[recordID], "the updated announcement remains present during peer expiry")
		})
	}
	test("host UUID claim changes", replacementHostUUID, verifiedPeerUUID)
	test("cluster UUID claim changes", verifiedPeerUUID, replacementPrincipalUUID)
}

// Changed claims remain available as unverified discovery data. They cannot
// disconnect a healthy verified peer, even when its cached measurements are old.
func TestDiscovery_ChangedClaimsPreserveVerifiedPeerAndConnection(t *testing.T) {
	const verifiedPeerUUID = "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"
	const otherPeerUUID = "acd0838e-19ba-4f5f-8dcb-b7bab1a51072"
	const expiredInventoryAge = 2 * retainedPeerGrace

	test := func(name, hostUUID, clusterUUID string) {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryPeerFixture(t, verifiedPeerUUID)
			f.discover(t)
			peer, present := f.daemon.dir.get(verifiedPeerUUID)
			require.True(t, present)
			require.Equal(t, noderec.IdentityPinned, peer.IdentityVerification)

			updated := f.raw
			updated.TXT = []string{
				"uuid=" + hostUUID,
				"cluster-uuid=" + clusterUUID,
				fmt.Sprintf("ni=%d", peer.Services[noderec.ServiceNodeInfo].Port),
				"ol=1",
			}
			recordID := nodeDiscoveryRecordID(f.raw)
			require.Equal(t, recordID, nodeDiscoveryRecordID(updated))
			// Poisoned announcements cannot declare a verified peer offline,
			// even when its cached measurements are old. The TLS server is alive.
			f.daemon.nodeInfoStatus[verifiedPeerUUID] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-expiredInventoryAge)}
			f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})

			observation, present := f.daemon.dir.get(recordID)
			require.True(t, present, "changed claims must remain visible as an independent discovery")
			assert.Equal(t, noderec.IdentityUnverified, observation.IdentityVerification)
			assert.False(t, observation.Trusted)
			after, present := f.daemon.dir.get(verifiedPeerUUID)
			require.True(t, present, "an unauthenticated update must not remove a verified peer")
			assert.Equal(t, peer, after)
			f.daemon.refreshTelemetryOnce(t.Context())
			assert.Equal(t, int32(1), f.connections.Load(), "announcement changes must preserve the authenticated connection")
		})
	}
	test("host UUID claim changes", otherPeerUUID, verifiedPeerUUID)
	test("cluster UUID claim changes", verifiedPeerUUID, otherPeerUUID)
}

func TestDiscovery_FailedRefreshPreservesRecentlyVerifiedPeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.server.Close()
	f.daemon.nodeInfoStatus["2abc3d03-84cc-4e2f-85ca-c2eae6594e7d"] = peerInfoStatus{lastAcceptedAt: time.Now().Add(-retainedPeerGrace / 2)}
	f.daemon.refreshTelemetryOnce(context.Background())
	node, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, present)
	assert.True(t, node.Trusted)
}

func TestDiscovery_RejectsNodeInfoResponsesExceedingSizeLimit(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.respond = func(w http.ResponseWriter, _ *http.Request) bool {
		assert.NoError(t, json.NewEncoder(w).Encode(f.info))
		// Valid JSON plus whitespace must still fit the complete-body limit.
		_, err := io.WriteString(w, strings.Repeat(" ", 64<<10))
		assert.NoError(t, err)
		return true
	}
	f.discover(t)
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
}

func TestDiscovery_RejectsRedirectsToPublicHTTP(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	var reads atomic.Int32
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reads.Add(1) }))
	t.Cleanup(public.Close)
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, public.URL, http.StatusTemporaryRedirect)
		return true
	}
	f.discover(t)
	assert.Equal(t, int32(0), reads.Load())
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
}

type peerProcessPipes struct {
	io.Reader
	io.Writer
}

func TestDiscovery_AuthenticatesRealNodeInfoProcess(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.server.Close()
	path := filepath.Join(t.TempDir(), "nvpair-node-info")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	build := exec.Command("go", "build", "-o", path, ".")
	build.Dir = "../nvpair-node-info"
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build node-info: %s", output)
	port := closedPort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, path, "--cluster-dir", f.peerDir, "--node-id", "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "--port", strconv.Itoa(port))
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		assert.NoError(t, stdin.Close())
		assert.NoError(t, cmd.Wait())
	})
	codec := NewCodec(peerProcessPipes{Reader: stdout, Writer: stdin})
	for {
		message, err := codec.Read()
		require.NoError(t, err)
		if message.Method == noderec.NotifyInfoUpdated {
			break
		}
	}
	metadata := noderec.PeerMetadataParams{HostUUID: "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", ClusterUUID: "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", Peer: noderec.PeerMetadata{
		Name: "owned process metadata", Addresses: []string{"127.0.0.1"}, Services: map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port, noderec.ServiceOllama: fakePeerPort},
	}}
	params, err := json.Marshal(metadata)
	require.NoError(t, err)
	id := json.RawMessage("1")
	require.NoError(t, json.NewEncoder(stdin).Encode(Message{JSONRPC: "2.0", ID: &id, Method: noderec.MethodSetPeerMetadata, Params: params}))
	for {
		message, err := codec.Read()
		require.NoError(t, err)
		if message.ID == nil {
			continue
		}
		require.Nil(t, message.Error)
		break
	}
	f.raw.TXT = []string{"uuid=2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "cluster-uuid=2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", fmt.Sprintf("ni=%d", port), "ol=1"}
	f.discover(t)
	node, ok := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	require.True(t, ok)
	assert.Equal(t, noderec.IdentityPinned, node.IdentityVerification)
	assert.Equal(t, metadata.Peer.Name, node.Name)
	assert.Equal(t, fakePeerPort, node.Services[noderec.ServiceOllama].Port)
	public := &http.Client{Timeout: time.Second}
	t.Cleanup(public.CloseIdleConnections)
	resp, err := public.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/v1/node-info")
	require.NoError(t, err)
	defer resp.Body.Close()
	var info NodeInfoResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&info))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", info.HostUUID)
	assert.Nil(t, info.Peer)
}

func TestDiscovery_UnverifiedAddressesCannotInfluenceLocalAddressSelection(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.daemon.onBrowse(DiscoveryEvent{Type: "discovered", Node: RawNode{ID: "rogue", Addresses: []string{"192.0.2.30"}, TXT: []string{"uuid=2abc3d03-84cc-4e2f-85ca-c2eae6594e7d", "ni=14318"}}})
	assert.Equal(t, []string{"127.0.0.1", "127.0.0.1"}, f.daemon.peerAddresses())
}

func TestDiscovery_FailedAnnouncementUpdateStillAllowsRemovalOfUnavailablePeer(t *testing.T) {
	f := newDiscoveryPeerFixture(t, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	f.discover(t)
	f.server.Close()
	delete(f.daemon.nodeInfoStatus, "2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	updated := f.raw
	updated.TXT = append(append([]string(nil), f.raw.TXT...), "er=14319")
	f.daemon.onBrowse(DiscoveryEvent{Type: "updated", Node: updated})
	f.daemon.refreshCandidatesOnce(context.Background())
	f.daemon.onBrowse(DiscoveryEvent{Type: "removed", Node: updated})
	f.daemon.refreshTelemetryOnce(t.Context())
	_, present := f.daemon.dir.get("2abc3d03-84cc-4e2f-85ca-c2eae6594e7d")
	assert.False(t, present)
}

// stalledResponder stands in for mdnsResponder with a shutdown a test
// controls: Run signals that it has begun its goodbye retraction (RFC 6762
// §10.1) and stays there until the test calls release, then closes finished
// as it returns. That is the state the real responder is in while the
// retraction is being sent — the interval daemon.run must not return ahead
// of. A test cannot use the real responder here: it sends the retraction in
// microseconds, so nothing about it could show whether the join was honored
// or skipped, and this proves the join rather than the send (the sends
// themselves are pinned in nvpair-shared/mdns's goodbye tests).
type stalledResponder struct {
	sendingGoodbye chan struct{} // closed when Run begins the retraction
	released       chan struct{} // closed by release
	finished       chan struct{} // closed when Run returns

	// release finishes the retraction and may be called more than once. The
	// test's cleanup calls it too, so a test that fails before releasing does
	// not leave Run blocked for the rest of the package.
	release func()
}

func newStalledResponder(t *testing.T) *stalledResponder {
	released := make(chan struct{})
	r := &stalledResponder{
		sendingGoodbye: make(chan struct{}),
		released:       released,
		finished:       make(chan struct{}),
		release:        sync.OnceFunc(func() { close(released) }),
	}
	t.Cleanup(r.release)
	return r
}

// Run stays inside its retraction until released, whatever ctx does, so the
// test decides when the responder is done rather than relying on a real
// multicast send to take long enough to notice.
func (r *stalledResponder) Run(context.Context) error {
	close(r.sendingGoodbye)
	<-r.released
	close(r.finished)
	return nil
}

func (r *stalledResponder) UpdateTXT([]string) {}

func (r *stalledResponder) AdvertisedHost() string { return "nvpair-self.local." }

// The two browser stubs below each force one way out of daemon.run's browse
// loop. The real browser closes events as it stops on ctx.Done(), so a
// cancelled context leaves both select cases ready at the same instant and Go
// picks either: a faithful browser could only reproduce that coin flip, not
// the branch it landed on. Pinning each branch keeps both tests
// deterministic — one proves the responder is still joined after
// cancellation, the other after the channel closes. Only the second failed
// before the wait moved into the deferred cleanup.
//
// Neither stub sends anything, so SendFailures reports nothing for the local
// address ranking to work from — a state these tests never reach anyway.

// neverClosesEventsBrowser stays in its scan until ctx is cancelled and
// leaves events open, so only ctx.Done() can end the browse loop.
type neverClosesEventsBrowser struct{}

func (neverClosesEventsBrowser) Run(ctx context.Context, events chan<- DiscoveryEvent) {
	<-ctx.Done()
}

func (neverClosesEventsBrowser) SendFailures() map[string]bool { return nil }

// closedEventsBrowser has already stopped: Run closes events and returns
// right away, so the browse loop ends on that closed channel with ctx still
// live — the way out that used to skip the responder.
type closedEventsBrowser struct{}

func (closedEventsBrowser) Run(_ context.Context, events chan<- DiscoveryEvent) {
	close(events)
}

func (closedEventsBrowser) SendFailures() map[string]bool { return nil }

// waitUntilSendingGoodbye blocks until the responder is in its retraction, so
// whatever ends the browse loop happens while the retraction is still in
// progress — the arrangement that has to hold for the wait to mean anything.
func waitUntilSendingGoodbye(t *testing.T, responder *stalledResponder) {
	t.Helper()
	select {
	case <-responder.sendingGoodbye:
	case <-time.After(time.Second):
		require.FailNow(t, "the responder never began its goodbye retraction")
	}
}

// assertStillWaitsForTheResponder checks that the browse loop ending did not
// skip the responder — daemon.run is still in its join while the retraction
// is unfinished — and that it comes back once the responder is done. The
// caller has already applied whatever ends the browse loop.
func assertStillWaitsForTheResponder(t *testing.T, runDone <-chan struct{}, responder *stalledResponder) {
	t.Helper()
	select {
	case <-runDone:
		require.FailNow(t, "daemon.run returned while the responder was still sending its goodbye",
			"the retraction has not left the machine, so process exit could cut it short")
	case <-time.After(100 * time.Millisecond):
	}

	responder.release()

	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "daemon.run never returned after the responder finished its goodbye")
	}
}

// TestDaemonRun_DoesNotReturnBeforeTheResponderHasShutDownWhenTheContextIsCancelled
// covers the way out of the browse loop that goes through ctx.Done(): the
// join must still be taken, and it must succeed rather than run out its
// timeout, so the scanner cannot reach process exit with the retraction
// unsent.
func TestDaemonRun_DoesNotReturnBeforeTheResponderHasShutDownWhenTheContextIsCancelled(t *testing.T) {
	responder := newStalledResponder(t)
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.1")
	d.responder = responder
	d.browser = neverClosesEventsBrowser{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		d.run(ctx)
	}()
	waitUntilSendingGoodbye(t, responder)

	cancel()

	assertStillWaitsForTheResponder(t, runDone, responder)
}

// TestDaemonRun_DoesNotReturnBeforeTheResponderHasShutDownWhenTheBrowserClosesItsEvents
// covers the other way out: the browser has closed its events channel, so the
// select takes that branch with ctx still live. Returning straight from it
// must not skip the responder's shutdown, because the same retraction is
// still in progress there.
func TestDaemonRun_DoesNotReturnBeforeTheResponderHasShutDownWhenTheBrowserClosesItsEvents(t *testing.T) {
	responder := newStalledResponder(t)
	d := newSelfTestDaemon("bc3b42fd-0371-4038-89ff-34eff3ef7305", "192.0.2.1")
	d.responder = responder
	d.browser = closedEventsBrowser{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		d.run(ctx)
	}()
	waitUntilSendingGoodbye(t, responder)

	// Nothing cancels ctx in this case: the browser has already closed
	// events, so that closed channel is the only thing that can end the
	// browse loop.

	assertStillWaitsForTheResponder(t, runDone, responder)
}
