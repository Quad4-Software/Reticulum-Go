// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package rnsgit

import "testing"

func TestDisplayVersionExplicit(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "1.2.3"
	if got := displayVersion(); got != "1.2.3" {
		t.Fatalf("displayVersion() = %q, want 1.2.3", got)
	}
}

func TestDisplayVersionDevFallback(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "dev"
	if got := displayVersion(); got == "" {
		t.Fatal("displayVersion() returned empty string")
	}
}
