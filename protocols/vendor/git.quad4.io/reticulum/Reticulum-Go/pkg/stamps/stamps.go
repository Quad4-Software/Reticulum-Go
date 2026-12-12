// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

// Package stamps implements the RNS 1.6.0 stamp primitives (Stamps.py):
// fixed-point cost quantization, target computation, detached hash stamps,
// stamped X25519 keys, and destination stamp persistence.
package stamps

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/big"
	"math/bits"
	"sort"
	"sync"

	"git.quad4.io/libraries/msgpack/v5/pkg/msgpack"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/cryptography"
)

const (
	StampLength = 14 // RNS.Identity.STAMPLENGTH, bytes
	StampSize   = 32 // RNS.Stamps.STAMP_SIZE, default detached stamp size

	StampCostCap = 100 // RNS.Transport.STAMP_COST_CAP
	LinkCostCap  = 40  // RNS.Transport.LINK_COST_CAP

	WorkblockExpandChunk  = 256
	WorkblockExpandRounds = 3000

	mantissaBits = 33
	costFPBits   = 8
	costFP       = 1 << costFPBits
)

// StampWorkblock returns the HKDF-expanded workblock for material. An
// expandRounds of 0 (or negative) returns material itself, matching
// Stamps.stamp_workblock(expand_rounds=0).
func StampWorkblock(material []byte, expandRounds int) ([]byte, error) {
	if expandRounds <= 0 {
		return material, nil
	}
	out := make([]byte, WorkblockExpandChunk*expandRounds)
	// material is appended to every round's salt; copy it once into a buffer
	// with headroom for the msgpack counter instead of allocating per round.
	saltIn := make([]byte, len(material), len(material)+16)
	copy(saltIn, material)
	nBuf := make([]byte, 0, 16)
	for n := range expandRounds {
		var err error
		nBuf, err = msgpack.AppendMarshal(nBuf[:0], n)
		if err != nil {
			return nil, err
		}
		saltIn = saltIn[:len(material)]
		salt := sha256.Sum256(append(saltIn, nBuf...))
		if err := cryptography.DeriveKeyInto(out[n*WorkblockExpandChunk:(n+1)*WorkblockExpandChunk], material, salt[:], nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CostToFP converts a float cost to the 8-bit-fraction fixed-point form,
// clamped to [0, StampCostCap*256]. Matches Stamps.cost_to_fp.
func CostToFP(cost float64) int {
	if math.IsNaN(cost) || cost <= 0 {
		return 0
	}
	if math.IsInf(cost, 1) || cost >= StampCostCap {
		return StampCostCap * costFP
	}
	v := int(math.Floor(cost*costFP + 0.5))
	return max(0, min(v, StampCostCap*costFP))
}

func FPToBytes(fp int) [2]byte {
	return [2]byte{byte((fp >> costFPBits) & 0xFF), byte(fp & 0xFF)}
}

func CostToBytes(cost float64) [2]byte {
	return FPToBytes(CostToFP(cost))
}

func FPFromBytes(b []byte) int {
	if len(b) < 2 {
		return 0
	}
	return int(b[0])<<costFPBits | int(b[1])
}

func CostFromBytes(b []byte) float64 {
	return CostFromFP(FPFromBytes(b))
}

func CostFromFP(fp int) float64 {
	return float64(fp) / costFP
}

func QuantizeCost(cost float64) float64 {
	return CostFromFP(CostToFP(cost))
}

// TargetFromFP computes the 256-bit stamp acceptance target for a fixed-point
// cost. Matches Stamps.target_from_fp.
func TargetFromFP(fp int) *big.Int {
	fp = max(0, min(fp, 256*costFP))
	v := 256*costFP - fp
	i, f := v/costFP, v%costFP
	t := new(big.Int).SetUint64(tab[f])
	t.Lsh(t, uint(i))
	return t.Rsh(t, mantissaBits)
}

func TargetFromCost(cost float64) *big.Int {
	return TargetFromFP(CostToFP(cost))
}

// StampValue returns the fixed-point value of a stamp as a float
// (value_fp/256), matching Stamps.stamp_value.
func StampValue(workblock, stamp []byte) float64 {
	var h [32]byte
	fullHashInto(&h, workblock, stamp)
	return stampValueFromHash(&h)
}

// stampValueFromHash is the allocation-free evaluation of the big.Int value
// formula on an already-computed 32-byte hash.
func stampValueFromHash(h *[32]byte) float64 {
	// Leading zero bits across the 256-bit big-endian field, and the 34-bit
	// mantissa window at offset lz, computed without a big.Int allocation.
	var w [4]uint64
	w[0] = binary.BigEndian.Uint64(h[0:8])
	w[1] = binary.BigEndian.Uint64(h[8:16])
	w[2] = binary.BigEndian.Uint64(h[16:24])
	w[3] = binary.BigEndian.Uint64(h[24:32])
	lz := 0
	for _, x := range w {
		if x == 0 {
			lz += 64
			continue
		}
		lz += bits.LeadingZeros64(x)
		break
	}
	if lz == 256 {
		return 256
	}
	nb := mantissaBits + 1
	// mn = the 34 bits of the hash starting at bit offset lz (MSB-first),
	// zero-padded on the right when fewer than 34 bits remain.
	byteIdx := lz >> 3
	bitOff := uint(lz & 7)
	var u uint64
	tail := h[byteIdx:]
	for i := 0; i < 8 && i < len(tail); i++ {
		u |= uint64(tail[i]) << uint(56-8*i)
	}
	mn := (u << bitOff) >> uint(64-nb)

	climb := sort.Search(costFP, func(i int) bool { return tab[i] > mn })
	valueFP := ((lz + 1) << costFPBits) - climb
	return CostFromFP(valueFP)
}

// StampValid reports whether sha256(workblock+stamp) <= target(cost),
// matching Stamps.stamp_valid.
func StampValid(stamp []byte, cost float64, workblock []byte) bool {
	tb, anyPass := targetBytesFromFP(CostToFP(cost))
	if anyPass {
		return true
	}
	var h [32]byte
	fullHashInto(&h, workblock, stamp)
	return bytes.Compare(h[:], tb[:]) <= 0
}

// StampValueLegacy returns the integer leading-zero value, matching
// Stamps.stamp_value_legacy.
func StampValueLegacy(workblock, stamp []byte) int {
	hn := new(big.Int).SetBytes(fullHash(workblock, stamp))
	return 256 - hn.BitLen()
}

func fullHash(workblock, stamp []byte) []byte {
	h := sha256Pool.Get().(hash256)
	h.Reset()
	_, _ = h.Write(workblock) // #nosec G104 -- hash.Hash Write never fails
	_, _ = h.Write(stamp)     // #nosec G104 -- hash.Hash Write never fails
	out := make([]byte, 32)
	h.Sum(out[:0])
	sha256Pool.Put(h)
	return out
}

type hash256 interface {
	Write([]byte) (int, error)
	Sum([]byte) []byte
	Reset()
}

var sha256Pool = sync.Pool{
	New: func() any { return sha256.New() },
}

// hashScratchPool provides [32]byte scratch buffers for Sum so the caller's
// dst never has to escape through the hash interface call.
var hashScratchPool = sync.Pool{
	New: func() any { return new([32]byte) },
}

func fullHashInto(dst *[32]byte, workblock, stamp []byte) {
	h := sha256Pool.Get().(hash256)
	h.Reset()
	_, _ = h.Write(workblock) // #nosec G104 -- hash.Hash Write never fails
	_, _ = h.Write(stamp)     // #nosec G104 -- hash.Hash Write never fails
	scratch := hashScratchPool.Get().(*[32]byte)
	h.Sum(scratch[:0])
	sha256Pool.Put(h)
	copy(dst[:], scratch[:])
	hashScratchPool.Put(scratch)
}

// targetBytesFromFP is the allocation-free twin of TargetFromFP: it returns
// the 256-bit acceptance target as big-endian bytes, or anyPass=true when
// the target exceeds 256 bits and every hash is accepted.
func targetBytesFromFP(fp int) (tb [32]byte, anyPass bool) {
	fp = max(0, min(fp, 256*costFP))
	v := 256*costFP - fp
	i, f := v/costFP, v%costFP
	o := i - mantissaBits
	tf := tab[f]
	if o >= 0 && o+bits.Len64(tf) > 256 {
		return tb, true
	}
	if o < 0 {
		tf >>= uint(-o)
		o = 0
	}
	put64AtLSB(&tb, tf, o)
	return tb, false
}

// put64AtLSB ORs v shifted left by lsbOffset bits into the 256-bit
// big-endian field tb, dropping bits beyond 255.
func put64AtLSB(tb *[32]byte, v uint64, lsbOffset int) {
	for v != 0 && lsbOffset < 256 {
		pos := lsbOffset >> 3
		bit := uint(lsbOffset & 7)
		tb[31-pos] |= byte(v << bit) // #nosec G115 -- truncation to the placed byte is intended
		if bit > 0 && pos+1 < 32 {
			tb[31-(pos+1)] |= byte(v >> (8 - bit)) // #nosec G115 -- carry bits only
		}
		lsbOffset += 8
		v >>= 8
	}
}

// hashLE compares a big-endian 32-byte hash to target without per-round
// big.Int allocation.
func hashLE(target *big.Int, hash []byte) bool {
	if target.BitLen() > 256 {
		return true
	}
	var tb [32]byte
	target.FillBytes(tb[:])
	for i := range tb {
		if hash[i] != tb[i] {
			return hash[i] < tb[i]
		}
	}
	return true
}
