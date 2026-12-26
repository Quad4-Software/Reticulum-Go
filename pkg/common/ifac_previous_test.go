// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package common_test

import (
	"bytes"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
)

func TestApplyIFACInboundAcceptsPreviousPassphrase(t *testing.T) {
	cur, err := ifac.New(8, "net", "current-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	prev, err := ifac.New(8, "net", "previous-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	other, err := ifac.New(8, "net", "someone-else-pass")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte{0x01, 0x00, 0x10, 0x20, 0x30, 0x40}
	oldWire, err := prev.Mask(raw)
	if err != nil {
		t.Fatal(err)
	}
	newWire, err := cur.Mask(raw)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.Mask(raw)
	if err != nil {
		t.Fatal(err)
	}

	iface := common.NewBaseInterfacePtr("roll", common.IFTypeUDP, true)
	iface.SetIFAC(cur)
	iface.SetIFACPrevious(prev)

	got, ok := common.ApplyIFACInbound(iface, oldWire)
	if !ok || !bytes.Equal(got, raw) {
		t.Fatalf("previous passphrase inbound ok=%v got=%x", ok, got)
	}
	got, ok = common.ApplyIFACInbound(iface, newWire)
	if !ok || !bytes.Equal(got, raw) {
		t.Fatalf("current passphrase inbound ok=%v got=%x", ok, got)
	}
	if _, ok = common.ApplyIFACInbound(iface, foreign); ok {
		t.Fatal("a third passphrase must still be dropped")
	}

	out, err := common.ApplyIFACOutbound(iface, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ = cur.Unmask(out); !ok {
		t.Fatal("outbound must verify under the current passphrase")
	}
	if _, ok, _ = prev.Unmask(out); ok {
		t.Fatal("outbound must not be masked with the previous passphrase")
	}
}
