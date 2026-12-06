// SPDX-License-Identifier: LicenseRef-Reticulum
package lxmf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"
)

func TestAcceptsPlainAndLegacyPNStamps(t *testing.T) {
	lxm := bytes.Repeat([]byte{0x5a}, Overhead+8)
	tid := sha256.Sum256(lxm)
	plain, _, err := GenerateStampCPU(t.Context(), tid[:], 4, 0)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _, err := GenerateStampCPU(t.Context(), tid[:], 4, WorkblockExpandRoundsPNLegacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, stamp := range [][]byte{plain, legacy} {
		msg := append(append([]byte{}, lxm...), stamp...)
		gotID, _, value, gotStamp := ValidatePNStamp(msg, 4)
		if gotID == nil || value < 4 || !bytes.Equal(gotStamp, stamp) {
			t.Fatal("stamp rejected")
		}
	}
	if _, ok := acceptStamp(plain, 4, tid[:], 0); !ok {
		t.Fatal("plain stamp rejected without a legacy fallback")
	}
}

func TestGenerateStampWithDeadline_Expired(t *testing.T) {
	ctx := context.Background()
	id := []byte("deadline-test-material-for-stamp")
	past := time.Now().Add(-time.Minute)
	_, _, err := GenerateStampWithDeadline(ctx, id, 8, WorkblockExpandRounds, past)
	if !errors.Is(err, ErrStampNotFound) {
		t.Fatalf("expected ErrStampNotFound, got %v", err)
	}
}
