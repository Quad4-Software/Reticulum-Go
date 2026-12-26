// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package backbone

import (
	"net"
	"runtime"
	"testing"
	"time"
)

func TestKernelHubIdleDoesNotSpin(t *testing.T) {
	var backends []Backend
	switch runtime.GOOS {
	case "linux", "android":
		backends = append(backends, BackendEpoll)
		if UringProbeAllowed() {
			backends = append(backends, BackendUring)
		}
	case "darwin", "freebsd", "netbsd", "openbsd":
		backends = append(backends, BackendKqueue)
	default:
		t.Skip("no kernel poller")
	}
	for _, backend := range backends {
		t.Run(string(backend), func(t *testing.T) {
			testKernelHubIdle(t, backend)
		})
	}
}

func testKernelHubIdle(t *testing.T, backend Backend) {
	t.Helper()
	before := pollWaitEntries.Load()
	hub := testHubWithBackend(t, backend)
	time.Sleep(250 * time.Millisecond)
	if got := pollWaitEntries.Load() - before; got != 0 {
		t.Fatalf("hub with no streams entered Wait %d times", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := hub.RegisterStream(conn, 4096, func([]byte) {}, nil); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for pollWaitEntries.Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pollWaitEntries.Load() == before {
		t.Fatal("registered stream never entered Wait")
	}
	parked := pollWaitEntries.Load()
	time.Sleep(300 * time.Millisecond)
	if got := pollWaitEntries.Load() - parked; got > 3 {
		t.Fatalf("idle stream polled %d times in 300ms", got)
	}

	closed := make(chan struct{})
	go func() {
		hub.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on idle poll")
	}
}
