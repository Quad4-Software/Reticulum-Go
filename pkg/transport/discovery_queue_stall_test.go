// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"sync"
	"testing"
	"time"
)

func TestDiscoveryPathRequestQueueDoesNotStall(t *testing.T) {
	tr := NewTransport(unstampedTestConfig(true))
	t.Cleanup(func() { _ = tr.Close() })
	tr.SetIdentity(mustIdentity(t))

	out := newRelayIface("disc-out")
	if err := tr.RegisterInterface(out.GetName(), out); err != nil {
		t.Fatal(err)
	}

	enqueue := func(n int) {
		dest := make([]byte, 16)
		dest[0] = byte(n)
		dest[1] = byte(n >> 8)
		tag := []byte("disc-tag-12345678")
		tr.queueDiscoveryPathRequest(dest, tag, nil, nil)
	}

	enqueue(1)
	waitDiscoveryIdle(t, tr)
	if got := len(out.snapshot()); got < 1 {
		t.Fatalf("first discovery path request emitted %d packets", got)
	}

	const workers = 4
	const perWorker = 2
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				enqueue(100 + w*perWorker + i)
			}
		}(w)
	}
	wg.Wait()
	waitDiscoveryIdle(t, tr)

	before := len(out.snapshot())
	enqueue(999)
	waitDiscoveryIdle(t, tr)
	if got := len(out.snapshot()); got <= before {
		t.Fatal("discovery queue stalled after the drain goroutine exited")
	}
}

func waitDiscoveryIdle(t *testing.T, tr *Transport) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tr.pendingDiscoveryPRMu.Lock()
		pending := len(tr.pendingDiscoveryPRs)
		draining := tr.discoveryDraining.Load()
		tr.pendingDiscoveryPRMu.Unlock()
		if pending == 0 && !draining {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	tr.pendingDiscoveryPRMu.Lock()
	pending := len(tr.pendingDiscoveryPRs)
	draining := tr.discoveryDraining.Load()
	tr.pendingDiscoveryPRMu.Unlock()
	t.Fatalf("discovery queue still pending=%d draining=%v", pending, draining)
}
