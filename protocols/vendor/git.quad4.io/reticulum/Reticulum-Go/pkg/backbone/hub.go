// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package backbone

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

// Stream is a non-blocking TCP/unix connection managed by the hub.
type Stream struct {
	hub    *Hub
	conn   net.Conn
	fd     int
	mtu    int
	closed atomic.Bool

	mu      sync.Mutex
	txBuf   []byte
	wantOut bool
	decoder *HDLCDecoder

	onFrame func([]byte)
	onClose func()
}

// Hub multiplexes listeners and streams on a single kernel event loop.
type Hub struct {
	backend Backend
	poller  poller
	goMode  bool

	mu              sync.Mutex
	streams         map[int]*Stream
	acceptListeners []net.Listener

	stop         chan struct{}
	stopOnce     sync.Once
	shutdownOnce sync.Once
	loopOnce     sync.Once
	wg           sync.WaitGroup
}

// pollRetryBackoff is the pause after a kernel poll error. The happy path
// blocks in Wait, so this only runs when the poller itself fails.
const pollRetryBackoff = 50 * time.Millisecond

func newHub(backend Backend) (*Hub, error) {
	p, err := newPoller(backend)
	if err != nil {
		return nil, err
	}
	h := &Hub{
		backend: backend,
		poller:  p,
		goMode:  backend == BackendGo,
		streams: make(map[int]*Stream),
		stop:    make(chan struct{}),
	}
	return h, nil
}

// ensurePollLoop starts the kernel event loop on the first registered stream.
// A node with no backbone or local socket never enters Wait, and an idle
// stream blocks there until I/O or shutdown instead of polling every millisecond.
func (h *Hub) ensurePollLoop() {
	if h == nil || h.goMode {
		return
	}
	h.loopOnce.Do(func() {
		if !h.beginWorker() {
			return
		}
		go h.loop()
	})
}

// Backend reports the active multiplexer implementation.
func (h *Hub) Backend() Backend {
	return h.backend
}

// RegisterListener adds a TCP/unix listener. Accept runs in a dedicated goroutine.
// established connections are multiplexed on the hub event loop.
func (h *Hub) RegisterListener(ln net.Listener, accept func(net.Conn)) error {
	if err := h.errIfClosed(); err != nil {
		return err
	}
	h.mu.Lock()
	h.acceptListeners = append(h.acceptListeners, ln)
	h.mu.Unlock()
	if !h.beginWorker() {
		h.mu.Lock()
		h.removeAcceptListener(ln)
		h.mu.Unlock()
		return h.errIfClosed()
	}
	go h.acceptLoop(ln, accept)
	return nil
}

func (h *Hub) removeAcceptListener(ln net.Listener) {
	for i, l := range h.acceptListeners {
		if l == ln {
			h.acceptListeners = append(h.acceptListeners[:i], h.acceptListeners[i+1:]...)
			return
		}
	}
}

func (h *Hub) stopped() bool {
	select {
	case <-h.stop:
		return true
	default:
		return false
	}
}

func (h *Hub) errIfClosed() error {
	if h.stopped() {
		return fmt.Errorf("backbone hub closed")
	}
	return nil
}

func (h *Hub) beginWorker() bool {
	if err := h.errIfClosed(); err != nil {
		return false
	}
	h.wg.Add(1)
	select {
	case <-h.stop:
		h.wg.Done()
		return false
	default:
		return true
	}
}

func (h *Hub) acceptLoop(ln net.Listener, accept func(net.Conn)) {
	defer h.wg.Done()
	defer func() {
		h.mu.Lock()
		h.removeAcceptListener(ln)
		h.mu.Unlock()
	}()
	for {
		select {
		case <-h.stop:
			return
		default:
		}
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-h.stop:
				return
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
		if accept != nil {
			accept(conn)
		}
	}
}

// RegisterStream attaches a connected socket to the hub for HDLC I/O.
func (h *Hub) RegisterStream(conn net.Conn, mtu int, onFrame func([]byte), onClose func()) (*Stream, error) {
	if err := h.errIfClosed(); err != nil {
		return nil, err
	}
	fd, err := connFD(conn)
	if err != nil {
		fd = -1
	}
	s := &Stream{
		hub:     h,
		conn:    conn,
		fd:      fd,
		mtu:     mtu,
		onFrame: onFrame,
		onClose: onClose,
	}
	s.decoder = NewHDLCDecoder(mtu, onFrame)
	if h.goMode {
		h.mu.Lock()
		if fd >= 0 {
			h.streams[fd] = s
		}
		h.mu.Unlock()
		if !h.beginWorker() {
			h.mu.Lock()
			if fd >= 0 {
				delete(h.streams, fd)
			}
			h.mu.Unlock()
			return nil, h.errIfClosed()
		}
		go h.goReadLoop(s)
		return s, nil
	}
	if fd < 0 {
		return nil, err
	}
	h.mu.Lock()
	h.streams[fd] = s
	h.mu.Unlock()
	if err := h.poller.Add(fd, evRead); err != nil {
		h.mu.Lock()
		delete(h.streams, fd)
		h.mu.Unlock()
		return nil, fmt.Errorf("register stream fd %d: %w", fd, err)
	}
	h.ensurePollLoop()
	if err := h.errIfClosed(); err != nil {
		h.removeStream(fd)
		return nil, err
	}
	return s, nil
}

func (h *Hub) goReadLoop(s *Stream) {
	defer h.wg.Done()
	buf := make([]byte, streamReadSize(s.mtu))
	for !s.closed.Load() {
		select {
		case <-h.stop:
			return
		default:
		}
		n, err := s.conn.Read(buf)
		if err != nil || n == 0 {
			s.Close()
			return
		}
		s.decoder.Feed(buf[:n])
	}
}

// QueueSend appends an HDLC frame to the transmit buffer and arms write interest.
// maxStreamQueueBytes bounds a stream's outbound queue. A peer that stops
// reading would otherwise pin unbounded memory on this node.
const maxStreamQueueBytes = 8 << 20

func (s *Stream) QueueSend(payload []byte) {
	if s == nil || s.closed.Load() {
		return
	}
	if s.hub.goMode {
		s.mu.Lock()
		s.txBuf = appendFrameHDLC(s.txBuf, payload)
		if len(s.txBuf) > maxStreamQueueBytes {
			s.mu.Unlock()
			s.Close()
			return
		}
		// Write the whole queued buffer, newest frame included, so leftover
		// bytes from an earlier partial write go first and the queue drains.
		written, err := s.conn.Write(s.txBuf)
		if written < 0 {
			written = 0
		}
		s.txBuf = s.txBuf[written:]
		s.mu.Unlock()
		if err != nil && written == 0 && !s.closed.Load() {
			debug.Log(debug.DebugVerbose, "go-mode backbone write stalled", "queued", len(s.txBuf))
		}
		return
	}
	s.mu.Lock()
	s.txBuf = appendFrameHDLC(s.txBuf, payload)
	if len(s.txBuf) > maxStreamQueueBytes {
		s.mu.Unlock()
		s.Close()
		return
	}
	needOut := !s.wantOut && len(s.txBuf) > 0
	if needOut {
		s.wantOut = true
	}
	s.mu.Unlock()
	if needOut {
		s.hub.pollerMod(s.fd, evRead|evWrite)
	}
}

func (s *Stream) requeueUnwritten(buf []byte, written int, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requeueUnwrittenLocked(buf, written, err)
}

func (s *Stream) requeueUnwrittenLocked(buf []byte, written int, err error) {
	if written < 0 {
		written = 0
	}
	if err != nil && written == 0 {
		s.txBuf = append(buf, s.txBuf...)
		return
	}
	if written < len(buf) {
		s.txBuf = append(buf[written:], s.txBuf...)
		return
	}
	if s.txBuf == nil {
		s.txBuf = buf[:0]
	}
}

func (h *Hub) pollerMod(fd int, events int) {
	if h.poller == nil {
		return
	}
	_ = h.poller.Mod(fd, events)
}

func (h *Hub) pollerDel(fd int) {
	if h.poller == nil {
		return
	}
	_ = h.poller.Del(fd)
}

// Close removes the stream from the hub and closes the socket.
func (s *Stream) Close() {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return
	}
	if s.fd >= 0 {
		s.hub.removeStream(s.fd)
	}
	_ = s.conn.Close()
	if s.onClose != nil {
		s.onClose()
	}
}

func (h *Hub) removeStream(fd int) {
	if fd < 0 {
		return
	}
	h.mu.Lock()
	delete(h.streams, fd)
	h.mu.Unlock()
	if !h.goMode {
		h.pollerDel(fd)
	}
}

// Close shuts down the hub event loop.
func (h *Hub) Close() {
	h.shutdownOnce.Do(func() {
		h.stopOnce.Do(func() { close(h.stop) })
		if h.poller != nil {
			_ = h.poller.Wake()
		}
		h.closeAllAcceptListeners()
		h.closeAllStreams()
		h.wg.Wait()
		if h.poller != nil {
			_ = h.poller.Close()
			h.poller = nil
		}
	})
}

func (h *Hub) closeAllAcceptListeners() {
	h.mu.Lock()
	lns := h.acceptListeners
	h.acceptListeners = nil
	h.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}

func (h *Hub) closeAllStreams() {
	h.mu.Lock()
	streams := make([]*Stream, 0, len(h.streams))
	for _, s := range h.streams {
		streams = append(streams, s)
	}
	h.streams = make(map[int]*Stream)
	h.mu.Unlock()
	for _, s := range streams {
		s.Close()
	}
}

func (h *Hub) loop() {
	defer h.wg.Done()
	readBuf := make([]byte, streamReadSize(0))
	for {
		if h.stopped() || h.poller == nil {
			return
		}
		events, err := h.poller.Wait(waitForever)
		if h.stopped() {
			return
		}
		if err != nil {
			debug.Log(debug.DebugError, "backbone poll", "error", err)
			timer := time.NewTimer(pollRetryBackoff)
			select {
			case <-h.stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		for _, ev := range events {
			if ev.events&evHangup != 0 {
				h.handleHangup(ev.fd)
				continue
			}
			h.mu.Lock()
			stream := h.streams[ev.fd]
			h.mu.Unlock()
			if stream != nil {
				if ev.events&evRead != 0 {
					h.readStream(stream, readBuf)
				}
				if ev.events&evWrite != 0 {
					h.writeStream(stream)
				}
			}
		}
	}
}

func (h *Hub) readStream(s *Stream, buf []byte) {
	if s.closed.Load() {
		return
	}
	readN, err := s.conn.Read(buf)
	if err != nil {
		if err == io.EOF {
			s.Close()
		}
		return
	}
	if readN > 0 {
		s.decoder.Feed(buf[:readN])
	}
}

func (h *Hub) writeStream(s *Stream) {
	s.mu.Lock()
	if len(s.txBuf) == 0 {
		s.wantOut = false
		// Disarm while holding s.mu: a concurrent QueueSend appends under the
		// same lock before arming evRead|evWrite, so the disarm can never
		// clobber a fresh arm issued between the state check and the Mod call.
		h.pollerMod(s.fd, evRead)
		s.mu.Unlock()
		return
	}
	buf := s.txBuf
	s.txBuf = nil
	s.mu.Unlock()

	written, err := s.conn.Write(buf)
	if written < 0 {
		written = 0
	}
	if err != nil && written == 0 {
		s.mu.Lock()
		s.txBuf = append(buf, s.txBuf...)
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	if written < len(buf) {
		s.txBuf = append(buf[written:], s.txBuf...)
	} else if s.txBuf == nil {
		s.txBuf = buf[:0]
	}
	if len(s.txBuf) == 0 {
		s.wantOut = false
		if s.txBuf == nil {
			s.txBuf = buf[:0]
		}
		h.pollerMod(s.fd, evRead)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
}

func (h *Hub) handleHangup(fd int) {
	h.mu.Lock()
	stream := h.streams[fd]
	h.mu.Unlock()
	if stream != nil {
		stream.Close()
	}
}
