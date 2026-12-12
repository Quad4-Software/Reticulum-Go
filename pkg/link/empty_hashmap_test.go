// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package link

import (
	"bytes"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/resource"
)

// RNS 1.6.0: an advertisement carrying an empty hashmap ("m": b"", used
// when the hashmap is deferred to HMU segments) must be accepted. The
// receiver then requests the initial hashmap with HASHMAP_IS_EMPTY (0xFE).
func TestEmptyHashmapAdvertisementAccepted(t *testing.T) {
	l := &Link{mdu: 500}
	adv := &resource.ResourceAdvertisement{
		Parts:        2,
		TransferSize: 64,
		Hash:         make([]byte, 32),
		RandomHash:   make([]byte, resource.RandomHashSize),
		// Empty hashmap: deferred to HMU (RNS 1.6.0).
	}
	if err := l.beginIncomingResource(adv); err != nil {
		t.Fatalf("beginIncomingResource rejected empty hashmap: %v", err)
	}
	defer l.resetIncomingResource()

	// The REQ attempt reaches SendPacketWithContext, which fails on an
	// inactive link. Before the fix this path was dead code: the function
	// fell through to the exhausted-map error instead.
	if err := l.sendIncomingResourceReqNext(); err == nil {
		t.Fatal("expected send attempt to fail on inactive link")
	}
	rx := l.incomingRx
	if rx == nil {
		t.Fatal("incomingRx cleared unexpectedly")
	}
	if !rx.waitingForHmu {
		t.Fatal("receiver did not mark waitingForHmu after HASHMAP_IS_EMPTY request")
	}
	if rx.hmuRounds != 1 {
		t.Fatalf("hmuRounds = %d, want 1", rx.hmuRounds)
	}

	// While waitingForHmu, repeat calls must not spam another 0xFE request:
	// the second call returns nil instead of reaching the send path.
	if err := l.sendIncomingResourceReqNext(); err != nil {
		t.Fatalf("waitingForHmu resend should be suppressed, got: %v", err)
	}
	if rx.hmuRounds != 1 {
		t.Fatalf("hmuRounds = %d after suppressed call, want 1", rx.hmuRounds)
	}
}

// The sender answers HASHMAP_IS_EMPTY with hashmap segment 0 directly and
// must NOT advance outgoingReceiverMinPart (Python Resource.py:1066-1079).
// The old code went through chooseHashmapUpdateSegment, which rejects
// segment <= 0, so the HMU was silently dropped and receiverMinPart was
// still advanced.
func TestHashmapIsEmptyServesSegmentZero(t *testing.T) {
	const sdu = 384
	payload := bytes.Repeat([]byte{0x52}, 40000)
	res, err := resource.New(payload, false)
	if err != nil {
		t.Fatalf("resource.New: %v", err)
	}
	identityEncrypt := func(plain []byte) ([]byte, error) {
		return bytes.Repeat([]byte{0x11}, len(plain)), nil
	}
	if err := res.PrepareOutboundForLink(identityEncrypt, sdu); err != nil {
		t.Fatalf("PrepareOutboundForLink: %v", err)
	}

	l := &Link{mdu: 500}
	l.outgoingRes = res

	req := append([]byte{hashmapIsEmpty}, res.GetHash()...)
	l.dispatchOutgoingResourceRequests(req)

	l.outgoingMu.Lock()
	minPart := l.outgoingReceiverMinPart
	l.outgoingMu.Unlock()
	if minPart != 0 {
		t.Fatalf("outgoingReceiverMinPart = %d after 0xFE reply, want 0", minPart)
	}
}

// End-to-end: responder receives an empty-hashmap advertisement, asks for
// hashmap segment 0 via 0xFE, the sender serves it, parts are requested
// and delivered, and the transfer completes.
func TestEmptyHashmapEndToEnd(t *testing.T) {
	init, resp, cleanup := establishImpairedLink(t, impairedOptions{})
	defer cleanup()

	if err := resp.SetResourceStrategy(AcceptAll); err != nil {
		t.Fatalf("SetResourceStrategy: %v", err)
	}
	got := make(chan []byte, 1)
	resp.SetResourceConcludedCallback(func(p any) {
		switch v := p.(type) {
		case IncomingResource:
			got <- v.Data
		case []byte:
			got <- v
		}
	})

	// Prepare the outgoing resource on the sender exactly as SendResource
	// does, but hold it manually so the crafted advertisement can carry an
	// empty hashmap.
	payload := bytes.Repeat([]byte{0x9C}, 120_000)
	res, err := resource.New(payload, false)
	if err != nil {
		t.Fatalf("resource.New: %v", err)
	}
	if err := res.PrepareOutboundForLink(init.encrypt, init.resourceSDU()); err != nil {
		t.Fatalf("PrepareOutboundForLink: %v", err)
	}
	res.Activate()
	init.outgoingMu.Lock()
	init.outgoingRes = res
	init.outgoingReceiverMinPart = 0
	init.outgoingMu.Unlock()

	adv := resource.NewResourceAdvertisement(res)
	if adv == nil {
		t.Fatal("NewResourceAdvertisement returned nil")
	}
	adv.Hashmap = nil // RNS 1.6.0 deferred hashmap
	advData, err := adv.Pack(0, init.mdu)
	if err != nil {
		t.Fatalf("adv.Pack: %v", err)
	}
	ct, err := init.encrypt(advData)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := resp.handleResourceAdvertisement(&packet.Packet{Data: ct}); err != nil {
		t.Fatalf("handleResourceAdvertisement: %v", err)
	}

	// beginIncomingResource happens synchronously inside the advertisement
	// handler. waitingForHmu may already be cleared again by the time we
	// look (the pipe delivers the HMU reply inline), so assert only that an
	// incoming resource was started; the transfer below proves the rest.
	resp.incomingMu.Lock()
	rx := resp.incomingRx
	resp.incomingMu.Unlock()
	if rx == nil {
		// The whole HMU + part exchange may have already completed on the
		// pipe. The concluded-callback assertion below is authoritative.
		t.Log("incomingRx already cleared; transfer likely completed inline")
	}

	select {
	case b := <-got:
		if !bytes.Equal(b, payload) {
			t.Fatalf("payload mismatch: got %d bytes want %d", len(b), len(payload))
		}
	case <-time.After(60 * time.Second):
		t.Fatal("resource transfer with deferred hashmap never concluded")
	}
}
