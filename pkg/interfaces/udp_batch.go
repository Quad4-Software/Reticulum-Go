// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package interfaces

import (
	"errors"
	"fmt"
	"net"
	"sync"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const (
	// udpSendBatchMax is how many datagrams already waiting on one socket
	// may leave in a single send. Each datagram stays its own message.
	udpSendBatchMax = 32

	// udpSendQueueMax bounds packets waiting on an in-flight write. A full
	// queue is backpressure: the caller gets an error and the datagram is
	// not dropped inside the interface.
	udpSendQueueMax = 64
)

var (
	errUDPSendQueueFull = errors.New("UDP send queue full")
	errUDPSendFailed    = errors.New("UDP send failed")
)

type udpSendWait struct {
	data []byte
	addr *net.UDPAddr
	errc chan error
}

// udpSendState coalesces datagrams that are already waiting. A lone packet
// is one write. The batch path uses one message per datagram so two packets
// never share a payload.
type udpSendState struct {
	mu     sync.Mutex
	busy   bool
	pend   []udpSendWait
	conn   *net.UDPConn
	batch  *ipv4.PacketConn
	batch6 *ipv6.PacketConn
}

type udpBatchScratch struct {
	msgs []ipv4.Message
	one  [udpSendBatchMax][]byte
}

var udpScratchPool = sync.Pool{New: func() any {
	return &udpBatchScratch{msgs: make([]ipv4.Message, udpSendBatchMax)}
}}

func borrowUDPScratch() *udpBatchScratch {
	return udpScratchPool.Get().(*udpBatchScratch)
}

func releaseUDPScratch(sc *udpBatchScratch) {
	for i := range sc.one {
		sc.one[i] = nil
	}
	for i := range sc.msgs {
		sc.msgs[i] = ipv4.Message{}
	}
	udpScratchPool.Put(sc)
}

func (ui *UDPInterface) writeDatagram(conn *net.UDPConn, data []byte, addr *net.UDPAddr) (err error) {
	ui.udpSend.mu.Lock()
	if ui.udpSend.busy {
		if len(ui.udpSend.pend) >= udpSendQueueMax {
			ui.udpSend.mu.Unlock()
			return errUDPSendQueueFull
		}
		w := udpSendWait{data: data, addr: addr, errc: make(chan error, 1)}
		ui.udpSend.pend = append(ui.udpSend.pend, w)
		ui.udpSend.mu.Unlock()
		return <-w.errc
	}
	ui.udpSend.busy = true
	ui.udpSend.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			debug.Log(debug.DebugError, "Panic in UDP send", "name", ui.Name, "panic", fmt.Sprint(r))
			ui.failSendPend(errUDPSendFailed)
			ui.udpSend.mu.Lock()
			ui.udpSend.busy = false
			ui.udpSend.mu.Unlock()
			if err == nil {
				err = errUDPSendFailed
			}
		}
	}()

	return ui.drainDatagrams(conn, data, addr)
}

func (ui *UDPInterface) failSendPend(err error) {
	ui.udpSend.mu.Lock()
	pend := ui.udpSend.pend
	ui.udpSend.pend = nil
	ui.udpSend.mu.Unlock()
	for i := range pend {
		if pend[i].errc != nil {
			pend[i].errc <- err
		}
		pend[i] = udpSendWait{}
	}
}

func (ui *UDPInterface) drainDatagrams(conn *net.UDPConn, first []byte, addr *net.UDPAddr) error {
	var firstErr error
	var batch [udpSendBatchMax]udpSendWait
	batch[0] = udpSendWait{data: first, addr: addr}
	n := 1
	for {
		ui.udpSend.mu.Lock()
		for n < udpSendBatchMax && len(ui.udpSend.pend) > 0 {
			batch[n] = ui.udpSend.pend[0]
			ui.udpSend.pend[0] = udpSendWait{}
			ui.udpSend.pend = ui.udpSend.pend[1:]
			n++
		}
		ui.udpSend.mu.Unlock()

		sent, err := writeUDPBatch(ui, conn, batch[:n])
		for i := 0; i < sent && i < n; i++ {
			if batch[i].errc != nil {
				batch[i].errc <- nil
			}
			batch[i] = udpSendWait{}
		}
		if err != nil || sent < n {
			if err == nil {
				err = errUDPSendFailed
			}
			if sent <= 0 {
				firstErr = err
			}
			for i := sent; i < n; i++ {
				if i == 0 && firstErr == nil {
					firstErr = err
				}
				if batch[i].errc != nil {
					batch[i].errc <- err
				}
				batch[i] = udpSendWait{}
			}
			ui.failSendPend(err)
			ui.udpSend.mu.Lock()
			ui.udpSend.busy = false
			ui.udpSend.mu.Unlock()
			return firstErr
		}

		n = 0
		ui.udpSend.mu.Lock()
		if len(ui.udpSend.pend) == 0 {
			ui.udpSend.busy = false
			ui.udpSend.mu.Unlock()
			return firstErr
		}
		ui.udpSend.mu.Unlock()
	}
}

func writeUDPBatch(ui *UDPInterface, conn *net.UDPConn, batch []udpSendWait) (int, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	if len(batch) == 1 {
		_, err := conn.WriteToUDP(batch[0].data, batch[0].addr)
		if err != nil {
			return 0, err
		}
		return 1, nil
	}
	n, err := writeUDPBatchMsgs(ui, conn, batch)
	if n >= len(batch) && err == nil {
		return n, nil
	}
	if n < 0 {
		n = 0
	}
	for i := n; i < len(batch); i++ {
		if _, werr := conn.WriteToUDP(batch[i].data, batch[i].addr); werr != nil {
			if err == nil {
				err = werr
			}
			return i, err
		}
	}
	return len(batch), nil
}

func writeUDPBatchMsgs(ui *UDPInterface, conn *net.UDPConn, batch []udpSendWait) (int, error) {
	v6 := batch[0].addr != nil && batch[0].addr.IP != nil && batch[0].addr.IP.To4() == nil
	sc := borrowUDPScratch()
	defer releaseUDPScratch(sc)
	if ui.udpSend.conn != conn {
		ui.udpSend.batch = ipv4.NewPacketConn(conn)
		ui.udpSend.batch6 = ipv6.NewPacketConn(conn)
		ui.udpSend.conn = conn
	}
	msgs := sc.msgs[:len(batch)]
	for i := range batch {
		sc.one[i] = batch[i].data
		msgs[i].Buffers = sc.one[i : i+1]
		msgs[i].Addr = batch[i].addr
	}
	pcWrite := ui.udpSend.batch.WriteBatch
	if v6 {
		pcWrite = ui.udpSend.batch6.WriteBatch
	}
	off := 0
	for off < len(msgs) {
		n, err := pcWrite(msgs[off:], 0)
		if n > 0 {
			off += n
		}
		if err != nil {
			return off, err
		}
		if n == 0 {
			return off, errUDPSendFailed
		}
	}
	return off, nil
}
