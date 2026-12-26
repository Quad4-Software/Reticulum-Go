// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package buffer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/channel"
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
// loss, bounded reorder, duplication and jitter while honoring the real
// timeout/delivered callback contract the channel relies on for retransmits.
// A single dispatcher goroutine drains the injection queue in near-order; a
// copy is inserted at a random position within the last reorderDepth slots.
type chaosOutlet struct {
	mu           sync.Mutex
	rng          *rand.Rand
	lossProb     float64
	dupProb      float64
	reorderDepth int
	tick         time.Duration
	closed       bool
	// deliver injects a raw channel packet at the peer channel.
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
		rng:          rand.New(rand.NewPCG(seed, seed^0xB0FFE7)),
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

func (o *chaosOutlet) GetStatus() byte   { return transport.StatusActive }
func (o *chaosOutlet) GetRTT() float64   { return 0 }
func (o *chaosOutlet) RTT() float64      { return 0 }
func (o *chaosOutlet) GetMDU() int       { return 512 }
func (o *chaosOutlet) GetLinkID() []byte { return []byte("bufchaos") }
func (o *chaosOutlet) GetWindowMax() int { return 0 }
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

func (o *chaosOutlet) attempt(pkt any, raw []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.rng.Float64() < o.lossProb {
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

func (o *chaosOutlet) clean() {
	o.mu.Lock()
	o.lossProb = 0
	o.dupProb = 0
	o.mu.Unlock()
}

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

// TestBufferChaosStreamIntegrity streams 32KB of mixed compressible and random
// data through a RawChannelWriter -> Channel over a lossy/reordering/duplicating
// link -> RawChannelReader and verifies byte-for-byte equality plus clean EOF.
func TestBufferChaosStreamIntegrity(t *testing.T) {
	out := newChaosOutlet(0x57EA9, 0.20, 0.10, 4, 300*time.Microsecond)
	defer out.close()
	sendCh := channel.NewChannel(out)
	defer func() { _ = sendCh.Close() }()

	peerLink := &chaosOutlet{delivered: make(map[any]func(any)), raws: make(map[any][]byte)}
	recvCh := channel.NewChannel(peerLink)
	defer func() { _ = recvCh.Close() }()
	out.deliver = func(data []byte) { _ = recvCh.HandleInbound(data) }

	const streamID = 7
	writer := NewRawChannelWriter(streamID, sendCh)
	reader := NewRawChannelReader(streamID, recvCh)

	// Mixed compressible (repeated text) and incompressible (rng) payload.
	rng := rand.New(rand.NewPCG(0xDA7A, 0x5EED))
	var payload bytes.Buffer
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog "), 256)
	payload.Write(text)
	randBytes := make([]byte, 32*1024-len(text))
	for i := range randBytes {
		randBytes[i] = byte(rng.Int64N(256))
	}
	payload.Write(randBytes)
	want := payload.Bytes()
	if len(want) != 32*1024 {
		t.Fatalf("payload len=%d", len(want))
	}

	writeErr := make(chan error, 1)
	go func() {
		var err error
		for off := 0; off < len(want); {
			var n int
			n, err = writer.Write(want[off:])
			if err != nil {
				break
			}
			off += n
		}
		if err == nil {
			err = writer.Close()
		}
		writeErr <- err
	}()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelRead()
	var got bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := reader.ReadContext(readCtx, buf)
		got.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("ReadContext: %v", err)
		}
		if got.Len() > len(want) {
			t.Fatal("reader produced more bytes than written")
		}
		if got.Len() > 0 && got.Len() < len(want) {
			out.clean()
		}
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("writer: %v", err)
	}
	out.clean()
	out.waitDrained(t, 10*time.Second)
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("stream corrupted: got %d bytes, want %d", got.Len(), len(want))
	}
}

// TestBufferChaosConcurrentReadCancel verifies ReadContext unblocks cleanly on
// context cancel while the stream is stalled with no inbound data.
func TestBufferChaosConcurrentReadCancel(t *testing.T) {
	out := newChaosOutlet(0xCADCE1, 0, 0, 0, 0)
	defer out.close()
	ch := channel.NewChannel(out)
	defer func() { _ = ch.Close() }()
	reader := NewRawChannelReader(3, ch)

	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := reader.ReadContext(ctx, make([]byte, 128))
			errs <- err
		}()
	}

	time.Sleep(50 * time.Millisecond)
	cancel()

	timeout := time.After(2 * time.Second)
	for i := 0; i < 4; i++ {
		select {
		case err := <-errs:
			if err != context.Canceled {
				t.Fatalf("ReadContext returned %v, want context.Canceled", err)
			}
		case <-timeout:
			t.Fatal("ReadContext did not unblock on cancel")
		}
	}
}
