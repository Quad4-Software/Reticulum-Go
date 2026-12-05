// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
)

// ifacRelayAllowed reports whether a packet received on inIface may leave
// on outIface.
//
// IFAC stays the per-interface access code from the manual. This method
// only decides what happens after the code is checked. It does not add a
// packet field. segment, the default, does not forward traffic that arrived
// on an IFAC interface onto an interface with no IFAC. open is Python
// transport: the code is removed and the packet may leave in the clear.
// same bridges only interfaces that share the current IFAC key.
//
// A nil ingress is local origination. ifac_only keeps that traffic off
// clear interfaces when this instance already has a wire IFAC interface.
// Delivery onto a local client stays on the host. Traffic that arrived in
// the clear is relay, not origination, and may still cross.
func (t *Transport) ifacRelayAllowed(inIface, outIface common.NetworkInterface) bool {
	if outIface == nil {
		return true
	}
	if isLocalClientInterface(outIface) {
		return true
	}
	if inIface == nil || isLocalClientInterface(inIface) {
		return t.AllowLocalIFACEgress(outIface)
	}
	if inIface.GetIFAC() == nil {
		return true
	}
	switch t.ifacPolicy() {
	case common.IFACPolicyOpen:
		return true
	case common.IFACPolicySame:
		return sameIFACKey(inIface.GetIFAC(), outIface.GetIFAC())
	default:
		return outIface.GetIFAC() != nil
	}
}

func (t *Transport) ifacPolicy() string {
	if t == nil || t.config == nil {
		return common.IFACPolicySegment
	}
	policy, _ := common.NormalizeIFACPolicy(t.config.IFACPolicy)
	return policy
}

func (t *Transport) ifacOnly() bool {
	return t != nil && t.config != nil && t.config.IFACOnly
}

// AllowLocalIFACEgress reports whether this instance may originate a packet
// on iface. ifac_only is a no-op until a non-local interface has an access
// code, so a node with no IFAC is not muted. Local clients are always allowed.
func (t *Transport) AllowLocalIFACEgress(iface common.NetworkInterface) bool {
	if iface == nil {
		return false
	}
	if isLocalClientInterface(iface) {
		return true
	}
	if !t.ifacOnly() || iface.GetIFAC() != nil {
		return true
	}
	return !t.hasWireIFAC()
}

func (t *Transport) hasWireIFAC() bool {
	if t == nil {
		return false
	}
	for _, e := range t.snapshotRegisteredInterfaces() {
		if e.iface == nil || isLocalClientInterface(e.iface) {
			continue
		}
		if e.iface.GetIFAC() != nil {
			return true
		}
	}
	return false
}

func sameIFACKey(a, b common.IFAC) bool {
	if a == nil || b == nil {
		return false
	}
	ai, ok := a.(*ifac.Identity)
	if !ok {
		return false
	}
	bi, ok := b.(*ifac.Identity)
	if !ok {
		return false
	}
	return ai.SameKey(bi)
}

func (t *Transport) noteIFACRelayDrop(inIface, outIface common.NetworkInterface) {
	if t != nil {
		t.ifacRelayDrops.Add(1)
	}
	inName := ""
	outName := ""
	if inIface != nil {
		inName = inIface.GetName()
	}
	if outIface != nil {
		outName = outIface.GetName()
	}
	policy := common.IFACPolicySegment
	if t != nil {
		policy = t.ifacPolicy()
	}
	debug.Log(debug.DebugVerbose, "Not relaying IFAC traffic onto this interface",
		"in", inName, "out", outName, "policy", policy)
}

// IFACRelayDrops returns how many relay decisions this process refused
// because of ifac_policy or ifac_only. The count stays inside this
// instance and is not a Python rnstatus field.
func (t *Transport) IFACRelayDrops() uint64 {
	if t == nil {
		return 0
	}
	return t.ifacRelayDrops.Load()
}
