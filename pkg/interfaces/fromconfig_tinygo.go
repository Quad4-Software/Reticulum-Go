// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo

package interfaces

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
)

// NewFromConfig constructs a logical interface from a loaded [common.InterfaceConfig].
func NewFromConfig(name string, cfg *common.InterfaceConfig) (Interface, error) {
	return NewFromConfigWithContext(name, cfg, nil)
}

// NewFromConfigWithContext constructs an interface using optional runtime context.
func NewFromConfigWithContext(name string, cfg *common.InterfaceConfig, ctx *FromConfigContext) (Interface, error) {
	if cfg == nil {
		return nil, errors.New("nil interface config")
	}
	var (
		iface Interface
		err   error
	)
	switch cfg.Type {
	case "UDPInterface":
		listen := cfg.Address
		if cfg.Port != 0 {
			host := cfg.Address
			if host == "" {
				host = "0.0.0.0"
			}
			if !strings.Contains(host, ":") {
				listen = net.JoinHostPort(host, strconv.Itoa(cfg.Port))
			}
		}
		target := cfg.TargetAddress
		if target == "" {
			target = cfg.TargetHost
		}
		iface, err = NewUDPInterfaceWithRetries(name, listen, target, cfg.Enabled, MaxReconnectTriesFromConfig(cfg))
	case "AutoInterface":
		iface, err = NewAutoInterface(name, cfg)
	case "TCPClientInterface":
		iface, err = NewTCPClientInterfaceWithRetries(
			name,
			cfg.TargetHost,
			cfg.TargetPort,
			cfg.KISSFraming,
			cfg.I2PTunneled,
			cfg.Enabled,
			MaxReconnectTriesFromConfig(cfg),
		)
	case "TCPServerInterface":
		iface, err = NewTCPServerInterface(
			name,
			cfg.Address,
			cfg.Port,
			cfg.KISSFraming,
			cfg.I2PTunneled,
			cfg.PreferIPv6,
		)
	case "SerialInterface":
		frameIdle := time.Duration(cfg.SerialFrameIdleMs) * time.Millisecond
		device := cfg.Device
		if device == "" {
			device = cfg.Address
		}
		if device == "" {
			device = "uart"
		}
		iface, err = NewSerialInterface(name, cfg.Enabled, SerialOptions{
			Device:            device,
			Speed:             cfg.Speed,
			DataBits:          cfg.DataBits,
			Parity:            cfg.Parity,
			StopBits:          cfg.StopBits,
			RTSCTS:            cfg.RTSCTS,
			DSRDTR:            cfg.DSRDTR,
			XONXOFF:           cfg.XONXOFF,
			FrameIdle:         frameIdle,
			MaxReconnectTries: MaxReconnectTriesFromConfig(cfg),
			MTU:               cfg.MTU,
			Bitrate:           cfg.Bitrate,
		})
	case "RNodeInterface":
		port := cfg.Device
		if port == "" {
			port = cfg.Address
		}
		if port == "" {
			port = "uart"
		}
		iface, err = NewRNodeInterface(name, cfg.Enabled, RNodeOptions{
			Port:                  port,
			Frequency:             cfg.FrequencyHz,
			Bandwidth:             cfg.Bandwidth,
			TXPower:               cfg.TXPower,
			SF:                    cfg.SpreadingFactor,
			CR:                    cfg.CodingRate,
			FlowControl:           cfg.FlowControl,
			IDInterval:            time.Duration(cfg.IDInterval) * time.Second,
			Callsign:              cfg.IDCallsign,
			STAirTimeLock:         rnodeAirtimeFromConfig(cfg.AirtimeLimitShort, cfg.AirtimeLimitShortSet),
			LTAirTimeLock:         rnodeAirtimeFromConfig(cfg.AirtimeLimitLong, cfg.AirtimeLimitLongSet),
			MaxReconnectTries:     MaxReconnectTriesFromConfig(cfg),
			PanicOnInterfaceError: ctx != nil && ctx.PanicOnInterfaceError,
		})
	default:
		return nil, fmt.Errorf("unsupported interface type %q on TinyGo", cfg.Type)
	}
	if err != nil {
		return nil, err
	}
	ni, ok := iface.(common.NetworkInterface)
	if !ok {
		return nil, fmt.Errorf("interface %q does not implement common.NetworkInterface", name)
	}
	if err := ApplyIFACFromConfig(ni, cfg); err != nil {
		return nil, err
	}
	return iface, nil
}
