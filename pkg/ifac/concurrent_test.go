// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package ifac

import (
	"bytes"
	"sync"
	"testing"
)

func TestMaskUnmaskConcurrentSamePacket(t *testing.T) {
	id, err := New(16, "bench-net", "bench-pass")
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 64)
	raw[0] = 0x12
	raw[1] = 0x34
	for i := 2; i < len(raw); i++ {
		raw[i] = byte(i)
	}
	golden, err := id.Mask(raw)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				masked, err := id.Mask(raw)
				if err != nil {
					t.Errorf("mask: %v", err)
					return
				}
				if !bytes.Equal(masked, golden) {
					t.Error("concurrent mask diverged from the single-threaded mask")
					return
				}
				got, ok, err := id.Unmask(masked)
				if err != nil || !ok || !bytes.Equal(got, raw) {
					t.Errorf("unmask ok=%v err=%v", ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkMaskUnmaskParallel(b *testing.B) {
	id, err := New(16, "bench-net", "bench-pass")
	if err != nil {
		b.Fatal(err)
	}
	raw := make([]byte, 18)
	raw[0] = 0x40
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			masked, err := id.Mask(raw)
			if err != nil {
				b.Fatal(err)
			}
			if _, ok, err := id.Unmask(masked); err != nil || !ok {
				b.Fatalf("unmask ok=%v err=%v", ok, err)
			}
		}
	})
}

func TestMaskUnmaskConcurrentDistinctPackets(t *testing.T) {
	id, err := New(8, "bench-net", "bench-pass")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			raw := make([]byte, 48)
			raw[0] = 0x01
			raw[1] = byte(n)
			for i := 2; i < len(raw); i++ {
				raw[i] = byte(n*17 + i)
			}
			for range 30 {
				masked, err := id.Mask(raw)
				if err != nil {
					t.Errorf("mask: %v", err)
					return
				}
				got, ok, err := id.Unmask(masked)
				if err != nil || !ok || !bytes.Equal(got, raw) {
					t.Errorf("payload %d torn ok=%v err=%v", n, ok, err)
					return
				}
			}
		}(n)
	}
	wg.Wait()
}
