// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"math"
	"testing"
)

func TestExtCostFloat(t *testing.T) {
	tests := []struct {
		name   string
		in     any
		want   float64
		wantOK bool
	}{
		{"NaN", math.NaN(), 0, false},
		{"+Inf", math.Inf(1), 0, false},
		{"-Inf", math.Inf(-1), 0, false},
		{"negative", -1.5, 0, false},
		{"zero", 0.0, 0, true},
		{"positive", 16.5, 16.5, true},
		{"int", 16, 0, false},
		{"int64", int64(16), 0, false},
		{"string", "16.5", 0, false},
		{"nil", nil, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := extCostFloat(tt.in)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("extCostFloat(%v) = %v,%v want %v,%v", tt.in, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestDestinationHashFromRaw(t *testing.T) {
	tid := []byte{0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7,
		0xA8, 0xA9, 0xAA, 0xAB, 0xAC, 0xAD, 0xAE, 0xAF}
	dest := []byte{0xB0, 0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6, 0xB7,
		0xB8, 0xB9, 0xBA, 0xBB, 0xBC, 0xBD, 0xBE, 0xBF}

	mkRaw := func(headerType, ifac int, fields ...[]byte) []byte {
		h := byte(headerType<<HeaderTypeShift) | byte(ifac<<HeaderIFACShift)
		raw := []byte{h, 0x00}
		for _, f := range fields {
			raw = append(raw, f...)
		}
		return raw
	}

	tests := []struct {
		name string
		raw  []byte
		want []byte
	}{
		{"HT1 no ifac", mkRaw(0, 0, dest), dest},
		{"HT1 ifac", mkRaw(0, 1, []byte{0xFF}, dest), dest},
		{"HT2 no ifac", mkRaw(1, 0, tid, dest), dest},
		{"HT2 ifac", mkRaw(1, 1, []byte{0xFF}, tid, dest), dest},
		{"empty", nil, nil},
		{"header only", []byte{0x00}, nil},
		{"HT1 truncated", mkRaw(0, 0, dest[:8]), nil},
		{"HT2 truncated", mkRaw(1, 0, tid, dest[:8]), nil},
		{"HT2 ifac truncated", mkRaw(1, 1, []byte{0xFF}, tid), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := destinationHashFromRaw(tt.raw)
			if len(got) != len(tt.want) {
				t.Fatalf("got len %d want %d (%x)", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %x want %x", got, tt.want)
				}
			}
		})
	}
}
