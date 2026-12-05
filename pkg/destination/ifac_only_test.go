// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package destination

import (
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
)

type ifacGateTransport struct {
	cfg    *common.ReticulumConfig
	ifaces map[string]common.NetworkInterface
	allow  bool
}

func (g *ifacGateTransport) GetConfig() *common.ReticulumConfig { return g.cfg }
func (g *ifacGateTransport) GetInterfaces() map[string]common.NetworkInterface {
	return g.ifaces
}
func (g *ifacGateTransport) RegisterDestination([]byte, any) {}
func (g *ifacGateTransport) AllowLocalIFACEgress(common.NetworkInterface) bool {
	return g.allow
}

type countingIface struct {
	*common.BaseInterface
	sent int
}

func (c *countingIface) Send([]byte, string) error {
	c.sent++
	return nil
}

func TestAnnounceHonorsIFACOnlyGate(t *testing.T) {
	cfg := &common.ReticulumConfig{}
	cfg.Stamps.StampDestinations = false
	cfg.Stamps.StampDestinationsSet = true
	wire := &countingIface{BaseInterface: common.NewBaseInterfacePtr("wire", common.IFTypeUDP, true)}
	wire.Online = true
	tr := &ifacGateTransport{
		cfg:    cfg,
		ifaces: map[string]common.NetworkInterface{"wire": wire},
		allow:  false,
	}
	id, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := New(id, In, Single, "ifaconly", tr, "svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.Announce(false, nil, nil); err == nil {
		t.Fatal("announce should fail when ifac_only blocks the only interface")
	}
	if wire.sent != 0 {
		t.Fatal("blocked announce was sent")
	}
	tr.allow = true
	releaseAnnounceTimebase(dest)
	if err := dest.Announce(false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if wire.sent != 1 {
		t.Fatalf("sent = %d, want 1", wire.sent)
	}
}
