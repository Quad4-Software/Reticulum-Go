// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package cryptography

import (
	"crypto/sha256"
	"errors"
	"hash"
	"runtime"
	"sync"
)

var hkdfZeroSalt [32]byte

// hkdfState carries all scratch state for one HKDF-SHA256 derivation so the
// hot path performs no allocations: HMAC pads, running hashes, and the
// per-iteration block buffers are reused via a sync.Pool.
type hkdfState struct {
	inner, outer hash.Hash
	keyBlock     [64]byte
	ipad, opad   [64]byte
	prk          [32]byte
	block        [32]byte
	tmp          [32]byte
}

var hkdfStatePool = sync.Pool{
	New: func() any {
		return &hkdfState{
			inner: sha256.New(),
			outer: sha256.New(),
		}
	},
}

// keyPads writes the RFC 2104 inner/outer pads for key into s.ipad/s.opad,
// hashing key first when it exceeds the SHA-256 block size.
func (s *hkdfState) keyPads(key []byte) {
	n := len(key)
	if n > 64 {
		s.inner.Reset()
		s.inner.Write(key)
		s.inner.Sum(s.keyBlock[:0])
		key = s.keyBlock[:32]
		n = 32
	}
	for i := range 64 {
		s.ipad[i] = 0x36
		s.opad[i] = 0x5c
	}
	for i := 0; i < n; i++ {
		s.ipad[i] ^= key[i]
		s.opad[i] ^= key[i]
	}
}

// hmacSum computes HMAC-SHA256 using the pads already in s.ipad/s.opad and
// appends the 32-byte digest to dst (pass a [:0] slice of a fixed array).
// s.tmp is clobbered.
func (s *hkdfState) hmacSum(dst []byte, msg []byte) {
	s.inner.Reset()
	s.inner.Write(s.ipad[:])
	s.inner.Write(msg)
	s.inner.Sum(s.tmp[:0])
	s.outer.Reset()
	s.outer.Write(s.opad[:])
	s.outer.Write(s.tmp[:32])
	s.outer.Sum(dst)
}

func implDeriveKeyWrite(dst []byte, secret, salt, info []byte) error {
	length := len(dst)
	if length < 1 {
		return errors.New("invalid output key length")
	}
	if len(secret) == 0 {
		return errors.New("cannot derive key from empty input material")
	}
	if len(salt) == 0 {
		salt = hkdfZeroSalt[:]
	}
	if info == nil {
		info = []byte{}
	}

	s := hkdfStatePool.Get().(*hkdfState)
	defer func() {
		clear(s.keyBlock[:])
		clear(s.ipad[:])
		clear(s.opad[:])
		clear(s.prk[:])
		clear(s.block[:])
		clear(s.tmp[:])
		s.inner.Reset()
		s.outer.Reset()
		runtime.KeepAlive(s)
		hkdfStatePool.Put(s)
	}()

	// extract
	s.keyPads(salt)
	s.hmacSum(s.prk[:0], secret)

	iterations := (length + 31) / 32
	if iterations > 255 {
		return errors.New("hkdf: output length exceeds maximum")
	}

	// expand: pads for prk are fixed across all iterations.
	s.keyPads(s.prk[:])
	var block []byte
	var counter [1]byte
	off := 0
	for i := range iterations {
		var msg []byte
		// T(i) = HMAC(prk, T(i-1) || info || i)
		need := len(block) + len(info) + 1
		if cap(s.keyBlock) >= need {
			msg = s.keyBlock[:0]
		}
		msg = append(msg, block...)
		msg = append(msg, info...)
		counter[0] = byte(i + 1)
		msg = append(msg, counter[:]...)
		s.hmacSum(s.block[:0], msg)
		block = s.block[:]
		n := copy(dst[off:], block)
		off += n
	}
	runtime.KeepAlive(&counter)
	return nil
}

func implDeriveKey(secret, salt, info []byte, length int) ([]byte, error) {
	if length < 1 {
		return nil, errors.New("invalid output key length")
	}
	derived := make([]byte, length)
	if err := implDeriveKeyWrite(derived, secret, salt, info); err != nil {
		return nil, err
	}
	return derived, nil
}

// DeriveKeyInto expands HKDF-SHA256 output into dst. len(dst) must be at least 1.
func DeriveKeyInto(dst []byte, secret, salt, info []byte) error {
	return implDeriveKeyWrite(dst, secret, salt, info)
}

// DeriveKey performs HKDF-SHA256 expansion (non-RFC 5869 extract. Matches legacy use).

func DeriveKey(secret, salt, info []byte, length int) ([]byte, error) {
	return ActiveProvider().DeriveKey(secret, salt, info, length)
}
