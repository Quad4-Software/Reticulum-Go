// SPDX-License-Identifier: LicenseRef-Reticulum

package lxmf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"time"
)

// Workblock expansion rounds. LXMF 1.3.2 generates stamps on the material
// itself. Stamps built with the previous expanded workblocks are still accepted.
const (
	WorkblockExpandRounds        = 0
	WorkblockExpandRoundsPN      = 0
	WorkblockExpandRoundsPeering = 0

	WorkblockExpandRoundsLegacy        = 3000
	WorkblockExpandRoundsPNLegacy      = 1000
	WorkblockExpandRoundsPeeringLegacy = 25

	StampSize = 32
)

// ErrStampNotFound means GenerateStamp ended before finding a stamp (e.g. cancelled context).
var ErrStampNotFound = errors.New("lxmf: stamp generation cancelled")

func hashWorkblockStamp(workblock, stamp []byte) [32]byte {
	h := sha256.New()
	h.Write(workblock)
	h.Write(stamp)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// StampValue returns the leading-zero-bit score of SHA256(workblock||stamp).
func StampValue(workblock, stamp []byte) int {
	if len(stamp) == 0 {
		return 0
	}
	sum := hashWorkblockStamp(workblock, stamp)

	value := 0
	for _, b := range sum {
		if b == 0 {
			value += 8
			continue
		}
		for bit := 7; bit >= 0; bit-- {
			if b&(1<<bit) != 0 {
				return value
			}
			value++
		}
		return value
	}
	return value
}

// StampValid reports whether the stamp satisfies targetCost against workblock.
func StampValid(stamp []byte, targetCost int, workblock []byte) bool {
	if targetCost <= 0 {
		return true
	}
	if len(stamp) != StampSize {
		return false
	}
	if targetCost > 256 {
		return false
	}
	sum := hashWorkblockStamp(workblock, stamp)
	target := stampTarget(targetCost)
	return bytes.Compare(sum[:], target[:]) <= 0
}

// MeetsCost reports whether stamp passes StampValid and StampValue >= cost.
func MeetsCost(stamp []byte, targetCost int, workblock []byte) bool {
	if !StampValid(stamp, targetCost, workblock) {
		return false
	}
	if targetCost <= 0 {
		return len(stamp) == StampSize
	}
	return StampValue(workblock, stamp) >= targetCost
}

// PNStampEntry is one validated propagation stamp batch entry.
type PNStampEntry struct {
	TransientID []byte
	LxmData     []byte
	Value       int
	Stamp       []byte
}

// ValidatePNStamp checks PN transient data (LXMF bytes + 32-byte stamp) and returns ids and stamp on success.
func ValidatePNStamp(transientData []byte, targetCost int) (transientID, lxmData []byte, value int, stamp []byte) {
	if len(transientData) <= Overhead+StampSize {
		return nil, nil, 0, nil
	}
	cut := len(transientData) - StampSize
	lxm := transientData[:cut]
	st := transientData[cut:]
	tidSum := sha256.Sum256(lxm)
	value, ok := acceptStamp(st, targetCost, tidSum[:], WorkblockExpandRoundsPNLegacy)
	if !ok {
		return nil, nil, 0, nil
	}
	return tidSum[:], append([]byte(nil), lxm...), value, append([]byte(nil), st...)
}

// ValidatePeeringKey checks peeringKey against targetCost using the peering workblock.
func ValidatePeeringKey(peeringID, peeringKey []byte, targetCost int) bool {
	_, ok := acceptStamp(peeringKey, targetCost, peeringID, WorkblockExpandRoundsPeeringLegacy)
	return ok
}

// acceptStamp reports whether stamp meets targetCost on the material itself
// or on the legacy expanded workblock. LXMF 1.3.2 checks the unexpanded
// workblock first and still accepts the previous expansion.
func acceptStamp(stamp []byte, targetCost int, material []byte, legacyRounds int) (int, bool) {
	if len(material) == 0 {
		return 0, false
	}
	if StampValid(stamp, targetCost, material) {
		return StampValue(material, stamp), true
	}
	if legacyRounds <= 0 {
		return 0, false
	}
	wb, err := StampWorkblock(material, legacyRounds)
	if err != nil || !StampValid(stamp, targetCost, wb) {
		return 0, false
	}
	return StampValue(wb, stamp), true
}

// GenerateStampWithDeadline wraps GenerateStamp with a deadline.
func GenerateStampWithDeadline(parent context.Context, messageID []byte, stampCost, expandRounds int, deadline time.Time) ([]byte, int, error) {
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	return GenerateStamp(ctx, messageID, stampCost, expandRounds)
}

func stampTarget(cost int) (target [32]byte) {
	if cost >= 256 {
		return target
	}
	pos := 256 - cost
	byteIdx := 31 - (pos / 8)
	bitIdx := pos % 8
	if byteIdx < 0 {
		return target
	}
	target[byteIdx] = 1 << bitIdx
	return target
}
