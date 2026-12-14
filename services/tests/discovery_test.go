// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grandcat/zeroconf"
)

const testDomain = "local."

func TestDiscovery_ResolvesRegisteredNode(t *testing.T) {
	requireMulticastLoopback(t)
	const (
		service  = "_test-disc._tcp"
		instance = "in-proc-test"
		port     = 55555
	)

	registerTestAdvertisement(t, instance, service, testHostOne, port, []string{"env=test"})
	time.Sleep(500 * time.Millisecond)

	resolver, err := zeroconf.NewResolver(nil)
	require.NoError(t, err, "resolver")

	entries := make(chan *zeroconf.ServiceEntry)
	found := make(chan *zeroconf.ServiceEntry, 1)
	go func() {
		for e := range entries {
			if e.Instance == instance {
				select {
				case found <- e:
				default:
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, resolver.Browse(ctx, service, testDomain, entries), "browse")

	select {
	case entry := <-found:
		assert.Equal(t, port, entry.Port, "port (%v)", port)
		assert.True(t, len(entry.Text) > 0 && entry.Text[0] == "env=test", "txt: %v", entry.Text)
		assert.True(t, hasAddress(entry), "no addresses resolved")
		t.Logf("OK: %s @ %s:%d addrs=%v txt=%v",
			entry.Instance, entry.HostName, entry.Port, entry.AddrIPv4, entry.Text)
	case <-ctx.Done():
		require.FailNow(t, "timed out waiting for discovery")
	}
}

func TestDiscovery_ResolvesMultipleRegisteredNodes(t *testing.T) {
	requireMulticastLoopback(t)
	const service = "_test-multi._tcp"
	instances := []string{"node-alpha", "node-beta", "node-gamma"}

	for i, inst := range instances {
		// registerTestAdvertisement unregisters each advertisement itself when
		// the test ends.
		registerTestAdvertisement(t, inst, service, fmt.Sprintf("%s-%d", testHostLoopPrefix, i+1), 50000+i, nil)
	}
	time.Sleep(500 * time.Millisecond)

	resolver, err := zeroconf.NewResolver(nil)
	require.NoError(t, err, "resolver")

	entries := make(chan *zeroconf.ServiceEntry)
	foundSet := make(map[string]bool)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range entries {
			for _, inst := range instances {
				if e.Instance == inst {
					foundSet[inst] = true
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, resolver.Browse(ctx, service, testDomain, entries), "browse")
	<-ctx.Done()
	<-done

	assert.Contains(t, foundSet, "node-alpha", "registered instance must be discovered")
	assert.Contains(t, foundSet, "node-beta", "registered instance must be discovered")
	assert.Contains(t, foundSet, "node-gamma", "registered instance must be discovered")
	t.Logf("OK: discovered %d/%d instances", len(foundSet), len(instances))
}

func TestDiscovery_RemovesDepartedNode(t *testing.T) {
	requireMulticastLoopback(t)
	const (
		service  = "_test-rmv._tcp"
		instance = "removable-node"
		port     = 55556
	)

	unregister := registerTestAdvertisement(t, instance, service, testHostThree, port, nil)

	// Phase 1: verify discoverable
	entry := browseForInstance(t, service, instance, 5*time.Second)
	require.NotNil(t, entry, "service not found before removal")
	t.Log("phase 1: service discovered")

	// Shut down the service
	require.True(t, unregister(),
		"the advertisement never finished unregistering, so grandcat may still be answering for it and the departure this test checks may never happen")
	time.Sleep(time.Second)

	// Phase 2: verify no longer discoverable
	entry = browseForInstance(t, service, instance, 5*time.Second)
	if entry != nil {
		assert.Fail(t, "service still discoverable after shutdown")
	} else {
		t.Log("phase 2: service correctly absent after removal")
	}
}

// --- helpers ---

func browseForInstance(t *testing.T, service, instance string, timeout time.Duration) *zeroconf.ServiceEntry {
	t.Helper()
	resolver, err := zeroconf.NewResolver(nil)
	require.NoError(t, err, "resolver")

	entries := make(chan *zeroconf.ServiceEntry)
	found := make(chan *zeroconf.ServiceEntry, 1)
	go func() {
		for e := range entries {
			if e.Instance == instance {
				select {
				case found <- e:
				default:
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	require.NoError(t, resolver.Browse(ctx, service, testDomain, entries), "browse")

	select {
	case e := <-found:
		return e
	case <-ctx.Done():
		return nil
	}
}

func hasAddress(e *zeroconf.ServiceEntry) bool {
	for _, ip := range e.AddrIPv4 {
		if ip != nil && !ip.IsUnspecified() {
			return true
		}
	}
	for _, ip := range e.AddrIPv6 {
		if ip != nil && !net.IP(ip).IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}
