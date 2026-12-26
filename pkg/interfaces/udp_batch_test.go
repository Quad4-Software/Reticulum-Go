// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import (
	"bytes"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

func TestUDPBatchKeepsDatagramsSeparate(t *testing.T) {
	ln, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	const n = 8
	batch := make([]udpSendWait, n)
	for i := range batch {
		payload := bytes.Repeat([]byte{byte(i + 1)}, 8)
		batch[i] = udpSendWait{data: payload, addr: ln.LocalAddr().(*net.UDPAddr)}
	}
	ui := &UDPInterface{}
	sent, err := writeUDPBatch(ui, conn, batch)
	if err != nil {
		t.Fatal(err)
	}
	if sent != n {
		t.Fatalf("sent %d, want %d", sent, n)
	}

	got := map[byte]int{}
	_ = ln.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	for range n {
		nn, _, err := ln.ReadFromUDP(buf)
		if err != nil {
			t.Fatal(err)
		}
		if nn != 8 {
			t.Fatalf("datagram length %d, want 8 (merged payloads)", nn)
		}
		got[buf[0]]++
	}
	if len(got) != n {
		t.Fatalf("unique datagrams %d, want %d", len(got), n)
	}
}

func TestUDPCoalesceConcurrentSeparateDatagrams(t *testing.T) {
	ln, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	const (
		workers = 8
		each    = 20
	)
	ui := &UDPInterface{Name: "coalesce"}
	target := ln.LocalAddr().(*net.UDPAddr)
	var wg sync.WaitGroup
	errCh := make(chan error, workers*each)
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range each {
				payload := []byte{byte(w + 1), byte(i)}
				if err := ui.writeDatagram(conn, payload, target); err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	got := 0
	buf := make([]byte, 64)
	deadline := time.Now().Add(3 * time.Second)
	for got < workers*each && time.Now().Before(deadline) {
		_ = ln.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		nn, _, err := ln.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			t.Fatal(err)
		}
		if nn != 2 {
			t.Fatalf("datagram length %d, want 2", nn)
		}
		got++
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if got != workers*each {
		t.Fatalf("received %d datagrams, want %d", got, workers*each)
	}
}

func TestUDPSendQueueFull(t *testing.T) {
	ui := &UDPInterface{}
	ui.udpSend.busy = true
	ui.udpSend.pend = make([]udpSendWait, udpSendQueueMax)
	err := ui.writeDatagram(nil, []byte{1}, &net.UDPAddr{})
	if !errors.Is(err, errUDPSendQueueFull) {
		t.Fatalf("err = %v, want queue full", err)
	}
}
