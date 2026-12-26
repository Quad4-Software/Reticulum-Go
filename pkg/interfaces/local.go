// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package interfaces

import (
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/backbone"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/protect"
)

const localReconnectWait = 8 * time.Second

// LocalSpawnHook is invoked when the shared-instance server accepts a client.
type LocalSpawnHook func(client *LocalClientInterface)

// LocalServerInterface listens for local shared-instance clients over TCP or
// Unix domain sockets with HDLC framing.
type LocalServerInterface struct {
	BaseInterface
	listener    net.Listener
	bindPort    int
	socketPath  string
	useUnix     bool
	hub         *backbone.Hub
	clients     atomic.Int32 // cumulative accepted count, used for unique client names
	liveClients atomic.Int32
	spawnHook   LocalSpawnHook
	done        chan struct{}
	stopOnce    sync.Once
	listenerGen atomic.Uint64
}

// NewLocalServerInterface binds a shared-instance listener on 127.0.0.1:port
// or on an abstract Unix socket @rns/<name> when useUnix is true.
func NewLocalServerInterface(port int, socketPath string, useUnix bool, spawn LocalSpawnHook, hub *backbone.Hub) (*LocalServerInterface, error) {
	if spawn == nil {
		return nil, fmt.Errorf("local server requires spawn hook")
	}
	if hub == nil {
		hub = backbone.Get()
	}
	ls := &LocalServerInterface{
		BaseInterface: NewBaseInterface("Reticulum", common.IFTypeUnix, true),
		bindPort:      port,
		socketPath:    socketPath,
		useUnix:       useUnix,
		hub:           hub,
		spawnHook:     spawn,
		done:          make(chan struct{}),
	}
	ls.Name = "Reticulum"
	ls.In = true
	ls.Out = true
	ls.Bitrate = 1_000_000_000
	ls.MTU = 262144
	ls.Online = false
	return ls, nil
}

func (ls *LocalServerInterface) String() string {
	if ls.useUnix {
		return fmt.Sprintf("Shared Instance[@rns/%s]", ls.socketPath)
	}
	return fmt.Sprintf("Shared Instance[%d]", ls.bindPort)
}

func (ls *LocalServerInterface) Start() error {
	ls.Mutex.Lock()
	if ls.listener != nil {
		ls.Mutex.Unlock()
		return nil
	}
	select {
	case <-ls.done:
		ls.done = make(chan struct{})
		ls.stopOnce = sync.Once{}
	default:
	}
	ls.Mutex.Unlock()

	var (
		ln  net.Listener
		err error
	)
	if ls.useUnix {
		name := ls.socketPath
		if name == "" {
			name = "default"
		}
		ln, err = net.Listen("unix", "@"+"rns/"+name)
	} else {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ls.bindPort)))
	}
	if err != nil {
		return err
	}

	ls.Mutex.Lock()
	ls.listener = ln
	ls.Online = true
	gen := ls.listenerGen.Add(1)
	done := ls.done
	ls.Mutex.Unlock()

	if ls.hub != nil {
		return ls.hub.RegisterListener(ln, ls.handleConnection)
	}
	go ls.acceptLoop(ln, done, gen)
	return nil
}

func (ls *LocalServerInterface) Stop() error {
	ls.Mutex.Lock()
	ls.Online = false
	if ls.listener != nil {
		_ = ls.listener.Close()
		ls.listener = nil
	}
	ls.Mutex.Unlock()
	ls.stopOnce.Do(func() {
		close(ls.done)
	})
	return nil
}

// acceptLoop is bound to the listener, done channel, and generation captured
// at Start. Re-reading the fields on a restart would let a stale loop adopt
// the new listener alongside the fresh acceptor.
func (ls *LocalServerInterface) acceptLoop(ln net.Listener, done <-chan struct{}, gen uint64) {
	for {
		select {
		case <-done:
			return
		default:
		}
		if ls.listenerGen.Load() != gen {
			return
		}
		conn, err := ln.Accept()
		if err != nil {
			ls.Mutex.RLock()
			online := ls.Online
			ls.Mutex.RUnlock()
			if !online || ls.listenerGen.Load() != gen {
				return
			}
			debug.Log(debug.DebugError, "Local shared instance accept error", "error", err)
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		d, release := protect.AdmitConn(ls.Name)
		if !d.Allow {
			_ = conn.Close()
			continue
		}
		// The admission slot must outlive the connection: releasing here
		// would report capacity while the client is still connected.
		ls.handleConnection(&releaseConn{Conn: conn, release: release})
	}
}

func localSpawnedClientName(conn net.Conn, ls *LocalServerInterface, idx int) string {
	if tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return strconv.Itoa(tcpAddr.Port)
	}
	if ls != nil && ls.useUnix {
		path := ls.socketPath
		if path == "" {
			path = "default"
		}
		return fmt.Sprintf("%d@rns/%s", idx, path)
	}
	if conn.RemoteAddr() != nil {
		if addr := conn.RemoteAddr().String(); addr != "" {
			return addr
		}
	}
	if ls != nil {
		return fmt.Sprintf("client-%d", idx)
	}
	return "client"
}

func (ls *LocalServerInterface) handleConnection(conn net.Conn) {
	// Allocate the client index atomically: reading clients.Load() for the
	// name and adding later races with concurrent accepts and produces
	// duplicate names.
	idx := int(ls.clients.Add(1) - 1)
	name := localSpawnedClientName(conn, ls, idx)
	ls.liveClients.Add(1)
	client := newLocalClientFromConn(name, conn, ls, true)
	client.Out = ls.Out
	client.In = ls.In
	client.Bitrate = ls.Bitrate
	client.MTU = ls.MTU
	ls.spawnHook(client)
	if ls.hub != nil {
		_ = client.attachToHub(ls.hub)
		return
	}
	go client.readLoop()
}

func (ls *LocalServerInterface) ProcessOutgoing([]byte) error {
	return nil
}

func (ls *LocalServerInterface) Send(data []byte, address string) error {
	if err := common.RejectReceiveOnly(ls); err != nil {
		return err
	}
	return ls.ProcessOutgoing(data)
}

func (ls *LocalServerInterface) GetConn() net.Conn { return nil }

func (ls *LocalServerInterface) SendPathRequest([]byte) error { return nil }

func (ls *LocalServerInterface) SendLinkPacket([]byte, []byte, time.Time) error { return nil }

func (ls *LocalServerInterface) GetBandwidthAvailable() bool { return true }

// LocalClientInterface connects to a local shared Reticulum instance.
type LocalClientInterface struct {
	BaseInterface
	conn            net.Conn
	stream          *backbone.Stream
	parent          *LocalServerInterface
	sharedInitiator bool
	reconnecting    bool
	liveReleased    atomic.Bool
	done            chan struct{}
	stopOnce        sync.Once
	readerActive    atomic.Bool
	targetPort      int
	socketPath      string
	useUnix         bool
	hub             *backbone.Hub
	onDisconnect    func()
	onReconnect     func()
	txMu            sync.Mutex
	txFrame         []byte
	readBuf         []byte
}

// NewLocalClientInterface dials the shared instance on localhost.
func NewLocalClientInterface(port int, socketPath string, useUnix bool, hub *backbone.Hub) (*LocalClientInterface, error) {
	lc := &LocalClientInterface{
		BaseInterface:   NewBaseInterface("Local shared instance", common.IFTypeUnix, true),
		targetPort:      port,
		socketPath:      socketPath,
		useUnix:         useUnix,
		hub:             hub,
		sharedInitiator: true,
		done:            make(chan struct{}),
		txFrame:         make([]byte, 0, 512),
		readBuf:         nil,
	}
	lc.In = true
	lc.Out = true
	lc.Bitrate = 1_000_000_000
	lc.MTU = 262144
	lc.readBuf = make([]byte, lc.MTU)
	return lc, nil
}

func newLocalClientFromConn(name string, conn net.Conn, parent *LocalServerInterface, spawned bool) *LocalClientInterface {
	lc := &LocalClientInterface{
		BaseInterface: NewBaseInterface(name, common.IFTypeUnix, true),
		conn:          conn,
		parent:        parent,
		done:          make(chan struct{}),
		txFrame:       make([]byte, 0, 512),
	}
	lc.In = true
	lc.Out = true
	lc.Bitrate = 1_000_000_000
	lc.MTU = 262144
	lc.readBuf = make([]byte, lc.MTU)
	lc.Online = true
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	if spawned {
		lc.sharedInitiator = false
	}
	return lc
}

func (lc *LocalClientInterface) IsSharedInstanceClient() bool {
	return lc.sharedInitiator
}

// IsLocalClientInterface reports whether this interface is a local client
// SpawnedParent returns the owning LocalServerInterface for counter
// propagation (Python parent_interface). Nil for outbound clients.
func (lc *LocalClientInterface) SpawnedParent() common.NetworkInterface {
	if lc.parent != nil && !lc.sharedInitiator {
		return lc.parent
	}
	return nil
}

// spawned by a shared-instance server (i.e. it has a parent server).
func (lc *LocalClientInterface) IsLocalClientInterface() bool {
	return lc.parent != nil
}

func (lc *LocalClientInterface) ShouldIngressLimitPR() bool { return false }

func (lc *LocalClientInterface) String() string {
	if lc.useUnix || lc.parent != nil {
		path := lc.socketPath
		if path == "" {
			path = "default"
		}
		return fmt.Sprintf("LocalInterface[@rns/%s]", path)
	}
	return fmt.Sprintf("LocalInterface[%d]", lc.targetPort)
}

func (lc *LocalClientInterface) Start() error {
	lc.Mutex.Lock()
	select {
	case <-lc.done:
		lc.done = make(chan struct{})
		lc.stopOnce = sync.Once{}
	default:
	}
	lc.Mutex.Unlock()
	if lc.conn != nil {
		if lc.hub != nil {
			return lc.attachToHub(lc.hub)
		}
		if lc.readerActive.CompareAndSwap(false, true) {
			go lc.readLoop()
		}
		return nil
	}
	if err := lc.connect(); err != nil {
		return err
	}
	if lc.hub != nil {
		return lc.attachToHub(lc.hub)
	}
	if lc.readerActive.CompareAndSwap(false, true) {
		go lc.readLoop()
	}
	return nil
}

func (lc *LocalClientInterface) attachToHub(hub *backbone.Hub) error {
	conn := lc.conn
	if conn == nil {
		return fmt.Errorf("local client has no connection")
	}
	onFrame := func(frame []byte) {
		lc.ProcessIncoming(frame)
	}
	onClose := func() {
		lc.handleDisconnect()
	}
	stream, err := hub.RegisterStream(conn, lc.MTU, onFrame, onClose)
	if err != nil {
		return err
	}
	lc.stream = stream
	return nil
}

func (lc *LocalClientInterface) connect() error {
	var (
		conn net.Conn
		err  error
	)
	if lc.useUnix {
		name := lc.socketPath
		if name == "" {
			name = "default"
		}
		conn, err = net.Dial("unix", "@"+"rns/"+name)
	} else {
		conn, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(lc.targetPort)))
	}
	if err != nil {
		return err
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	lc.Mutex.Lock()
	lc.conn = conn
	lc.Online = true
	lc.Mutex.Unlock()
	return nil
}

func (lc *LocalClientInterface) Stop() error {
	lc.Mutex.Lock()
	lc.Enabled = false
	lc.Online = false
	stream := lc.stream
	lc.stream = nil
	if lc.conn != nil {
		_ = lc.conn.Close()
		lc.conn = nil
	}
	lc.Mutex.Unlock()
	if stream != nil {
		stream.Close()
	}
	lc.stopOnce.Do(func() {
		close(lc.done)
	})
	return nil
}

func (lc *LocalClientInterface) ProcessOutgoing(data []byte) error {
	lc.Mutex.RLock()
	conn := lc.conn
	stream := lc.stream
	online := lc.Online
	lc.Mutex.RUnlock()
	if !online || conn == nil {
		return fmt.Errorf("local interface offline")
	}
	if stream != nil {
		stream.QueueSend(data)
		return nil
	}
	// The scratch frame is shared across sends, and HDLC frames must not
	// interleave on the connection either. Serialize only this non-hub path;
	// hub streams already queue writes themselves.
	lc.txMu.Lock()
	frame := appendFrameHDLC(lc.txFrame[:0], data)
	lc.txFrame = frame
	_, err := conn.Write(frame)
	lc.txMu.Unlock()
	return err
}

func (lc *LocalClientInterface) Send(data []byte, address string) error {
	if err := common.RejectReceiveOnly(lc); err != nil {
		return err
	}
	masked, err := common.ApplyIFACOutbound(lc, data)
	if err != nil {
		return err
	}
	if err := lc.ProcessOutgoing(masked); err != nil {
		return err
	}
	lc.updateBandwidthStats(uint64(len(masked)))
	return nil
}

func (lc *LocalClientInterface) readLoop() {
	defer lc.readerActive.Store(false)
	lc.runHDLCLoop(func(frame []byte) {
		lc.ProcessIncoming(frame)
	})
}

func (lc *LocalClientInterface) runHDLCLoop(onFrame func([]byte)) {
	decoder := newHDLCStreamDecoder(lc.MTU, onFrame)
	n := streamReadSize(lc.MTU)
	if cap(lc.readBuf) < n {
		lc.readBuf = make([]byte, n)
	}
	buffer := lc.readBuf[:n]

	for {
		lc.Mutex.RLock()
		conn := lc.conn
		done := lc.done
		lc.Mutex.RUnlock()
		if conn == nil {
			return
		}
		select {
		case <-done:
			return
		default:
		}
		n, err := conn.Read(buffer)
		if n == 0 {
			if err != nil {
				lc.handleDisconnect()
				return
			}
			if !pauseZeroRead(done) {
				return
			}
			continue
		}
		decoder.feed(buffer[:n])
		if err != nil {
			lc.handleDisconnect()
			return
		}
	}
}

func (lc *LocalClientInterface) handleDisconnect() {
	lc.Mutex.Lock()
	lc.Online = false
	if lc.conn != nil {
		_ = lc.conn.Close()
		lc.conn = nil
	}
	spawned := lc.parent != nil && !lc.sharedInitiator
	lc.Mutex.Unlock()
	if spawned {
		if lc.liveReleased.CompareAndSwap(false, true) {
			lc.parent.liveClients.Add(-1)
		}
		if lc.onDisconnect != nil {
			lc.onDisconnect()
		}
		return
	}
	if lc.sharedInitiator && lc.Enabled && !lc.Detached {
		if lc.onDisconnect != nil {
			lc.onDisconnect()
		}
		go lc.reconnect()
	}
}

func (lc *LocalClientInterface) reconnect() {
	if lc.reconnecting {
		return
	}
	lc.reconnecting = true
	defer func() { lc.reconnecting = false }()
	for lc.Enabled && !lc.Detached {
		time.Sleep(localReconnectWait)
		if err := lc.connect(); err != nil {
			debug.Log(debug.DebugTrace, "Local shared instance reconnect failed", "error", err)
			continue
		}
		debug.Log(debug.DebugInfo, "Reconnected to local shared instance")
		if lc.onReconnect != nil {
			lc.onReconnect()
		}
		if lc.hub != nil {
			if err := lc.attachToHub(lc.hub); err != nil {
				debug.Log(debug.DebugError, "local reconnect hub attach failed", "error", err)
				continue
			}
			return
		}
		if lc.readerActive.CompareAndSwap(false, true) {
			lc.readLoop()
			lc.readerActive.Store(false)
		}
		return
	}
}

func (lc *LocalClientInterface) GetConn() net.Conn {
	lc.Mutex.RLock()
	defer lc.Mutex.RUnlock()
	return lc.conn
}

func (lc *LocalClientInterface) SendPathRequest([]byte) error { return nil }

func (lc *LocalClientInterface) SendLinkPacket([]byte, []byte, time.Time) error { return nil }

func (lc *LocalClientInterface) GetBandwidthAvailable() bool {
	lc.Mutex.RLock()
	defer lc.Mutex.RUnlock()
	return lc.Online && lc.conn != nil
}

func (lc *LocalClientInterface) SetDisconnectHooks(onDisconnect, onReconnect func()) {
	lc.onDisconnect = onDisconnect
	lc.onReconnect = onReconnect
}

func (lc *LocalClientInterface) ParentClients() *atomic.Int32 {
	if lc.parent == nil {
		return nil
	}
	return &lc.parent.liveClients
}

// Clients reports the number of currently connected spawned clients.
func (ls *LocalServerInterface) Clients() int {
	if ls == nil {
		return 0
	}
	return int(ls.liveClients.Load())
}

// releaseConn returns the admission slot when the connection closes, so
// protect accounting tracks live clients rather than accept attempts.
type releaseConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *releaseConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
