// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package link

import (
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/destination"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/transport"
)

const hubReceiptTCPPlumbingEnv = "RETICULUM_RUN_TCP_PLUMBING"

func requireHubReceiptTCPPlumbing(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping TCP loopback test in -short mode")
	}
	switch strings.ToLower(os.Getenv(hubReceiptTCPPlumbingEnv)) {
	case "1", "true", "yes", "on":
		return
	default:
		t.Skipf("skipping TCP plumbing test, set %s=1 to enable", hubReceiptTCPPlumbingEnv)
	}
}

func pickLoopbackTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func relayEndpointConfig() *common.ReticulumConfig {
	cfg := unstampedLinkConfig()
	cfg.EnableTransport = false
	cfg.ShareInstance = false
	cfg.InMemoryPathTable = true
	cfg.InMemoryKnownDestinations = true
	return cfg
}

func relayHubConfig() *common.ReticulumConfig {
	cfg := unstampedLinkConfig()
	cfg.EnableTransport = true
	cfg.ShareInstance = false
	cfg.InMemoryPathTable = true
	cfg.InMemoryKnownDestinations = true
	return cfg
}

func hubMutualPath(t *testing.T, trA, trB *transport.Transport, hashA, hashB []byte, destA, destB *destination.Destination) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	lastAnnounce := time.Time{}
	for {
		if trA.HasPath(hashB) && trB.HasPath(hashA) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("mutual path timeout: a->b=%v b->a=%v", trA.HasPath(hashB), trB.HasPath(hashA))
		}
		if time.Since(lastAnnounce) >= 1500*time.Millisecond {
			_ = destA.Announce(false, nil, nil)
			_ = destB.Announce(false, nil, nil)
			lastAnnounce = time.Now()
		}
		time.Sleep(60 * time.Millisecond)
	}
}

func registerTCPServer(t *testing.T, tr *transport.Transport, name string, port int) *interfaces.TCPServerInterface {
	t.Helper()
	srv, err := interfaces.NewTCPServerInterface(name, "127.0.0.1", port, false, false, false)
	if err != nil {
		t.Fatalf("tcp server %s: %v", name, err)
	}
	srv.In = true
	srv.Out = true
	if err := tr.RegisterInterface(name, srv); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	return srv
}

func registerTCPClient(t *testing.T, tr *transport.Transport, name string, port int) *interfaces.TCPClientInterface {
	t.Helper()
	cli, err := interfaces.NewTCPClientInterface(name, "127.0.0.1", port, false, false, true)
	if err != nil {
		t.Fatalf("tcp client %s: %v", name, err)
	}
	cli.In = true
	cli.Out = true
	if err := tr.RegisterInterface(name, cli); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !cli.IsOnline() {
		if time.Now().After(deadline) {
			t.Fatalf("tcp client %s offline", name)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() { _ = cli.Stop() })
	return cli
}

// TestHubRelaysLinkReceiptProof drives a forced direct link delivery proof
// across an enabling transport hub. Without link-table proof relay the
// initiator receipt times out near the minute mark.
func TestHubRelaysLinkReceiptProof(t *testing.T) {
	requireHubReceiptTCPPlumbing(t)
	skipHeavyLinkTestsIfShort(t)

	portAH := pickLoopbackTCPPort(t)
	portBH := pickLoopbackTCPPort(t)

	trHub := transport.NewTransport(relayHubConfig())
	trA := transport.NewTransport(relayEndpointConfig())
	trB := transport.NewTransport(relayEndpointConfig())
	t.Cleanup(func() {
		_ = trA.Close()
		_ = trB.Close()
		_ = trHub.Close()
	})

	registerTCPServer(t, trHub, "hub-a", portAH)
	registerTCPServer(t, trHub, "hub-b", portBH)
	cliA := registerTCPClient(t, trA, "a-hub", portAH)
	_ = registerTCPClient(t, trB, "b-hub", portBH)

	idA, err := identity.New()
	if err != nil {
		t.Fatalf("identity A: %v", err)
	}
	idB, err := identity.New()
	if err != nil {
		t.Fatalf("identity B: %v", err)
	}

	destA, err := destination.New(idA, destination.In, destination.Single, "hubrcp", trA, "a")
	if err != nil {
		t.Fatalf("dest A: %v", err)
	}
	destB, err := destination.New(idB, destination.In, destination.Single, "hubrcp", trB, "b")
	if err != nil {
		t.Fatalf("dest B: %v", err)
	}
	destB.AcceptsLinks(true)
	destB.SetProofStrategy(destination.ProveAll)

	hashA := destA.GetHash()
	hashB := destB.GetHash()
	identity.Remember(nil, hashA, idA.GetPublicKey(), nil)
	identity.Remember(nil, hashB, idB.GetPublicKey(), nil)

	_ = trA.InitializePathRequestHandler()
	_ = trB.InitializePathRequestHandler()

	hubMutualPath(t, trA, trB, hashA, hashB, destA, destB)

	var respLink *Link
	var respMu sync.Mutex
	destB.SetLinkEstablishedCallback(func(l any) {
		if lk, ok := l.(*Link); ok {
			respMu.Lock()
			respLink = lk
			respMu.Unlock()
		}
	})

	est := make(chan struct{}, 1)
	initLink := NewLink(destB, trA, cliA, func(*Link) {
		select {
		case est <- struct{}{}:
		default:
		}
	}, nil)
	if err := initLink.Establish(); err != nil {
		t.Fatalf("Establish: %v", err)
	}
	select {
	case <-est:
	case <-time.After(15 * time.Second):
		t.Fatal("initiator link establishment timeout")
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		respMu.Lock()
		have := respLink != nil
		respMu.Unlock()
		if have {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("responder link never became active")
		}
		time.Sleep(20 * time.Millisecond)
	}

	delivered := make(chan struct{}, 1)
	plain := []byte("hub-relay-receipt-proof")
	enc, err := initLink.encrypt(plain)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	pkt := &packet.Packet{
		HeaderType:      packet.HeaderType1,
		PacketType:      packet.PacketTypeData,
		Context:         packet.ContextNone,
		ContextFlag:     packet.FlagUnset,
		Hops:            0,
		DestinationType: DestTypeLink,
		DestinationHash: initLink.GetLinkID(),
		Data:            enc,
		Link:            initLink,
	}
	if err := pkt.Pack(); err != nil {
		t.Fatalf("pack: %v", err)
	}

	receipt := packet.NewPacketReceipt(pkt)
	receipt.SetLink(initLink)
	receipt.SetDeliveryCallback(func(*packet.PacketReceipt) {
		select {
		case delivered <- struct{}{}:
		default:
		}
	})
	trA.RegisterReceipt(receipt)
	defer receipt.Cancel()

	initLink.recordOutboundData()
	if err := trA.SendPacket(pkt); err != nil {
		t.Fatalf("SendPacket: %v", err)
	}

	select {
	case <-delivered:
		if !receipt.IsDelivered() {
			t.Fatal("callback fired but receipt not DELIVERED")
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for relayed proof status=%d", receipt.GetStatus())
	}
}
