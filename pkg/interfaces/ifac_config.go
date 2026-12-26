// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import (
	"fmt"
	"strings"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
)

const (
	sdrDefaultIFACSize    = 8
	modem73TinyGoIFACSize = 8
)

// ApplyIFACFromConfig derives and attaches an Interface Access Code to iface
// when network_name, passphrase, ifac_netname, or ifac_netkey are set in cfg.
func ApplyIFACFromConfig(iface common.NetworkInterface, cfg *common.InterfaceConfig) error {
	if iface == nil || cfg == nil {
		return nil
	}
	netname := cfg.IFACNetname
	if netname == "" {
		netname = cfg.NetworkName
	}
	netkey := cfg.IFACNetkey
	if netkey == "" {
		netkey = cfg.Passphrase
	}
	if netname == "" && netkey == "" {
		return nil
	}
	size := cfg.IFACSize
	if size <= 0 {
		switch {
		case strings.EqualFold(cfg.Type, "SerialInterface"):
			size = serialDefaultIFACSize
		case strings.EqualFold(cfg.Type, "RNodeInterface"),
			strings.EqualFold(cfg.Type, "RNodeMultiInterface"):
			size = rnodeDefaultIFACSize
		case strings.EqualFold(cfg.Type, "Modem73Interface"):
			size = modem73IFACSize()
		case strings.EqualFold(cfg.Type, "SDRInterface"):
			size = sdrDefaultIFACSize
		default:
			size = ifac.DefaultSize
		}
	}
	id, err := ifac.New(size, netname, netkey)
	if err != nil {
		return fmt.Errorf("ifac for interface %q: %w", cfg.Name, err)
	}
	iface.SetIFAC(id)
	return attachPreviousIFAC(iface, size, netname, netkey, cfg)
}

type ifacPreviousSetter interface {
	SetIFACPrevious(common.IFAC)
}

func attachPreviousIFAC(iface common.NetworkInterface, size int, netname, netkey string, cfg *common.InterfaceConfig) error {
	prevName := cfg.PreviousNetworkName
	prevKey := cfg.PreviousPassphrase
	if prevName == "" && prevKey == "" {
		return nil
	}
	if prevName == "" {
		prevName = netname
	}
	if prevKey == "" {
		prevKey = netkey
	}
	if prevName == netname && prevKey == netkey {
		debug.Log(debug.DebugWarning, "previous IFAC passphrase matches the current one and was not installed", "interface", cfg.Name)
		return nil
	}
	prev, err := ifac.New(size, prevName, prevKey)
	if err != nil {
		return fmt.Errorf("previous ifac for interface %q: %w", cfg.Name, err)
	}
	setter, ok := iface.(ifacPreviousSetter)
	if !ok {
		return fmt.Errorf("interface %q cannot store a previous IFAC", cfg.Name)
	}
	setter.SetIFACPrevious(prev)
	return nil
}
