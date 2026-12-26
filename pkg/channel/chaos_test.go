// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package channel

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/transport"
)

// chaosInject is one queued wire delivery. fireCb marks the copy that raises
// the link-level delivered callback.
type chaosInject struct {
	pkt    any
	raw    []byte
	fireCb bool
}

// chaosOutlet is a deterministic transport.LinkInterface that injects packet
// loss, bounded reorder, duplication and jitter, while honoring the real
// timeout/delivered callback contract the channel relies on for retransmits.
// A single dispatcher goroutine drains the injection queue in near-order; a
// copy is inserted at a random position within the last reorderDepth slots,
// so reorder never exceeds the channel's RX window.
type chaosOutlet struct {
	mu           sync.Mutex
	rng          *rand.Rand
	status       byte
	rtt          float64
	lossProb     float64
	dupProb      float64
	reorderDepth int
	tick         time.Duration // serialized pacing between deliveries
	closed       bool
	// deliver injects a raw channel packet at the peer (peer.HandleInbound).
	deliver func(data []byte)

	pending    []chaosInject
	wake       chan struct{}
	quit       chan struct{}
	delivered  map[any]func(any)
	pendingAck map[any]bool
	raws       map[any][]byte
	wg         sync.WaitGroup
}

func newChaosOutlet(seed uint64, lossProb, dupProb float64, reorderDepth int, tick time.Duration) *chaosOutlet {
	o := &chaosOutlet{
		rng:          rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		status:       transport.StatusActive,
		rtt:          0.01,
		lossProb:     lossProb,
		dupProb:      dupProb,
		reorderDepth: reorderDepth,
		tick:         tick,
		wake:         make(chan struct{}, 1),
		quit:         make(chan struct{}),
		delivered:    make(map[any]func(any)),
		pendingAck:   make(map[any]bool),
		raws:         make(map[any][]byte),
	}
	o.wg.Add(1)
	go o.dispatch()
	return o
}

// dispatch serializes wire delivery and delivered-callback invocation.
func (o *chaosOutlet) dispatch() {
	defer o.wg.Done()
	for {
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			return
		}
		if len(o.pending) == 0 {
			o.mu.Unlock()
			select {
			case <-o.wake:
				continue
			case <-o.quit:
				return
			}
		}
		inj := o.pending[0]
		o.pending = o.pending[1:]
		deliver := o.deliver
		var cb func(any)
		if inj.fireCb {
			cb = o.delivered[inj.pkt]
			if cb == nil {
				o.pendingAck[inj.pkt] = true
			}
		}
		o.mu.Unlock()

		if deliver != nil {
			deliver(inj.raw)
		}
		if o.tick > 0 {
			time.Sleep(o.tick)
		}
		if cb != nil {
			cb(inj.pkt)
		}
	}
}

func (o *chaosOutlet) GetStatus() byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0
	}
	return o.status
}

// clean disables loss and duplication so in-flight retries land
// deterministically once the chaos phase of a test is over.
func (o *chaosOutlet) clean() {
	o.mu.Lock()
	o.lossProb = 0
	o.dupProb = 0
	o.mu.Unlock()
}

func (o *chaosOutlet) setStatus(s byte) {
	o.mu.Lock()
	o.status = s
	o.mu.Unlock()
}

func (o *chaosOutlet) GetRTT() float64   { return o.rtt }
func (o *chaosOutlet) RTT() float64      { return o.rtt }
func (o *chaosOutlet) GetMDU() int       { return 512 }
func (o *chaosOutlet) GetLinkID() []byte { return []byte("chaoslink") }

func (o *chaosOutlet) Send(data []byte) any {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	raw := append([]byte(nil), data...)
	pkt := &packet.Packet{Raw: raw}
	o.raws[pkt] = raw
	o.mu.Unlock()
	o.attempt(pkt, raw)
	return pkt
}

func (o *chaosOutlet) Resend(p any) error {
	o.mu.Lock()
	raw, ok := o.raws[p]
	closed := o.closed
	o.mu.Unlock()
	if !ok || closed {
		return fmt.Errorf("chaos outlet cannot resend")
	}
	o.attempt(p, raw)
	return nil
}

// attempt rolls loss/duplication for one transmission and inserts the
// surviving copies at randomized tail positions in the delivery queue.
func (o *chaosOutlet) attempt(pkt any, raw []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.rng.Float64() < o.lossProb {
		// Silent loss: only the registered timeout callback will fire.
		return
	}
	copies := 1
	if o.rng.Float64() < o.dupProb {
		copies = 2
	}
	for i := 0; i < copies; i++ {
		pos := len(o.pending)
		if back := min(len(o.pending), o.reorderDepth); back > 0 {
			pos = len(o.pending) - 1 - int(o.rng.Int64N(int64(back)))
		}
		o.pending = slices.Insert(o.pending, pos, chaosInject{pkt: pkt, raw: raw, fireCb: i == 0})
	}
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *chaosOutlet) SetPacketTimeout(p any, cb func(any), d time.Duration) {
	o.wg.Add(1)
	time.AfterFunc(d, func() {
		defer o.wg.Done()
		cb(p)
	})
}

func (o *chaosOutlet) SetPacketDelivered(p any, cb func(any)) {
	o.mu.Lock()
	o.delivered[p] = cb
	fire := o.pendingAck[p]
	if fire {
		delete(o.pendingAck, p)
	}
	o.mu.Unlock()
	if fire && cb != nil {
		cb(p)
	}
}

func (o *chaosOutlet) HandleInbound(pkt *packet.Packet) error { return nil }
func (o *chaosOutlet) ValidateLinkProof(pkt *packet.Packet, networkIface common.NetworkInterface) error {
	return nil
}
func (o *chaosOutlet) LinkedNetworkInterface() common.NetworkInterface { return nil }

func (o *chaosOutlet) close() {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	close(o.quit)
}

// waitDrained blocks until the injection queue is empty and the dispatcher
// is parked. Stray timeout AfterFuncs may still be armed; those are timers,
// not goroutines, and their callbacks no-op on delivered packets.
func (o *chaosOutlet) waitDrained(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		o.mu.Lock()
		n := len(o.pending)
		o.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("chaos outlet still has %d queued injections after %v", n, timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestChannelChaosLossReorderDuplicate pushes 80 messages across the 16-bit
// sequence wraparound boundary through 25% loss, 15% duplication and bounded
// reorder, and asserts exact-once, in-order delivery.
func TestChannelChaosLossReorderDuplicate(t *testing.T) {
	out := newChaosOutlet(0xC4A05, 0.25, 0.15, 4, 500*time.Microsecond)
	out.rtt = 0 // keeps the window at WindowMaxSlow and retries at the 25ms floor
	defer out.close()
	sender := NewChannel(out)
	sender.maxTries = 32
	defer func() { _ = sender.Close() }()

	peer := &chaosOutlet{status: transport.StatusActive, delivered: make(map[any]func(any)), raws: make(map[any][]byte)}
	receiver := NewChannel(peer)
	defer func() { _ = receiver.Close() }()
	out.deliver = func(data []byte) { _ = receiver.HandleInbound(data) }

	var mu sync.Mutex
	var got []string
	receiver.AddMessageHandler(func(m MessageBase) bool {
		g, ok := m.(*GenericMessage)
		if !ok {
			return false
		}
		mu.Lock()
		got = append(got, string(g.Data))
		mu.Unlock()
		return true
	})

	// Start 20 short of the wraparound so the run crosses SeqMax -> 0.
	const start = uint16(SeqMax - 20)
	sender.mutex.Lock()
	sender.nextSequence = start
	sender.mutex.Unlock()
	receiver.mutex.Lock()
	receiver.nextRxSequence = start
	receiver.mutex.Unlock()

	const n = 80
	for i := 0; i < n; i++ {
		msg := &testMessage{data: []byte(fmt.Sprintf("msg-%02d", i))}
		for {
			err := sender.Send(msg)
			if err == nil {
				break
			}
			if err != ErrLinkNotReady {
				t.Fatalf("Send %d: %v", i, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err = sender.WaitReady(ctx)
			cancel()
			if err != nil {
				t.Fatalf("WaitReady before send %d: %v", i, err)
			}
		}
	}

	// Chaos runs during the send loop. Delivery is asserted after loss
	// stops: retry timeouts scale with ring occupancy, so an unlucky
	// packet can still be inside its retry chain when the last Send
	// returns. Waiting for 80/80 while loss is still 25% flakes under load.
	out.clean()
	deadline := time.Now().Add(20 * time.Second)
	for {
		mu.Lock()
		m := len(got)
		mu.Unlock()
		if m >= n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d messages delivered, tx ring %d", m, n, sender.TxRingLen())
		}
		time.Sleep(5 * time.Millisecond)
	}
	drainDeadline := time.Now().Add(10 * time.Second)
	for sender.TxRingLen() != 0 {
		if time.Now().After(drainDeadline) {
			t.Fatalf("%d TX envelopes still in flight after lossless drain", sender.TxRingLen())
		}
		time.Sleep(5 * time.Millisecond)
	}
	out.waitDrained(t, 5*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatalf("delivered %d messages, want exactly %d (dup leaked)", len(got), n)
	}
	for i, s := range got {
		want := fmt.Sprintf("msg-%02d", i)
		if s != want {
			t.Fatalf("message %d = %q, want %q", i, s, want)
		}
	}
}

// TestChannelChaosTeardownUnblocksWaiters fills the TX window, parks several
// WaitReady waiters, then tears the outlet down: every waiter must observe
// the dead outlet promptly instead of deadlocking.
func TestChannelChaosTeardownUnblocksWaiters(t *testing.T) {
	out := newChaosOutlet(0x7EA2D, 1.0, 0, 0, 0) // 100% loss: window never drains
	defer out.close()
	c := NewChannel(out)
	defer func() { _ = c.Close() }()

	for i := 0; ; i++ {
		err := c.Send(&testMessage{data: []byte{byte(i)}})
		if err == ErrLinkNotReady {
			break
		}
		if err != nil {
			t.Fatalf("fill send %d: %v", i, err)
		}
		if i > WindowMax+4 {
			t.Fatal("window never filled")
		}
	}
	if c.TxRingLen() == 0 {
		t.Fatal("expected pending TX envelopes")
	}

	const waiters = 4
	errs := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			errs <- c.WaitReady(ctx)
		}()
	}

	// Let waiters park, then kill the outlet.
	time.Sleep(50 * time.Millisecond)
	out.setStatus(0)
	c.NotifyClosed()

	timeout := time.After(2 * time.Second)
	for i := 0; i < waiters; i++ {
		select {
		case err := <-errs:
			if err != ErrLinkNotReady {
				t.Fatalf("waiter returned %v, want ErrLinkNotReady", err)
			}
		case <-timeout:
			t.Fatal("WaitReady waiter stuck after outlet teardown")
		}
	}
}
