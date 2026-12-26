// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import (
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
)

func TestApplyIFACFromConfigInstallsPrevious(t *testing.T) {
	iface := common.NewBaseInterfacePtr("udp", common.IFTypeUDP, true)
	cfg := &common.InterfaceConfig{
		Name:               "udp",
		Type:               "UDPInterface",
		NetworkName:        "mesh",
		Passphrase:         "current-passphrase",
		IFACSize:           8,
		PreviousPassphrase: "previous-passphrase",
	}
	if err := ApplyIFACFromConfig(iface, cfg); err != nil {
		t.Fatal(err)
	}
	if iface.GetIFAC() == nil || iface.GetIFACPrevious() == nil {
		t.Fatal("expected current and previous IFAC identities")
	}
	cur, ok := iface.GetIFAC().(*ifac.Identity)
	if !ok {
		t.Fatal("current IFAC type")
	}
	prev, ok := iface.GetIFACPrevious().(*ifac.Identity)
	if !ok {
		t.Fatal("previous IFAC type")
	}
	if cur.SameKey(prev) {
		t.Fatal("previous passphrase must not collapse onto the current key")
	}
}

func TestApplyIFACFromConfigSkipsDuplicatePrevious(t *testing.T) {
	iface := common.NewBaseInterfacePtr("udp", common.IFTypeUDP, true)
	cfg := &common.InterfaceConfig{
		Name:                "udp",
		Type:                "UDPInterface",
		NetworkName:         "mesh",
		Passphrase:          "current-passphrase",
		PreviousNetworkName: "mesh",
		PreviousPassphrase:  "current-passphrase",
	}
	if err := ApplyIFACFromConfig(iface, cfg); err != nil {
		t.Fatal(err)
	}
	if iface.GetIFAC() == nil {
		t.Fatal("current IFAC missing")
	}
	if iface.GetIFACPrevious() != nil {
		t.Fatal("a previous code equal to the current one must not be installed")
	}
}
