// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package stamps

import (
	"crypto/sha256"
	"math"
	"math/big"
	"math/rand"
	"sort"
	"testing"
)

func TestCostToFPEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		cost float64
		want int
	}{
		{"NaN", math.NaN(), 0},
		{"+Inf", math.Inf(1), StampCostCap * costFP},
		{"-Inf", math.Inf(-1), 0},
		{"negative", -5.0, 0},
		{"zero", 0, 0},
		{"one", 1.0, costFP},
		{"cap", float64(StampCostCap), StampCostCap * costFP},
		{"over cap", 1000.0, StampCostCap * costFP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CostToFP(tt.cost); got != tt.want {
				t.Fatalf("CostToFP(%v) = %d want %d", tt.cost, got, tt.want)
			}
		})
	}
}

func TestTargetFromFPClamps(t *testing.T) {
	for _, fp := range []int{-100, -1, 0, 1, 256 * costFP, 256*costFP + 1, 1 << 30} {
		got := TargetFromFP(fp) // must not panic
		clamped := max(0, min(fp, 256*costFP))
		want := new(big.Int).SetUint64(tab[(256*costFP-clamped)%costFP])
		want.Lsh(want, uint((256*costFP-clamped)/costFP))
		want.Rsh(want, mantissaBits)
		if got.Cmp(want) != 0 {
			t.Fatalf("TargetFromFP(%d) = %v want %v", fp, got, want)
		}
	}
}

func TestFPFromBytesShort(t *testing.T) {
	if got := FPFromBytes(nil); got != 0 {
		t.Fatalf("FPFromBytes(nil) = %d want 0", got)
	}
	if got := FPFromBytes([]byte{0x42}); got != 0 {
		t.Fatalf("FPFromBytes(1 byte) = %d want 0", got)
	}
	if got := FPFromBytes([]byte{0x01, 0x02}); got != 0x102 {
		t.Fatalf("FPFromBytes = %d want %d", got, 0x102)
	}
}

// TestStampValueEquivalence checks the fast StampValue against the original
// big.Int formula across every leading-zero count and hash byte pattern.
func TestStampValueEquivalence(t *testing.T) {
	reference := func(h []byte) float64 {
		hn := new(big.Int).SetBytes(h)
		if hn.Sign() == 0 {
			return 256
		}
		nb := mantissaBits + 1
		bl := hn.BitLen()
		lz := 256 - bl
		var mn uint64
		if bl > nb {
			mn = new(big.Int).Rsh(hn, uint(bl-nb)).Uint64()
		} else {
			mn = new(big.Int).Lsh(hn, uint(nb-bl)).Uint64()
		}
		climb := sort.Search(costFP, func(i int) bool { return tab[i] > mn })
		return CostFromFP(((lz + 1) << costFPBits) - climb)
	}

	var h [32]byte
	for lz := 0; lz <= 256; lz++ {
		for i := range h {
			h[i] = 0
		}
		// Set bit at position lz (MSB-first), fill remainder with a pattern.
		for i := range h {
			h[i] = byte(0xA5 + i*7)
		}
		if lz == 256 {
			for i := range h {
				h[i] = 0
			}
		} else {
			for i := 0; i < lz; i++ {
				h[i/8] &^= 0x80 >> uint(i%8)
			}
			h[lz/8] |= 0x80 >> uint(lz%8)
		}
		got := stampValueFromHash(&h)
		want := reference(h[:])
		if got != want {
			t.Fatalf("lz=%d: stampValueFromHash=%v want %v (hash %x)", lz, got, want, h[:8])
		}
	}

	// Random patterns.
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 2000; n++ {
		for i := range h {
			h[i] = byte(rng.Intn(256))
		}
		if got, want := stampValueFromHash(&h), reference(h[:]); got != want {
			t.Fatalf("random: stampValueFromHash=%v want %v", got, want)
		}
	}
}

// TestTargetBytesFromFPEquivalence checks every fixed-point cost against the
// big.Int target plus the >256-bit pass rule.
func TestTargetBytesFromFPEquivalence(t *testing.T) {
	for fp := 0; fp <= StampCostCap*costFP; fp++ {
		target := TargetFromFP(fp)
		got, anyPass := targetBytesFromFP(fp)
		if target.BitLen() > 256 {
			if !anyPass {
				t.Fatalf("fp=%d: target %d bits should be anyPass", fp, target.BitLen())
			}
			continue
		}
		var want [32]byte
		target.FillBytes(want[:])
		if anyPass {
			t.Fatalf("fp=%d: unexpected anyPass for %d-bit target", fp, target.BitLen())
		}
		if got != want {
			t.Fatalf("fp=%d: target bytes mismatch\n got %x\nwant %x", fp, got[:8], want[:8])
		}
	}
}

// TestStampValidEquivalence cross-checks fast StampValid vs the big.Int path.
func TestStampValidEquivalence(t *testing.T) {
	workblock := []byte("valid-workblock")
	rng := rand.New(rand.NewSource(2))
	for n := 0; n < 500; n++ {
		stamp := make([]byte, StampLength)
		_, _ = rng.Read(stamp)
		cost := rng.Float64() * 110
		fast := StampValid(stamp, cost, workblock)
		ref := hashLE(TargetFromCost(cost), fullHash(workblock, stamp))
		if fast != ref {
			t.Fatalf("cost=%v stamp=%x: fast=%v ref=%v", cost, stamp, fast, ref)
		}
	}
}

func BenchmarkStampValue(b *testing.B) {
	workblock := []byte("bench-workblock-material")
	stamp := []byte("12345678901234")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = StampValue(workblock, stamp)
	}
}

func BenchmarkStampValid(b *testing.B) {
	workblock := []byte("bench-workblock-material")
	stamp := []byte("12345678901234")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = StampValid(stamp, 25.0, workblock)
	}
}

func BenchmarkStampWorkblock(b *testing.B) {
	material := sha256.Sum256([]byte("bench-material"))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := StampWorkblock(material[:], 8); err != nil {
			b.Fatal(err)
		}
	}
}
