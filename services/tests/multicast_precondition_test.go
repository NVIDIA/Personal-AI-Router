// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/grandcat/zeroconf"
	"github.com/stretchr/testify/require"
)

// multicastSend holds, for the whole package run, why this host will not send
// mDNS from a non-loopback interface; reason is empty when it will.
var multicastSend struct {
	once   sync.Once
	reason string
}

// requireMulticastLoopback skips a test that needs this host to discover its
// own mDNS advertisements when the operating system will not let an mDNS
// packet out of any non-loopback interface, which is where PAIR's discovery
// sends. Anywhere a packet does leave, the test runs and passes or fails on
// its own merits.
//
// The check is a single query written with a plain UDP socket, without any
// PAIR code, so a fault in PAIR's discovery can never turn into a skip.
// Hosted macOS runners are the case in mind: macOS refuses multicast from a
// binary that has not been granted Local Network access ("sendto: no route to
// host"), and nothing can grant it to a freshly built test binary.
func requireMulticastLoopback(t *testing.T) {
	t.Helper()
	multicastSend.once.Do(func() { multicastSend.reason = probeMulticastSend() })
	if multicastSend.reason != "" {
		t.Skip(multicastSend.reason)
	}
}

func probeMulticastSend() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Sprintf("cannot list network interfaces (%v), so mDNS discovery cannot be tested here", err)
	}
	var refused []string
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		source := ipv4Of(ifi)
		if source == nil {
			continue
		}
		err := sendMulticastProbe(source)
		if err == nil {
			return ""
		}
		refused = append(refused, fmt.Sprintf("%s: %v", ifi.Name, err))
	}
	if len(refused) == 0 {
		return "this host has no up, non-loopback, multicast-capable IPv4 interface, so mDNS discovery cannot be tested here"
	}
	return fmt.Sprintf("the operating system would not send an mDNS query from any interface (%s); hosted macOS runners refuse multicast to binaries without Local Network access, so mDNS discovery cannot be tested here",
		strings.Join(refused, "; "))
}

func sendMulticastProbe(source net.IP) error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: source})
	if err != nil {
		return err
	}
	defer conn.Close()
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	_, err = conn.WriteToUDP(mdnsQuery("_nvpair-precondition._tcp.local."), group)
	return err
}

// On Macs with many virtual interfaces, zeroconf can stall while sending
// the first announcement or query. Keep synthetic traffic on one working
// LAN when available. The scanner itself still browses all interfaces.
func testMulticastInterfaces() ([]net.Interface, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	return multicastLAN(ifaces, func(ifi net.Interface) error {
		source := ipv4Of(ifi)
		if source == nil {
			return syscall.EADDRNOTAVAIL
		}
		return sendMulticastProbe(source)
	})
}

func multicastLAN(ifaces []net.Interface, probe func(net.Interface) error) ([]net.Interface, error) {
	const required = net.FlagUp | net.FlagMulticast | net.FlagBroadcast
	for _, ifi := range ifaces {
		if ifi.Flags&required != required || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		err := probe(ifi)
		if err == nil {
			return []net.Interface{ifi}, nil
		}
		if errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT) ||
			errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
			errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			continue
		}
		return nil, fmt.Errorf("probe multicast on %s: %w", ifi.Name, err)
	}
	// Preserve zeroconf's normal dual-stack behavior on other networks.
	return nil, nil
}

func newTestResolver() (*zeroconf.Resolver, error) {
	ifaces, err := testMulticastInterfaces()
	if err != nil {
		return nil, err
	}
	if len(ifaces) == 0 {
		return zeroconf.NewResolver(nil)
	}
	return zeroconf.NewResolver(zeroconf.SelectIfaces(ifaces), zeroconf.SelectIPTraffic(zeroconf.IPv4))
}

func ipv4Of(ifi net.Interface) net.IP {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok {
			if ip := ipNet.IP.To4(); ip != nil {
				return ip
			}
		}
	}
	return nil
}

// mdnsQuery is a one-question PTR query for name: a 12-byte header with one
// question, the name as length-prefixed labels, then type PTR and class IN.
// It names a service nothing advertises, so no responder answers it.
func mdnsQuery(name string) []byte {
	packet := []byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		packet = append(packet, byte(len(label)))
		packet = append(packet, label...)
	}
	return append(packet, 0, 0, 12, 0, 1)
}

func TestMulticastLAN_SelectsOneReachableInterfaceForDiscovery(t *testing.T) {
	const active = net.FlagUp | net.FlagMulticast
	ifaces := []net.Interface{
		{Name: "local", Flags: active | net.FlagLoopback},
		{Name: "tunnel", Flags: active | net.FlagPointToPoint},
		{Name: "unreachable", Flags: active | net.FlagBroadcast},
		{Name: "wifi", Flags: active | net.FlagBroadcast},
		{Name: "wired", Flags: active | net.FlagBroadcast},
	}
	var attempted []string
	selected, err := multicastLAN(ifaces, func(ifi net.Interface) error {
		attempted = append(attempted, ifi.Name)
		if ifi.Name == "unreachable" {
			return syscall.ENETUNREACH
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"unreachable", "wifi"}, attempted)
	require.Equal(t, []net.Interface{ifaces[3]}, selected)
}

func TestMulticastLAN_LeavesDualStackDiscoveryAvailableWithoutIPv4(t *testing.T) {
	ifaces := []net.Interface{{Name: "wifi", Flags: net.FlagUp | net.FlagMulticast | net.FlagBroadcast}}
	selected, err := multicastLAN(ifaces, func(net.Interface) error { return syscall.EADDRNOTAVAIL })
	require.NoError(t, err)
	require.Empty(t, selected)
}

func TestMulticastLAN_ReportsExhaustedFileDescriptors(t *testing.T) {
	ifaces := []net.Interface{{Name: "wifi", Flags: net.FlagUp | net.FlagMulticast | net.FlagBroadcast}}
	_, err := multicastLAN(ifaces, func(net.Interface) error { return syscall.EMFILE })
	require.ErrorIs(t, err, syscall.EMFILE)
}
