// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"bytes"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
)

// Regression: a proof arriving on the wrong interface must not consume the
// single-use reverse-table entry. The real proof may still arrive on the
// correct outbound interface afterwards.
func TestReverseProofWrongIfaceKeepsEntry(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	wan := newRelayIface("wan")
	rogue := newRelayIface("rogue")
	client := newRelayIface("local")
	client.Type = common.IFTypeUnix
	_ = tr.RegisterInterface("wan", wan)
	_ = tr.RegisterInterface("rogue", rogue)
	_ = tr.RegisterInterface("local", client)

	th := bytes.Repeat([]byte{0x11}, 16)
	tr.reverseTable.put(th, &ReverseEntry{
		ReceivedIface: client,
		OutboundIface: wan,
		Timestamp:     time.Now(),
	})

	flags := byte(0)
	flags |= (packet.HeaderType1 << 6) & packet.HeaderMaskHeaderType
	flags |= (packet.DestinationSingle << 2) & packet.HeaderMaskDestinationType
	flags |= packet.PacketTypeProof & packet.HeaderMaskPacketType
	proofRaw := make([]byte, 0, 2+16+1+8)
	proofRaw = append(proofRaw, flags, 0x01)
	proofRaw = append(proofRaw, th...)
	proofRaw = append(proofRaw, packet.ContextNone)
	proofRaw = append(proofRaw, []byte{1, 2, 3, 4, 5, 6, 7, 8}...)

	proof := &packet.Packet{Raw: proofRaw}
	if err := proof.Unpack(); err != nil {
		t.Fatalf("unpack proof: %v", err)
	}

	// Forged copy on the wrong interface: consumed-but-dropped behavior
	// would kill the real receipt that follows.
	if !tr.forwardReverseProof(proof, rogue) {
		t.Fatal("wrong-iface proof should still be claimed")
	}
	if got := client.snapshot(); len(got) != 0 {
		t.Fatalf("wrong-iface proof delivered %d packets", len(got))
	}

	// The real proof on the outbound interface must still find the entry.
	if !tr.forwardReverseProof(proof, wan) {
		t.Fatal("expected reverse proof forward on correct iface")
	}
	if got := client.snapshot(); len(got) != 1 {
		t.Fatalf("client got %d proofs want 1", len(got))
	}
}

// Regression: HT2 link data carries the link id at raw[18:34], not [2:18].
// Forwarding by fixed offset dropped every multi-hop Python link packet.
func TestForwardLinkDataHT2(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	in := newRelayIface("in")
	out := newRelayIface("out")
	_ = tr.RegisterInterface("in", in)
	_ = tr.RegisterInterface("out", out)

	linkID := bytes.Repeat([]byte{0x42}, 16)
	tr.linkTable.put(linkID, &LinkRelayEntry{
		ReceivedIface: in,
		NextHopIface:  out,
		TakenHops:     1,
		RemainingHops: 1,
		Validated:     true,
		Timestamp:     time.Now(),
	})

	// HT2: flags transport|link|data, transport id at [2:18], link id at [18:34].
	flags := byte(0)
	flags |= (packet.HeaderType2 << 6) & packet.HeaderMaskHeaderType
	flags |= (packet.PropagationTransport << 4) & packet.HeaderMaskTransportType
	flags |= (packet.DestinationLink << 2) & packet.HeaderMaskDestinationType
	flags |= packet.PacketTypeData & packet.HeaderMaskPacketType
	raw := make([]byte, 0, 2+16+16+1+4)
	// One hop taken so far means zero additional hops on the wire.
	raw = append(raw, flags, 0x00)
	raw = append(raw, bytes.Repeat([]byte{0x77}, 16)...) // transport id
	raw = append(raw, linkID...)
	raw = append(raw, packet.ContextNone)
	raw = append(raw, []byte{0xAA, 0xBB, 0xCC, 0xDD}...)

	pkt := &packet.Packet{Raw: raw}
	if err := pkt.Unpack(); err != nil {
		t.Fatalf("unpack ht2: %v", err)
	}
	if !tr.forwardLinkData(pkt.DestinationHash, raw, in) {
		t.Fatal("HT2 link data was not relayed")
	}
	got := out.snapshot()
	if len(got) != 1 {
		t.Fatalf("expected 1 relayed packet, got %d", len(got))
	}
	if got[0][1] != 1 {
		t.Fatalf("hops not incremented: got %d want 1", got[0][1])
	}
}

// Regression: forged link requests must not grow the relay table forever.
func TestLinkRelayTableCap(t *testing.T) {
	lt := newLinkRelayTable()
	for i := range maxLinkRelayEntries + 64 {
		var id [16]byte
		id[0] = byte(i >> 8)
		id[1] = byte(i)
		lt.put(id[:], &LinkRelayEntry{Timestamp: time.Now(), Validated: false})
	}
	lt.mu.RLock()
	n := len(lt.entries)
	lt.mu.RUnlock()
	if n > maxLinkRelayEntries {
		t.Fatalf("link relay table %d exceeds cap %d", n, maxLinkRelayEntries)
	}
}

// Regression: the reverse table is bounded too. Oldest entries evict first.
func TestReverseTableCap(t *testing.T) {
	rt := &reverseTable{entries: make(map[hash16]*ReverseEntry)}
	for i := range maxReverseEntries + 64 {
		var id [16]byte
		id[0] = byte(i >> 8)
		id[1] = byte(i)
		rt.put(id[:], &ReverseEntry{Timestamp: time.Now()})
	}
	rt.mu.Lock()
	n := len(rt.entries)
	rt.mu.Unlock()
	if n > maxReverseEntries {
		t.Fatalf("reverse table %d exceeds cap %d", n, maxReverseEntries)
	}
}

// Regression: an inbound HT2 link request forwarded onto a 1-hop path is
// stripped to HT1 in place, which mutates the parsed packet's Raw buffer.
// The relayed-link entry must key on the forwarded bytes: the responder
// hashes those into the link ID it sends the proof to, so keying on the
// mutated inbound packet dropped every proof at the relay.
func TestRecordLinkRelayKeysForwardedPacket(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })
	tr.SetIdentity(mustIdentity(t))

	in := newRelayIface("in")
	out := newRelayIface("out")
	_ = tr.RegisterInterface("in", in)
	_ = tr.RegisterInterface("out", out)

	destHash := bytes.Repeat([]byte{0xAA}, 16)
	tr.UpdatePath(destHash, destHash, "out", 1)

	requestData := bytes.Repeat([]byte{0x42}, packet.LinkRequestECPubSize+3)
	flags := byte(0)
	flags |= (packet.HeaderType2 << 6) & packet.HeaderMaskHeaderType
	flags |= (packet.PropagationTransport << 4) & packet.HeaderMaskTransportType
	flags |= (packet.DestinationSingle << 2) & packet.HeaderMaskDestinationType
	flags |= packet.PacketTypeLinkReq & packet.HeaderMaskPacketType

	raw := make([]byte, 0, 2+16+16+1+len(requestData))
	raw = append(raw, flags, 0x00)
	raw = append(raw, tr.ourTransportID()...)
	raw = append(raw, destHash...)
	raw = append(raw, packet.ContextNone)
	raw = append(raw, requestData...)

	pkt := &packet.Packet{Raw: raw}
	if err := pkt.Unpack(); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if !tr.forwardTransportPacket(pkt, raw, in) {
		t.Fatal("HT2 link request was not relayed")
	}
	sent := out.snapshot()
	if len(sent) != 1 {
		t.Fatalf("expected 1 forwarded packet, got %d", len(sent))
	}

	fwd := &packet.Packet{Raw: sent[0]}
	if err := fwd.Unpack(); err != nil {
		t.Fatalf("unpack forwarded: %v", err)
	}
	wantID := packet.LinkIDFromLinkRequest(fwd)
	entry, ok := tr.linkTable.get(wantID)
	if !ok {
		t.Fatal("relayed link not keyed by forwarded packet link ID")
	}
	if !bytes.Equal(entry.DestinationHash, destHash) {
		t.Fatalf("entry dest hash = %x want %x", entry.DestinationHash, destHash)
	}
}

// Regression: reverse proof forwarding must account inbound hops on the
// receiving interface (wire+1 for normal ifaces, unchanged for local
// clients), matching the forward relay path. Before the fix the proof was
// re-emitted with the incoming hop count.
func TestReverseProofAccountsInboundHops(t *testing.T) {
	buildProof := func(th []byte, hops byte) *packet.Packet {
		flags := byte(0)
		flags |= (packet.HeaderType1 << 6) & packet.HeaderMaskHeaderType
		flags |= (packet.DestinationSingle << 2) & packet.HeaderMaskDestinationType
		flags |= packet.PacketTypeProof & packet.HeaderMaskPacketType
		raw := make([]byte, 0, 2+16+1+8)
		raw = append(raw, flags, hops)
		raw = append(raw, th...)
		raw = append(raw, packet.ContextNone)
		raw = append(raw, []byte{1, 2, 3, 4, 5, 6, 7, 8}...)
		p := &packet.Packet{Raw: raw}
		if err := p.Unpack(); err != nil {
			t.Fatalf("unpack proof: %v", err)
		}
		return p
	}

	t.Run("non-local iface increments hops", func(t *testing.T) {
		tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
		t.Cleanup(func() { _ = tr.Close() })

		back := newRelayIface("back")
		out := newRelayIface("out")
		_ = tr.RegisterInterface("back", back)
		_ = tr.RegisterInterface("out", out)

		th := bytes.Repeat([]byte{0x22}, 16)
		tr.reverseTable.put(th, &ReverseEntry{
			ReceivedIface: back,
			OutboundIface: out,
			Timestamp:     time.Now(),
		})

		if !tr.forwardReverseProof(buildProof(th, 2), out) {
			t.Fatal("expected reverse proof forward")
		}
		got := back.snapshot()
		if len(got) != 1 {
			t.Fatalf("back got %d packets want 1", len(got))
		}
		if got[0][1] != 3 {
			t.Fatalf("hops = %d, want wire 2 + inbound 1 = 3", got[0][1])
		}
	})

	t.Run("local client iface preserves hops", func(t *testing.T) {
		tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
		t.Cleanup(func() { _ = tr.Close() })

		back := newRelayIface("back")
		local := newRelayIface("local")
		local.Type = common.IFTypeUnix
		_ = tr.RegisterInterface("back", back)
		_ = tr.RegisterInterface("local", local)

		th := bytes.Repeat([]byte{0x33}, 16)
		tr.reverseTable.put(th, &ReverseEntry{
			ReceivedIface: back,
			OutboundIface: local,
			Timestamp:     time.Now(),
		})

		if !tr.forwardReverseProof(buildProof(th, 2), local) {
			t.Fatal("expected reverse proof forward")
		}
		got := back.snapshot()
		if len(got) != 1 {
			t.Fatalf("back got %d packets want 1", len(got))
		}
		if got[0][1] != 2 {
			t.Fatalf("hops = %d, want unchanged 2 for local client iface", got[0][1])
		}
	})
}

// Regression: forwardTransportPacket must key the reverse-table entry on the
// packet's own truncated hash captured BEFORE stripHeaderType2 mutates raw.
// The HT2 hashable covers raw[18:], so hashing after the in-place strip
// produced a key no proof could ever match.
func TestForwardTransportPacketReverseEntryKeyedOnOriginalHash(t *testing.T) {
	tr := NewTransport(unstampedTestConfig(true))
	t.Cleanup(func() { _ = tr.Close() })

	in := newRelayIface("in")
	out := newRelayIface("out")
	_ = tr.RegisterInterface("in", in)
	_ = tr.RegisterInterface("out", out)

	dest := bytes.Repeat([]byte{0xAB}, 16)
	nextHop := bytes.Repeat([]byte{0xCD}, 16)
	tr.UpdatePath(dest, nextHop, "out", 1)

	raw := buildHT2Packet(tr.ourTransportID(), dest, 0, []byte("strip-me"))

	// True truncated hash of the HT2 packet, from a pristine copy. The
	// forwarded packet is NOT pre-hashed, so any lazy-hash reuse inside the
	// relay sees the mutated raw.
	truth := &packet.Packet{Raw: append([]byte(nil), raw...)}
	if err := truth.Unpack(); err != nil {
		t.Fatalf("unpack truth: %v", err)
	}
	th := append([]byte(nil), truth.TruncatedHash()...)

	pkt := &packet.Packet{Raw: raw}
	if err := pkt.Unpack(); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if !tr.forwardTransportPacket(pkt, raw, in) {
		t.Fatal("expected transport relay")
	}

	if _, ok := tr.reverseTable.get(th); !ok {
		t.Fatal("reverse entry missing under the true packet truncated hash")
	}

	// The matching proof must be honored end to end.
	flags := byte(0)
	flags |= (packet.HeaderType1 << 6) & packet.HeaderMaskHeaderType
	flags |= (packet.DestinationSingle << 2) & packet.HeaderMaskDestinationType
	flags |= packet.PacketTypeProof & packet.HeaderMaskPacketType
	proofRaw := make([]byte, 0, 2+16+1+8)
	proofRaw = append(proofRaw, flags, 0x00)
	proofRaw = append(proofRaw, th...)
	proofRaw = append(proofRaw, packet.ContextNone)
	proofRaw = append(proofRaw, []byte{9, 9, 9, 9}...)
	proof := &packet.Packet{Raw: proofRaw}
	if err := proof.Unpack(); err != nil {
		t.Fatalf("unpack proof: %v", err)
	}
	if !tr.forwardReverseProof(proof, out) {
		t.Fatal("proof for relayed HT2 packet was not matched")
	}
	if got := in.snapshot(); len(got) != 1 {
		t.Fatalf("proof should return on ingress iface, got %d", len(got))
	}
}
