// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"bytes"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
)

func newIFACIface(t *testing.T, name, netname string) *mockInterface {
	t.Helper()
	id, err := ifac.New(8, netname, "passphrase")
	if err != nil {
		t.Fatalf("ifac.New: %v", err)
	}
	iface := &mockInterface{}
	iface.Name = name
	iface.Enabled = true
	iface.Online = true
	iface.Mode = common.IFModeFull
	iface.SetIFAC(id)
	return iface
}

func newClearIface(name string) *mockInterface {
	iface := &mockInterface{}
	iface.Name = name
	iface.Enabled = true
	iface.Online = true
	iface.Mode = common.IFModeFull
	return iface
}

func TestIFACRelayAllowedMatrix(t *testing.T) {
	ifacA := newIFACIface(t, "a", "net-a")
	ifacB := newIFACIface(t, "b", "net-b")
	clear := newClearIface("clear")
	local := newClearIface("local")
	local.Type = common.IFTypeUnix

	if ifacRelayAllowed(ifacA, clear) {
		t.Fatal("IFAC ingress must not leave on an interface without IFAC")
	}
	if !ifacRelayAllowed(ifacA, ifacB) {
		t.Fatal("IFAC ingress may leave on another IFAC interface")
	}
	if !ifacRelayAllowed(clear, ifacA) || !ifacRelayAllowed(clear, clear) {
		t.Fatal("clear ingress stays forwardable")
	}
	if !ifacRelayAllowed(nil, clear) {
		t.Fatal("locally originated traffic may use a clear interface")
	}
	if !ifacRelayAllowed(ifacA, local) || !ifacRelayAllowed(local, clear) {
		t.Fatal("local clients stay on the host")
	}
}

func TestIFACAnnounceDoesNotLeaveInTheClear(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	defer func() { _ = tr.Close() }()

	ifacA := newIFACIface(t, "ifac-a", "net-a")
	ifacB := newIFACIface(t, "ifac-b", "net-b")
	clear := newClearIface("clear")
	for name, iface := range map[string]*mockInterface{
		"ifac-a": ifacA,
		"ifac-b": ifacB,
		"clear":  clear,
	} {
		if err := tr.RegisterInterface(name, iface); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	dest := bytes.Repeat([]byte{0x11}, 16)
	raw := []byte{0x00, 0x01, 0x02, 0x03}
	if err := tr.forwardAnnouncePacket(raw, hash16{}, dest, ifacA, nil); err != nil {
		t.Fatalf("forward announce: %v", err)
	}
	if len(clear.sent) != 0 {
		t.Fatalf("clear interface received %d IFAC announces", len(clear.sent))
	}
	if len(ifacA.sent) == 0 || len(ifacB.sent) == 0 {
		t.Fatalf("IFAC interfaces should still carry the announce, a=%d b=%d", len(ifacA.sent), len(ifacB.sent))
	}

	ifacA.sent = nil
	ifacB.sent = nil
	if err := tr.forwardAnnouncePacket(raw, hash16{}, dest, clear, nil); err != nil {
		t.Fatalf("forward clear announce: %v", err)
	}
	if len(clear.sent) == 0 || len(ifacA.sent) == 0 || len(ifacB.sent) == 0 {
		t.Fatalf("clear ingress should still reach every interface, clear=%d a=%d b=%d", len(clear.sent), len(ifacA.sent), len(ifacB.sent))
	}
}

func TestIFACPathRequestDoesNotFanOutInTheClear(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	defer func() { _ = tr.Close() }()

	ifacA := newIFACIface(t, "ifac-a", "net-a")
	ifacB := newIFACIface(t, "ifac-b", "net-b")
	clear := newClearIface("clear")
	for name, iface := range map[string]*mockInterface{
		"ifac-a": ifacA,
		"ifac-b": ifacB,
		"clear":  clear,
	} {
		if err := tr.RegisterInterface(name, iface); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	got := tr.discoveryFanoutIfaces(ifacA)
	names := map[string]bool{}
	for _, iface := range got {
		names[iface.GetName()] = true
	}
	if names["clear"] {
		t.Fatal("path request from IFAC fanned out to a clear interface")
	}
	if !names["ifac-b"] {
		t.Fatal("path request from IFAC should still fan out to another IFAC interface")
	}

	got = tr.discoveryFanoutIfaces(clear)
	names = map[string]bool{}
	for _, iface := range got {
		names[iface.GetName()] = true
	}
	if !names["ifac-a"] || !names["ifac-b"] {
		t.Fatalf("clear path request should still reach IFAC interfaces: %+v", names)
	}
}

func TestIFACLinkRelayDoesNotLeaveInTheClear(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	defer func() { _ = tr.Close() }()

	ifacA := newIFACIface(t, "ifac-a", "net-a")
	clear := newClearIface("clear")
	if err := tr.RegisterInterface("ifac-a", ifacA); err != nil {
		t.Fatalf("register ifac: %v", err)
	}
	if err := tr.RegisterInterface("clear", clear); err != nil {
		t.Fatalf("register clear: %v", err)
	}

	linkID := bytes.Repeat([]byte{0xab}, identity.TruncatedHashLength/8)
	raw := make([]byte, identity.TruncatedHashLength/8+2)
	tr.linkTable.put(linkID, &LinkRelayEntry{
		ReceivedIface: ifacA,
		NextHopIface:  clear,
		TakenHops:     1,
		RemainingHops: 1,
	})
	if !tr.forwardLinkData(linkID, raw, ifacA) {
		t.Fatal("expected the relay to handle the packet")
	}
	if len(clear.sent) != 0 {
		t.Fatal("link data from IFAC was sent in the clear")
	}

	tr.linkTable.put(linkID, &LinkRelayEntry{
		ReceivedIface: clear,
		NextHopIface:  ifacA,
		TakenHops:     1,
		RemainingHops: 1,
	})
	if !tr.forwardLinkData(linkID, raw, clear) {
		t.Fatal("expected clear-to-IFAC relay to handle the packet")
	}
	if len(ifacA.sent) == 0 {
		t.Fatal("link data from a clear interface should still enter an IFAC interface")
	}
}

func TestIFACBridgedLinkRequestDoesNotLeaveInTheClear(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	defer func() { _ = tr.Close() }()

	ifacA := newIFACIface(t, "ifac-a", "net-a")
	clear := newClearIface("clear")
	if err := tr.RegisterInterface("ifac-a", ifacA); err != nil {
		t.Fatalf("register ifac: %v", err)
	}
	if err := tr.RegisterInterface("clear", clear); err != nil {
		t.Fatalf("register clear: %v", err)
	}

	dest := bytes.Repeat([]byte{0x22}, 16)
	next := bytes.Repeat([]byte{0x33}, 16)
	tr.UpdatePath(dest, next, "clear", 1)
	pkt := &packet.Packet{
		HeaderType:      packet.HeaderType1,
		DestinationHash: dest,
		PacketType:      packet.PacketTypeLinkReq,
		Raw:             []byte{0x00, 0x00},
	}
	if !tr.relayBridgedLinkRequestHT1(pkt, pkt.Raw, ifacA) {
		t.Fatal("expected the bridged link request to be handled")
	}
	if len(clear.sent) != 0 {
		t.Fatal("bridged link request from IFAC was sent in the clear")
	}

	tr.UpdatePath(dest, next, "ifac-a", 1)
	if !tr.relayBridgedLinkRequestHT1(pkt, append([]byte(nil), pkt.Raw...), clear) {
		t.Fatal("expected clear-to-IFAC link request to be handled")
	}
	if len(ifacA.sent) == 0 {
		t.Fatal("link request from a clear interface should still enter an IFAC interface")
	}
}

func TestIFACPathResponseDoesNotLeaveInTheClear(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	defer func() { _ = tr.Close() }()

	ifacA := newIFACIface(t, "ifac-a", "net-a")
	clear := newClearIface("clear")
	dest := bytes.Repeat([]byte{0x44}, 16)
	tr.emitAnnounceTableEntry(hash16{}, &PathAnnounceEntry{
		Packet:            &packet.Packet{DestinationHash: dest},
		ReceivedFrom:      ifacA,
		AttachedInterface: clear,
	})
	if len(clear.sent) != 0 {
		t.Fatal("path response for an IFAC-learned announce was sent in the clear")
	}
}
