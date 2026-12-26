// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !rns_slim && !tinygo

package node

import (
	"bytes"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/discovery"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
)

func TestAutoconnectI2PCreatesPeer(t *testing.T) {
	cfg := common.DefaultConfig()
	cfg.AutoconnectDiscoveredInterfaces = 2
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Stop() }()

	dest := "peer.b32.i2p"
	info := &discovery.ReceivedAnnounceInfo{
		Info: discovery.Info{
			Type:          "I2PInterface",
			TransportImpl: "RNS",
			TransportVers: "1.6.2",
			Name:          "i2p peer",
			ReachableOn:   dest,
			Transport:     true,
		},
		RemoteIdentity: bytes.Repeat([]byte{0x22}, 16),
	}
	n.autoconnect(info)
	if n.autoconnectCount() != 1 {
		t.Fatalf("autoconnect count %d want 1", n.autoconnectCount())
	}
	n.acMu.Lock()
	entry := n.acEntries[0]
	n.acMu.Unlock()
	peer, ok := entry.iface.(*interfaces.I2PInterfacePeer)
	if !ok {
		t.Fatalf("expected I2PInterfacePeer, got %T", entry.iface)
	}
	if peer.TargetDest() != dest {
		t.Fatalf("dest %q", peer.TargetDest())
	}
}
