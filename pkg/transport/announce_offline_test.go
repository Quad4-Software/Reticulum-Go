// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
)

// Python Transport._outbound gates every interface on OUT and online before
// an announce can be transmitted or queued. An offline or receive-only
// interface must never collect queued announces: nothing can drain them, so
// the queue only grows (seen in the wild as a multi-thousand entry idle
// queue on QUIC interfaces).
func TestForwardAnnounceSkipsOfflineInterface(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	in := &statsQueueIface{}
	in.Name = "off-in"
	in.Enabled = true
	in.Online = true
	in.Bitrate = 1_000_000
	in.Mode = common.IFModeFull

	out := &statsQueueIface{}
	out.Name = "off-out"
	out.Enabled = true
	out.Online = false
	out.Bitrate = 1_000_000
	out.Mode = common.IFModeFull

	if err := tr.RegisterInterface(in.GetName(), in); err != nil {
		t.Fatal(err)
	}
	if err := tr.RegisterInterface(out.GetName(), out); err != nil {
		t.Fatal(err)
	}

	dest := make([]byte, 16)
	dest[0] = 0xab
	pkt := make([]byte, 48)
	copy(pkt[2:], dest)
	pkt[1] = 1

	if err := tr.forwardAnnouncePacket(pkt, destKey(dest), dest, in, nil); err != nil {
		t.Fatal(err)
	}
	if len(out.sent) != 0 {
		t.Fatalf("offline interface sent %d packets, want 0", len(out.sent))
	}
	if n := out.AnnounceQueueLen(); n != 0 {
		t.Fatalf("offline interface queued %d announces, want 0", n)
	}
}

func TestForwardAnnounceSkipsReceiveOnlyInterface(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	in := &statsQueueIface{}
	in.Name = "ro-in"
	in.Enabled = true
	in.Online = true
	in.Bitrate = 1_000_000
	in.Mode = common.IFModeFull

	out := &statsQueueIface{}
	out.Name = "ro-out"
	out.Enabled = true
	out.Online = true
	out.Bitrate = 1_000_000
	out.Mode = common.IFModeFull
	out.SetOutgoingAllowed(false)

	if err := tr.RegisterInterface(in.GetName(), in); err != nil {
		t.Fatal(err)
	}
	if err := tr.RegisterInterface(out.GetName(), out); err != nil {
		t.Fatal(err)
	}

	dest := make([]byte, 16)
	dest[0] = 0xab
	pkt := make([]byte, 48)
	copy(pkt[2:], dest)
	pkt[1] = 1

	if err := tr.forwardAnnouncePacket(pkt, destKey(dest), dest, in, nil); err != nil {
		t.Fatal(err)
	}
	if len(out.sent) != 0 {
		t.Fatalf("receive-only interface sent %d packets, want 0", len(out.sent))
	}
	if n := out.AnnounceQueueLen(); n != 0 {
		t.Fatalf("receive-only interface queued %d announces, want 0", n)
	}
}

// An online interface that can transmit must still queue when its
// announce_cap window is in the future, so cap pacing keeps working.
func TestForwardAnnounceStillQueuesWhenCappedOnline(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	in := &statsQueueIface{}
	in.Name = "cap-in"
	in.Enabled = true
	in.Online = true
	in.Bitrate = 1_000_000
	in.Mode = common.IFModeFull

	out := &statsQueueIface{}
	out.Name = "cap-out"
	out.Enabled = true
	out.Online = true
	out.Bitrate = 1_000_000
	out.Mode = common.IFModeFull

	if err := tr.RegisterInterface(in.GetName(), in); err != nil {
		t.Fatal(err)
	}
	if err := tr.RegisterInterface(out.GetName(), out); err != nil {
		t.Fatal(err)
	}

	dest := make([]byte, 16)
	dest[0] = 0xab
	pkt := make([]byte, 48)
	copy(pkt[2:], dest)
	pkt[1] = 1

	if err := tr.forwardAnnouncePacket(pkt, destKey(dest), dest, in, nil); err != nil {
		t.Fatal(err)
	}
	pkt2 := append([]byte(nil), pkt...)
	pkt2[3] = 0xcd
	if err := tr.forwardAnnouncePacket(pkt2, destKey(dest), dest, in, nil); err != nil {
		t.Fatal(err)
	}
	if len(out.sent) != 1 {
		t.Fatalf("online interface sent=%d want 1", len(out.sent))
	}
	if n := out.AnnounceQueueLen(); n != 1 {
		t.Fatalf("online capped interface queued %d announces, want 1", n)
	}
}
