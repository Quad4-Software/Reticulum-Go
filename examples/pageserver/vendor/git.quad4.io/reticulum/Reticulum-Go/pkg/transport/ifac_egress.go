// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

// ifacRelayAllowed reports whether a packet received on inIface may be
// forwarded on outIface.
//
// Traffic that arrived under an Interface Access Code is not rebroadcast in
// the clear. Egress onto another IFAC interface is allowed because that
// interface masks with its own code, matching Python Transport.transmit.
// Locally originated traffic has a nil ingress and may use every interface.
// Delivery to or from a local client stays on the host.
func ifacRelayAllowed(inIface, outIface common.NetworkInterface) bool {
	if inIface == nil || outIface == nil {
		return true
	}
	if isLocalClientInterface(inIface) || isLocalClientInterface(outIface) {
		return true
	}
	if inIface.GetIFAC() == nil {
		return true
	}
	return outIface.GetIFAC() != nil
}

func logIFACRelayDrop(inIface, outIface common.NetworkInterface) {
	inName := ""
	outName := ""
	if inIface != nil {
		inName = inIface.GetName()
	}
	if outIface != nil {
		outName = outIface.GetName()
	}
	debug.Log(debug.DebugVerbose, "Not relaying IFAC traffic onto an interface without IFAC",
		"in", inName, "out", outName)
}
