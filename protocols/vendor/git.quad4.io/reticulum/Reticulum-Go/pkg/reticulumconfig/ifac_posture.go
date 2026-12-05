// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package reticulumconfig

import (
	"strings"
	"unicode/utf8"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

// ifacPassphraseHintLen is the length below which a configured passphrase is
// worth a warning. The manual's example passphrase is longer than this.
// A short value is still accepted so an existing Python config keeps loading.
const ifacPassphraseHintLen = 16

// IFACPosture is the local routing picture for a loaded config. It does not
// change the wire format.
type IFACPosture struct {
	Policy           string
	Mixed            bool
	IFACInterfaces   int
	ClearInterfaces  int
	ShortPassphrases []string
	IFACOnly         bool
}

// AssessIFACPosture counts wire interfaces with and without an access code
// and lists passphrases shorter than ifacPassphraseHintLen. LocalInterface
// entries are host sockets and are not part of the mix.
func AssessIFACPosture(cfg *common.ReticulumConfig) IFACPosture {
	out := IFACPosture{Policy: common.IFACPolicySegment}
	if cfg == nil {
		return out
	}
	policy, _ := common.NormalizeIFACPolicy(cfg.IFACPolicy)
	out.Policy = policy
	out.IFACOnly = cfg.IFACOnly
	eachWireInterface(cfg, func(name string, ic *common.InterfaceConfig) {
		if interfaceConfigHasIFAC(ic) {
			out.IFACInterfaces++
			noteShortPassphrase(&out, name, "passphrase", ic.Passphrase)
			noteShortPassphrase(&out, name, "ifac_netkey", ic.IFACNetkey)
			noteShortPassphrase(&out, name, "previous_passphrase", ic.PreviousPassphrase)
			return
		}
		out.ClearInterfaces++
	})
	out.Mixed = out.IFACInterfaces > 0 && out.ClearInterfaces > 0
	return out
}

func warnIFACPosture(cfg *common.ReticulumConfig) {
	posture := AssessIFACPosture(cfg)
	for _, item := range posture.ShortPassphrases {
		debug.Log(debug.DebugWarning, "IFAC passphrase is shorter than 16 characters", "field", item)
	}
	if !posture.Mixed {
		return
	}
	switch posture.Policy {
	case common.IFACPolicyOpen:
		debug.Log(debug.DebugWarning, "This instance has interfaces with an Interface Access Code and interfaces without one. ifac_policy open matches Python transport. Traffic that arrives on an IFAC interface is forwarded onto interfaces without one, unmasked.")
	case common.IFACPolicySame:
		debug.Log(debug.DebugWarning, "This instance has interfaces with an Interface Access Code and interfaces without one. ifac_policy same only bridges interfaces that share the current access code. A Python transport elsewhere on the path can still unmask and forward.")
	default:
		debug.Log(debug.DebugWarning, "This instance has interfaces with an Interface Access Code and interfaces without one. ifac_policy segment does not forward traffic that arrived on an IFAC interface onto an interface without one. A Python transport elsewhere on the path can still unmask and forward.")
	}
	if posture.IFACOnly {
		debug.Log(debug.DebugInfo, "ifac_only is set, so packets this instance originates stay off interfaces without an access code")
	}
}

func eachWireInterface(cfg *common.ReticulumConfig, fn func(name string, ic *common.InterfaceConfig)) {
	if cfg == nil {
		return
	}
	for name, ic := range cfg.Interfaces {
		considerWireInterface(name, ic, fn)
		if ic == nil {
			continue
		}
		for subName, sub := range ic.SubInterfaces {
			considerWireInterface(name+"."+subName, sub, fn)
		}
	}
}

func considerWireInterface(name string, ic *common.InterfaceConfig, fn func(name string, ic *common.InterfaceConfig)) {
	if ic == nil || !ic.Enabled {
		return
	}
	if strings.EqualFold(ic.Type, "LocalInterface") {
		return
	}
	fn(name, ic)
}

func interfaceConfigHasIFAC(ic *common.InterfaceConfig) bool {
	if ic == nil {
		return false
	}
	return ic.NetworkName != "" || ic.Passphrase != "" || ic.IFACNetname != "" || ic.IFACNetkey != ""
}

func noteShortPassphrase(out *IFACPosture, iface, field, value string) {
	if value == "" || utf8.RuneCountInString(value) >= ifacPassphraseHintLen {
		return
	}
	out.ShortPassphrases = append(out.ShortPassphrases, iface+" "+field)
}

// PassphraseIsShort reports whether a configured IFAC passphrase is below
// the hint length. An empty value is not a passphrase and is not short.
func PassphraseIsShort(value string) bool {
	if value == "" {
		return false
	}
	return utf8.RuneCountInString(value) < ifacPassphraseHintLen
}
