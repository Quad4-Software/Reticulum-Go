// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package main

import (
	"encoding/hex"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
)

func TestBytesSeq(t *testing.T) {
	tests := []struct {
		name string
		n    int
		want []byte
	}{
		{"empty", 0, []byte{}},
		{"one", 1, []byte{0}},
		{"four", 4, []byte{0, 1, 2, 3}},
		{"wraps at byte", 260, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := bytesSeq(tt.n)
			if len(got) != tt.n {
				t.Fatalf("len = %d; want %d", len(got), tt.n)
			}
			for i, b := range got {
				if b != byte(i) {
					t.Fatalf("bytesSeq(%d)[%d] = %d; want %d", tt.n, i, b, byte(i))
				}
			}
		})
	}
}

func TestPackVector(t *testing.T) {
	destHash := bytesSeq(16)
	p := &packet.Packet{
		HeaderType:      packet.HeaderType1,
		PacketType:      packet.PacketTypeData,
		DestinationType: packet.DestinationSingle,
		DestinationHash: destHash,
		Context:         packet.ContextNone,
		Data:            []byte("hello"),
		Hops:            2,
	}
	v, err := packVector(p, "test_pkt")
	if err != nil {
		t.Fatalf("packVector: %v", err)
	}
	if v.Name != "test_pkt" {
		t.Fatalf("name = %q; want test_pkt", v.Name)
	}
	if v.Hops != 2 || v.Context != packet.ContextNone || v.HeaderType != packet.HeaderType1 ||
		v.PacketType != packet.PacketTypeData || v.DestinationType != packet.DestinationSingle {
		t.Fatalf("metadata mismatch: %+v", v)
	}
	raw, err := hex.DecodeString(v.RawHex)
	if err != nil {
		t.Fatalf("raw_hex: %v", err)
	}
	if len(raw) == 0 || raw[0] != v.Flags {
		t.Fatalf("flags byte mismatch")
	}
	if _, err := hex.DecodeString(v.HashHex); err != nil {
		t.Fatalf("hash_hex: %v", err)
	}

	bad := &packet.Packet{DestinationHash: []byte{1, 2}}
	if _, err := packVector(bad, "bad"); err == nil {
		t.Fatal("expected error for malformed packet")
	}
}
