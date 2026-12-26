// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build linux && !tinygo

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/securemem"
	"golang.org/x/sys/unix"
)

// KeyringBackend stores secrets in the Linux user keyring (no D-Bus).
type KeyringBackend struct{}

func NewKeyringBackend() (*KeyringBackend, error) {
	if _, err := unix.KeyctlGetKeyringID(unix.KEY_SPEC_USER_KEYRING, true); err != nil {
		return nil, fmt.Errorf("%w: user keyring: %v", ErrLocked, err)
	}
	b := &KeyringBackend{}
	b.ensurePersistent()
	return b, nil
}

func (KeyringBackend) ensurePersistent() {
	uid := unix.Getuid()
	_, _ = unix.KeyctlInt(unix.KEYCTL_GET_PERSISTENT, uid, unix.KEY_SPEC_USER_KEYRING, 0, 0)
}

func keyDesc(attrs map[string]string) string {
	path := attrs[AttrIdentityPath]
	sum := sha256.Sum256([]byte(path))
	desc := "reticulum-go:id:" + hex.EncodeToString(sum[:8])
	// Wrap passphrases share the path with identity secrets but must not
	// collide with them: Set invalidates any existing key at the same
	// description.
	if attrs[AttrIdentityKind] == wrapKind {
		desc += ":wrap"
	}
	return desc
}

func (b KeyringBackend) find(attrs map[string]string) (int, error) {
	desc := keyDesc(attrs)
	id, err := unix.KeyctlSearch(unix.KEY_SPEC_USER_KEYRING, "user", desc, 0)
	if err != nil {
		return 0, ErrNotFound
	}
	return id, nil
}

func (b KeyringBackend) Get(attrs map[string]string) ([]byte, error) {
	id, err := b.find(attrs)
	if err != nil {
		return nil, err
	}
	n, err := unix.KeyctlBuffer(unix.KEYCTL_READ, id, nil, 0)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	n, err = unix.KeyctlBuffer(unix.KEYCTL_READ, id, buf, 0)
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), buf[:n]...)
	securemem.WipeBytes(buf)
	return out, nil
}

func (b KeyringBackend) Set(attrs map[string]string, secret []byte, label string) error {
	_ = label
	desc := keyDesc(attrs)
	if id, err := b.find(attrs); err == nil {
		_, _ = unix.KeyctlInt(unix.KEYCTL_INVALIDATE, id, 0, 0, 0)
	}
	_, err := unix.AddKey("user", desc, secret, unix.KEY_SPEC_USER_KEYRING)
	if err != nil {
		return fmt.Errorf("keyring add_key: %w", err)
	}
	b.ensurePersistent()
	return nil
}

func (b KeyringBackend) Delete(attrs map[string]string) error {
	id, err := b.find(attrs)
	if err != nil {
		return err
	}
	_, err = unix.KeyctlInt(unix.KEYCTL_INVALIDATE, id, 0, 0, 0)
	return err
}
