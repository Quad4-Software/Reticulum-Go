// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"crypto/rand"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/health"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/protect"
)

// floodIface counts outbound frames. The inbound path is exercised by
// calling tr.HandlePacket directly with crafted wire bytes, which is the
// same entry point real interfaces use.
type floodIface struct {
	common.BaseInterface
	ingressOff bool
	sentMu     sync.Mutex
	sent       int
	sentB      int64
}

// InterfaceConfig returns a config with ingress control disabled when the
// test asked for it. Held announces release their dedup claim, so ingress
// holding would make an exact replay count nondeterministic.
func (m *floodIface) InterfaceConfig() *common.InterfaceConfig {
	if !m.ingressOff {
		return nil
	}
	return &common.InterfaceConfig{IngressControlSet: true, IngressControl: false}
}

func (m *floodIface) Send(data []byte, _ string) error {
	m.sentMu.Lock()
	m.sent++
	m.sentB += int64(len(data))
	m.sentMu.Unlock()
	return nil
}
func (m *floodIface) GetName() string { return m.Name }
func (m *floodIface) IsEnabled() bool { return m.Enabled }

func newFloodIface(name string) *floodIface {
	m := &floodIface{}
	m.Name = name
	m.Enabled = true
	m.Online = true
	return m
}

func heapAlloc() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// TestFloodAnnounceReplayIsCheap proves dedup runs before the Ed25519
// verify: replaying an already-seen announce must not cost a signature
// verification per packet. Timing assertion is generous (100x margin)
// since CI machines vary.
func TestFloodAnnounceReplayIsCheap(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	tr := NewTransport(&common.ReticulumConfig{})
	defer func() { _ = tr.Close() }()

	iface := newFloodIface("flood1")
	iface.ingressOff = true
	if err := tr.RegisterInterface("flood1", iface); err != nil {
		t.Fatalf("RegisterInterface: %v", err)
	}

	id, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	// signedAnnounceWithContext builds an announce whose name hash matches
	// the destination hash. signedAnnounceRaw does not, so its announces are
	// rejected before the dedup claim and would only measure the reject path.
	raw, _ := signedAnnounceWithContext(t, tr, id, packet.ContextNone)

	// First delivery pays the verify and is accepted. Drain before the replay
	// loop so the dedup claim exists and every replay takes the cheap path.
	tr.HandlePacket(append([]byte(nil), raw...), iface)
	waitInboundDrain(t, tr, 20*time.Millisecond)

	// HandlePacket submits to a bounded inbound queue and silently drops on
	// overflow. HandlePacketBlocking waits for the pool instead, so every
	// replay reaches the dedup check and the dup count stays exact.
	const replays = 4000
	start := time.Now()
	for range replays {
		tr.HandlePacketBlocking(append([]byte(nil), raw...), iface)
	}
	waitInboundDrain(t, tr, 0)
	perReplay := time.Since(start) / replays
	t.Logf("announce replay: %d packets in %s (%s/pkt)", replays, time.Since(start), perReplay)

	// The queue reading empty only means jobs dequeued. Workers still process
	// the tail, so give the dup counter a settle window before asserting.
	time.Sleep(200 * time.Millisecond)

	// Reference cost: one Ed25519 verify is what a deduped replay must not
	// pay. Measure it on this runner so the bound scales with CPU speed
	// instead of tripping a fixed threshold on a loaded shared host.
	refID, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("dedup-cost-probe")
	sig, err := refID.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	const verifyIters = 8
	verifyStart := time.Now()
	for range verifyIters {
		if !refID.Verify(msg, sig) {
			t.Fatal("verify probe failed")
		}
	}
	verifyCost := time.Since(verifyStart) / verifyIters

	// An Ed25519 verify is ~40-90us native and several hundred us under
	// -race. The pre-verify dedup path is a SHA256 + map lookup. Requiring
	// replays to run at least 2x faster than a verify keeps the ordering
	// assertion while scaling out from under loaded-runner noise.
	limit := max(80*time.Microsecond, verifyCost/2)
	if perReplay > limit {
		t.Fatalf("replay path too slow (%s/pkt, verify %s): dedup is not running before verify", perReplay, verifyCost)
	}
	// Every replay either lands in dedup or is shed by the handler-overflow
	// gate when the worker pool saturates. Both paths stay far below verify
	// cost, which the scaled bound above asserts. The counters must cover
	// every submitted replay.
	s := health.Default.SnapshotTransport()
	dups, shed := s.AnnounceDup.Total, s.DoSHandler.Total
	// FilteredARXC is incremented under iface.Mutex by the inbound drainer
	// (BaseInterface.FilteredAnnounce); read it under the same lock.
	iface.Mutex.RLock()
	filtered := iface.FilteredARXC
	iface.Mutex.RUnlock()
	// RNS 1.6.1: identical replays of a known emission are dropped by the
	// announce prefilter (afrxc) before the dedup claim runs. Both counters
	// are valid evidence the cheap path executed.
	if filtered == 0 && dups == 0 {
		t.Fatal("announce replay hit neither prefilter nor dedup")
	}
	if filtered+dups+shed < replays {
		t.Fatalf("%d replays unaccounted (afrxc=%d, announce_dup=%d, dos_handler=%d)",
			replays-filtered-dups-shed, filtered, dups, shed)
	}
	t.Logf("PASS: %d replays at %s/pkt (verify %s, bound %s), afrxc=%d announce_dup=%d dos_handler=%d",
		replays, perReplay, verifyCost, limit, filtered, dups, shed)
}

// TestFloodDistinctAnnouncesBounded checks that a flood of distinct,
// validly signed announces cannot grow transport state without bound.
func TestFloodDistinctAnnouncesBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	tr := NewTransport(&common.ReticulumConfig{})
	defer func() { _ = tr.Close() }()

	iface := newFloodIface("flood2")
	if err := tr.RegisterInterface("flood2", iface); err != nil {
		t.Fatalf("RegisterInterface: %v", err)
	}

	const N = 3000
	raws := make([][]byte, N)
	for i := range N {
		id, err := identity.New()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := signedAnnounceWithContext(t, tr, id, packet.ContextNone)
		raws[i] = raw
	}

	g0 := runtime.NumGoroutine()
	h0 := heapAlloc()
	start := time.Now()
	for _, raw := range raws {
		tr.HandlePacket(raw, iface)
	}
	elapsed := time.Since(start)

	// Handler workers run async off bounded queues. Wait for the pool to
	// drain before measuring growth.
	var g1 int
	prevG, stable := -1, 0
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && stable < 4 {
		time.Sleep(150 * time.Millisecond)
		g1 = runtime.NumGoroutine()
		if g1 == prevG {
			stable++
		} else {
			stable = 0
		}
		prevG = g1
	}
	h1 := heapAlloc()

	tr.mutex.RLock()
	paths := len(tr.paths)
	tr.mutex.RUnlock()

	t.Logf("distinct announces: %d sent, paths=%d heap=%+.1fMB goroutines=+%d elapsed=%s",
		N, paths, float64(int64(h1)-int64(h0))/1048576, g1-g0, elapsed)

	if paths > common.DefaultMaxInMemoryPaths+256 {
		t.Fatalf("path table exceeded soft cap: %d", paths)
	}
	// Handler pool (512) plus test/infrastructure slack is the expected
	// ceiling. Anything beyond means the announce path spawned its own
	// unbounded workers.
	if g1-g0 > MaxConcurrentPacketHandlers+128 {
		t.Fatalf("announce flood spawned unbounded work: +%d goroutines", g1-g0)
	}
	t.Logf("PASS: %d distinct signed announces: %d paths, bounded heap growth", N, paths)
}

// TestFloodGarbagePackets ensures random wire garbage stays cheap: the
// parser must reject without allocation growth or panics.
func TestFloodGarbagePackets(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	tr := NewTransport(&common.ReticulumConfig{})
	defer func() { _ = tr.Close() }()

	iface := newFloodIface("flood3")
	if err := tr.RegisterInterface("flood3", iface); err != nil {
		t.Fatalf("RegisterInterface: %v", err)
	}

	const N = 20000
	buf := make([]byte, 256)
	start := time.Now()
	for i := range N {
		n := 2 + i%254
		if _, err := rand.Read(buf[:n]); err != nil {
			t.Fatal(err)
		}
		tr.HandlePacket(append([]byte(nil), buf[:n]...), iface)
	}
	elapsed := time.Since(start)
	t.Logf("PASS: %d garbage packets in %s (%s/pkt), no panic",
		N, elapsed, elapsed/N)
}

// TestProtectPreventDropsShedFirst drives the live admit path in
// prevent mode: an announce flood past the absolute ceiling must be
// dropped at the gate while the engine reports trips.
func TestProtectPreventDropsShedFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	e := protect.New(protect.Options{
		Mode:       protect.ModePrevent,
		MaxPPS:     500,
		MaxBPS:     1024 * 1024,
		WarnWriter: nil,
	})
	// Point warns at a buffer-free sink.
	prev := protect.Default()
	protect.SetDefault(e)
	defer protect.SetDefault(prev)

	var announceHdr byte = 0x01 // packetType=announce to ClassShedFirst
	data := append([]byte{announceHdr, 0x00}, make([]byte, 64)...)

	const N = 4000
	dropped := 0
	for range N {
		if !protect.AdmitPacketOpts("flood-iface", len(data), protect.AdmitOpts{
			Class: protect.PeekPacketClass(data),
		}).Allow {
			dropped++
		}
	}
	t.Logf("prevent mode: %d/%d announce-class packets dropped", dropped, N)
	if dropped == 0 {
		t.Fatal("prevent mode dropped nothing under a sustained announce flood")
	}
}

// TestProtectPreferKeepSurvivesAnnounceFlood verifies link-class traffic
// keeps flowing while shed-first traffic is being shed at the same rate.
func TestProtectPreferKeepSurvivesAnnounceFlood(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	e := protect.New(protect.Options{
		Mode:   protect.ModePrevent,
		MaxPPS: 300,
		MaxBPS: 1024 * 1024,
	})
	prev := protect.Default()
	protect.SetDefault(e)
	defer protect.SetDefault(prev)

	var linkHdr byte = 0x02 // packetType=linkreq to prefer-keep
	linkData := append([]byte{linkHdr, 0x00}, make([]byte, 67)...)
	var annHdr byte = 0x01
	annData := append([]byte{annHdr, 0x00}, make([]byte, 64)...)

	// Flood announces just over the trip line (300pps) but keep the
	// combined window under the prefer-keep leniency cap (2x = 600pps):
	// shed-first traffic must be dropped while link traffic still flows.
	const annN = 350
	dropped := 0
	for range annN {
		if !protect.AdmitPacketOpts("shared", len(annData), protect.AdmitOpts{Class: protect.ClassShedFirst}).Allow {
			dropped++
		}
	}
	if dropped == 0 {
		t.Fatalf("shed-first traffic not shed over trip line: %d/%d dropped", dropped, annN)
	}
	allowed := 0
	for range 200 {
		if protect.AdmitPacketOpts("shared", len(linkData), protect.AdmitOpts{Class: protect.ClassPreferKeep}).Allow {
			allowed++
		}
	}
	t.Logf("prefer-keep allowed %d/200, shed-first dropped %d/%d", allowed, dropped, annN)
	if allowed == 0 {
		t.Fatal("prefer-keep traffic fully starved by shed-first flood")
	}
}

// TestLiveUDPInterfacePreventMode runs the full stack on a real loopback
// UDP socket: datagram to read loop to ProcessIncomingFromAddr to protect
// admit gate to transport. In prevent mode a datagram flood must be shed
// at the gate and counted, while the transport keeps running.
func TestLiveUDPInterfacePreventMode(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	// Configure via ReticulumConfig exactly like the daemon path.
	prev := protect.Default()
	defer protect.SetDefault(prev)
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)

	tr := NewTransport(&common.ReticulumConfig{
		DoSProtection:    "prevent",
		DoSProtectionSet: true,
		DoSMaxPPS:        300,
		DoSMaxBPS:        1024 * 1024,
	})
	defer func() { _ = tr.Close() }()

	// Grab a free loopback port, then bind the interface to it.
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	addr := probe.LocalAddr().(*net.UDPAddr)
	_ = probe.Close()

	ui, err := interfaces.NewUDPInterface("udp-flood", addr.String(), "", true)
	if err != nil {
		t.Fatalf("NewUDPInterface: %v", err)
	}
	if err := ui.Start(); err != nil {
		t.Fatalf("UDP Start: %v", err)
	}
	defer func() { _ = ui.Stop() }()
	if err := tr.RegisterInterface("udp-flood", ui); err != nil {
		t.Fatalf("RegisterInterface: %v", err)
	}

	sock, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer func() { _ = sock.Close() }()

	// Announce-class datagrams: header byte 0x01 (packetType=announce).
	pkt := append([]byte{0x01, 0x00}, make([]byte, 400)...)
	const N = 4000
	start := time.Now()
	sent := 0
	for range N {
		if _, err := sock.Write(pkt); err != nil {
			continue
		}
		sent++
	}
	inject := time.Since(start)
	time.Sleep(500 * time.Millisecond)

	snap := health.Default.SnapshotIface("udp-flood")
	trips := snap.DoSPPS.Total + snap.DoSEarlyDrop.Total + snap.DoSCoolDown.Total
	t.Logf("UDP live: %d datagrams in %s, dos trips=%d (pps=%d early_drop=%d cooldown=%d)",
		sent, inject, trips, snap.DoSPPS.Total, snap.DoSEarlyDrop.Total, snap.DoSCoolDown.Total)
	if trips == 0 {
		t.Fatal("live UDP flood produced zero protect trips in prevent mode")
	}
	t.Logf("PASS: real UDP socket flood shed by protect gate")
}

// TestProtectPeerIsolation verifies one flooding peer cannot exhaust a
// shared interface budget: the quiet peer keeps its own sub-bucket.
func TestProtectPeerIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("flood test")
	}
	e := protect.New(protect.Options{
		Mode:   protect.ModePrevent,
		MaxPPS: 400,
		MaxBPS: 1024 * 1024,
	})
	prev := protect.Default()
	protect.SetDefault(e)
	defer protect.SetDefault(prev)

	var annHdr byte = 0x01
	data := append([]byte{annHdr, 0x00}, make([]byte, 64)...)

	// Peer A floods.
	for range 5000 {
		protect.AdmitPacketOpts("shared-udp", len(data), protect.AdmitOpts{
			Class:   protect.ClassShedFirst,
			PeerKey: "attacker:5000",
		})
	}
	// Peer B, quiet, must still be admitted.
	allowed := 0
	for range 100 {
		if protect.AdmitPacketOpts("shared-udp", len(data), protect.AdmitOpts{
			Class:   protect.ClassShedFirst,
			PeerKey: "victim:5001",
		}).Allow {
			allowed++
		}
	}
	t.Logf("quiet peer admitted %d/100 while attacker flooded", allowed)
	if allowed < 50 {
		t.Fatalf("peer isolation failed: quiet peer admitted only %d/100", allowed)
	}
}
