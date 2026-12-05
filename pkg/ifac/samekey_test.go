// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package ifac

import "testing"

func TestSameKeyIgnoresSizeAndRejectsPrevious(t *testing.T) {
	a, err := New(8, "mesh", "shared-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(16, "mesh", "shared-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(8, "mesh", "other-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if !a.SameKey(b) {
		t.Fatal("the same name and passphrase are the same key at any IFAC size")
	}
	if a.SameKey(c) || a.SameKey(nil) {
		t.Fatal("a different passphrase is not the same key")
	}
}
