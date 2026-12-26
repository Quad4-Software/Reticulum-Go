// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/backbone"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

// FromConfigContext carries runtime dependencies for interface types that
// need storage paths, transport identity, or dynamic peer registration.
type FromConfigContext struct {
	I2PStoragePath        string
	TransportID           []byte
	RegisterPeer          func(name string, peer common.NetworkInterface) error
	UnregisterPeer        func(name string)
	SetupPeer             func(peer common.NetworkInterface)
	SynthesizeTunnel      func(TunnelPeer)
	VoidTunnel            func(TunnelPeer)
	DefaultGravity        int
	WatchInterfaces       bool
	DiscoverInterfaces    bool
	PanicOnInterfaceError bool
	BackboneHub           *backbone.Hub
	SpawnBackbone         func(client *BackboneClientInterface)
	SpawnLocal            LocalSpawnHook
	SpawnAware            AwareSpawnHook
	SpawnTCP              func(client *TCPServerClientInterface)
	AwareDriver           AwareDriver
	ConfigDir             string
}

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
			if target != "" && cfg.TargetPort != 0 && !strings.Contains(target, ":") {
				target = net.JoinHostPort(target, strconv.Itoa(cfg.TargetPort))
			}
		}
		iface, err = NewUDPInterfaceWithRetries(
			name,
			listen,
			target,
			cfg.Enabled,
			MaxReconnectTriesFromConfig(cfg),
		)
		if err == nil && cfg.KeepaliveSec > 0 {
			if u, ok := iface.(*UDPInterface); ok {
				u.SetKeepaliveInterval(time.Duration(cfg.KeepaliveSec) * time.Second)
			}
		}
	case "AutoInterface":
		iface, err = NewAutoInterface(name, cfg)
		if err == nil {
			if auto, ok := iface.(*AutoInterface); ok && ctx != nil && ctx.WatchInterfaces {
				auto.SetWatchInterfaces(true)
			}
		}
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
		if err == nil {
			if tc, ok := iface.(*TCPClientInterface); ok && ctx != nil && ctx.SynthesizeTunnel != nil {
				tc.SetTunnelSynth(ctx.SynthesizeTunnel)
			}
		}
	case "BackboneInterface", "BackboneClientInterface":
		var hub *backbone.Hub
		var spawn func(*BackboneClientInterface)
		if ctx != nil {
			hub = ctx.BackboneHub
			spawn = ctx.SpawnBackbone
		}
		iface, err = NewBackboneFromConfig(name, cfg, hub, spawn)
		if err == nil {
			if bc, ok := iface.(*BackboneClientInterface); ok && ctx != nil && ctx.SynthesizeTunnel != nil {
				bc.SetTunnelSynth(ctx.SynthesizeTunnel)
			}
		}
	case "AwareInterface":
		role := cfg.AwareRole
		if role == "" && (cfg.Mode == "publish" || cfg.Mode == "subscribe") {
			role = cfg.Mode
		}
		var driver AwareDriver
		var spawn AwareSpawnHook
		if ctx != nil {
			driver = ctx.AwareDriver
			spawn = ctx.SpawnAware
		}
		iface, err = NewAwareInterface(name, role, cfg.AwarePeers, driver, spawn)
		if err == nil {
			if ai, ok := iface.(*AwareInterface); ok && ctx != nil {
				ai.SetUnregisterHook(ctx.UnregisterPeer)
			}
		}
	case "WebSocketInterface":
		wsURL := cfg.Address
		if wsURL == "" {
			wsURL = cfg.TargetHost
		}
		iface, err = NewWebSocketInterface(name, wsURL, cfg.Enabled)
	case "TCPServerInterface":
		var srv *TCPServerInterface
		srv, err = NewTCPServerInterface(
			name,
			cfg.Address,
			cfg.Port,
			cfg.KISSFraming,
			cfg.I2PTunneled,
			cfg.PreferIPv6,
		)
		if err == nil && ctx != nil && ctx.SpawnTCP != nil {
			srv.EnableSpawnedClients(cfg, ctx.SpawnTCP)
		}
		iface = srv
	case "PipeInterface":
		delay := time.Duration(cfg.RespawnDelay) * time.Second
		panicOnErr := ctx != nil && ctx.PanicOnInterfaceError
		iface, err = NewPipeInterface(name, cfg.Command, cfg.Enabled, delay, panicOnErr)
	case "SerialInterface":
		frameIdle := time.Duration(cfg.SerialFrameIdleMs) * time.Millisecond
		device := cfg.Device
		if device == "" {
			device = cfg.Address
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
	case "RNodeMultiInterface":
		port := cfg.Device
		if port == "" {
			port = cfg.Address
		}
		// Keep the embedded options in a plain variable: go fix's embedlit
		// rewrite of the inline nested form needs Go 1.27, but Haiku's
		// bootstrap is Go 1.26.
		rnodeOpts := RNodeOptions{
			Port:                  port,
			IDInterval:            time.Duration(cfg.IDInterval) * time.Second,
			Callsign:              cfg.IDCallsign,
			MaxReconnectTries:     MaxReconnectTriesFromConfig(cfg),
			PanicOnInterfaceError: ctx != nil && ctx.PanicOnInterfaceError,
		}
		opts := RNodeMultiOptions{
			RNodeOptions:  rnodeOpts,
			SubInterfaces: cfg.SubInterfaces,
		}
		if ctx != nil {
			opts.RegisterPeer = ctx.RegisterPeer
			opts.UnregisterPeer = ctx.UnregisterPeer
			opts.SetupPeer = ctx.SetupPeer
		}
		iface, err = NewRNodeMultiInterface(name, cfg.Enabled, opts)
	case "Modem73Interface":
		autoFrag := true
		if cfg.AutoFragSet {
			autoFrag = cfg.AutoFragmentation
		}
		autoBitrate := true
		if cfg.AutoBitrateSet {
			autoBitrate = cfg.AutoBitrate
		}
		csma := true
		if cfg.CSMAOverheadSet {
			csma = cfg.CSMAOverhead
		}
		iface, err = NewModem73Interface(name, cfg.Enabled, Modem73Options{
			TargetHost:        cfg.TargetHost,
			TargetPort:        cfg.TargetPort,
			ControlHost:       cfg.ControlHost,
			ControlPort:       cfg.ControlPort,
			MTUOverhead:       cfg.MTUOverhead,
			Bitrate:           cfg.Bitrate,
			AutoFragmentation: autoFrag,
			ShortFrames:       cfg.ShortFrames,
			ShortMTU:          cfg.ShortMTU,
			HandshakeX2:       cfg.HandshakeX2,
			ProofX2:           cfg.ProofX2,
			AutoBitrate:       autoBitrate,
			CSMAOverhead:      csma,
			TimeoutMargin:     cfg.TimeoutMargin,
			MaxReconnectTries: MaxReconnectTriesFromConfig(cfg),
		})
	case "DNSRendezvousInterface":
		interval := time.Duration(cfg.ResolveIntervalSec) * time.Second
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
		iface, err = NewDNSRendezvousInterface(name, cfg.Enabled, DNSRendezvousOptions{
			Domain:          cfg.Domain,
			ListenAddr:      listen,
			ResolveInterval: interval,
		})
	case "VSOCKClientInterface":
		cid := uint32(1)
		if cfg.ContextID != 0 {
			parsed, perr := ParseVSOCKContextID(cfg.ContextID)
			if perr != nil {
				return nil, perr
			}
			cid = parsed
		}
		iface, err = NewVSOCKClientInterfaceWithRetries(
			name,
			cid,
			uint32(cfg.Port), // #nosec G115
			cfg.Enabled,
			MaxReconnectTriesFromConfig(cfg),
		)
	case "VSOCKServerInterface":
		srv, serr := NewVSOCKServerInterface(name, uint32(cfg.Port)) // #nosec G115
		if serr != nil {
			return nil, serr
		}
		if cfg.ContextID != 0 {
			parsed, perr := ParseVSOCKContextID(cfg.ContextID)
			if perr != nil {
				return nil, perr
			}
			srv.SetListenContextID(parsed)
		}
		iface = srv
	case "HTTPSClientInterface":
		lp := time.Duration(cfg.LongPollSec) * time.Second
		iface, err = NewHTTPSClientInterfaceWithRetries(
			name,
			cfg.TargetHost,
			cfg.TargetPort,
			cfg.Enabled,
			MaxReconnectTriesFromConfig(cfg),
			HTTPSClientOptions{
				CertFile: cfg.CertFile,
				KeyFile:  cfg.KeyFile,
				PeerKey:  cfg.PeerKey,
				SNI:      cfg.SNI,
				Path:     cfg.Path,
				LongPoll: lp,
			},
		)
	case "HTTPSServerInterface":
		lp := time.Duration(cfg.LongPollSec) * time.Second
		iface, err = NewHTTPSServerInterface(
			name,
			cfg.Address,
			cfg.Port,
			HTTPSServerOptions{
				CertFile: cfg.CertFile,
				KeyFile:  cfg.KeyFile,
				PeerKey:  cfg.PeerKey,
				Path:     cfg.Path,
				LongPoll: lp,
			},
		)
	case "LocalInterface", "LocalServerInterface":
		iface, err = NewLocalFromConfig(name, cfg, ctx)
	default:
		if factory := lookupBuiltinFromConfig(cfg.Type); factory != nil {
			iface, err = factory(name, cfg, ctx)
		} else {
			iface, err = loadExternalInterface(name, cfg, ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	ni, ok := iface.(common.NetworkInterface)
	if !ok {
		return nil, fmt.Errorf("interface %q does not implement common.NetworkInterface", name)
	}
	applyModeFromConfig(iface, cfg, ctx)
	applyBitrateFromConfig(iface, cfg)
	applyAnnounceCapFromConfig(iface, cfg)
	applyOutgoingFromConfig(iface, cfg)
	if err := ApplyIFACFromConfig(ni, cfg); err != nil {
		return nil, err
	}
	return iface, nil
}

func rnodeAirtimeFromConfig(value float64, set bool) *float64 {
	if !set {
		return nil
	}
	v := value
	return &v
}

// applyModeFromConfig sets Mode, RecursivePRs, gravity, and announce flags from cfg.
func applyModeFromConfig(iface Interface, cfg *common.InterfaceConfig, ctx *FromConfigContext) {
	if cfg == nil || iface == nil {
		return
	}
	mode := common.ParseInterfaceMode(cfg.Mode)
	afi := announcesFromInternal(cfg)
	ati := announcesToInternal(cfg)
	gravity := cfg.Gravity
	if !cfg.GravitySet {
		gravity = 0
		if ctx != nil {
			gravity = ctx.DefaultGravity
		}
	}
	if base := baseInterfaceOf(iface); base != nil {
		base.Mode = mode
		base.RecursivePRs = cfg.RecursivePRs
		base.AnnouncesFromInternal = afi
		base.AnnouncesToInternal = ati
		base.Gravity = gravity
		base.DestinationCost = cfg.DestinationCost
		base.DestinationCostSet = cfg.DestinationCostSet
		base.PRCost = cfg.PRCost
		base.PRCostSet = cfg.PRCostSet
		if cfg.HopLimiterSet {
			base.SetHopLimiter(cfg.HopLimiter)
		}
	}
}

func applyBitrateFromConfig(iface Interface, cfg *common.InterfaceConfig) {
	if cfg == nil || cfg.Bitrate <= 0 {
		return
	}
	if base := baseInterfaceOf(iface); base != nil {
		base.Bitrate = cfg.Bitrate
	}
}

func applyAnnounceCapFromConfig(iface Interface, cfg *common.InterfaceConfig) {
	if cfg == nil {
		return
	}
	if base := baseInterfaceOf(iface); base != nil {
		base.SetAnnounceCap(cfg.AnnounceCap)
	}
}

func announcesToInternal(cfg *common.InterfaceConfig) bool {
	if cfg.AnnouncesToInternalSet {
		return cfg.AnnouncesToInternal
	}
	return false
}

// applyOutgoingFromConfig sets the transmit permit from outgoing / selected_outgoing.
func applyOutgoingFromConfig(iface Interface, cfg *common.InterfaceConfig) {
	if cfg == nil || iface == nil || !cfg.OutgoingSet {
		return
	}
	allowed := cfg.Outgoing
	if setter, ok := iface.(common.OutgoingController); ok {
		setter.SetOutgoingAllowed(allowed)
		return
	}
	if base := baseInterfaceOf(iface); base != nil {
		base.ReceiveOnly = !allowed
		return
	}
	if !allowed {
		debug.Log(debug.DebugError, "outgoing=no ignored interface type lacks SetOutgoingAllowed", "type", cfg.Type)
	}
}

func announcesFromInternal(cfg *common.InterfaceConfig) bool {
	if cfg.AnnouncesFromInternalSet {
		return cfg.AnnouncesFromInternal
	}
	return true
}

type hasBaseInterface interface {
	base() *BaseInterface
}

func baseInterfaceOf(iface Interface) *BaseInterface {
	if b, ok := iface.(hasBaseInterface); ok {
		return b.base()
	}
	return nil
}
