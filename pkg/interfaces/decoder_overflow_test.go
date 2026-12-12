// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import (
	"bytes"
	"testing"
)

// Regression: one oversized HDLC frame used to flip inFrame on overflow,
// which inverted the flag-toggle phase and desynced every subsequent frame
// on the stream. The decoder must discard the oversized frame and keep
// delivering frames that follow it.
func TestTCPHDLCDecoderRecoversAfterOversizedFrame(t *testing.T) {
	var got [][]byte
	d := newTCPHDLCStreamDecoder(DefaultMTU, func(p []byte) {
		got = append(got, append([]byte(nil), p...))
	})

	oversized := bytes.Repeat([]byte{0xAA}, DefaultMTU+64)
	valid := bytes.Repeat([]byte{0x5B}, 64)

	var blob []byte
	blob = append(blob, HDLCFlag)
	blob = append(blob, oversized...)
	blob = append(blob, HDLCFlag, HDLCFlag)
	blob = append(blob, valid...)
	blob = append(blob, HDLCFlag)
	d.feed(blob)

	if len(got) != 1 {
		t.Fatalf("delivered %d frames, want 1", len(got))
	}
	if !bytes.Equal(got[0], valid) {
		t.Fatalf("frame mismatch: got %d bytes", len(got[0]))
	}

	// A second valid frame must still decode (phase intact).
	d.feed(appendFrameHDLC(nil, valid))
	if len(got) != 2 {
		t.Fatalf("after second frame: delivered %d, want 2", len(got))
	}
}

// Regression: an oversized KISS frame made feed() return early, dropping
// every following frame in the same buffer.
func TestKISSDecoderRecoversAfterOversizedFrame(t *testing.T) {
	var got [][]byte
	d := newKISSStreamDecoder(DefaultMTU, func(p []byte) {
		got = append(got, append([]byte(nil), p...))
	})

	oversized := bytes.Repeat([]byte{0xAA}, DefaultMTU+64)
	valid := []byte{0x01, 0x02, 0x03, 0x04}

	var blob []byte
	blob = append(blob, KISSFend, KISSCmdData)
	blob = append(blob, oversized...)
	blob = append(blob, KISSFend, KISSFend, KISSCmdData)
	blob = append(blob, valid...)
	blob = append(blob, KISSFend)
	d.feed(blob)

	if len(got) != 1 {
		t.Fatalf("delivered %d frames, want 1", len(got))
	}
	if !bytes.Equal(got[0], valid) {
		t.Fatalf("frame mismatch: got %v want %v", got[0], valid)
	}
}
