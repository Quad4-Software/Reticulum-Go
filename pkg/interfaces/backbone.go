// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package interfaces

import (
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/backbone"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/protect"
)

const (
	defaultBlockFastFlapping    = true
	defaultFastFlapThresholdSec = 20.0
	defaultFastFlapGrace        = 5
	defaultFastFlapExpirySec    = 12 * 60 * 60
	// defaultBackboneClientLimit is Python BackboneInterface.CLIENT_LIMIT.
	defaultBackboneClientLimit = 500
)

// fastFlapEntry tracks short-lived reconnects from one remote IP.
// Fields: started, lastFlap, flaps.
type fastFlapEntry struct {
	started  time.Time
	lastFlap time.Time
	flaps    int
}

// permanentlyBlockedIPs mirrors Python's class-level fast_flapping entries
// seeded from the config-dir blocked_ips file: every BackboneInterface
// instance shares them and they never expire.
var permanentlyBlockedIPs sync.Map

// BlockPermanently marks remoteIP as blocked for the lifetime of the
// process (Python blocked_ips file entries use a ~1000-year expiry).
func BlockPermanently(remoteIP string) {
	permanentlyBlockedIPs.Store(remoteIP, struct{}{})
}

// PermanentlyBlockedIPs returns the configured blocked_ips entries.
func PermanentlyBlockedIPs() []string {
	var out []string
	permanentlyBlockedIPs.Range(func(k, _ any) bool {
		out = append(out, k.(string))
		return true
	})
	sort.Strings(out)
	return out
}

// BackboneInterface is a high-throughput TCP server using the process-wide I/O hub.
// Each accepted client becomes a spawned BackboneClientInterface, matching reference
// Reticulum's epoll backbone model.
type BackboneInterface struct {
	BaseInterface
	listener   net.Listener
	bindAddr   string
	bindPort   int
	preferIPv6 bool
	hub        *backbone.Hub
	spawned    []*BackboneClientInterface
	spawnMu    sync.Mutex
	spawnHook  func(*BackboneClientInterface)
	callback   common.PacketCallback
	done       chan struct{}
	stopOnce   sync.Once

	blockFastFlapping bool
	fastFlapThreshold time.Duration
	fastFlapGrace     int
	fastFlapExpiry    time.Duration
	fastFlapMu        sync.Mutex
	fastFlapping      map[string]*fastFlapEntry

	// clientLimit caps live spawned peers (Python CLIENT_LIMIT, 500).
	clientLimit int
}

// NewBackboneInterface binds a local TCP listener using cfg.Address/cfg.Port or cfg.Interface.
func NewBackboneInterface(name string, cfg *common.InterfaceConfig, hub *backbone.Hub, spawn func(*BackboneClientInterface)) (*BackboneInterface, error) {
	if hub == nil {
		hub = backbone.Get()
	}
	if hub == nil {
		return nil, fmt.Errorf("backbone I/O hub not initialised")
	}

	bindAddr := cfg.Address
	bindPort := cfg.Port

	if cfg.Interface != "" {
		iface, err := net.InterfaceByName(cfg.Interface)
		if err != nil {
			return nil, fmt.Errorf("find interface %q: %w", cfg.Interface, err)
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("list addresses for %q: %w", cfg.Interface, err)
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP
			if cfg.PreferIPv6 {
				if ip.To4() == nil {
					bindAddr = ip.String()
					break
				}
			} else {
				if ip.To4() != nil {
					bindAddr = ip.String()
					break
				}
			}
		}
		if bindAddr == "" && len(addrs) > 0 {
			if ipnet, ok := addrs[0].(*net.IPNet); ok {
				bindAddr = ipnet.IP.String()
			}
		}
	}

	if bindPort <= 0 {
		return nil, fmt.Errorf("no port for BackboneInterface %q", name)
	}

	blockFlap := defaultBlockFastFlapping
	if cfg != nil && cfg.BlockFastFlappingSet {
		blockFlap = cfg.BlockFastFlapping
	}
	thresholdSec := defaultFastFlapThresholdSec
	if cfg != nil && cfg.FastFlappingThreshold > 0 {
		thresholdSec = cfg.FastFlappingThreshold
	}
	grace := defaultFastFlapGrace
	if cfg != nil && cfg.FastFlappingGrace > 0 {
		grace = cfg.FastFlappingGrace
	}
	expirySec := float64(defaultFastFlapExpirySec)
	if cfg != nil && cfg.FastFlappingBlockTimeMin > 0 {
		expirySec = cfg.FastFlappingBlockTimeMin * 60
	}

	bi := &BackboneInterface{
		BaseInterface:     NewBaseInterface(name, common.IFTypeBackbone, cfg.Enabled),
		bindAddr:          bindAddr,
		bindPort:          bindPort,
		preferIPv6:        cfg.PreferIPv6,
		hub:               hub,
		spawnHook:         spawn,
		done:              make(chan struct{}),
		blockFastFlapping: blockFlap,
		fastFlapThreshold: time.Duration(thresholdSec * float64(time.Second)),
		fastFlapGrace:     grace,
		fastFlapExpiry:    time.Duration(expirySec * float64(time.Second)),
		fastFlapping:      make(map[string]*fastFlapEntry),
	}
	bi.clientLimit = defaultBackboneClientLimit
	if cfg != nil && cfg.ClientLimit > 0 {
		bi.clientLimit = cfg.ClientLimit
	}
	bi.MTU = backboneHWMTU
	bi.Bitrate = backboneServerBitrateGuess
	bi.In = true
	bi.Out = false
	bi.SetTunnelsAllowed(true)
	bi.SetLosslessMedium(true)
	return bi, nil
}

func (bi *BackboneInterface) String() string {
	addr := bi.bindAddr
	if addr == "" {
		if bi.preferIPv6 {
			addr = "[::0]"
		} else {
			addr = "0.0.0.0"
		}
	}
	return fmt.Sprintf("BackboneInterface[%s/%s:%d]", bi.Name, addr, bi.bindPort)
}

func (bi *BackboneInterface) Start() error {
	bi.Mutex.Lock()
	if bi.listener != nil {
		bi.Mutex.Unlock()
		return nil
	}
	select {
	case <-bi.done:
		bi.done = make(chan struct{})
		bi.stopOnce = sync.Once{}
	default:
	}
	bi.Mutex.Unlock()

	addr := net.JoinHostPort(bi.bindAddr, fmt.Sprintf("%d", bi.bindPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("backbone listen: %w", common.WrapListenError(err))
	}

	bi.Mutex.Lock()
	bi.listener = ln
	bi.Online = true
	bi.Mutex.Unlock()

	if err := bi.hub.RegisterListener(ln, bi.acceptConn); err != nil {
		_ = ln.Close()
		return err
	}
	return nil
}

func (bi *BackboneInterface) Stop() error {
	bi.Mutex.Lock()
	bi.Online = false
	if bi.listener != nil {
		_ = bi.listener.Close()
		bi.listener = nil
	}
	bi.Mutex.Unlock()

	bi.spawnMu.Lock()
	spawned := append([]*BackboneClientInterface(nil), bi.spawned...)
	bi.spawned = nil
	bi.spawnMu.Unlock()

	for _, c := range spawned {
		_ = c.Stop()
	}

	bi.stopOnce.Do(func() {
		close(bi.done)
	})
	return nil
}

func (bi *BackboneInterface) acceptConn(conn net.Conn) {
	select {
	case <-bi.done:
		_ = conn.Close()
		return
	default:
	}

	remoteIP := peerIP(conn)
	if bi.isFastFlappingBlocked(remoteIP) {
		debug.Log(debug.DebugVerbose, "Ignoring incoming connection from fast-flapping IP", "ip", remoteIP)
		_ = conn.Close()
		return
	}

	// Same admission control as every other listener: without it a backbone
	// accept binds a hub stream and a ~2 MiB decoder budget per socket.
	d, release := protect.AdmitConn(bi.Name)
	if !d.Allow {
		_ = conn.Close()
		return
	}

	client := newSpawnedBackboneClient(bi, conn)
	bi.spawnMu.Lock()
	select {
	case <-bi.done:
		bi.spawnMu.Unlock()
		release()
		_ = conn.Close()
		return
	default:
	}
	if len(bi.spawned) >= bi.clientLimit {
		bi.spawnMu.Unlock()
		release()
		debug.Log(debug.DebugVerbose, "Ignoring incoming connection over client limit",
			"iface", bi.Name, "limit", bi.clientLimit)
		_ = conn.Close()
		return
	}
	if bi.isFastFlappingBlocked(remoteIP) {
		bi.spawnMu.Unlock()
		release()
		debug.Log(debug.DebugVerbose, "Ignoring incoming connection from fast-flapping IP", "ip", remoteIP)
		_ = conn.Close()
		return
	}
	client.admitRelease = release
	bi.spawned = append(bi.spawned, client)
	cb := bi.callback
	hook := bi.spawnHook
	bi.spawnMu.Unlock()

	if cb != nil {
		client.SetPacketCallback(cb)
	}
	if hook != nil {
		hook(client)
	}
	if err := client.attachStream(); err != nil {
		debug.Log(debug.DebugError, "backbone spawn attach failed", "error", err)
		if client.admitRelease != nil {
			client.admitRelease()
			client.admitRelease = nil
		}
		// No stream was registered so onClose never runs: drop the client
		// from spawned here or the slot leaks.
		bi.removeSpawned(client)
		_ = client.Stop()
	}
}

func peerIP(conn net.Conn) string {
	if conn == nil || conn.RemoteAddr() == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return conn.RemoteAddr().String()
	}
	return host
}

func (bi *BackboneInterface) isFastFlappingBlocked(remoteIP string) bool {
	if remoteIP == "" {
		return false
	}
	if _, ok := permanentlyBlockedIPs.Load(remoteIP); ok {
		return true
	}
	if !bi.blockFastFlapping {
		return false
	}
	now := time.Now()
	bi.fastFlapMu.Lock()
	defer bi.fastFlapMu.Unlock()
	bi.expireFastFlapsLocked(now)
	ffe, ok := bi.fastFlapping[remoteIP]
	if !ok {
		return false
	}
	return ffe.flaps > bi.fastFlapGrace
}

// BlockedIPCount returns how many remote IPs are currently blocked for flapping.
func (bi *BackboneInterface) BlockedIPCount() int {
	count := len(PermanentlyBlockedIPs())
	if !bi.blockFastFlapping {
		return count
	}
	now := time.Now()
	bi.fastFlapMu.Lock()
	defer bi.fastFlapMu.Unlock()
	bi.expireFastFlapsLocked(now)
	for ip, ffe := range bi.fastFlapping {
		if ffe.flaps > bi.fastFlapGrace {
			if _, ok := permanentlyBlockedIPs.Load(ip); !ok {
				count++
			}
		}
	}
	return count
}

// BlockedIPs returns remote IPs currently blocked for fast-flapping.
// Unlike Python's blocked_ip_list (which returns every tracked flap entry),
// Go only exports IPs that have exceeded the grace threshold.
func (bi *BackboneInterface) BlockedIPs() []string {
	out := PermanentlyBlockedIPs()
	if !bi.blockFastFlapping {
		return out
	}
	now := time.Now()
	bi.fastFlapMu.Lock()
	defer bi.fastFlapMu.Unlock()
	bi.expireFastFlapsLocked(now)
	seen := make(map[string]bool, len(out))
	for _, ip := range out {
		seen[ip] = true
	}
	for ip, ffe := range bi.fastFlapping {
		if ffe.flaps > bi.fastFlapGrace && !seen[ip] {
			out = append(out, ip)
		}
	}
	sort.Strings(out)
	return out
}

func (bi *BackboneInterface) expireFastFlapsLocked(now time.Time) {
	for ip, ffe := range bi.fastFlapping {
		if now.Sub(ffe.lastFlap) > bi.fastFlapExpiry {
			delete(bi.fastFlapping, ip)
			debug.Log(debug.DebugVerbose, "Fast-flapping block expired", "ip", ip)
		}
	}
}

func (bi *BackboneInterface) recordFastFlap(remoteIP string, connectedFor time.Duration) {
	if !bi.blockFastFlapping || remoteIP == "" {
		return
	}
	if connectedFor >= bi.fastFlapThreshold {
		return
	}
	now := time.Now()
	bi.fastFlapMu.Lock()
	defer bi.fastFlapMu.Unlock()
	ffe := bi.fastFlapping[remoteIP]
	if ffe == nil {
		ffe = &fastFlapEntry{started: now}
		bi.fastFlapping[remoteIP] = ffe
	}
	ffe.lastFlap = now
	ffe.flaps++
	if ffe.flaps > bi.fastFlapGrace {
		debug.Log(debug.DebugError, "Ignoring further connections due to fast-flapping",
			"ip", remoteIP, "flaps", ffe.flaps, "connected_for", connectedFor)
	} else {
		debug.Log(debug.DebugVerbose, "Backbone client fast flapping",
			"ip", remoteIP, "flaps", ffe.flaps, "connected_for", connectedFor)
	}
}

func (bi *BackboneInterface) removeSpawned(client *BackboneClientInterface) {
	bi.spawnMu.Lock()
	defer bi.spawnMu.Unlock()
	for i, c := range bi.spawned {
		if c == client {
			bi.spawned = append(bi.spawned[:i], bi.spawned[i+1:]...)
			return
		}
	}
}

func (bi *BackboneInterface) SetPacketCallback(cb common.PacketCallback) {
	bi.Mutex.Lock()
	bi.callback = cb
	bi.packetCallback = cb
	bi.Mutex.Unlock()
	bi.spawnMu.Lock()
	for _, c := range bi.spawned {
		c.SetPacketCallback(cb)
	}
	bi.spawnMu.Unlock()
}

// SpawnedInterfaces returns the currently connected spawned clients,
// matching Python BackboneInterface.spawned_interfaces for detach walks.
func (bi *BackboneInterface) SpawnedInterfaces() []Interface {
	bi.spawnMu.Lock()
	defer bi.spawnMu.Unlock()
	out := make([]Interface, 0, len(bi.spawned))
	for _, c := range bi.spawned {
		out = append(out, c)
	}
	return out
}

func (bi *BackboneInterface) ProcessOutgoing([]byte) error {
	return nil
}

func (bi *BackboneInterface) Send(data []byte, address string) error {
	if err := common.RejectReceiveOnly(bi); err != nil {
		return err
	}
	bi.spawnMu.Lock()
	spawned := append([]*BackboneClientInterface(nil), bi.spawned...)
	bi.spawnMu.Unlock()
	for _, c := range spawned {
		if err := c.Send(data, address); err != nil {
			debug.Log(debug.DebugVerbose, "backbone fan-out send error", "client", c.Name, "error", err)
		}
	}
	return nil
}

func (bi *BackboneInterface) GetConn() net.Conn { return nil }

func (bi *BackboneInterface) Clients() int {
	bi.spawnMu.Lock()
	defer bi.spawnMu.Unlock()
	return len(bi.spawned)
}
