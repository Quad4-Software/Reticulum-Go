// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package resource

import (
	"testing"
	"time"
)

// Regression: callbacks ran while r.mutex was held, so a callback calling
// GetStatus/GetProgress/GetHash deadlocked forever.
func TestCancelCallbackCanReadState(t *testing.T) {
	r, err := New([]byte("deadlock-check"), false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan byte, 1)
	r.SetCallback(func(res *Resource) {
		_ = res.GetProgress()
		_ = res.GetHash()
		done <- res.GetStatus()
	})
	r.Activate()
	r.Cancel()
	select {
	case st := <-done:
		if st != StatusCancelled {
			t.Fatalf("status = %d want StatusCancelled", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback deadlocked on r.mutex")
	}
}

func TestMarkSegmentCompleteCallbackCanReadState(t *testing.T) {
	r, err := New([]byte("deadlock-check"), false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan float64, 1)
	r.SetProgressCallback(func(res *Resource) {
		_ = res.GetStatus()
		done <- res.GetProgress()
	})
	completed := make(chan byte, 1)
	r.SetCallback(func(res *Resource) {
		completed <- res.GetStatus()
	})
	r.MarkSegmentComplete(0)
	select {
	case p := <-done:
		if p <= 0 {
			t.Fatalf("progress = %v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("progress callback deadlocked")
	}
	select {
	case st := <-completed:
		if st != StatusComplete {
			t.Fatalf("status = %d want StatusComplete", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("completion callback deadlocked")
	}
}

func TestSetFailedCallbackCanReadState(t *testing.T) {
	r, err := New([]byte("deadlock-check"), false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan byte, 1)
	r.SetCallback(func(res *Resource) {
		_ = res.GetProgress()
		done <- res.GetStatus()
	})
	r.SetFailed()
	select {
	case st := <-done:
		if st != StatusFailed {
			t.Fatalf("status = %d want StatusFailed", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback deadlocked on r.mutex")
	}
}

// Regression: Pack panicked on out-of-range segment indexes.
func TestAdvertisementPackOutOfRangeSegment(t *testing.T) {
	ra := &ResourceAdvertisement{
		TransferSize: 64,
		DataSize:     64,
		Parts:        1,
		Hash:         make([]byte, 32),
		RandomHash:   make([]byte, RandomHashSize),
		Hashmap:      make([]byte, MapHashLen),
	}
	for _, seg := range []int{-1, 999} {
		data, err := ra.Pack(seg, 500)
		if err != nil {
			t.Fatalf("Pack(%d): %v", seg, err)
		}
		if len(data) == 0 {
			t.Fatalf("Pack(%d) returned empty", seg)
		}
	}
}
