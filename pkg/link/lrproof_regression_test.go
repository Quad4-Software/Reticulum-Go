// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package link

import (
	"bytes"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/destination"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/transport"
)

// newPendingInitiatorLink returns an initiator link in StatusPending with a
// real destination identity, matching the state ValidateLinkProof expects
// after a LINKREQUEST has gone out.
func newPendingInitiatorLink(t *testing.T) (*Link, *identity.Identity) {
	t.Helper()
	responderIdent, err := identity.NewIdentity()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	tr := transport.NewTransport(unstampedLinkConfig())
	t.Cleanup(func() { _ = tr.Close() })

	dest, err := destination.New(responderIdent, destination.In, destination.Single, "test", tr, "link")
	if err != nil {
		t.Fatalf("destination: %v", err)
	}
	l := &Link{
		destination:  dest,
		transport:    tr,
		initiator:    true,
		linkID:       bytes.Repeat([]byte{0xAB}, 16),
		expectedHops: transport.PathfinderM,
		requestTime:  time.Now(),
		mtu:          500,
		mode:         ModeDefault,
	}
	l.status.Store(int32(StatusPending))
	if err := l.generateEphemeralKeys(); err != nil {
		t.Fatalf("generateEphemeralKeys: %v", err)
	}
	return l, responderIdent
}

// craftLinkProof builds an LRPROOF packet for the responder's ephemeral pub
// with optional signalling bytes. sigData is what the responder identity
// signs; test cases control whether the signature is genuine or forged.
func craftLinkProof(t *testing.T, l *Link, responder *Link, ident *identity.Identity, signalling []byte, forged bool) *packet.Packet {
	t.Helper()
	ownerSigPub := ident.GetPublicKey()[KeySize:ECPubSize]

	signedData := append([]byte(nil), l.linkID...)
	signedData = append(signedData, responder.pub...)
	signedData = append(signedData, ownerSigPub...)
	signedData = append(signedData, signalling...)

	var signature []byte
	if forged {
		signature = make([]byte, identity.SigLength/8)
		for i := range signature {
			signature[i] = byte(i)
		}
	} else {
		var err error
		signature, err = ident.Sign(signedData)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
	}

	proofData := append([]byte(nil), signature...)
	proofData = append(proofData, responder.pub...)
	proofData = append(proofData, signalling...)

	return &packet.Packet{
		HeaderType:      packet.HeaderType1,
		PacketType:      packet.PacketTypeProof,
		Context:         packet.ContextLRProof,
		DestinationType: DestTypeLink,
		DestinationHash: l.linkID,
		Data:            proofData,
	}
}

// A 96-byte LRPROOF (signature + pub only, no signalling) is valid per RNS:
// Python Link.py:480 defaults signalling to b"" and transport/lrproof.go:92
// accepts the short form.
func TestLRProofNoSignallingAccepted(t *testing.T) {
	l, responderIdent := newPendingInitiatorLink(t)
	responder := &Link{}
	if err := responder.generateEphemeralKeys(); err != nil {
		t.Fatal(err)
	}

	proof := craftLinkProof(t, l, responder, responderIdent, nil, false)
	if len(proof.Data) != identity.SigLength/8+KeySize {
		t.Fatalf("proof len = %d, want %d", len(proof.Data), identity.SigLength/8+KeySize)
	}
	if err := l.ValidateLinkProof(proof, nil); err != nil {
		t.Fatalf("96-byte LRPROOF rejected: %v", err)
	}
	if l.status.Load() != int32(StatusActive) {
		t.Fatalf("status = %d, want ACTIVE", l.status.Load())
	}
	if !bytes.Equal(l.peerPub, responder.pub) {
		t.Fatal("peerPub not set from proof")
	}
	if l.mtu != 500 {
		t.Fatalf("mtu mutated without signalling: %d", l.mtu)
	}
}

// A forged proof carrying bogus MTU signalling must not mutate the pending
// link: mtu, mode and peerPub are only committed after Verify succeeds.
func TestLRProofForgedDoesNotMutate(t *testing.T) {
	l, responderIdent := newPendingInitiatorLink(t)
	responder := &Link{}
	if err := responder.generateEphemeralKeys(); err != nil {
		t.Fatal(err)
	}

	bogus := signallingBytes(9999, ModeDefault)
	proof := craftLinkProof(t, l, responder, responderIdent, bogus, true)
	err := l.ValidateLinkProof(proof, nil)
	if err == nil {
		t.Fatal("forged LRPROOF accepted")
	}
	if l.mtu != 500 {
		t.Fatalf("mtu mutated by forged proof: %d", l.mtu)
	}
	if l.mode != ModeDefault {
		t.Fatalf("mode mutated by forged proof: %d", l.mode)
	}
	if l.peerPub != nil {
		t.Fatal("peerPub set by forged proof")
	}
	if l.status.Load() != int32(StatusPending) {
		t.Fatalf("status = %d after forged proof, want PENDING", l.status.Load())
	}
}

// A proof advertising a different link mode is rejected before signature
// verification (Python Link.py:484).
func TestLRProofModeMismatchRejected(t *testing.T) {
	l, responderIdent := newPendingInitiatorLink(t)
	responder := &Link{}
	if err := responder.generateEphemeralKeys(); err != nil {
		t.Fatal(err)
	}

	// Even a correctly signed proof must fail when the mode differs.
	sig := signallingBytes(500, ModeAES128CBC)
	proof := craftLinkProof(t, l, responder, responderIdent, sig, false)
	err := l.ValidateLinkProof(proof, nil)
	if err == nil {
		t.Fatal("mode-mismatched LRPROOF accepted")
	}
	if l.mtu != 500 || l.mode != ModeDefault {
		t.Fatalf("link mutated by mode-mismatched proof: mtu=%d mode=%d", l.mtu, l.mode)
	}
}

// Odd proof lengths are rejected outright.
func TestLRProofInvalidLengthRejected(t *testing.T) {
	l, responderIdent := newPendingInitiatorLink(t)
	responder := &Link{}
	if err := responder.generateEphemeralKeys(); err != nil {
		t.Fatal(err)
	}

	proof := craftLinkProof(t, l, responder, responderIdent, nil, false)
	proof.Data = append(proof.Data, 0x00) // 97 bytes: neither form
	if err := l.ValidateLinkProof(proof, nil); err == nil {
		t.Fatal("97-byte LRPROOF accepted")
	}
}
