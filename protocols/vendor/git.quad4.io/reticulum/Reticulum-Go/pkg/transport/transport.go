// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/internal/sqlitestore"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/announce"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/blackhole"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/destination"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/health"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/pathfinder"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/protect"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/rate"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/stamps"
)

var (
	transportInstance *Transport
	transportMutex    sync.Mutex
)

type PathInfo struct {
	NextHop     []byte
	Interface   string
	Hops        uint8
	LastUpdated time.Time
}

type hash16 struct {
	bytes [packet.TruncatedHashLength]byte
	n     int
}

type destinationPacketReceiver interface {
	// Receive decrypts and delivers. Returns false when decrypt or delivery fails
	// so callers must not send opportunistic proofs for undelivered packets.
	Receive(pkt *packet.Packet, iface common.NetworkInterface) bool
}

type destinationLinkRequestHandler interface {
	HandleIncomingLinkRequest(pkt any, transport any, networkIface common.NetworkInterface) error
}

type registeredDestination struct {
	raw                any
	dest               *destination.Destination
	packetReceiver     destinationPacketReceiver
	linkRequestHandler destinationLinkRequestHandler
}

func hash16FromSlice(b []byte) hash16 {
	var k hash16
	if len(b) > len(k.bytes) {
		b = b[:len(k.bytes)]
	}
	copy(k.bytes[:], b)
	k.n = len(b)
	return k
}

func destKey(h []byte) hash16 {
	return hash16FromSlice(h)
}

// packetCopyPoolMaxCap is the largest buffer returned to the HandlePacket copy pool.
const packetCopyPoolMaxCap = 8192

var packetCopyPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 1500)
		return &b
	},
}

// packetCopy holds a pooled slice header pointer so put never stores a stack address.
type packetCopy struct {
	buf []byte
	bp  *[]byte
}

func getPacketCopy(n int) packetCopy {
	if n <= 0 {
		return packetCopy{}
	}
	if n > packetCopyPoolMaxCap {
		return packetCopy{buf: make([]byte, n)}
	}
	bp := packetCopyPool.Get().(*[]byte)
	buf := *bp
	if cap(buf) < n {
		buf = make([]byte, n)
		*bp = buf[:0]
	} else {
		buf = buf[:n]
	}
	return packetCopy{buf: buf, bp: bp}
}

func putPacketCopy(pc packetCopy) {
	if pc.bp == nil {
		return
	}
	if cap(pc.buf) == 0 || cap(pc.buf) > packetCopyPoolMaxCap {
		b := make([]byte, 0, 1500)
		*pc.bp = b
		packetCopyPool.Put(pc.bp)
		return
	}
	*pc.bp = pc.buf[:0]
	packetCopyPool.Put(pc.bp)
}

// inboundPacketPool recycles parsed packet.Packet structs. Each inbound
// packet allocates a ~300-byte struct. Under load that dominates GC pressure.
// The struct carries no retained state after dispatch: all wire fields alias
// the pooled pc.buf, and no consumer stores the Packet itself.
var inboundPacketPool = sync.Pool{
	New: func() any { return &packet.Packet{} },
}

func getInboundPacket() *packet.Packet {
	return inboundPacketPool.Get().(*packet.Packet)
}

// putInboundPacket resets and recycles a packet. Call only when the packet is
// no longer referenced: after a preprocess drop or once runPacketJob's
// dispatch has returned.
func putInboundPacket(p *packet.Packet) {
	if p == nil {
		return
	}
	*p = packet.Packet{}
	inboundPacketPool.Put(p)
}

type pendingDiscoveryPR struct {
	destHash []byte
	tag      []byte
	ext      []byte
	exclude  common.NetworkInterface
}

type Transport struct {
	mutex      sync.RWMutex
	config     *common.ReticulumConfig
	interfaces map[string]common.NetworkInterface
	ifaceSnap  []registeredIface
	links      map[hash16]LinkInterface
	// linkPathKeys marks path-table rows installed by registerLinkPath so
	// UnregisterLink can remove them without touching a real path that
	// happens to collide on the same 16-byte key.
	linkPathKeys       map[hash16]struct{}
	incomingHandshakes int
	destinations       map[hash16]registeredDestination
	// unusedPathLinger* and pathPool* snapshot the matching package knobs
	// at construction so maintenance goroutines never read mutable globals.
	unusedPathLinger      time.Duration
	unusedPathLingerLeaf  time.Duration
	pathSlowBitrate       int64
	pathSlowLingerFactor  int
	pathPoolUnusedMax     int
	pathPoolUnusedMin     int
	pathPoolUsedTarget    int
	announceRate          *rate.Limiter
	seenAnnounces         map[[32]byte]time.Time
	packetQ               chan packetJob
	handlerN              int
	handlerCap            int
	handlerLive           atomic.Int32
	handlerClosed         atomic.Bool
	handlerOnce           sync.Once
	handlerWG             sync.WaitGroup
	growMu                sync.Mutex
	pendingAnnounceJobs   []delayedAnnounceJob
	pendingAnnounceMu     sync.Mutex
	announceFwdKick       chan struct{}
	pathfinder            *pathfinder.PathFinder
	announceHandlers      []announce.Handler
	destFilters           *destinationFilters
	filterRequiredOnly    bool
	filterHopLimiter      int
	announceHandlerSnap   []announce.Handler
	paths                 map[[PathMapKeySize]byte]*common.Path
	receipts              []*packet.PacketReceipt
	receiptsByHash        map[[32]byte]*packet.PacketReceipt
	receiptsMutex         sync.RWMutex
	pathStates            map[[PathMapKeySize]byte]byte
	discoveryPathRequests map[hash16]*DiscoveryPathRequest
	discoveryPRTags       map[[32]byte]bool
	announceTable         map[hash16]*PathAnnounceEntry
	heldAnnounces         map[hash16]*PathAnnounceEntry
	announcePacketCache   map[hash16]*cachedAnnounce
	announceCacheDB       *sqlitestore.AnnounceCache
	pendingLocalPathReqs  map[hash16]common.NetworkInterface
	// backupPaths and pendingAltAnnounces retain bounded alternate-path
	// state for failover. See path_failover.go.
	backupPaths         map[[PathMapKeySize]byte][]backupPath
	pendingAltAnnounces map[[PathMapKeySize]byte][]pendingAltAnnounce
	// pathsPeak, seenAnnouncesPeak and announceCachePeak are the high-water
	// marks feeding shrinkSparseMap: Go maps keep bucket memory after
	// deletes, so a table that peaked large is rebuilt once it drops below
	// half its peak.
	pathsPeak         int
	seenAnnouncesPeak int
	announceCachePeak int

	// pathPoolLastChecked gates the RNS 1.6.0 unused-path pool cull
	// (Python pool_size_last_checked). Guarded by t.mutex.
	pathPoolLastChecked time.Time
	transportIdentity   *identity.Identity
	// transportIDCache is the truncated hash of transportIdentity, kept so
	// relay hot paths can compare TransportID without rehashing every packet.
	transportIDCache []byte
	// rateTableSeed holds the announce rate table loaded from storage until
	// interfaces register their egress controls (RNS 1.6.1).
	rateTableSeed map[[16]byte]rateTableEntry

	// rpcIdentity is the persisted transport identity used for shared-instance
	// RPC auth when an ephemeral wire identity is active.
	rpcIdentity              *identity.Identity
	identityLoadErr          error
	networkIdentity          *identity.Identity
	networkDestination       *destination.Destination
	networkInstanceDest      *destination.Destination
	pathRequestDest          any
	blackholeTable           *blackhole.Table
	localHopsDelta           int
	probeDestination         *destination.Destination
	remoteManagementDest     *destination.Destination
	blackholeDest            *destination.Destination
	mgmtDestinations         []*destination.Destination
	lastMgmtAnnounce         time.Time
	linkTable                *linkRelayTable
	reverseTable             *reverseTable
	packetHashes             *packetHashList
	lastPathRequest          map[[PathMapKeySize]byte]time.Time
	lastPathRequestWarn      map[[PathMapKeySize]byte]time.Time
	pendingOutboundEstablish map[[PathMapKeySize]byte]struct{}
	establishBusyWarn        map[[PathMapKeySize]byte]time.Time
	ifaceStates              *ifaceStateTable
	pendingDiscoveryPRs      []pendingDiscoveryPR
	pendingDiscoveryPRMu     sync.Mutex
	discoveryDraining        atomic.Bool
	pathPersistMemory        atomic.Bool
	pathPersistDisabled      atomic.Bool
	pathPersistDir           string
	pathPersistDirty         atomic.Bool
	pathPersistGen           atomic.Uint64
	pathPersistSaving        sync.Mutex
	pathPersistLast          atomic.Int64
	announceCacheLastFlush   time.Time
	announceCacheLastClean   time.Time
	pendingPathEntries       []pendingPathEntry
	done                     chan struct{}
	stopOnce                 sync.Once
	startTime                time.Time
	ppsMu                    sync.Mutex
	ppsSampleAt              time.Time
	ppsLastRxPackets         uint64
	ppsLastTxPackets         uint64
	rxPPS                    float64
	txPPS                    float64
	destinationsLastCleaned  atomic.Int64
	knownDestCleaning        atomic.Bool

	// RNS 1.6.1 transport-wide filtered/link traffic counters.
	linkRxB           atomic.Uint64
	linkTxB           atomic.Uint64
	filteredRxB       atomic.Uint64
	filteredTxB       atomic.Uint64
	filteredARXC      atomic.Uint64
	ppsLastLinkRx     uint64
	ppsLastLinkTx     uint64
	ppsLastFilteredRx uint64
	ppsLastFilteredTx uint64

	rebalanceMu     sync.Mutex
	rebalanceByDest map[[PathMapKeySize]byte]*rebalanceEntry
	ifacePenalties  map[string]*ifacePenalty

	tunnelMu           sync.Mutex
	tunnels            map[[32]byte]*tunnelEntry
	tunnelSynthOutHash []byte

	inboundQueues       *inboundQueues
	linkLanes           []chan packetJob
	announceLanes       []chan packetJob
	inboundWG           sync.WaitGroup
	inboundQueueSizes   [inboundQueueCount]int
	pathRequestDestHash []byte
	prStamps            prStampCache
	prStampMu           sync.Mutex
	prStampJobs         chan prStampJob
	prStampPending      map[string]struct{}
	// PRRxCount/PRTxCount count accepted inbound and emitted outbound path
	// requests for later RPC/stats exposure (RNS 1.6.0 prxpkts/prtxpkts).
	PRRxCount atomic.Uint64
	PRTxCount atomic.Uint64

	// ifacRelayDrops counts relay and origination decisions refused by
	// ifac_policy or ifac_only. It is not exported on the Python stats map.
	ifacRelayDrops atomic.Uint64
}

// SetBlackholeTable sets the blackhole table. handleAnnouncePacket drops
// blackholed identities before path updates or rebroadcast. Path lookups
// consult the same table via RPC helpers.
func (t *Transport) SetBlackholeTable(tab *blackhole.Table) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.blackholeTable = tab
}

// BlackholeTable returns the active table or nil. The table is internally
// synchronized. The returned pointer is safe to use.

func (t *Transport) BlackholeTable() *blackhole.Table {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	return t.blackholeTable
}

type DiscoveryPathRequest struct {
	DestinationHash []byte
	Timeout         time.Time
	RequestingIface common.NetworkInterface
}

type PathAnnounceEntry struct {
	CreatedAt         time.Time
	RetransmitTimeout time.Time
	Retries           int
	ReceivedFrom      common.NetworkInterface
	AnnounceHops      byte
	Packet            *packet.Packet
	LocalRebroadcasts int
	BlockRebroadcasts bool
	AttachedInterface common.NetworkInterface
}

// delayedAnnounceJob carries a pending announce forward as data rather than
// a closure so the hot path allocates once and the packet buffer is pooled.
// pktHash is the received-wire packet hash and dedup the interfaces that
// delivered an identical copy while the forward was pending, matching
// Python announce_table IDX_AT_DEDUP_IFS / Packet.blocked_interfaces.
// retries and localRebroadcasts mirror IDX_AT_RETRIES/IDX_AT_LCL_RBRD: the
// job retransmits while retries <= PathfinderR and is dropped early when
// heard rebroadcasts show propagation already happened.
type delayedAnnounceJob struct {
	due               time.Time
	data              []byte // pooled via announceForwardPool. Released when the job completes
	dest              hash16
	dst               [16]byte
	from              common.NetworkInterface
	pktHash           [32]byte
	dedup             map[string]struct{}
	retries           int
	localRebroadcasts int
}

// announceForwardPool recycles the announce forward-copy buffer. Entries are
// retained only between schedule and execution.
var announceForwardPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 2*common.DefaultMTU)
		return &b
	},
}

// signDataPool recycles the signature-verification scratch buffer used while
// validating announces.
var signDataPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

type Path struct {
	NextHop   []byte
	Interface common.NetworkInterface
	HopCount  byte
}

func NewTransport(cfg *common.ReticulumConfig) *Transport {
	if cfg != nil {
		cfg.ApplyPersistenceEnv()
		cfg.NormalizeInMemoryFlags()
		if cfg.SoftMemoryLimitBytes > 0 {
			common.ApplySoftMemoryLimit(cfg.SoftMemoryLimitBytes)
		} else {
			common.ApplyDefaultSoftMemoryLimit()
		}
		if err := identity.ApplyIdentityBackendFromConfig(cfg.IdentityBackend); err != nil {
			debug.Log(debug.DebugError, "identity_backend unavailable", "backend", cfg.IdentityBackend, "error", err)
		}
	}

	t := &Transport{
		interfaces:               make(map[string]common.NetworkInterface),
		paths:                    make(map[[PathMapKeySize]byte]*common.Path),
		unusedPathLinger:         UnusedPathLinger,
		unusedPathLingerLeaf:     UnusedPathLingerLeaf,
		pathSlowBitrate:          int64(PathSlowBitrate),
		pathSlowLingerFactor:     PathSlowLingerFactor,
		pathPoolUnusedMax:        PathPoolUnusedMax,
		pathPoolUnusedMin:        PathPoolUnusedMin,
		pathPoolUsedTarget:       PathPoolUsedTarget,
		seenAnnounces:            make(map[[32]byte]time.Time),
		announceRate:             rate.NewLimiter(rate.DefaultBurstFreq, AnnounceRateKbps),
		mutex:                    sync.RWMutex{},
		config:                   cfg,
		links:                    make(map[hash16]LinkInterface),
		linkPathKeys:             make(map[hash16]struct{}),
		destinations:             make(map[hash16]registeredDestination),
		pathfinder:               pathfinder.NewPathFinder(),
		receipts:                 make([]*packet.PacketReceipt, 0),
		receiptsByHash:           make(map[[32]byte]*packet.PacketReceipt),
		receiptsMutex:            sync.RWMutex{},
		pathStates:               make(map[[PathMapKeySize]byte]byte),
		discoveryPathRequests:    make(map[hash16]*DiscoveryPathRequest),
		discoveryPRTags:          make(map[[32]byte]bool),
		announceTable:            make(map[hash16]*PathAnnounceEntry),
		heldAnnounces:            make(map[hash16]*PathAnnounceEntry),
		announcePacketCache:      make(map[hash16]*cachedAnnounce),
		destFilters:              newDestinationFilters(),
		pendingLocalPathReqs:     make(map[hash16]common.NetworkInterface),
		backupPaths:              make(map[[PathMapKeySize]byte][]backupPath),
		pendingAltAnnounces:      make(map[[PathMapKeySize]byte][]pendingAltAnnounce),
		linkTable:                newLinkRelayTable(),
		reverseTable:             newReverseTable(reverseEntriesLimit(cfg)),
		packetHashes:             newPacketHashList(effectivePacketHashlistMax(cfg)),
		lastPathRequest:          make(map[[PathMapKeySize]byte]time.Time),
		lastPathRequestWarn:      make(map[[PathMapKeySize]byte]time.Time),
		pendingOutboundEstablish: make(map[[PathMapKeySize]byte]struct{}),
		establishBusyWarn:        make(map[[PathMapKeySize]byte]time.Time),
		ifaceStates:              newIfaceStateTable(),
		pendingDiscoveryPRs:      make([]pendingDiscoveryPR, 0, maxQueuedDiscoveryPRs),
		done:                     make(chan struct{}),
		announceFwdKick:          make(chan struct{}, 1),
		startTime:                time.Now(),
		pathPoolLastChecked:      time.Now(),
		lastMgmtAnnounce:         time.Now().Add(-MgmtAnnounceInterval + MgmtAnnounceFirstDelay),
	}

	if cfg != nil {
		stamps.SetMaxWorkers(cfg.StampsSettings().MaxWorkers)
	}

	inMemory := cfg == nil || cfg.UseInMemoryStorage()
	storagePath := ""
	if !inMemory {
		storagePath = transportStoragePath(cfg)
	}
	// Only touch the protect engine when the operator actually configured
	// dos_protection (or a caller set the field programmatically). A bare
	// NewTransport must not silently downgrade a previously installed
	// engine back to ModeOff.
	if cfg != nil && (cfg.DoSProtectionSet || cfg.DoSProtection != "") {
		protectStore := ""
		if storagePath != "" {
			protectStore = filepath.Join(storagePath, protect.StoreFileName)
		}
		protect.ConfigureFromConfig(cfg.DoSProtection, cfg.SoftMemoryLimitBytes, protectStore, cfg)
	}

	transportIdent, err := identity.LoadOrCreateTransportIdentity(storagePath)
	if err != nil {
		// Kept so InitializePathRequestHandler reports the real cause
		// (for example a failed RNE1 unlock) instead of a bare
		// "not initialized" later.
		t.identityLoadErr = err
	}
	if err == nil {
		t.rpcIdentity = transportIdent
		t.setTransportIdentityLocked(transportIdent)
		if cfg != nil && !cfg.EnableTransport && !cfg.StaticTransportIdentity {
			ephemeral, eerr := identity.New()
			if eerr == nil {
				t.setTransportIdentityLocked(ephemeral)
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose, "Initialized ephemeral transport identity",
						"hash", debug.Hex(ephemeral.Hash()))
				}
			}
		}
		blackhole.SetLocalIdentityHash(t.rpcIdentity.Hash())
	}

	// Always keep a blackhole table. Empty dir means RAM-only persistence.
	bhDir := ""
	if storagePath != "" {
		bhDir = filepath.Join(storagePath, "blackhole")
	}
	if cfg != nil {
		blackhole.SetEnabledSources(cfg.BlackholeSources)
	}
	tab := blackhole.New(bhDir)
	if bhDir != "" {
		_ = tab.LoadAll()
	}
	t.blackholeTable = tab

	identity.SetKnownDestinationsMaxEntries(0)
	if cfg != nil {
		identity.SetKnownDestinationsMaxEntries(cfg.EffectiveMaxInMemoryKnownDestinations())
	}

	go t.startMaintenanceJobs()

	t.ensureRebalanceState()
	t.initLocalHopsDelta()
	t.initPathPersistence(cfg)
	t.loadAnnounceRateTable()
	inMemoryKnown := false
	if cfg != nil {
		inMemoryKnown = cfg.InMemoryKnownDestinations || cfg.ConnectedToSharedInstance || cfg.UseInMemoryStorage()
	} else {
		inMemoryKnown = true
	}
	identity.InitKnownDestinationsPersistence(configPath(cfg), inMemoryKnown)
	if storagePath != "" && !inMemoryKnown {
		t.announceCacheDB = openAnnounceCacheDB(storagePath)
	}

	handlers := common.DefaultMaxPacketHandlers
	handlerCap := handlers
	if cfg != nil {
		handlers = cfg.EffectiveMaxPacketHandlers()
		if !cfg.MaxPacketHandlersSet {
			// Packet handling is crypto-bound. Workers beyond a few times
			// GOMAXPROCS mostly add goroutine and lock-convoy overhead. The
			// queue keeps the full configured depth for burst absorption.
			// An explicit MaxPacketHandlers still lifts the cap.
			handlerCap = min(handlers, max(32, runtime.GOMAXPROCS(0)*8))
		}
	}
	t.handlerN = handlers
	t.handlerCap = handlerCap
	t.packetQ = make(chan packetJob, handlers)

	sizes := inboundQueueSizesFromConfig(cfg)
	t.inboundQueueSizes = sizes
	t.inboundQueues = newInboundQueues(sizes)
	laneCount := linkDataLaneCount()
	laneBuf := sizes[TCData]
	if laneBuf <= 0 {
		laneBuf = defaultInboundDataQueueLen
	}
	t.linkLanes = make([]chan packetJob, laneCount)
	for i := range t.linkLanes {
		t.linkLanes[i] = make(chan packetJob, laneBuf)
	}
	annCount := announceLaneCount()
	annBuf := sizes[TCAnnounce]
	if annBuf <= 0 {
		annBuf = defaultInboundAnnounceQueueLen
	}
	t.announceLanes = make([]chan packetJob, annCount)
	for i := range t.announceLanes {
		t.announceLanes[i] = make(chan packetJob, annBuf)
	}
	t.pathRequestDestHash = pathRequestDestinationHash()
	t.startInboundDrainer()

	return t
}

func transportStoragePath(cfg *common.ReticulumConfig) string {
	if cfg == nil || cfg.UseInMemoryStorage() {
		return ""
	}
	if cfg.ConfigPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.ConfigPath), "storage")
}

// runMaintenanceTick isolates each tick behind a recover so one bad
// interface callback cannot permanently kill the maintenance goroutine.
func (t *Transport) runMaintenanceTick(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			debug.Log(debug.DebugError, "Panic in transport maintenance job. Job skipped",
				"panic", fmt.Sprint(r))
			health.Inc("", health.KindJobPanic)
		}
	}()
	fn()
}

func (t *Transport) startMaintenanceJobs() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	announceTicker := time.NewTicker(announceTableCheckInterval)
	defer announceTicker.Stop()
	// Armed only while a delayed forward or an interface announce queue is
	// pending. An idle node must not wake every announceForwardCheckInterval.
	announceFwd := time.NewTimer(announceForwardCheckInterval)
	if !announceFwd.Stop() {
		select {
		case <-announceFwd.C:
		default:
		}
	}
	defer announceFwd.Stop()
	announceFwdArmed := false
	armAnnounceFwd := func() {
		if announceFwdArmed {
			return
		}
		announceFwd.Reset(announceForwardCheckInterval)
		announceFwdArmed = true
	}
	runAnnounceFwd := func() {
		t.runMaintenanceTick(func() {
			t.processDelayedAnnounceJobs()
			t.processInterfaceAnnounceQueues()
		})
		if t.announceForwardDue() {
			armAnnounceFwd()
		}
	}

	for {
		select {
		case <-ticker.C:
			t.runMaintenanceTick(func() {
				t.cleanupExpiredPaths()
				t.cleanupAnnouncePacketCache()
				t.cleanupExpiredTunnels()
				t.cleanupExpiredDiscoveryRequests()
				t.cleanupExpiredAnnounces()
				t.cleanupExpiredReceipts()
				t.cleanupSeenAnnounces()
				t.persistPathTableIfDirty()
				t.maintainAnnounceCacheDB()
				identity.PersistKnownDestinationsIfDirty()
				t.maybeCleanKnownDestinations()
				if tab := t.BlackholeTable(); tab != nil {
					tab.SweepExpired()
				}
				if t.linkTable != nil {
					expired, _ := t.linkTable.sweep(LinkTimeout)
					for _, e := range expired {
						t.handleUnvalidatedLinkExpiry(e)
					}
				}
				if t.reverseTable != nil {
					t.reverseTable.sweep(ReverseTimeout)
				}
				t.cleanupExpiredPathRequestThrottle()
				t.cleanupAnnounceRateHistory()
				t.releaseHeldAnnounces()
				t.sampleInterfaceTraffic()
				t.maybeAnnounceMgmtDestinations()
				t.maybeTrimMemory()
			})
		case <-announceTicker.C:
			t.runMaintenanceTick(t.processAnnounceTable)
		case <-announceFwd.C:
			announceFwdArmed = false
			runAnnounceFwd()
		case <-t.announceFwdKick:
			if announceFwdArmed {
				// The armed timer will observe the job that raised the kick.
				break
			}
			runAnnounceFwd()
		case <-t.done:
			return
		}
	}
}

func (t *Transport) kickAnnounceForward() {
	if t == nil || t.announceFwdKick == nil {
		return
	}
	select {
	case t.announceFwdKick <- struct{}{}:
	default:
	}
}

func (t *Transport) announceForwardDue() bool {
	if t == nil {
		return false
	}
	t.pendingAnnounceMu.Lock()
	pending := len(t.pendingAnnounceJobs) > 0
	t.pendingAnnounceMu.Unlock()
	if pending {
		return true
	}
	for _, e := range t.snapshotRegisteredInterfaces() {
		q, ok := e.iface.(interfaces.OutgoingAnnounceQueue)
		if ok && q.AnnounceQueueLen() > 0 {
			return true
		}
	}
	return false
}

func (t *Transport) sampleInterfaceTraffic() {
	for _, e := range t.snapshotRegisteredInterfaces() {
		if e.iface == nil {
			continue
		}
		if sampler, ok := e.iface.(interface{ SampleTraffic() }); ok {
			sampler.SampleTraffic()
		}
	}
}

func (t *Transport) maybeCleanKnownDestinations() {
	last := t.destinationsLastCleaned.Load()
	now := time.Now().UnixNano()
	if last != 0 && time.Duration(now-last) < KnownDestinationsInterval {
		return
	}
	if !t.knownDestCleaning.CompareAndSwap(false, true) {
		return
	}
	if !t.destinationsLastCleaned.CompareAndSwap(last, now) {
		t.knownDestCleaning.Store(false)
		return
	}
	go func() {
		defer func() {
			t.destinationsLastCleaned.Store(time.Now().UnixNano())
			t.knownDestCleaning.Store(false)
		}()
		identity.CleanKnownDestinations(t.HasPath)
		identity.PersistKnownDestinationsIfDirty()
	}()
}

func (t *Transport) cleanupSeenAnnounces() {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	now := time.Now()
	cutoff := now.Add(-SeenAnnounceTTL)
	for k, v := range t.seenAnnounces {
		if v.Before(cutoff) {
			delete(t.seenAnnounces, k)
		}
	}
	t.evictSeenAnnouncesUnlocked(now)
	t.seenAnnounces = shrinkSparseMap(t.seenAnnounces, &t.seenAnnouncesPeak)
}

func (t *Transport) rememberSeenAnnounceUnlocked(h [32]byte, now time.Time) {
	t.seenAnnounces[h] = now
	t.evictSeenAnnouncesUnlocked(now)
}

func (t *Transport) evictSeenAnnouncesUnlocked(now time.Time) {
	limit := common.DefaultMaxSeenAnnounces
	if t.config != nil && t.config.MaxSeenAnnounces != 0 {
		limit = t.config.MaxSeenAnnounces
	}
	if limit <= 0 || len(t.seenAnnounces) <= limit {
		return
	}
	// Evict down to 90% of the cap in one sorted pass. The previous
	// selection scan ran O(n) on every remember once over the cap. Batching
	// amortizes it over thousands of inserts.
	need := max(len(t.seenAnnounces)-limit*9/10, 1)
	evictOldestMapKeys(t.seenAnnounces,
		func(v time.Time) time.Time { return v },
		nil, need)
}

func (t *Transport) cleanupExpiredPaths() {
	linger := t.unusedPathLinger
	if !t.transportEnabled() {
		linger = t.unusedPathLingerLeaf
	}
	t.mutex.Lock()

	now := time.Now()
	var failover [][PathMapKeySize]byte
	// RNS 1.6.0 path table sharding: track never-used paths so the pool
	// can be culled down to the RNS 1.6.1 unused pool target when it
	// overflows. Local destinations (hops == 0) are exempt from expiry,
	// linger and hop-limit culling (RNS 1.6.1 local-path fix).
	poolCheckDue := now.Sub(t.pathPoolLastChecked) >= pathPoolCheckInterval
	var unusedPaths []unusedPathInfo
	usedCount := 0
	for key, path := range t.paths {
		localDest := path.HopCount == 0
		if path.EverUsed() {
			usedCount++
		}
		if pathExpired(path, now) && !localDest {
			t.dropPathEntryUnlocked(key)
			if len(t.backupPaths[key]) > 0 || len(t.pendingAltAnnounces[key]) > 0 {
				failover = append(failover, key)
			}
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Expired path", "dest_hash", debug.Hex(key[:8]))
			}
			continue
		}
		// RNS 1.6.0: a path whose attached interface no longer exists is
		// removed immediately.
		if path.Interface != nil {
			iface := t.interfaces[path.Interface.GetName()]
			if iface == nil || iface != path.Interface {
				t.dropPathEntryUnlocked(key)
				if len(t.backupPaths[key]) > 0 || len(t.pendingAltAnnounces[key]) > 0 {
					failover = append(failover, key)
				}
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose, "Path removed, attached interface no longer exists", "dest_hash", debug.Hex(key[:8]))
				}
				continue
			}
		}
		if !path.EverUsed() && !localDest {
			slow := interfaceIsSlowForPath(path.Interface, t.pathSlowBitrate)
			lingerLimit := linger
			if slow {
				lingerLimit *= time.Duration(t.pathSlowLingerFactor)
			}
			if now.Sub(path.LastUpdated) > lingerLimit {
				t.dropPathEntryUnlocked(key)
				if len(t.backupPaths[key]) > 0 || len(t.pendingAltAnnounces[key]) > 0 {
					failover = append(failover, key)
				}
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose, "Removing never used path", "dest_hash", debug.Hex(key[:8]))
				}
				continue
			}
			if poolCheckDue {
				unusedPaths = append(unusedPaths, unusedPathInfo{
					slow:   slow,
					expiry: path.Expires.UnixNano(),
					key:    key,
				})
			}
		}
		// RNS 1.6.1: paths beyond the hop limiter are culled.
		if int(path.HopCount) > t.effectiveHopLimiter() {
			t.dropPathEntryUnlocked(key)
			if len(t.backupPaths[key]) > 0 || len(t.pendingAltAnnounces[key]) > 0 {
				failover = append(failover, key)
			}
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Removing excessive hops path", "dest_hash", debug.Hex(key[:8]), "hops", path.HopCount)
			}
			continue
		}
	}
	if poolCheckDue {
		t.pathPoolLastChecked = now
		t.cullUnusedPathPoolLocked(unusedPaths, usedCount, now)
	}
	t.paths = shrinkSparseMap(t.paths, &t.pathsPeak)
	t.pathStates = shrinkSparseMap(t.pathStates, &t.pathsPeak)
	t.announcePacketCache = shrinkSparseMap(t.announcePacketCache, &t.announceCachePeak)
	t.markPathTableDirty()
	t.mutex.Unlock()

	// Restoring a path can re-verify announces and queue forwards, so it
	// must run after the table lock is released.
	for _, key := range failover {
		t.maybeFailoverPath(key)
	}
}

// unusedPathInfo tracks one never-used path entry for pool-size culling.
// The sort order matches Python: non-slow interfaces cull first, then
// earliest expiry, then hash.
type unusedPathInfo struct {
	slow   bool
	expiry int64
	key    [PathMapKeySize]byte
}

func (a unusedPathInfo) less(b unusedPathInfo) bool {
	if a.slow != b.slow {
		return !a.slow && b.slow
	}
	if a.expiry != b.expiry {
		return a.expiry < b.expiry
	}
	return bytes.Compare(a.key[:], b.key[:]) < 0
}

// effectiveHopLimiter returns the active inbound hop limit (Python
// Transport.HOP_LIMITER): the [filter] hop_limiter override or PATHFINDER_M.
func (t *Transport) effectiveHopLimiter() int {
	if t.filterHopLimiter > 0 {
		return t.filterHopLimiter
	}
	return PathfinderM
}

// cullUnusedPathPoolLocked drops the oldest never-used paths down to the
// RNS 1.6.2 unused pool target: PATH_POOL_UNUSED_MAX reduced by however far
// used paths exceed PATH_POOL_USED_TARGET, floored at PATH_POOL_UNUSED_MIN.
// Caller must hold t.mutex.
func (t *Transport) cullUnusedPathPoolLocked(unused []unusedPathInfo, usedCount int, now time.Time) {
	unusedTrim := max(0, usedCount-t.pathPoolUsedTarget)
	target := max(t.pathPoolUnusedMin, t.pathPoolUnusedMax-unusedTrim)
	if len(unused) <= target {
		return
	}
	cullCount := len(unused) - target
	sort.Slice(unused, func(i, j int) bool { return unused[i].less(unused[j]) })
	for _, info := range unused[:cullCount] {
		if _, ok := t.paths[info.key]; !ok {
			continue
		}
		t.dropPathEntryUnlocked(info.key)
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Culling never used path to reach pool size target",
				"dest_hash", debug.Hex(info.key[:8]),
				"target", target)
		}
	}
}

// interfaceIsSlowForPath reports whether the path's interface counts as
// slow for never-used linger purposes (Python PATH_SLOW_BITRATE check).
func interfaceIsSlowForPath(iface common.NetworkInterface, slowBitrate int64) bool {
	if iface == nil {
		return false
	}
	bitrate := int64(0)
	if b, ok := iface.(interface{ GetBitrate() int64 }); ok {
		bitrate = b.GetBitrate()
	}
	return bitrate > 0 && bitrate < slowBitrate
}

func (t *Transport) cleanupExpiredDiscoveryRequests() {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	now := time.Now()
	for destHash, req := range t.discoveryPathRequests {
		if now.After(req.Timeout) {
			delete(t.discoveryPathRequests, destHash)
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Expired discovery path request",
					"dest_hash", debug.Hex(destHash.bytes[:8]))
			}
		}
	}
}

func (t *Transport) cleanupExpiredAnnounces() {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	announceExpiry := 24 * time.Hour

	for destHash, entry := range t.announceTable {
		if entry != nil && time.Since(entry.CreatedAt) > announceExpiry {
			delete(t.announceTable, destHash)
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Expired announce entry",
					"dest_hash", debug.Hex(destHash.bytes[:8]))
			}
		}
	}

	for destHash, entry := range t.heldAnnounces {
		if entry != nil && time.Since(entry.CreatedAt) > announceExpiry {
			delete(t.heldAnnounces, destHash)
		}
	}
}

// MemoryStats reports sizes of the largest transport in-memory tables.
type MemoryStats struct {
	Paths               int
	PacketHashes        int
	AnnouncePacketCache int
	SeenAnnounces       int
	AnnounceTable       int
	HeldAnnounces       int
}

func (t *Transport) memoryStatsUnlocked() MemoryStats {
	if t == nil {
		return MemoryStats{}
	}
	ph := 0
	if t.packetHashes != nil {
		ph = t.packetHashes.Len()
	}
	return MemoryStats{
		Paths:               len(t.paths),
		PacketHashes:        ph,
		AnnouncePacketCache: len(t.announcePacketCache),
		SeenAnnounces:       len(t.seenAnnounces),
		AnnounceTable:       len(t.announceTable),
		HeldAnnounces:       len(t.heldAnnounces),
	}
}

// MemoryStats returns a snapshot of transport memory-related table sizes.
func (t *Transport) MemoryStats() MemoryStats {
	if t == nil {
		return MemoryStats{}
	}
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	return t.memoryStatsUnlocked()
}

// releaseHeldAnnounces replays announces held by per-interface ingress control
// through handleAnnouncePacket after burst-clear timing allows. Entries that
// can no longer win against the known path are culled first (Python 1.6.1
// process_held_announces). Announces answering destinations with pending local
// path requests are released first: path latency is user-visible while
// announce redundancy is not.
func (t *Transport) releaseHeldAnnounces() {
	if t.ifaceStates == nil {
		return
	}
	t.mutex.RLock()
	pendingDests := make([][16]byte, 0, len(t.pendingLocalPathReqs))
	for k := range t.pendingLocalPathReqs {
		pendingDests = append(pendingDests, k.bytes)
	}
	t.mutex.RUnlock()

	for _, entry := range t.ifaceStates.snapshot() {
		st := entry.state
		if st == nil || st.ingress == nil {
			continue
		}
		t.mutex.RLock()
		iface, ok := t.interfaces[entry.name]
		t.mutex.RUnlock()
		if !ok || iface == nil {
			continue
		}
		st.ingress.CullHeldAnnounce(func(dest [16]byte, data []byte) bool {
			return t.heldAnnounceUseless(destKey(dest[:]), data, iface)
		})
		for _, dest := range pendingDests {
			for {
				_, data, ok := st.ingress.ReleaseHeldAnnounceFor(dest)
				if !ok {
					break
				}
				if err := t.handleAnnouncePacketHeld(data, iface); err != nil {
					debug.Log(debug.DebugVerbose,
						"Priority released held announce failed reprocessing",
						"iface", entry.name, "error", err)
				}
			}
		}
		for {
			_, data, ok := st.ingress.ReleaseHeldAnnounce()
			if !ok {
				break
			}
			if err := t.handleAnnouncePacketHeld(data, iface); err != nil {
				debug.Log(debug.DebugVerbose,
					"Released held announce failed reprocessing",
					"iface", entry.name, "error", err)
			}
		}
	}
}

// cleanupAnnounceRateHistory drops expired per-destination egress rate
// history on every interface so the tables cannot grow without bound.
func (t *Transport) cleanupAnnounceRateHistory() {
	if t.ifaceStates == nil {
		return
	}
	for _, entry := range t.ifaceStates.snapshot() {
		if entry.state != nil && entry.state.egress != nil {
			entry.state.egress.CleanupExpired()
		}
	}
}

// cleanupExpiredPathRequestThrottle drops last-path-request entries older than
// the throttle window so the map cannot grow without bound.
func (t *Transport) cleanupExpiredPathRequestThrottle() {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	cutoff := time.Now().Add(-2 * PathRequestMI)
	for k, ts := range t.lastPathRequest {
		if ts.Before(cutoff) {
			delete(t.lastPathRequest, k)
			delete(t.lastPathRequestWarn, k)
			delete(t.establishBusyWarn, k)
		}
	}
}

func (t *Transport) cleanupExpiredReceipts() {
	t.receiptsMutex.Lock()
	defer t.receiptsMutex.Unlock()

	oldLen := len(t.receipts)
	write := 0
	for read := range oldLen {
		receipt := t.receipts[read]
		if receipt != nil && !receipt.IsTimedOut() {
			status := receipt.GetStatus()
			if status == packet.ReceiptSent || status == packet.ReceiptDelivered {
				t.receipts[write] = receipt
				write++
			}
		}
	}
	if write < oldLen {
		for i := write; i < oldLen; i++ {
			t.receipts[i] = nil
		}
		t.receipts = t.receipts[:write]
		debug.Log(debug.DebugVerbose, "Cleaned up expired receipts", "remaining", write)
	}
}

func (t *Transport) MarkPathUnresponsive(destHash []byte) {
	key := pathMapKey(destHash)
	t.mutex.Lock()
	t.pathStates[key] = StateUnresponsive
	var failedIface common.NetworkInterface
	if p := t.paths[key]; p != nil {
		failedIface = p.Interface
	}
	t.mutex.Unlock()
	// Feed the measured-failure penalty so later announce contests prefer
	// healthier interfaces over the one that just failed.
	if failedIface != nil {
		t.noteIfacePathFailure(failedIface)
	}
	t.maybeFailoverPath(key)
}

func (t *Transport) MarkPathResponsive(destHash []byte) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.pathStates[pathMapKey(destHash)] = StateResponsive
}

func (t *Transport) PathIsUnresponsive(destHash []byte) bool {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	state, exists := t.pathStates[pathMapKey(destHash)]
	return exists && state == StateUnresponsive
}

// RegisterDestination registers a destination to receive incoming link requests.
func (t *Transport) RegisterDestination(hash []byte, dest any) {
	if dest == nil {
		debug.Log(debug.DebugError, common.MsgTransportNilDestination)
		return
	}
	if len(hash) == 0 {
		debug.Log(debug.DebugError, common.MsgTransportEmptyDestinationHash)
		return
	}
	key := hash16FromSlice(hash)
	t.mutex.Lock()
	defer t.mutex.Unlock()
	registered := t.destinations[key]
	registered.raw = dest
	registered.packetReceiver = nil
	registered.linkRequestHandler = nil
	if d, ok := dest.(*destination.Destination); ok {
		registered.dest = d
	}
	if recv, ok := dest.(destinationPacketReceiver); ok {
		registered.packetReceiver = recv
	}
	if handler, ok := dest.(destinationLinkRequestHandler); ok {
		registered.linkRequestHandler = handler
	}
	t.destinations[key] = registered
	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Registered destination with transport", "hash", debug.Hex(hash))
	}
}

func GetTransportInstance() *Transport {
	transportMutex.Lock()
	defer transportMutex.Unlock()
	return transportInstance
}

func SetTransportInstance(t *Transport) {
	transportMutex.Lock()
	defer transportMutex.Unlock()
	transportInstance = t
}

// abstractBaseInterfaceTypes names pointer types that must not be registered
// alone. Concrete interfaces must embed a base and override Send and related methods.

var abstractBaseInterfaceTypes = map[string]struct{}{
	"*common.BaseInterface":     {},
	"*interfaces.BaseInterface": {},
}

// assertConcreteInterface rejects abstract base interface pointer types listed
// in abstractBaseInterfaceTypes. Wrappers that embed a base type are still allowed.

func assertConcreteInterface(iface common.NetworkInterface) error {
	if iface == nil {
		return errors.New("nil network interface")
	}
	rt := reflect.TypeOf(iface)
	if rt.Kind() != reflect.Pointer {
		return fmt.Errorf("network interface must be a pointer, got %s", rt.Kind())
	}
	name := "*" + rt.Elem().PkgPath() + "." + rt.Elem().Name()
	short := "*" + rt.Elem().String()
	if _, bad := abstractBaseInterfaceTypes[short]; bad {
		return fmt.Errorf("refusing to register abstract base interface type %s, embed it in a concrete interface that overrides Send/ProcessOutgoing", name)
	}
	return nil
}

func (t *Transport) RegisterInterface(name string, iface common.NetworkInterface) error {
	if err := assertConcreteInterface(iface); err != nil {
		return err
	}

	t.mutex.Lock()
	defer t.mutex.Unlock()

	if _, exists := t.interfaces[name]; exists {
		return errors.New("interface already registered")
	}

	t.registerInterfaceLocked(name, iface)
	t.activatePendingPathsForInterface(name, iface)
	t.notifyProtectInterfacesLocked()
	return nil
}

// registerInterfaceLocked registers iface under name. Transport mutex must be held.
func (t *Transport) registerInterfaceLocked(name string, iface common.NetworkInterface) {
	if deferrable, ok := iface.(interface{ SetDeferInboundIFAC(bool) }); ok {
		deferrable.SetDeferInboundIFAC(true)
	}
	iface.SetPacketCallback(func(data []byte, _ common.NetworkInterface) {
		t.HandlePacket(data, iface)
	})
	t.interfaces[name] = iface
	t.ifaceSnap = nil
	cfg := t.interfaceConfig(name)
	if p, ok := iface.(interfaces.InterfaceConfigProvider); ok {
		if pc := p.InterfaceConfig(); pc != nil {
			cfg = pc
		}
	}
	t.ifaceStates.put(name, buildIfaceState(cfg, t.transportEnabled()))
	t.seedEgressRateHistory(t.ifaceStates.get(name))
	applyIfacePRConfig(iface, cfg)
}

func (t *Transport) notifyProtectInterfacesLocked() {
	names := make([]string, 0, len(t.interfaces))
	for n := range t.interfaces {
		names = append(names, n)
	}
	protect.Default().NotifyInterfaces(names)
}

func (t *Transport) invalidateInterfaceReferencesLocked(iface common.NetworkInterface) {
	if iface == nil {
		return
	}
	for k, p := range t.paths {
		if p != nil && p.Interface == iface {
			t.dropPathEntryUnlocked(k)
		}
	}
	for k, req := range t.discoveryPathRequests {
		if req != nil && req.RequestingIface == iface {
			delete(t.discoveryPathRequests, k)
		}
	}
	for k, e := range t.announceTable {
		if e != nil && (e.ReceivedFrom == iface || e.AttachedInterface == iface) {
			delete(t.announceTable, k)
		}
	}
	for k, e := range t.heldAnnounces {
		if e != nil && (e.ReceivedFrom == iface || e.AttachedInterface == iface) {
			delete(t.heldAnnounces, k)
		}
	}
	for k, reqIface := range t.pendingLocalPathReqs {
		if reqIface == iface {
			delete(t.pendingLocalPathReqs, k)
		}
	}
	if t.linkTable != nil {
		t.linkTable.removeEntriesReferencing(iface)
	}
	if t.reverseTable != nil {
		t.reverseTable.removeEntriesReferencing(iface)
	}
	for k, linkObj := range t.links {
		if linkObj == nil {
			continue
		}
		if ni := linkObj.LinkedNetworkInterface(); ni != nil && ni == iface {
			delete(t.links, k)
		}
	}
}

// UnregisterInterface removes a logical interface and drops paths, link relay
// rows, discovery path requests, and announce cache entries tied to it.
func (t *Transport) UnregisterInterface(name string) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	iface, ok := t.interfaces[name]
	if !ok {
		return
	}
	t.invalidateInterfaceReferencesLocked(iface)
	iface.SetPacketCallback(nil)
	delete(t.interfaces, name)
	t.ifaceSnap = nil
	t.ifaceStates.delete(name)
	t.markPathTableDirty()
	health.RemoveIface(name)
}

// ReplaceInterface swaps the registered implementation for name, scrubbing
// transport state that referenced the previous instance. If name was not
// registered, behaves like [Transport.RegisterInterface].
func (t *Transport) ReplaceInterface(name string, iface common.NetworkInterface) error {
	if err := assertConcreteInterface(iface); err != nil {
		return err
	}
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if old, ok := t.interfaces[name]; ok && old != nil {
		t.invalidateInterfaceReferencesLocked(old)
		old.SetPacketCallback(nil)
		delete(t.interfaces, name)
		t.ifaceSnap = nil
		t.ifaceStates.delete(name)
		health.RemoveIface(name)
	}
	t.registerInterfaceLocked(name, iface)
	t.activatePendingPathsForInterface(name, iface)
	return nil
}

// SetReticulumConfig replaces the config pointer used for per-interface limits
// (e.g. after hot reload). Call after reloading disk config.
func (t *Transport) SetReticulumConfig(cfg *common.ReticulumConfig) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.config = cfg
	if cfg != nil {
		t.applyFilterConfig(cfg.Filter)
		stamps.SetMaxWorkers(cfg.StampsSettings().MaxWorkers)
	} else {
		stamps.SetMaxWorkers(0)
	}
}

// interfaceConfig returns config for name by map key or by InterfaceConfig.Name, or nil.
func (t *Transport) interfaceConfig(name string) *common.InterfaceConfig {
	if t.config == nil || t.config.Interfaces == nil {
		return nil
	}
	if cfg, ok := t.config.Interfaces[name]; ok {
		return cfg
	}
	for _, cfg := range t.config.Interfaces {
		if cfg != nil && cfg.Name == name {
			return cfg
		}
	}
	return nil
}

func (t *Transport) GetInterface(name string) (common.NetworkInterface, error) {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	iface, exists := t.interfaces[name]
	if !exists {
		return nil, errors.New("interface not found")
	}

	return iface, nil
}

// registeredIface pairs a logical interface name with its implementation
// for snapshots taken under the transport mutex.
type registeredIface struct {
	name  string
	iface common.NetworkInterface
}

// snapshotRegisteredInterfaces returns the cached interface list.
// Callers may call iface methods without holding the transport mutex.
// The slice must not be mutated.
func (t *Transport) snapshotRegisteredInterfaces() []registeredIface {
	t.mutex.RLock()
	if t.ifaceSnap != nil {
		out := t.ifaceSnap
		t.mutex.RUnlock()
		return out
	}
	t.mutex.RUnlock()

	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.ifaceSnap != nil {
		return t.ifaceSnap
	}
	out := make([]registeredIface, 0, len(t.interfaces))
	for name, iface := range t.interfaces {
		if iface != nil {
			out = append(out, registeredIface{name: name, iface: iface})
		}
	}
	t.ifaceSnap = out
	return out
}

func (t *Transport) Close() error {
	t.stopOnce.Do(func() {
		close(t.done)
		if t.inboundQueues != nil {
			t.inboundQueues.wakeAll()
		}
	})
	destination.StopStamper()
	t.inboundWG.Wait()
	t.handlerClosed.Store(true)
	t.handlerOnce.Do(func() {})
	t.growMu.Lock()
	t.growMu.Unlock() //nolint:staticcheck // intentional quiesce: drains in-flight growOneHandler before handlerWG.Wait
	t.handlerWG.Wait()

	if e := protect.Default(); e != nil {
		e.StopMemoryMonitor()
	}

	t.mutex.Lock()
	for _, iface := range t.interfaces {
		iface.Detach()
	}
	t.mutex.Unlock()

	// savePathTableSync/SaveKnownDestinationsSync take their own locks
	// internally. T.mutex must be released above before calling them, or a

	// write-lock-then-read-lock self-deadlock results (sync.RWMutex is not
	// reentrant).
	t.savePathTableSync()
	identity.SaveKnownDestinationsSync()

	t.closeAnnounceCacheDB()
	identity.CloseKnownDestinationsStore()
	return nil
}

type Link struct {
	mutex               sync.RWMutex
	destination         []byte
	establishedAt       time.Time
	lastInbound         time.Time
	lastOutbound        time.Time
	lastData            time.Time
	rtt                 time.Duration
	establishedCb       func()
	closedCb            func()
	packetCb            func([]byte, *packet.Packet)
	resourceCb          func(any) bool
	resourceStrategy    int
	resourceStartedCb   func(any)
	resourceConcludedCb func(any)
	remoteIdentifiedCb  func(*Link, []byte)
	connectedCb         func()
	disconnectedCb      func()
	remoteIdentity      []byte
	physicalStats       bool
	staleTime           time.Duration
	staleGrace          time.Duration
	status              int
}

type Destination struct {
	Identity  any
	Direction int
	Type      int
	AppName   string
	Aspects   []string
}

func NewLink(dest []byte, establishedCallback func(), closedCallback func()) *Link {
	return &Link{
		destination:   dest,
		establishedAt: time.Now(),
		lastInbound:   time.Now(),
		lastOutbound:  time.Now(),
		lastData:      time.Now(),
		establishedCb: establishedCallback,
		closedCb:      closedCallback,
		staleTime:     time.Duration(StaleTime) * time.Second,
		staleGrace:    time.Duration(StaleGrace) * time.Second,
	}
}

func (l *Link) GetAge() time.Duration {
	return time.Since(l.establishedAt)
}

func (l *Link) NoInboundFor() time.Duration {
	return time.Since(l.lastInbound)
}

func (l *Link) NoOutboundFor() time.Duration {
	return time.Since(l.lastOutbound)
}

func (l *Link) NoDataFor() time.Duration {
	return time.Since(l.lastData)
}

func (l *Link) InactiveFor() time.Duration {
	inbound := l.NoInboundFor()
	outbound := l.NoOutboundFor()
	if inbound < outbound {
		return inbound
	}
	return outbound
}

func (l *Link) SetPacketCallback(cb func([]byte, *packet.Packet)) {
	l.packetCb = cb
}

func (l *Link) SetResourceCallback(cb func(any) bool) {
	l.resourceCb = cb
}

func (l *Link) Teardown() {
	if l.disconnectedCb != nil {
		l.disconnectedCb()
	}
	if l.closedCb != nil {
		l.closedCb()
	}
}

func (l *Link) Send(data []byte) any {
	l.mutex.Lock()
	l.lastOutbound = time.Now()
	l.lastData = time.Now()
	l.mutex.Unlock()

	packet := &LinkPacket{
		Destination: l.destination,
		Data:        data,
		Timestamp:   time.Now(),
	}

	if l.rtt == 0.0 {
		l.rtt = l.InactiveFor()
	}

	err := packet.send()
	if err != nil {
		return nil
	}

	return packet
}

func (t *Transport) RegisterAnnounceHandler(handler announce.Handler) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.announceHandlers = append(t.announceHandlers, handler)
	t.announceHandlerSnap = nil
}

func (t *Transport) UnregisterAnnounceHandler(handler announce.Handler) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	for i, h := range t.announceHandlers {
		if h == handler {
			t.announceHandlers = append(t.announceHandlers[:i], t.announceHandlers[i+1:]...)
			break
		}
	}
	t.announceHandlerSnap = nil
}

func (t *Transport) notifyAnnounceHandlersFiltered(destHash []byte, identity any, appData []byte, hops uint8, isPathResponse bool) {
	handlers := t.snapshotAnnounceHandlers()

	for _, handler := range handlers {
		if isPathResponse && !handler.ReceivePathResponses() {
			continue
		}
		if err := handler.ReceivedAnnounce(destHash, identity, appData, hops); err != nil {
			debug.Log(debug.DebugError, "Error in announce handler", "error", err)
		}
	}
}

func (t *Transport) snapshotAnnounceHandlers() []announce.Handler {
	t.mutex.RLock()
	if t.announceHandlerSnap != nil {
		out := t.announceHandlerSnap
		t.mutex.RUnlock()
		return out
	}
	t.mutex.RUnlock()

	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.announceHandlerSnap != nil {
		return t.announceHandlerSnap
	}
	out := make([]announce.Handler, len(t.announceHandlers))
	copy(out, t.announceHandlers)
	t.announceHandlerSnap = out
	return out
}

func (t *Transport) HasPath(destinationHash []byte) bool {
	key := pathMapKey(destinationHash)
	now := time.Now()

	t.mutex.RLock()
	path, exists := t.paths[key]
	t.mutex.RUnlock()
	if !exists || path == nil {
		return false
	}
	if !pathExpired(path, now) {
		return true
	}

	t.mutex.Lock()
	if cur, ok := t.paths[key]; ok && pathExpired(cur, time.Now()) {
		delete(t.paths, key)
		delete(t.pathStates, key)
		t.markPathTableDirty()
	}
	t.mutex.Unlock()
	return false
}

// pathExpired reports whether a path row is past PATHFINDER_E / Expires.
func pathExpired(path *common.Path, now time.Time) bool {
	if path == nil {
		return true
	}
	if !path.Expires.IsZero() {
		return !now.Before(path.Expires)
	}
	return now.Sub(path.LastUpdated) > time.Duration(PathfinderE)*time.Second
}

// livePath returns a non-expired path under t.mutex (caller must hold RLock or Lock).
func (t *Transport) livePath(destinationHash []byte, now time.Time) (*common.Path, bool) {
	path, exists := t.paths[pathMapKey(destinationHash)]
	if !exists || path == nil || pathExpired(path, now) {
		return nil, false
	}
	return path, true
}

func (t *Transport) HopsTo(destinationHash []byte) uint8 {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	path, ok := t.livePath(destinationHash, time.Now())
	if !ok {
		return PathfinderM
	}

	return path.HopCount
}

func (t *Transport) NextHop(destinationHash []byte) []byte {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	path, ok := t.livePath(destinationHash, time.Now())
	if !ok {
		return nil
	}

	return path.NextHop
}

func (t *Transport) NextHopInterface(destinationHash []byte) string {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	path, ok := t.livePath(destinationHash, time.Now())
	if !ok || path.Interface == nil {
		return ""
	}

	return path.Interface.GetName()
}

func (t *Transport) RequestPath(destinationHash []byte, onInterface string, tag []byte, recursive bool) error {
	return t.requestPath(destinationHash, onInterface, tag, nil, recursive)
}

func (t *Transport) requestPath(destinationHash []byte, onInterface string, tag, ext []byte, recursive bool) error {
	if t == nil {
		return common.ErrNoPathToDestination
	}
	if len(destinationHash) != 0 && len(destinationHash) != 16 {
		return common.ErrTransportEmptyDestinationHash
	}
	// RNS 1.6.0 tags are truncated to 16 bytes.
	if len(tag) > identity.TruncatedHashLength/8 {
		tag = tag[:identity.TruncatedHashLength/8]
	}
	if tag == nil {
		t.mutex.Lock()
		key := pathMapKey(destinationHash)
		if last, ok := t.lastPathRequest[key]; ok && time.Since(last) < PathRequestMI {
			wait := PathRequestMI - time.Since(last)
			lastWarn := t.lastPathRequestWarn[key]
			if lastWarn.IsZero() || time.Since(lastWarn) >= time.Minute {
				t.lastPathRequestWarn[key] = time.Now()
				t.mutex.Unlock()
				debug.Log(debug.DebugWarning, "Path request throttled",
					"dest_hash", debug.Hex(destinationHash),
					"retry_s", wait.Seconds(),
					"hint", "use Transport.AwaitPath, do not loop RequestPath")
			} else {
				t.mutex.Unlock()
			}
			return common.ErrPathRequestThrottledf(destinationHash, wait)
		}
		t.lastPathRequest[key] = time.Now()
		t.mutex.Unlock()
		tag = make([]byte, 16)
		if _, err := rand.Read(tag); err != nil {
			return fmt.Errorf("failed to generate random tag: %w", err)
		}
	}

	// RNS 1.6.0 stamped path requests: serve from the stamp cache, else
	// defer emission to the background stamper (Transport.enqueue_stamped_pr).
	if ext == nil && t.StampPRs() {
		material := append(append([]byte{}, destinationHash...), tag...)
		if stamp, ok := t.prStamps.get(material); ok {
			ext = append([]byte{stamps.ExtPayloadMarker, 0x00}, stamp...)
		} else {
			if t.enqueueStampedPR(prStampJob{destHash: destinationHash, tag: tag, ifaceName: onInterface, recursive: recursive}) {
				return nil
			}
		}
	}

	// From 1.6.0 path requests always carry the transport identity:
	// dst_hash | transport_id | tag, 48 bytes before any ext payload.
	tid := t.prTransportID()
	pathRequestData := make([]byte, 0, len(destinationHash)+len(tid)+len(tag)+prExtPayloadLen)
	pathRequestData = append(pathRequestData, destinationHash...)
	pathRequestData = append(pathRequestData, tid...)
	pathRequestData = append(pathRequestData, tag...)
	pathRequestData = append(pathRequestData, ext...)

	pathRequestName := "rnstransport.path.request"
	nameHashFull := sha256.Sum256([]byte(pathRequestName))
	nameHash10 := nameHashFull[:10]
	finalHashFull := sha256.Sum256(nameHash10)
	pathRequestDestHash := finalHashFull[:16]

	pkt := packet.NewPacket(
		packet.DestinationPlain,
		pathRequestData,
		0x00,
		0x00,
		packet.PropagationBroadcast,
		0x00,
		nil,
		false,
		0x00,
	)
	pkt.DestinationHash = pathRequestDestHash

	if err := pkt.Pack(); err != nil {
		return fmt.Errorf("failed to pack path request: %w", err)
	}

	t.PRTxCount.Add(1)
	debug.Log(debug.DebugVerbose, "Sending path request", "dest_hash", debug.Hex(destinationHash), "data_len", len(pathRequestData), "packet_len", len(pkt.Raw))

	if onInterface != "" {
		t.mutex.RLock()
		iface, ok := t.interfaces[onInterface]
		t.mutex.RUnlock()
		if !ok || iface == nil {
			return fmt.Errorf("interface not found: %s", onInterface)
		}
		if !ifaceReadyForPathRequest(iface) {
			return common.ErrTransportIfaceNotReadyForPRf(onInterface)
		}
		if !t.AllowLocalIFACEgress(iface) {
			t.noteIFACRelayDrop(nil, iface)
			return ErrIFACOnlyClear
		}
		if err := sendOnInterface(iface, pkt.Raw, ""); err != nil {
			return err
		}
		pathRequestSent(iface, len(pkt.Raw))
		return nil
	}

	var sent int
	var blockedClear int
	for _, e := range t.snapshotRegisteredInterfaces() {
		if !ifaceReadyForPathRequest(e.iface) {
			continue
		}
		if !t.AllowLocalIFACEgress(e.iface) {
			blockedClear++
			t.noteIFACRelayDrop(nil, e.iface)
			continue
		}
		if err := sendOnInterface(e.iface, pkt.Raw, ""); err != nil {
			if errors.Is(err, ErrInterfaceReceiveOnly) {
				continue
			}
			debug.Log(debug.DebugError, "Failed to send path request on interface", "interface", e.iface.GetName(), "error", err)
		} else {
			pathRequestSent(e.iface, len(pkt.Raw))
			sent++
		}
	}
	if sent == 0 {
		if blockedClear > 0 {
			return ErrIFACOnlyClear
		}
		debug.Log(debug.DebugWarning, common.MsgTransportNoOutgoingForPR,
			"dest_hash", debug.Hex(destinationHash),
			"hint", "enable an online outgoing interface with positive bitrate")
		return common.ErrTransportNoOutgoingForPR
	}

	return nil
}

func (t *Transport) updatePathUnlocked(destinationHash []byte, nextHop []byte, interfaceName string, hops uint8, randomBlob []byte, packetHash []byte, now time.Time) {
	iface, exists := t.interfaces[interfaceName]
	if !exists {
		debug.Log(debug.DebugVerbose, "Interface not found", "name", interfaceName)
		return
	}

	key := pathMapKey(destinationHash)
	var blobs [][]byte
	if existing, ok := t.paths[key]; ok && len(existing.RandomBlobs) > 0 {
		blobs = appendRandomBlob(existing.RandomBlobs, randomBlob)
	} else if len(randomBlob) == 10 {
		blobs = appendRandomBlob(nil, randomBlob)
	}
	expires := now.Add(pathLifetimeFor(iface))
	// Demote the displaced path into the bounded backup list so a later
	// failure can fail over without waiting for a path request. A refresh
	// through the same interface is not an alternate path: promotion
	// skips the current interface anyway, so keeping it would only waste
	// a backup slot.
	if existing, ok := t.paths[key]; ok && existing.Interface != nil &&
		existing.Interface.GetName() != interfaceName {
		t.demotePathToBackupUnlocked(key, existing)
	}
	// Own NextHop bytes: HT1 announce parsing aliases destinationHash into the
	// inbound buffer, and sync HandlePacket can reuse that buffer under load.
	t.paths[key] = &common.Path{
		NextHop:     append([]byte(nil), nextHop...),
		Interface:   iface,
		Hops:        hops,
		HopCount:    hops,
		LastUpdated: now,
		RandomBlobs: blobs,
		Expires:     expires,
	}
	t.pathStates[key] = StateUnknown
	t.evictPathsIfNeededUnlocked(now)
	t.markPathTableDirty()
}

// dropPathEntryUnlocked removes one path and its announce-cache payload.
// Caller must hold t.mutex.
func (t *Transport) dropPathEntryUnlocked(key [PathMapKeySize]byte) {
	delete(t.paths, key)
	delete(t.pathStates, key)
	delete(t.announcePacketCache, hash16FromSlice(key[:]))
}

// evictPathsIfNeededUnlocked drops oldest paths when the soft path-table cap
// is exceeded. Caller must hold t.mutex. One pass selects a batch of at
// least 64 oldest entries when the table is large enough.
func (t *Transport) evictPathsIfNeededUnlocked(now time.Time) {
	limit := 0
	if t.config != nil {
		limit = t.config.EffectiveMaxInMemoryPaths()
	} else {
		limit = common.DefaultMaxInMemoryPaths
	}
	if limit <= 0 || len(t.paths) <= limit {
		return
	}
	over := len(t.paths) - limit
	batch := max(over, 64)
	if batch > len(t.paths) {
		batch = over
	}
	if batch < 1 {
		return
	}
	keys := make([][PathMapKeySize]byte, 0, batch)
	times := make([]time.Time, 0, batch)
	maxIdx := -1
	for k, p := range t.paths {
		when := now
		if p != nil && !p.LastUpdated.IsZero() {
			when = p.LastUpdated
		}
		if len(keys) < batch {
			keys = append(keys, k)
			times = append(times, when)
			if maxIdx < 0 || when.After(times[maxIdx]) {
				maxIdx = len(times) - 1
			}
			continue
		}
		if when.Before(times[maxIdx]) {
			keys[maxIdx] = k
			times[maxIdx] = when
			maxIdx = 0
			for i := 1; i < batch; i++ {
				if times[i].After(times[maxIdx]) {
					maxIdx = i
				}
			}
		}
	}
	for _, k := range keys {
		t.dropPathEntryUnlocked(k)
	}
}

func (t *Transport) UpdatePath(destinationHash []byte, nextHop []byte, interfaceName string, hops uint8) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.updatePathUnlocked(destinationHash, nextHop, interfaceName, hops, nil, nil, time.Now())
}

func (t *Transport) HandleAnnounce(data []byte, sourceIface common.NetworkInterface) error {
	// Delegate to the verified announce path. The old implementation
	// incremented data[0] (header flags) as if it were the hop byte and
	// rebroadcast without signature checks.
	return t.handleAnnouncePacket(data, sourceIface)
}

func (t *Transport) NewDestination(identity any, direction int, destType int, appName string, aspects ...string) *Destination {
	return &Destination{
		Identity:  identity,
		Direction: direction,
		Type:      destType,
		AppName:   appName,
		Aspects:   aspects,
	}
}

func (t *Transport) NewLink(dest []byte, establishedCallback func(), closedCallback func()) *Link {
	return NewLink(dest, establishedCallback, closedCallback)
}

type PathRequest struct {
	DestinationHash []byte
	Tag             []byte
	TTL             int
	Recursive       bool
}

type LinkPacket struct {
	Destination []byte
	Data        []byte
	Timestamp   time.Time
}

func (p *LinkPacket) send() error {
	t := GetTransportInstance()
	if t == nil {
		return errors.New("transport not initialized")
	}

	header := make([]byte, 0, 64)
	header = append(header, PacketTypeLink)
	header = append(header, p.Destination...)

	ts := make([]byte, 8)
	binary.BigEndian.PutUint64(ts, uint64(p.Timestamp.Unix())) // #nosec G115
	header = append(header, ts...)

	packet := append(header, p.Data...)

	nextHop := t.NextHop(p.Destination)
	if nextHop == nil {
		return common.ErrNoPathToDestinationf(p.Destination)
	}

	ifaceName := t.NextHopInterface(p.Destination)
	t.mutex.RLock()
	iface, ok := t.interfaces[ifaceName]
	t.mutex.RUnlock()
	if !ok || iface == nil {
		return errors.New("interface not found")
	}
	if !t.AllowLocalIFACEgress(iface) {
		t.noteIFACRelayDrop(nil, iface)
		return ErrIFACOnlyClear
	}

	return sendOnInterface(iface, packet, "")
}

type NetworkInterface struct {
	Name    string
	Addr    *net.UDPAddr
	Conn    *net.UDPConn
	MTU     int
	Enabled bool
}

func SendAnnounce(packet []byte) error {
	t := GetTransportInstance()
	if t == nil {
		return errors.New("transport not initialized")
	}

	var destHash []byte
	if len(packet) >= HeaderSize+AddrHashSize {
		destHash = packet[HeaderSize : HeaderSize+AddrHashSize]
	}

	var lastErr error
	sent := 0
	blockedClear := 0
	for _, e := range t.snapshotRegisteredInterfaces() {
		if !e.iface.IsEnabled() || !e.iface.IsOnline() {
			continue
		}
		if !common.InterfaceAllowsOutgoing(e.iface) {
			continue
		}
		if !t.AllowLocalIFACEgress(e.iface) {
			blockedClear++
			t.noteIFACRelayDrop(nil, e.iface)
			continue
		}
		if len(destHash) > 0 && !t.shouldForwardAnnounceOn(destHash, e.iface, nil) {
			continue
		}
		if err := sendOnInterface(e.iface, packet, ""); err != nil {
			if errors.Is(err, ErrInterfaceReceiveOnly) {
				continue
			}
			lastErr = err
			continue
		}
		sent++
	}
	if sent == 0 && blockedClear > 0 && lastErr == nil {
		return ErrIFACOnlyClear
	}

	return lastErr
}

func (t *Transport) HandlePacket(data []byte, iface common.NetworkInterface) {
	t.handleInboundPacket(data, iface, false)
}

// HandlePacketBlocking queues an inbound packet and waits when the handler
// pool is full. In-process pipes use this so a faster sender does not drop.
func (t *Transport) HandlePacketBlocking(data []byte, iface common.NetworkInterface) {
	t.handleInboundPacket(data, iface, true)
}

func (t *Transport) handleInboundPacket(data []byte, iface common.NetworkInterface, block bool) {
	defer func() {
		if r := recover(); r != nil {
			ifaceName := ""
			if iface != nil {
				ifaceName = iface.GetName()
			}
			debug.Log(debug.DebugError, "Panic in inbound packet preprocessing. Packet dropped",
				"panic", fmt.Sprint(r), "packet_size", len(data), "source", ifaceName)
			health.Inc(ifaceName, health.KindUnpackFail)
		}
	}()
	if len(data) < 2 {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Dropping packet: insufficient length", "bytes", len(data))
		}
		return
	}

	headerByte := data[0]
	packetType := headerByte & HeaderPacketTypeMask
	headerType := (headerByte & HeaderTypeMask) >> HeaderTypeShift
	contextFlag := (headerByte & HeaderContextFlagMask) >> HeaderContextFlagShift
	propType := (headerByte & HeaderPropTypeMask) >> HeaderPropTypeShift
	destType := (headerByte & HeaderDestTypeMask) >> HeaderDestTypeShift

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "TRANSPORT: Packet received",
			"type", fmt.Sprintf("0x%02x", packetType),
			"header", headerType, "context", contextFlag,
			"propType", propType, "destType", destType, "size", len(data))
	}
	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Interface and raw header",
			"name", iface.GetName(), "header", fmt.Sprintf("0x%02x", headerByte))
	}

	if len(data) == SuspiciousLinkPacketSize && packetType == PacketTypeLink && debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "67-byte link packet detected",
			"header", fmt.Sprintf("0x%02x", headerByte),
			"packet_type_bits", fmt.Sprintf("0x%02x", packetType),
			"first_32_bytes", debug.Hex(data[:32]))
	}

	// The PLAIN/GROUP multi-hop filter runs in preprocessInboundPacket
	// after IFAC unmasking. On deferred-IFAC interfaces the header byte here
	// still carries the IFAC flag, so parsing it would read the IFAC bytes
	// as hops and drop valid traffic.
	job, tc, ok := t.preprocessInboundPacket(data, iface)
	if !ok {
		return
	}
	t.submitInboundJob(job, tc, block)
}

func (t *Transport) handleAnnouncePacket(data []byte, iface common.NetworkInterface) error {
	return t.handleAnnouncePacketEx(data, iface, false, len(data))
}

// handleAnnouncePacketHeld replays an announce released from ingress
// control. The announce already won the path contest when it was first
// received, so propagation is forced even though the replayed copy loses
// the re-run contest against the path it installed.
func (t *Transport) handleAnnouncePacketHeld(data []byte, iface common.NetworkInterface) error {
	return t.handleAnnouncePacketEx(data, iface, true, len(data))
}

func (t *Transport) handleAnnouncePacketEx(data []byte, iface common.NetworkInterface, forcePropagate bool, wireLen int) error {
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Processing announce packet", "length", len(data))
	}
	if len(data) < 2 {
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		announceReject(iface, health.KindAnnounceMalformed)
		return fmt.Errorf("packet too small for header")
	}

	headerByte1 := data[0]
	hopCount := data[1]

	// RNS 1.6.0 [filter] hop_limiter: Python drops any packet with
	// hops >= HOP_LIMITER before processing (interface.hop_limiter_hit()).
	// Default limiter is PATHFINDER_M. [filter] hop_limiter overrides.
	limiter := t.filterHopLimiter
	if limiter <= 0 {
		// No [filter] hop_limiter configured: the default PATHFINDER_M bound
		// is enforced later by the existing MaxHops path which also counts
		// announce_max_hops drops.
		goto hopLimiterDone
	}
	if int(hopCount) >= limiter {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Dropped announce by hop limiter", "hops", hopCount, "limiter", limiter)
		}
		if iface != nil {
			t.filteredInbound(iface, wireLen)
			if h, ok := iface.(interface{ HopLimiterHit() }); ok {
				h.HopLimiterHit()
			}
		}
		return nil
	}
hopLimiterDone:

	ifacFlag := (headerByte1 & HeaderIFACMask) >> HeaderIFACShift
	headerType := (headerByte1 & HeaderTypeMask) >> HeaderTypeShift
	contextFlag := (headerByte1 & HeaderContextFlagMask) >> HeaderContextFlagShift
	propType := (headerByte1 & HeaderPropTypeMask) >> HeaderPropTypeShift
	destType := (headerByte1 & HeaderDestTypeMask) >> HeaderDestTypeShift
	packetType := headerByte1 & HeaderPacketTypeMask

	if destType == DestTypePlain || destType == DestTypeGroup {
		debug.Log(debug.DebugVerbose, "Dropped PLAIN/GROUP announce",
			"dest_type", destType, "packet_type", packetType)
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		announceReject(iface, health.KindAnnounceDestType)
		return nil
	}

	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Announce header", "ifac", ifacFlag, "headerType", headerType, "context", contextFlag, "propType", propType, "destType", destType, "packetType", packetType)
	}

	startIdx := HeaderSize
	if ifacFlag == 1 {
		startIdx++
	}

	addrSize := AddrHashSize
	if headerType == 1 {
		addrSize = DoubleAddrSize
	}

	minSize := startIdx + addrSize + ContextByteLen
	if len(data) < minSize {
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		announceReject(iface, health.KindAnnounceMalformed)
		return fmt.Errorf("packet too small: %d bytes", len(data))
	}

	// Cheap dedup key, computed before signature verification. The announce
	// hash covers everything from the destination hash onward, so a replayed
	// announce is recognised here for the cost of one SHA-256 plus a map
	// lookup instead of a full Ed25519 verify. Skipping the transport id
	// keeps dedup stable when each relay rewrites header type 2 with its own
	// transport identity: without that, every hop produces fresh bytes and
	// the announce is re-verified and re-forwarded once per upstream
	// neighbour instead of once per emission.
	// Rejected announces never enter seenAnnounces (the claim below only
	// happens after a successful verify), so retries still reach the
	// verifier. The dedup hit itself is evaluated after parsing, where the
	// cleartext contest fields are available.
	announceHash := sha256.Sum256(data[startIdx+addrSize-AddrHashSize:])

	var destinationHash []byte
	var context byte
	var payload []byte
	var receivedFrom []byte

	if headerType == 0 {
		destinationHash = data[startIdx : startIdx+AddrHashSize]
		context = data[startIdx+AddrHashSize]
		payload = data[startIdx+AddrHashSize+ContextByteLen:]
		receivedFrom = destinationHash
	} else {
		receivedFrom = make([]byte, AddrHashSize)
		copy(receivedFrom, data[startIdx:startIdx+AddrHashSize])
		destinationHash = data[startIdx+AddrHashSize : startIdx+DoubleAddrSize]
		context = data[startIdx+DoubleAddrSize]
		payload = data[startIdx+DoubleAddrSize+ContextByteLen:]
	}

	// Dedup gate. A seen announce is not an automatic drop: the copy may
	// have arrived via a different interface and carry a better route
	// (fewer hops, newer emission, better gravity, or a path marked
	// unresponsive). The contest below reads only cleartext fields, so
	// losers still cost one SHA-256 plus a map lookup while possible
	// winners pay for signature verification like the reference
	// implementation, which verifies every copy. Nothing unverified ever
	// reaches the path table: winners re-run the full contest after
	// verification and only then update paths or propagate.
	dupeWinner := false
	t.mutex.RLock()
	lastSeen, wasSeen := t.seenAnnounces[announceHash]
	t.mutex.RUnlock()
	if wasSeen && time.Since(lastSeen) < SeenAnnounceTTL {
		win, curIfaceName := t.duplicateAnnounceContest(hopCount, iface, destinationHash, payload)
		if !win {
			// Python evaluates the announce_table heard-rebroadcast rules on
			// validated copies: a transport-id announce matching a pending
			// forward's hop pattern must reach verification, not the dedup
			// drop, so the rules can cancel or count the rebroadcast.
			if headerType == 1 && t.transportEnabled() &&
				t.announceHeardMatch(destKey(destinationHash), hopCount) {
				dupeWinner = true
			} else {
				dupIface := ""
				if iface != nil {
					dupIface = iface.GetName()
				}
				health.Inc(dupIface, health.KindAnnounceDup)
				t.notePendingAltAnnounce(destinationHash, data, iface, hopCount, curIfaceName)
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose, "Ignoring duplicate announce (pre-verify)", "hash", debug.Hex(announceHash[:8]))
				}
				return nil
			}
		} else {
			dupeWinner = true
		}
	}
	if dupeWinner {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Duplicate announce passes path contest, verifying", "hash", debug.Hex(announceHash[:8]))
		}
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Destination hash", "hash", debug.Hex(destinationHash))
		debug.Log(debug.DebugVerbose, "Context and payload", "context", fmt.Sprintf("%02x", context), "payload_len", len(payload))
		debug.Log(debug.DebugVerbose, "Packet total length", "length", len(data))
	}

	var id *identity.Identity
	var appData []byte
	var pubKey []byte

	minAnnounceSize := 64 + 10 + 10 + 64
	if len(payload) < minAnnounceSize {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Payload too small for announce", "bytes", len(payload), "minimum", minAnnounceSize)
		}
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		announceReject(iface, health.KindAnnounceMalformed)
		return fmt.Errorf("payload too small for announce")
	}

	pos := 0
	pubKey = payload[pos : pos+64]
	pos += 64
	nameHash := payload[pos : pos+10]
	pos += 10
	randomHash := payload[pos : pos+10]
	pos += 10

	var ratchetData []byte
	if contextFlag == 1 {
		if len(payload) < pos+32+64 {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Payload too small for announce with ratchet")
			}
			t.filteredInbound(iface, wireLen)
			ifaceProtocolViolation(iface)
			announceReject(iface, health.KindAnnounceMalformed)
			return fmt.Errorf("payload too small for announce with ratchet")
		}
		ratchetData = payload[pos : pos+32]
		pos += 32
	}

	signature := payload[pos : pos+64]
	pos += 64
	appData = payload[pos:]

	// RNS 1.6.0 announce stamps: the trailing 18-byte ext payload is
	// validated against the receiving interface's destination_cost. The
	// signature below still covers the full unstripped app_data. Only a
	// valid stamp strips the trailer for storage and handler delivery.
	// RNS 1.6.0 [filter]: drop blocked destination types and (when
	// required_only is set) announces for types no local client needs.
	// Mirrors Python Transport.inbound ordering: filter runs before the
	// stamp/signature path.
	if t.destFilters != nil {
		if !t.destFilters.announceAllowed(nameHash, int(hopCount), t.filterRequiredOnly, iface != nil && isLocalClientInterface(iface)) {
			if debug.Enabled(debug.DebugVerbose) {
				t.filteredInboundAnnounce(iface)
				t.filteredInbound(iface, wireLen)
				debug.Log(debug.DebugVerbose, "Dropped announce by destination filter", "name_hash", debug.Hex(nameHash))
			}
			return nil
		}
	}

	settings := t.StampsSettings()
	var stampInfo *identity.StampInfo
	storedAppData := appData
	stamped, stampOk := false, false
	if settings.Enabled && len(appData) > 0 {
		requiredCost := t.interfaceDestinationCost(iface, settings)
		var stripped []byte
		var stamp []byte
		var stampValue, lrCost float64
		stripped, stamped, stampOk, stamp, stampValue, lrCost = stamps.ParseAnnounceExt(appData, destinationHash, pubKey, nameHash, requiredCost)
		if stamped {
			info := &identity.StampInfo{Stamp: stamp, Value: stampValue}
			if stampOk {
				c := lrCost
				info.LRCost = &c
				storedAppData = stripped
			}
			stampInfo = info
		}
	}
	if settings.Enabled && settings.Enforced {
		if !stamped {
			debug.Log(debug.DebugVerbose, "Dropping unstamped announce (stamps enforced)", "dest_hash", debug.Hex(destinationHash))
			t.filteredInboundAnnounce(iface)
			t.filteredInbound(iface, wireLen)
			announceReject(iface, health.KindAnnounceNoStamp)
			return nil
		}
		if !stampOk {
			debug.Log(debug.DebugVerbose, "Dropping announce with invalid stamp (stamps enforced)", "dest_hash", debug.Hex(destinationHash))
			t.filteredInboundAnnounce(iface)
			t.filteredInbound(iface, wireLen)
			announceReject(iface, health.KindAnnounceInvalidStamp)
			return nil
		}
	}

	if debug.Enabled(debug.DebugVerbose) {
		var ratchetHex any = "(none)"
		if len(ratchetData) > 0 {
			ratchetHex = debug.Hex(ratchetData[:8])
		}
		debug.Log(debug.DebugVerbose, "Parsed announce", "pubKey", debug.Hex(pubKey[:8]), "nameHash", debug.Hex(nameHash), "randomHash", debug.Hex(randomHash), "ratchet", ratchetHex, "appData_len", len(appData))
	}

	id = identity.KnownIdentityMatching(destinationHash, pubKey)
	if id == nil {
		id = identity.FromPublicKey(pubKey)
	}
	if id == nil {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Failed to create identity from public key")
		}
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		announceReject(iface, health.KindAnnounceMalformed)
		return fmt.Errorf("invalid identity")
	}

	signDataP := signDataPool.Get().(*[]byte)
	signData := append((*signDataP)[:0], destinationHash...)
	signData = append(signData, pubKey...)
	signData = append(signData, nameHash...)
	signData = append(signData, randomHash...)
	if len(ratchetData) > 0 {
		signData = append(signData, ratchetData...)
	}
	signData = append(signData, appData...)

	ifaceName := ""
	if iface != nil {
		ifaceName = iface.GetName()
	}
	d, release := protect.AdmitCrypto(ifaceName)
	if !d.Allow {
		signDataPool.Put(signDataP)
		t.filteredInbound(iface, wireLen)
		return fmt.Errorf("dos_protection refused crypto")
	}
	ok := id.Verify(signData, signature)
	release()
	signDataPool.Put(signDataP)
	if !ok {
		if debug.Enabled(debug.DebugWarning) {
			debug.Log(debug.DebugWarning, "Signature verification failed - announce rejected")
		}
		t.filteredInbound(iface, wireLen)
		ifaceProtocolViolation(iface)
		health.Inc(ifaceName, health.KindAnnounceSigFail)
		return fmt.Errorf("invalid announce signature")
	}

	if tab := t.BlackholeTable(); tab != nil && tab.Has(id.Hash()) {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Ignoring announce from blackholed identity",
				"identity", debug.Hex(id.Hash()))
		}
		t.filteredInboundAnnounce(iface)
		t.filteredInbound(iface, wireLen)
		announceReject(iface, health.KindAnnounceBlackholed)
		return nil
	}

	if iface != nil {
		health.Inc(iface.GetName(), health.KindAnnounceOK)
	}

	hashMaterial := make([]byte, 0, len(nameHash)+identity.TruncatedHashLength/8)
	hashMaterial = append(hashMaterial, nameHash...)
	hashMaterial = append(hashMaterial, id.Hash()...)
	expectedHashFull := sha256.Sum256(hashMaterial)
	expectedHash := expectedHashFull[:16]

	if !bytes.Equal(destinationHash, expectedHash) {
		if debug.Enabled(debug.DebugWarning) {
			debug.Log(debug.DebugWarning, "Destination hash mismatch - announce rejected")
		}
		announceReceived(iface, wireLen)
		t.acceptedInbound(iface, wireLen)
		announceReject(iface, health.KindAnnounceMalformed)
		return fmt.Errorf("destination hash mismatch")
	}

	// Claim the dedup slot atomically with the check: concurrent inbound
	// workers must not both pass before either records the announce. The
	// claim is released on the early returns below so a dropped copy does
	// not block a valid re-arrival (for example a shorter path). A copy
	// that already won the pre-verify contest skips the fresh-duplicate
	// return: the entry it saw is the same emission it is allowed to
	// challenge, and the post-verification contest below decides whether
	// it actually improves the path.
	t.mutex.Lock()
	if last, ok := t.seenAnnounces[announceHash]; ok {
		if time.Since(last) < SeenAnnounceTTL && !dupeWinner {
			t.mutex.Unlock()
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Ignoring duplicate announce", "hash", debug.Hex(announceHash[:8]))
			}
			dupIface := ""
			if iface != nil {
				dupIface = iface.GetName()
			}
			announceReceived(iface, wireLen)
			t.acceptedInbound(iface, wireLen)
			health.Inc(dupIface, health.KindAnnounceDup)
			return nil
		}
	}
	t.rememberSeenAnnounceUnlocked(announceHash, time.Now())
	t.mutex.Unlock()

	if !identity.RememberStamped(data, destinationHash, pubKey, storedAppData, id, stampInfo) {
		if debug.Enabled(debug.DebugWarning) {
			debug.Log(debug.DebugWarning, "Rejected announce: destination hash already known with a different public key")
		}
		announceReceived(iface, wireLen)
		t.acceptedInbound(iface, wireLen)
		announceReject(iface, health.KindAnnounceKeyMismatch)
		t.unclaimAnnounce(announceHash)
		return fmt.Errorf("announce public key mismatch")
	}
	if len(ratchetData) == 32 {
		identity.RememberRatchet(destinationHash, ratchetData)
	}

	isNewDest := iface != nil && !t.HasPath(destinationHash)

	announceHops := int(hopCount) + 1
	if isLocalClientInterface(iface) {
		announceHops = int(hopCount)
	}
	if announceHops > MaxHops {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Announce exceeded max hops", "wire_hops", hopCount, "announce_hops", announceHops)
		}
		announceReceived(iface, wireLen)
		t.acceptedInbound(iface, wireLen)
		announceReject(iface, health.KindAnnounceMaxHops)
		t.unclaimAnnounce(announceHash)
		return nil
	}

	isPathResponse := context == packet.ContextPathResponse

	// Python announce_table heard-rebroadcast rules: for non-local
	// destinations announced via a transport id, an in-flight pending
	// forward for the same destination counts or cancels on heard
	// rebroadcasts before the path contest runs.
	if headerType == 1 && t.transportEnabled() {
		t.mutex.RLock()
		_, isLocalDest := t.destinations[destKey(destinationHash)]
		t.mutex.RUnlock()
		if !isLocalDest {
			t.heardAnnounceRebroadcast(destKey(destinationHash), hopCount)
		}
	}

	// shouldAdd mirrors the reference path contest: only announces that
	// improve the path table propagate to the mesh, local clients, and
	// handlers. Verified copies that lose the contest update nothing and
	// forward nothing, matching Python Transport behaviour. iface == nil
	// keeps unconditional delivery for internal callers, and
	// forcePropagate (held-announce replay) restores an announce that
	// already won the contest when it was first received.
	shouldAdd := true
	insertionOnly := false
	if iface != nil {
		nextHop := receivedFrom
		if len(nextHop) == 0 {
			nextHop = destinationHash
		}
		now := time.Now()
		annAff := t.pathingAffinity(iface)
		t.mutex.RLock()
		destKey := pathMapKey(destinationHash)
		existingPeek := t.paths[destKey]
		var curIface common.NetworkInterface
		if existingPeek != nil {
			curIface = existingPeek.Interface
		}
		t.mutex.RUnlock()
		curAff := t.pathingAffinity(curIface)
		affKnown := existingPeek == nil || curIface != nil
		if existingPeek != nil && curIface != nil && curIface != iface && isLocalClientInterface(iface) && isLocalClientInterface(curIface) {
			debug.Log(debug.DebugWarning, "Conflicting announces for one destination from separate shared-instance clients", "dest_hash", debug.Hex(destinationHash), "existing_client", curIface.GetName(), "client", iface.GetName())
		}

		t.mutex.Lock()
		existing := t.paths[destKey]
		destinationKnown := existing != nil
		pathUnresponsive := false
		if st, ok := t.pathStates[destKey]; ok && st == StateUnresponsive {
			pathUnresponsive = true
		}
		shouldAdd, insertionOnly = announcePathDecision(existing, announcePathInput{
			destinationKnown: destinationKnown,
			announceHops:     uint8(announceHops),
			randomBlob:       randomHash,
			now:              now,
			announceAffinity: annAff,
			currentAffinity:  curAff,
			affinityKnown:    affKnown,
		}, pathUnresponsive)
		if shouldAdd {
			t.updatePathUnlocked(destinationHash, nextHop, iface.GetName(), uint8(announceHops), randomHash, announceHash[:], now)
		}
		t.mutex.Unlock()
		if shouldAdd {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Registered path", "hash", debug.Hex(destinationHash), "interface", iface.GetName(), "hops", announceHops, "nextHop", debug.Hex(nextHop))
			}
			if tun, ok := iface.(TunnelInterface); ok && len(tun.TunnelID()) == 32 {
				t.associateTunnelPath(tun, destinationHash, receivedFrom, announceHash[:], uint8(announceHops))
			}
		}
	}

	if !shouldAdd && !forcePropagate {
		// Python IDX_AT_DEDUP_IFS: when an identical copy of a pending
		// announce arrives on a non-shared-medium interface, that interface
		// is excluded from the queued rebroadcast.
		if iface != nil {
			shared := false
			if sm, ok := iface.(interface{ SharedMedium() bool }); ok {
				shared = sm.SharedMedium()
			}
			if !shared {
				t.noteAnnounceDedupIface(destKey(destinationHash), sha256.Sum256(data), iface.GetName())
			}
		}
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Announce lost path contest, not propagating",
				"dest_hash", debug.Hex(destinationHash))
		}
		return nil
	}

	t.cacheAnnouncePacket(destinationHash, &packet.Packet{
		HeaderType:      headerType,
		PacketType:      packetType,
		TransportType:   propType,
		Context:         context,
		ContextFlag:     contextFlag,
		Hops:            hopCount,
		DestinationType: destType,
		DestinationHash: destinationHash,
		Data:            payload,
	})

	t.answerPendingLocalPathRequest(destinationHash, byte(announceHops))

	t.notifyAnnounceHandlersFiltered(destinationHash, id, storedAppData, uint8(announceHops), isPathResponse)

	if iface != nil {
		if st := t.ifaceStates.get(iface.GetName()); st != nil && st.ingress != nil {
			if !st.ingress.ProcessAnnounceHashDest(announceHash, data, isNewDest, destKey(destinationHash).bytes) {
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose,
						"Announce held by ingress control",
						"iface", iface.GetName(),
						"dest_hash", debug.Hex(destinationHash),
						"queue_depth", st.ingress.HeldCount())
				}
				announceReceived(iface, 0)
				t.filteredInbound(iface, wireLen)
				announceReject(iface, health.KindAnnounceHeld)
				// The hold owns the bytes now. Release the dedup claim or the
				// replayed announce on release dies as a duplicate and the new
				// destination never propagates.
				t.unclaimAnnounce(announceHash)
				return nil
			}
		}
	}

	// Python received_announce/accepted_inbound: the announce survived
	// validation and ingress control, so it counts arxc/arxb and rxb on
	// the receiving interface and spawned parents.
	announceReceived(iface, wireLen)
	t.acceptedInbound(iface, wireLen)

	fromLocal := isLocalClientInterface(iface)
	accountedHops := byte(announceHops)

	// Local clients get a copy even when this instance is not a transport node.
	if err := t.forwardAnnounceToLocalClients(data, destinationHash, iface, accountedHops); err != nil {
		debug.Log(debug.DebugVerbose, "Failed to forward announce to local shared-instance clients",
			"dest_hash", debug.Hex(destinationHash), "error", err)
	}

	if !t.transportEnabled() {
		if fromLocal && !isPathResponse && !insertionOnly {
			t.scheduleAnnounceForward(data, destKey(destinationHash), destinationHash, iface, accountedHops, fromLocal)
		}
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Not forwarding announce on mesh: transport disabled",
				"dest_hash", debug.Hex(destinationHash))
		}
		return nil
	}

	if isPathResponse {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Not forwarding PATH_RESPONSE announce",
				"dest_hash", debug.Hex(destinationHash))
		}
		return nil
	}

	if !t.announceRateAllow() {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Announce rate limit exceeded, not forwarding")
		}
		announceReject(iface, health.KindAnnounceSuppressed)
		return nil
	}

	// Python table_insertion_only: an announce that only replaced an
	// unresponsive path on the same emission timebase is not retransmitted.
	if insertionOnly {
		return nil
	}

	t.scheduleAnnounceForward(data, destKey(destinationHash), destinationHash, iface, accountedHops, fromLocal)

	return nil
}

// unclaimAnnounce releases the dedup slot taken for a dropped announce so a
// later copy can still be accepted.
func (t *Transport) unclaimAnnounce(announceHash [32]byte) {
	t.mutex.Lock()
	delete(t.seenAnnounces, announceHash)
	t.mutex.Unlock()
}

// scheduleAnnounceForward queues an announce rebroadcast for the
// announce-forward ticker after the pathfinder rebroadcast delay. hops is
// written to the copy. The packet copy comes from announceForwardPool and
// returns to it after the job runs. Drops when the pending queue is full.
func (t *Transport) scheduleAnnounceForward(data []byte, dest hash16, destinationHash []byte, from common.NetworkInterface, hops byte, fromLocalClient bool) {
	if t == nil || len(data) == 0 {
		return
	}
	due := time.Now().Add(pathfinderRebroadcastDelay())
	// Python: announces from local clients are emitted immediately and only
	// once (retries starts at PATHFINDER_R).
	retries := 0
	if fromLocalClient {
		due = time.Now()
		retries = PathfinderR
	}
	t.pendingAnnounceMu.Lock()
	if len(t.pendingAnnounceJobs) >= MaxPendingAnnounceForwards {
		t.pendingAnnounceMu.Unlock()
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Announce forward backlog full, dropping rebroadcast")
		}
		return
	}
	fwdBuf := announceForwardPool.Get().(*[]byte)
	fwd := append((*fwdBuf)[:0], data...)
	if len(fwd) >= 2 {
		fwd[1] = hops
	}
	var dst [16]byte
	copy(dst[:], destinationHash)
	t.pendingAnnounceJobs = append(t.pendingAnnounceJobs, delayedAnnounceJob{
		due:     due,
		data:    fwd,
		dest:    dest,
		dst:     dst,
		from:    from,
		pktHash: sha256.Sum256(data),
		retries: retries,
	})
	t.pendingAnnounceMu.Unlock()
	t.kickAnnounceForward()
}

// hasPendingAnnounceForward reports whether an accepted announce for dest is
// still queued for rebroadcast. Python's equivalent gate is announce_table
// membership, which also covers normal announces awaiting retransmission.
func (t *Transport) hasPendingAnnounceForward(dest hash16) bool {
	t.pendingAnnounceMu.Lock()
	defer t.pendingAnnounceMu.Unlock()
	for i := range t.pendingAnnounceJobs {
		if t.pendingAnnounceJobs[i].dest == dest {
			return true
		}
	}
	return false
}

// noteAnnounceDedupIface records a non-shared-medium interface that delivered
// an identical copy of a pending announce so the queued rebroadcast skips it
// (Python announce_table IDX_AT_DEDUP_IFS to Packet.blocked_interfaces).
func (t *Transport) noteAnnounceDedupIface(dest hash16, pktHash [32]byte, ifaceName string) {
	t.pendingAnnounceMu.Lock()
	defer t.pendingAnnounceMu.Unlock()
	for i := range t.pendingAnnounceJobs {
		job := &t.pendingAnnounceJobs[i]
		if job.dest == dest && job.pktHash == pktHash {
			if job.dedup == nil {
				job.dedup = make(map[string]struct{})
			}
			job.dedup[ifaceName] = struct{}{}
			return
		}
	}
}

// announceHeardMatch reports whether wireHops matches either heard-rebroadcast
// pattern against a pending forward or announce-table entry for dest. Used
// pre-verification so copies that would feed the heard-rebroadcast rule are
// not dropped as duplicates.
func (t *Transport) announceHeardMatch(dest hash16, wireHops byte) bool {
	t.pendingAnnounceMu.Lock()
	for i := range t.pendingAnnounceJobs {
		job := &t.pendingAnnounceJobs[i]
		if job.dest != dest || len(job.data) < 2 {
			continue
		}
		if wireHops == job.data[1] || wireHops == job.data[1]+1 {
			t.pendingAnnounceMu.Unlock()
			return true
		}
	}
	t.pendingAnnounceMu.Unlock()
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	if entry, ok := t.announceTable[dest]; ok && entry != nil {
		return wireHops == entry.AnnounceHops || wireHops == entry.AnnounceHops+1
	}
	return false
}

// heardAnnounceRebroadcast applies the Python announce_table heard-rebroadcast
// rules for an announce with wireHops on destination dest. A rebroadcast of the
// same emission counts toward the local rebroadcast limit. A relayed copy of
// our own rebroadcast cancels the pending retries.
func (t *Transport) heardAnnounceRebroadcast(dest hash16, wireHops byte) {
	now := time.Now()
	t.pendingAnnounceMu.Lock()
	keep := t.pendingAnnounceJobs[:0]
	for i := range t.pendingAnnounceJobs {
		job := &t.pendingAnnounceJobs[i]
		if job.dest != dest || len(job.data) < 2 {
			keep = append(keep, *job)
			continue
		}
		jobHops := job.data[1]
		if wireHops == jobHops {
			job.localRebroadcasts++
			if job.retries > 0 && job.localRebroadcasts >= LocalRebroadcastsMax {
				continue
			}
		}
		if wireHops == jobHops+1 && job.retries > 0 && now.Before(job.due) {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Rebroadcasted announce passed on, no further tries needed",
					"dest_hash", debug.Hex(job.dst[:]))
			}
			continue
		}
		keep = append(keep, *job)
	}
	for i := len(keep); i < len(t.pendingAnnounceJobs); i++ {
		t.pendingAnnounceJobs[i] = delayedAnnounceJob{}
	}
	t.pendingAnnounceJobs = keep
	t.pendingAnnounceMu.Unlock()
	// Removed jobs' data buffers are not returned to announceForwardPool:
	// a shallow copy in processDelayedAnnounceJobs' due list may still be
	// mid-forward reading the same buffer.

	// The same rules cover announce-table entries (path responses) in
	// Python's shared announce_table.
	t.mutex.Lock()
	for key, entry := range t.announceTable {
		if key != dest || entry == nil {
			continue
		}
		if wireHops == entry.AnnounceHops {
			entry.LocalRebroadcasts++
			if entry.Retries > 0 && entry.LocalRebroadcasts >= LocalRebroadcastsMax {
				delete(t.announceTable, key)
			}
		}
		if wireHops == entry.AnnounceHops+1 && entry.Retries > 0 && now.Before(entry.RetransmitTimeout) {
			delete(t.announceTable, key)
		}
	}
	t.mutex.Unlock()
}

func (t *Transport) processDelayedAnnounceJobs() {
	if t == nil {
		return
	}
	now := time.Now()
	t.pendingAnnounceMu.Lock()
	if len(t.pendingAnnounceJobs) == 0 {
		t.pendingAnnounceMu.Unlock()
		return
	}
	due := make([]delayedAnnounceJob, 0, len(t.pendingAnnounceJobs))
	keep := t.pendingAnnounceJobs[:0]
	var released [][]byte
	for i := range t.pendingAnnounceJobs {
		job := &t.pendingAnnounceJobs[i]
		if len(job.data) == 0 {
			continue
		}
		// Python announce_table job order: retry limits are checked before
		// the retransmit timeout, so a job at retries > PATHFINDER_R (or the
		// local rebroadcast cap) completes without another emit.
		if job.retries > 0 && job.retries >= LocalRebroadcastsMax {
			released = append(released, job.data)
			continue
		}
		if job.retries > PathfinderR {
			released = append(released, job.data)
			continue
		}
		if !now.Before(job.due) {
			job.due = now.Add(time.Duration((PathfinderG+effectivePathfinderRW())*1000.0) * time.Millisecond)
			job.retries++
			dueJob := *job
			// forwardAnnouncePacket reads dedup after pendingAnnounceMu is
			// released. NoteAnnounceDedupIface may still add to the live
			// map, so the emit gets a snapshot.
			if job.dedup != nil {
				d := make(map[string]struct{}, len(job.dedup))
				for k := range job.dedup {
					d[k] = struct{}{}
				}
				dueJob.dedup = d
			}
			due = append(due, dueJob)
		}
		keep = append(keep, *job)
	}
	for i := len(keep); i < len(t.pendingAnnounceJobs); i++ {
		t.pendingAnnounceJobs[i] = delayedAnnounceJob{}
	}
	t.pendingAnnounceJobs = keep
	t.pendingAnnounceMu.Unlock()

	for _, job := range due {
		_ = t.forwardAnnouncePacket(job.data, job.dest, job.dst[:], job.from, job.dedup)
	}
	for _, buf := range released {
		if cap(buf) <= 4*common.DefaultMTU {
			buf = buf[:0]
			announceForwardPool.Put(&buf)
		}
	}
}

// forwardAnnounceToLocalClients sends an accepted announce on each local
// client interface except fromIface. hops is written to the copy.
func (t *Transport) forwardAnnounceToLocalClients(data []byte, destinationHash []byte, fromIface common.NetworkInterface, hops byte) error {
	if len(data) < 2 {
		return nil
	}
	var lastErr error
	for _, e := range t.snapshotRegisteredInterfaces() {
		outIface := e.iface
		if outIface == fromIface || !outIface.IsEnabled() || !isLocalClientInterface(outIface) {
			continue
		}
		if !t.shouldForwardAnnounceOn(destinationHash, outIface, fromIface) {
			continue
		}
		fwd := append([]byte(nil), data...)
		fwd[1] = hops
		if err := t.transmitOrQueueAnnounce(outIface, e.name, fwd, destinationHash); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

func (t *Transport) forwardAnnouncePacket(data []byte, dest hash16, destinationHash []byte, fromIface common.NetworkInterface, dedup map[string]struct{}) error {
	// Upstream retransmits announces as header type 2 packets carrying
	// this node's transport identity, so downstream nodes learn this
	// node as the next hop for transport addressing. Forwarding the
	// announce raw would advertise the upstream relay's transport id, or
	// none at all, and break multi-hop packet forwarding.
	wrapped := data
	if tid := t.ourTransportID(); len(tid) == identity.TruncatedHashLength/8 && len(data) > 2 {
		headerType := (data[0] & HeaderTypeMask) >> HeaderTypeShift
		var werr error
		if headerType == packet.HeaderType2 {
			wrapped, werr = rebuildHeaderType2(append([]byte(nil), data...), data[1], tid)
		} else {
			wrapped, werr = insertHeaderType2(data, data[1], tid)
		}
		if werr != nil {
			debug.Log(debug.DebugError, "Failed to wrap announce for forwarding", "error", werr)
			wrapped = data
		} else {
			// Upstream keeps the announce's BROADCAST propagation type on
			// retransmit. Only the transport id marks the emitter.
			wrapped[0] &^= HeaderPropTypeMask
		}
	}

	var lastErr error
	for _, e := range t.snapshotRegisteredInterfaces() {
		name := e.name
		outIface := e.iface
		// Python announce_table retransmits to every OUT interface, including
		// the receiving one. Only blocked (dedup) interfaces are excluded.
		if !outIface.IsEnabled() || isLocalClientInterface(outIface) {
			continue
		}
		if _, ok := dedup[name]; ok {
			continue
		}

		if !t.shouldForwardAnnounceOn(destinationHash, outIface, fromIface) {
			continue
		}
		if !t.ifacRelayAllowed(fromIface, outIface) {
			t.noteIFACRelayDrop(fromIface, outIface)
			continue
		}

		if st := t.ifaceStates.get(name); st != nil && st.egress != nil {
			if !st.egress.AllowAnnounceHash(dest.bytes) {
				if debug.Enabled(debug.DebugVerbose) {
					debug.Log(debug.DebugVerbose,
						"Skipping announce forwarding due to per-destination rate target",
						"iface", name,
						"dest_hash", debug.Hex(destinationHash))
				}
				continue
			}
		}

		debug.Log(debug.DebugAll, "Forwarding announce on interface", "name", name)
		if err := t.transmitOrQueueAnnounce(outIface, name, wrapped, destinationHash); err != nil {
			debug.Log(debug.DebugAll, "Failed to forward announce", "name", name, "error", err)
			lastErr = err
		}
	}

	return lastErr
}

func announceHops(data []byte) byte {
	if len(data) < 2 {
		return 0
	}
	return data[1]
}

func (t *Transport) transmitOrQueueAnnounce(outIface common.NetworkInterface, name string, data []byte, dest []byte) error {
	// Python Transport._outbound never considers interfaces with OUT false.
	// Without this gate a receive-only interface (outgoing = no, or a
	// spawned-mode listener) hoards announces on a queue nothing can drain.
	if !AllowsOutgoing(outIface) {
		return nil
	}
	hops := announceHops(data)
	if hops > 0 {
		if q, ok := outIface.(interfaces.OutgoingAnnounceQueue); ok {
			if q.ShouldQueueAnnounce() {
				q.QueueOutgoingAnnounce(data, dest, hops, 0)
				t.kickAnnounceForward()
				return nil
			}
			q.NoteAnnounceSent(len(data))
		} else if !outIface.GetBandwidthAvailable() {
			debug.Log(debug.DebugVerbose, "Skipping announce forwarding on interface due to bandwidth cap", "name", name)
			return nil
		}
	}

	if err := sendOnInterface(outIface, data, ""); err != nil {
		return err
	}
	announceSent(outIface, len(data))
	return nil
}

func (t *Transport) processInterfaceAnnounceQueues() {
	for _, e := range t.snapshotRegisteredInterfaces() {
		if e.iface == nil {
			continue
		}
		q, ok := e.iface.(interfaces.OutgoingAnnounceQueue)
		if !ok {
			continue
		}
		// Pop until the cap window blocks further sends. One entry per tick
		// would drain at most 40 Hz while the cap can allow a much faster
		// pace on high-bitrate interfaces.
		for {
			raw, ready := q.NextOutgoingAnnounce()
			if !ready {
				break
			}
			if err := sendOnInterface(e.iface, raw, ""); err != nil {
				debug.Log(debug.DebugAll, "Failed to send queued announce", "name", e.name, "error", err)
				break
			}
			announceSent(e.iface, len(raw))
		}
	}
}

func (t *Transport) handleLinkPacket(data []byte, pkt *packet.Packet, iface common.NetworkInterface, packetType byte) {
	startTime := time.Now()
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Handling link packet", "bytes", len(data), "packet_type", fmt.Sprintf("0x%02x", packetType), "interface", iface.GetName())
	}

	if pkt == nil {
		pkt = &packet.Packet{Raw: data}
		if err := pkt.Unpack(); err != nil {
			debug.Log(debug.DebugError, "Failed to unpack link packet", "error", err, "elapsed", time.Since(startTime).Seconds())
			health.Inc(iface.GetName(), health.KindUnpackFail)
			return
		}
	}

	if packetType == PacketTypeLink {
		debug.Log(debug.DebugVerbose, "Processing LINKREQUEST (type=0x02)", "interface", iface.GetName())

		if !t.applyPacketFilter(pkt, iface) {
			return
		}
		t.maybeRememberPacketHash(pkt)

		if t.forwardTransportPacket(pkt, data, iface) {
			return
		}

		destHash := pkt.DestinationHash
		if len(destHash) > 16 {
			destHash = destHash[:16]
		}

		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Link request for destination", "hash", debug.Hex(destHash), "interface", iface.GetName())
		}

		destKey := hash16FromSlice(destHash)

		t.mutex.RLock()
		destIface, exists := t.destinations[destKey]
		t.mutex.RUnlock()

		if !exists {
			if t.relayBridgedLinkRequest(pkt, data, iface) {
				return
			}
			if isLocalClientInterface(iface) {
				if allowNoPathLog(destHash, iface.GetName()) {
					debug.Log(debug.DebugError, common.MsgTransportNoPathForLinkRelay,
						"hash", debug.Hex(destHash),
						"iface", iface.GetName(),
						"hint", "path may have expired, call Transport.AwaitPath again")
				}
			} else if allowNoPathLog(destHash, iface.GetName()) {
				debug.Log(debug.DebugError, common.MsgTransportNoDestForLinkRequest,
					"hash", debug.Hex(destHash),
					"elapsed", time.Since(startTime).Seconds())
			}
			return
		}

		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Found registered destination", "hash", debug.Hex(destHash), "elapsed", time.Since(startTime).Seconds())
		}

		reqStartTime := time.Now()
		t.handleIncomingLinkRequest(pkt, destIface, iface)
		debug.Log(debug.DebugVerbose, "Link request handling completed", "elapsed", time.Since(reqStartTime).Seconds(), "total_elapsed", time.Since(startTime).Seconds())
		return
	}

	debug.Log(debug.DebugVerbose, "Processing link data packet", "interface", iface.GetName())

	if !t.applyPacketFilter(pkt, iface) {
		return
	}
	t.maybeRememberPacketHash(pkt)

	linkID := pkt.DestinationHash
	if len(linkID) > 16 {
		linkID = linkID[:16]
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Link data for link ID", "link_id", debug.Hex(linkID), "context", fmt.Sprintf("0x%02x", pkt.Context), "packet_type", fmt.Sprintf("0x%02x", pkt.PacketType), "interface", iface.GetName())
	}

	linkKey := hash16FromSlice(linkID)

	t.mutex.RLock()
	linkObj, exists := t.links[linkKey]
	t.mutex.RUnlock()

	if exists && linkObj != nil {
		debug.Log(debug.DebugVerbose, "Routing packet to established link")
		if err := linkObj.HandleInbound(pkt); err != nil {
			debug.Log(debug.DebugError, "Error handling inbound packet", "error", err)
		}
		return
	}

	if t.forwardLinkData(linkID, data, iface) {
		return
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "No established link found for link ID", "link_id", debug.Hex(linkID))
	}
}

func (t *Transport) handleIncomingLinkRequest(pkt *packet.Packet, destIface registeredDestination, networkIface common.NetworkInterface) {
	startTime := time.Now()
	debug.Log(debug.DebugVerbose, "Handling incoming link request", "interface", networkIface.GetName())

	linkID := pkt.Data
	if len(linkID) == 0 {
		debug.Log(debug.DebugVerbose, "No link ID in link request packet", "elapsed", time.Since(startTime).Seconds())
		return
	}

	if debug.Enabled(debug.DebugVerbose) {
		idShort := linkID
		if len(idShort) > 8 {
			idShort = idShort[:8]
		}
		debug.Log(debug.DebugVerbose, "Link request with ID", "id", debug.Hex(idShort), "full_id", debug.Hex(linkID), "elapsed", time.Since(startTime).Seconds())
	}

	if destIface.linkRequestHandler == nil {
		debug.Log(debug.DebugError, "Destination does not have HandleIncomingLinkRequest method", "elapsed", time.Since(startTime).Seconds())
		return
	}
	callStartTime := time.Now()
	if err := destIface.linkRequestHandler.HandleIncomingLinkRequest(pkt, t, networkIface); err != nil {
		debug.Log(debug.DebugError, "Failed to handle incoming link request", "error", err, "call_elapsed", time.Since(callStartTime).Seconds(), "total_elapsed", time.Since(startTime).Seconds())
		return
	}
	debug.Log(debug.DebugVerbose, "Link request handled successfully by destination", "call_elapsed", time.Since(callStartTime).Seconds(), "total_elapsed", time.Since(startTime).Seconds())
}

func (t *Transport) handlePathResponse(data []byte, iface common.NetworkInterface) {
	// PATH_RESPONSE is an announce context (signed, verified in
	// handleAnnouncePacket). Unsigned Plain DATA with that context must not
	// mutate the path table (path poisoning).
	_ = data
	_ = iface
	debug.Log(debug.DebugVerbose, "Ignoring unsigned DATA PATH_RESPONSE (paths come from verified announces only)")
}

func (t *Transport) handleTransportPacket(data []byte, pkt *packet.Packet, iface common.NetworkInterface) {
	if len(data) < 2 {
		return
	}

	if pkt == nil {
		pkt = &packet.Packet{Raw: data}
	}
	if err := pkt.Unpack(); err != nil {
		if debug.Enabled(debug.DebugWarning) {
			debug.Log(debug.DebugWarning, "Failed to unpack transport packet", "error", err)
		}
		ifaceName := ""
		if iface != nil {
			ifaceName = iface.GetName()
		}
		health.Inc(ifaceName, health.KindUnpackFail)
		return
	}
	if !t.applyPacketFilter(pkt, iface) {
		return
	}
	t.maybeRememberPacketHash(pkt)

	headerByte := data[0]
	packetType := headerByte & HeaderPacketTypeMask
	destType := (headerByte & HeaderDestTypeMask) >> HeaderDestTypeShift

	if packetType == packet.PacketTypeData {
		if destType == DestTypePlain {
			if len(data) < MinTransportPacketSize {
				return
			}

			context := data[MinTransportPacketSize-ContextByteLen]

			if context == packet.ContextPathResponse {
				t.handlePathResponse(data[MinTransportPacketSize:], iface)
				return
			}
		}

		if t.forwardTransportPacket(pkt, data, iface) {
			return
		}

		if destType == DestTypeLink && t.forwardLinkData(pkt.DestinationHash, data, iface) {
			return
		}

		// Packets from shared-instance clients addressed to non-local
		// destinations are originated by this transport on the client's
		// behalf, mirroring relayBridgedLinkRequest for link requests.
		if destType == DestTypeSingle && t.forwardLocalClientPacket(pkt, data, iface) {
			return
		}

		// Inbound traffic for destinations owned by shared-instance local
		// clients is forwarded to the client interface per the zero-hop
		// path entry recorded from the client's announce.
		if t.forwardInboundToLocalClient(pkt, data, iface) {
			return
		}

		destHash := pkt.DestinationHash
		if len(destHash) > 16 {
			destHash = destHash[:16]
		}

		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Looking up destination for data packet", "hash", debug.Hex(destHash))
		}

		destKey := hash16FromSlice(destHash)

		t.mutex.RLock()
		destIface, exists := t.destinations[destKey]
		t.mutex.RUnlock()

		if exists {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Routing data packet to destination", "hash", debug.Hex(destHash))
			}

			delivered := false
			if destIface.packetReceiver != nil {
				delivered = destIface.packetReceiver.Receive(pkt, iface)
			} else {
				debug.Log(debug.DebugVerbose, "Destination does not have Receive method")
			}
			if delivered {
				if d := destIface.dest; d != nil {
					t.maybeProvePacket(pkt, d, iface)
				}
			}
		} else if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, common.MsgTransportNoDestForData, "hash", debug.Hex(destHash))
		}
	}
}

func (t *Transport) InitializePathRequestHandler() error {
	if t.identityLoadErr != nil {
		return t.identityLoadErr
	}
	if t.transportIdentity == nil {
		return errors.New("transport identity not initialized")
	}

	pathRequestDest, err := destination.New(nil, destination.In, destination.Plain, "rnstransport", t, "path", "request")
	if err != nil {
		return fmt.Errorf("failed to create path request destination: %w", err)
	}

	pathRequestDest.SetPacketCallback(func(data []byte, iface common.NetworkInterface) {
		t.handlePathRequest(data, iface)
	})

	pathRequestDest.AcceptsLinks(true)
	t.pathRequestDest = pathRequestDest
	t.RegisterDestination(pathRequestDest.GetHash(), pathRequestDest)

	if err := t.InitializeTunnelHandler(); err != nil {
		return fmt.Errorf("tunnel handler: %w", err)
	}

	debug.Log(debug.DebugInfo, "Path request handler initialized")
	return nil
}

func (t *Transport) handlePathRequest(data []byte, iface common.NetworkInterface) {
	// RNS 1.6.0: stamped path requests are 64 bytes. Larger is a
	// protocol violation, and tagless requests are rejected below.
	if len(data) > prStampedPRDataLen {
		ifaceProtocolViolation(iface)
		return
	}
	destHash, requestorTransportID, tag, ext, ok := parsePathRequestWire(data)
	if !ok {
		if len(data) < identity.TruncatedHashLength/8 {
			debug.Log(debug.DebugVerbose, "Path request too short")
		} else {
			ifaceProtocolViolation(iface)
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Ignoring tagless path request", "dest_hash", debug.Hex(destHash))
			}
		}
		return
	}
	t.PRRxCount.Add(1)

	// RNS 1.6.0: validate the stamp ext (marker 0xC1 + 14-byte stamp over
	// material dst|tag) against the receiving interface's pr_cost. The 0xFF
	// flag marks a lenient-relayed unstamped request. It is validated the
	// same way. Dropped only when stamps are enforced.
	settings := t.StampsSettings()
	if settings.Enabled {
		stampOK := false
		if ext != nil && ext[0] == stamps.ExtPayloadMarker {
			required := t.interfacePRCost(iface, settings)
			stampOK = validatePRStamp(ext[2:], destHash, tag, required)
		}
		if !stampOK && settings.Enforced {
			ifaceName := ""
			if iface != nil {
				ifaceName = iface.GetName()
			}
			health.Inc(ifaceName, health.KindPathReqDup)
			return
		}
	}

	tagKey := discoveryPRTagKey(destHash, tag)

	t.mutex.Lock()
	if t.discoveryPRTags[tagKey] {
		t.mutex.Unlock()
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Ignoring duplicate path request", "dest_hash", debug.Hex(destHash), "tag", debug.Hex(tag))
		}
		ifaceName := ""
		if iface != nil {
			ifaceName = iface.GetName()
		}
		health.Inc(ifaceName, health.KindPathReqDup)
		return
	}
	t.discoveryPRTags[tagKey] = true
	for len(t.discoveryPRTags) > DiscoveryPRTagsCap {
		evicted := false
		for k := range t.discoveryPRTags {
			if k == tagKey {
				continue
			}
			delete(t.discoveryPRTags, k)
			evicted = true
			break
		}
		if !evicted {
			break
		}
	}
	t.mutex.Unlock()

	// Path-request byte accounting happens in preprocessInboundPacket so
	// every wire arrival (including duplicates) counts toward PR burst
	// frequency once. Counting again here would double-count unique PRs.
	t.processPathRequest(destHash, iface, requestorTransportID, tag, ext)
}

func discoveryPRTagKey(destHash, tag []byte) [32]byte {
	var k [32]byte
	n := copy(k[:], destHash)
	copy(k[n:], tag)
	return k
}

// parsePathRequestWire extracts dest hash, optional requestor transport ID,
// and tag from a path-request payload. ok is false when the payload is too
// short or tagless (matching Python Transport.path_request_handler).
// parsePathRequestWire mirrors Transport.parse_path_request (RNS 1.6.0):
// 64 bytes is stamped (dst|tid|tag|ext), >32 is dst|tid|tag with the tag
// truncated to 16, >16 is legacy dst|tag, <=16 fails.
func parsePathRequestWire(data []byte) (destHash, requestorTransportID, tag, ext []byte, ok bool) {
	hashLen := identity.TruncatedHashLength / 8
	if len(data) < hashLen {
		return nil, nil, nil, nil, false
	}
	destHash = data[:hashLen]
	if len(data) == prStampedPRDataLen {
		return destHash, data[hashLen : hashLen*2], data[hashLen*2 : hashLen*3], data[hashLen*3:], true
	}
	if len(data) > hashLen*2 {
		requestorTransportID = data[hashLen : hashLen*2]
		tag = data[hashLen*2:]
	} else if len(data) > hashLen {
		tag = data[hashLen:]
	} else {
		return destHash, nil, nil, nil, false
	}
	if len(tag) > hashLen {
		tag = tag[:hashLen]
	}
	if len(tag) == 0 {
		return destHash, requestorTransportID, nil, nil, false
	}
	return destHash, requestorTransportID, tag, nil, true
}

func (t *Transport) processPathRequest(destHash []byte, attachedIface common.NetworkInterface, requestorTransportID []byte, tag, ext []byte) {
	destHashKey := destKey(destHash)
	pathKey := pathMapKey(destHash)
	isFromLocalClient := isLocalClientInterface(attachedIface)
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Processing path request",
			"dest_hash", debug.Hex(destHash),
			"from_local_client", isFromLocalClient)
	}

	destKeyLocal := hash16FromSlice(destHash)
	t.mutex.RLock()
	localDest, isLocal := t.destinations[destKeyLocal]
	path, hasPath := t.paths[pathKey]
	t.mutex.RUnlock()

	if hasPath && path != nil {
		if pathExpired(path, time.Now()) {
			t.mutex.Lock()
			if cur, ok := t.paths[pathKey]; ok && cur == path && pathExpired(cur, time.Now()) {
				delete(t.paths, pathKey)
				delete(t.pathStates, pathKey)
				t.markPathTableDirty()
			}
			t.mutex.Unlock()
			hasPath = false
			path = nil
		}
	}

	if isLocal {
		if dest := localDest.dest; dest != nil {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Answering path request for local destination", "dest_hash", debug.Hex(destHash))
			}
			if err := dest.Announce(true, tag, attachedIface); err != nil {
				debug.Log(debug.DebugError, "Failed to announce local destination for path request", "error", err)
			}
		}
		return
	}

	if hasPath {
		if !t.transportEnabled() && !isFromLocalClient {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Not answering remote path request: transport disabled",
					"dest_hash", debug.Hex(destHash))
			}
			return
		}
		nextHop := path.NextHop
		if requestorTransportID != nil && bytes.Equal(nextHop, requestorTransportID) {
			debug.Log(debug.DebugVerbose, "Not answering path request, next hop is requestor", "dest_hash", debug.Hex(destHash))
			ifaceName := ""
			if attachedIface != nil {
				ifaceName = attachedIface.GetName()
			}
			health.Inc(ifaceName, health.KindPathRespSuppressed)
			return
		}

		debug.Log(debug.DebugVerbose, "Answering path request with known path", "dest_hash", debug.Hex(destHash), "hops", path.HopCount)

		if t.queuePathResponseAnnounce(destHash, path, attachedIface, isFromLocalClient) {
			return
		}
		// Known path but no cached announce payload to replay. For shared-
		// instance clients, fall through to discovery forwarding so the
		// request is not silently dropped.
		if !isFromLocalClient {
			debug.Log(debug.DebugVerbose, "Not answering path request: no cached announce",
				"dest_hash", debug.Hex(destHash))
			ifaceName := ""
			if attachedIface != nil {
				ifaceName = attachedIface.GetName()
			}
			health.Inc(ifaceName, health.KindPathReqNoCache)
			return
		}
		debug.Log(debug.DebugVerbose, "Known path without cached announce, forwarding local-client path request",
			"dest_hash", debug.Hex(destHash))
	}

	// Forward path requests from local (shared-instance) clients on all other
	// interfaces unconditionally, bypassing mode/transport/ingress gates that
	// apply to normal relayed path requests. Python reuses the received tag
	// and ext payload so the path response correlates and loops are avoided.
	if isFromLocalClient {
		forwardTag := tag
		if len(forwardTag) == 0 {
			forwardTag = make([]byte, identity.TruncatedHashLength/8)
			if _, err := rand.Read(forwardTag); err != nil {
				debug.Log(debug.DebugError, "Failed to generate path request tag", "error", err)
				return
			}
		}
		t.notePendingLocalPathRequest(destHash, attachedIface)
		debug.Log(debug.DebugVerbose, "Forwarding path request from local client",
			"dest_hash", debug.Hex(destHash), "iface", attachedIface.GetName())
		var forwarded int
		for _, e := range t.snapshotRegisteredInterfaces() {
			if e.iface == attachedIface || !e.iface.IsEnabled() {
				continue
			}
			if err := t.requestPath(destHash, e.iface.GetName(), forwardTag, ext, false); err != nil {
				debug.Log(debug.DebugVerbose, "Failed to forward path request from local client",
					"iface", e.iface.GetName(), "error", err)
			} else {
				forwarded++
			}
		}
		if forwarded == 0 {
			debug.Log(debug.DebugWarning, common.MsgTransportNoOutgoingForPR,
				"dest_hash", debug.Hex(destHash),
				"hint", "shared-instance client path request had no egress interface")
		}
		return
	}

	if attachedIface == nil {
		debug.Log(debug.DebugVerbose, "Ignoring path request, no path known", "dest_hash", debug.Hex(destHash))
		return
	}
	if !t.transportEnabled() {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Not rebroadcasting path request: transport disabled",
				"dest_hash", debug.Hex(destHash))
		}
		return
	}
	if !ifaceDiscoversUnknownPaths(attachedIface) {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Not discovering unknown path: interface mode does not discover",
				"dest_hash", debug.Hex(destHash), "iface", attachedIface.GetName())
		}
		return
	}
	if attachedIface.ShouldIngressLimitPR() {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Not rebroadcasting path request: ingress limiting active",
				"dest_hash", debug.Hex(destHash), "iface", attachedIface.GetName())
		}
		return
	}

	discoveryTimeout := t.DiscoveryTimeout(attachedIface)
	debug.Log(debug.DebugVerbose, "Attempting to discover unknown path",
		"dest_hash", debug.Hex(destHash),
		"timeout_s", discoveryTimeout.Seconds())

	t.mutex.Lock()
	if _, exists := t.discoveryPathRequests[destHashKey]; exists {
		t.mutex.Unlock()
		debug.Log(debug.DebugVerbose, "Path request already pending", "dest_hash", debug.Hex(destHash))
		return
	}
	if len(t.discoveryPathRequests) >= maxDiscoveryPathRequests {
		t.mutex.Unlock()
		debug.Log(debug.DebugVerbose, "Discovery path request table full, dropping",
			"dest_hash", debug.Hex(destHash))
		return
	}

	prEntry := &DiscoveryPathRequest{
		// destHash aliases the pooled inbound packet buffer. Copy it before
		// storing or recycled packet bytes corrupt the pending request.
		DestinationHash: append([]byte(nil), destHash...),
		Timeout:         time.Now().Add(discoveryTimeout),
		RequestingIface: attachedIface,
	}
	t.discoveryPathRequests[destHashKey] = prEntry
	t.mutex.Unlock()

	t.queueDiscoveryPathRequest(destHash, tag, ext, attachedIface)
}

func (t *Transport) SendPacket(p *packet.Packet) error {
	if p != nil && p.DestinationType == packet.DestinationGroup {
		return t.sendGroupBroadcast(p)
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Sending packet", "type", fmt.Sprintf("0x%02x", p.PacketType), "header", p.HeaderType)
	}

	destHash := p.DestinationHash
	if len(destHash) > 16 {
		destHash = destHash[:16]
	}
	if debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "Destination hash", "hash", debug.Hex(destHash))
	}

	// Snapshot the path and release the lock before serialize+send: a wedged
	// interface write must not stall every inbound worker on t.mutex.
	t.mutex.RLock()
	path, exists := t.paths[pathMapKey(destHash)]
	t.mutex.RUnlock()
	if !exists {
		debug.Log(debug.DebugVerbose, "No path found for destination", "hash", debug.Hex(destHash))
		return common.ErrNoPathToDestinationf(destHash)
	}

	// RNS 1.6.0 path table sharding: every outbound packet routed over a
	// path marks it used (Python sets IDX_PT_USED in Transport.outbound).
	// Announces are excluded: they do not travel via the path table and
	// Python's outbound marks only non-announce traffic. Never-used paths
	// are culled after a short linger, so usage marking is what keeps a
	// hot destination's path alive beyond that window.
	if p.PacketType != packet.PacketTypeAnnounce {
		path.MarkUsed(time.Now())
	}

	// Upstream also injects single-hop packets into transport when the
	// sender is behind a shared instance, so the instance relays them
	// onto the network instead of the packet dying at the hub.
	multiHop := path.HopCount > 1 || (path.HopCount == 1 && t.ConnectedToSharedInstance())
	if p.DestinationType != DestTypeLink && multiHop && len(path.NextHop) > 0 && !bytes.Equal(path.NextHop, destHash) {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Rewrapping packet for transport", "destHash", debug.Hex(destHash), "nextHop", debug.Hex(path.NextHop), "hops", path.HopCount)
		}
		p.HeaderType = packet.HeaderType2
		p.TransportType = packet.PropagationTransport
		p.TransportID = path.NextHop
		p.Packed = false
	}

	t.applyLocalHopsDeltaIfNeeded(p, path.Interface)

	if path.Interface != nil && !t.AllowLocalIFACEgress(path.Interface) {
		t.noteIFACRelayDrop(nil, path.Interface)
		return ErrIFACOnlyClear
	}

	data, err := p.Serialize()
	if err != nil {
		debug.Log(debug.DebugWarning, "Packet serialization failed", "error", err)
		return fmt.Errorf("failed to serialize packet: %w", err)
	}
	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Serialized packet size", "bytes", len(data))
	}

	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Using path", "interface", path.Interface.GetName(), "nextHop", debug.Hex(path.NextHop), "hops", path.HopCount)
	}

	if err := sendOnInterface(path.Interface, data, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to send packet", "error", err)
		return fmt.Errorf("failed to send packet: %w", err)
	}

	p.Sent = true
	p.SentAt = time.Now()

	if p.CreateReceipt {
		receipt := packet.NewPacketReceipt(p)
		t.RegisterReceipt(receipt)
		if debug.Enabled(debug.DebugPackets) {
			debug.Log(debug.DebugPackets, "Created packet receipt")
		}
	}

	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet sent successfully")
	}
	return nil
}

// TryBeginOutboundEstablish records an in-flight initiator handshake for destHash.
// A second NewLink/Establish to the same destination while the first is still
// pending returns ErrLinkEstablishBusy so apps cannot flood LINKREQUEST packets.
func (t *Transport) TryBeginOutboundEstablish(destHash []byte) error {
	if t == nil {
		return common.ErrLinkTransportRequired
	}
	if len(destHash) != 16 {
		return common.ErrTransportEmptyDestinationHash
	}
	key := pathMapKey(destHash)
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if _, ok := t.pendingOutboundEstablish[key]; ok {
		if last, ok := t.establishBusyWarn[key]; !ok || time.Since(last) >= time.Minute {
			t.establishBusyWarn[key] = time.Now()
			debug.Log(debug.DebugWarning, "Outbound link handshake already in progress",
				"dest_hash", debug.Hex(destHash),
				"hint", "wait for the established callback, do not loop NewLink/Establish")
		}
		return common.ErrLinkEstablishBusy
	}
	t.pendingOutboundEstablish[key] = struct{}{}
	return nil
}

// EndOutboundEstablish clears the in-flight initiator handshake for destHash.
func (t *Transport) EndOutboundEstablish(destHash []byte) {
	if t == nil || len(destHash) != 16 {
		return
	}
	t.mutex.Lock()
	delete(t.pendingOutboundEstablish, pathMapKey(destHash))
	t.mutex.Unlock()
}

func (t *Transport) RegisterLink(linkID []byte, linkObj LinkInterface) {
	linkKey := hash16FromSlice(linkID)

	t.mutex.Lock()
	defer t.mutex.Unlock()

	t.links[linkKey] = linkObj
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Registered link", "link_id", debug.Hex(linkID))
	}
}

func (t *Transport) LinkCount() int {
	if t == nil {
		return 0
	}
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	return len(t.links)
}

func (t *Transport) CanAcceptIncomingLink() bool {
	if t == nil {
		return false
	}
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	return len(t.links)+t.incomingHandshakes < MaxRegisteredLinks
}

// BeginIncomingHandshake reserves one incoming handshake slot under
// MaxRegisteredLinks. Pair with EndIncomingHandshake after RegisterLink
// or when the request is rejected.
func (t *Transport) BeginIncomingHandshake() bool {
	if t == nil {
		return false
	}
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if len(t.links)+t.incomingHandshakes >= MaxRegisteredLinks {
		return false
	}
	t.incomingHandshakes++
	return true
}

// EndIncomingHandshake releases a slot taken by BeginIncomingHandshake.
func (t *Transport) EndIncomingHandshake() {
	if t == nil {
		return
	}
	t.mutex.Lock()
	if t.incomingHandshakes > 0 {
		t.incomingHandshakes--
	}
	t.mutex.Unlock()
}

// FindLink returns a registered link by link ID, or nil.
func (t *Transport) FindLink(linkID []byte) LinkInterface {
	if t == nil || len(linkID) == 0 {
		return nil
	}
	linkKey := hash16FromSlice(linkID)
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	return t.links[linkKey]
}

// MarkLinkPath records that the path row for linkID was installed by a
// link, so UnregisterLink can drop it at teardown.
func (t *Transport) MarkLinkPath(linkID []byte) {
	if t == nil || len(linkID) == 0 {
		return
	}
	t.mutex.Lock()
	t.linkPathKeys[hash16FromSlice(linkID)] = struct{}{}
	t.mutex.Unlock()
}

func (t *Transport) UnregisterLink(linkID []byte) {
	linkKey := hash16FromSlice(linkID)

	t.mutex.Lock()
	defer t.mutex.Unlock()

	delete(t.links, linkKey)
	if _, ok := t.linkPathKeys[linkKey]; ok {
		delete(t.linkPathKeys, linkKey)
		pk := pathMapKey(linkID)
		delete(t.paths, pk)
		delete(t.pathStates, pk)
	}
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Unregistered link", "link_id", debug.Hex(linkID))
	}
}

func (l *Link) OnConnected(cb func()) {
	l.connectedCb = cb
	if !l.establishedAt.IsZero() && cb != nil {
		cb()
	}
}

func (l *Link) OnDisconnected(cb func()) {
	l.disconnectedCb = cb
}

func (l *Link) GetRemoteIdentity() []byte {
	return l.remoteIdentity
}

func (l *Link) TrackPhyStats(track bool) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.physicalStats = track
}

func (l *Link) GetRSSI() int {
	return 0
}

func (l *Link) GetSNR() float64 {
	return 0
}

func (l *Link) GetQ() float64 {
	return 0
}

func (l *Link) SetResourceStrategy(strategy int) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	if strategy != AcceptNone && strategy != AcceptAll && strategy != AcceptApp {
		return errors.New("invalid resource strategy")
	}

	l.resourceStrategy = strategy
	return nil
}

func (l *Link) SetResourceStartedCallback(cb func(any)) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.resourceStartedCb = cb
}

func (l *Link) SetResourceConcludedCallback(cb func(any)) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.resourceConcludedCb = cb
}

func (l *Link) SetRemoteIdentifiedCallback(cb func(*Link, []byte)) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.remoteIdentifiedCb = cb
}

func (l *Link) HandleResource(resource any) bool {
	l.mutex.RLock()
	defer l.mutex.RUnlock()

	switch l.resourceStrategy {
	case AcceptNone:
		return false
	case AcceptAll:
		return true
	case AcceptApp:
		if l.resourceCb != nil {
			return l.resourceCb(resource)
		}
		return false
	default:
		return false
	}
}

// SetIdentity sets the identity for the Transport.
func (t *Transport) SetIdentity(id *identity.Identity) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.setTransportIdentityLocked(id)
}

// setTransportIdentityLocked updates transportIdentity and its cached hash.
// Caller must hold t.mutex when concurrent readers may observe the fields.
func (t *Transport) setTransportIdentityLocked(id *identity.Identity) {
	t.transportIdentity = id
	if id == nil {
		t.transportIDCache = nil
		return
	}
	t.transportIDCache = id.Hash()
}

// Start initializes the Transport.
func (t *Transport) Start() error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return nil
}

// LinkInterface is the channel-facing link API (status, RTT, send, proofs).
type LinkInterface interface {
	GetStatus() byte
	GetRTT() float64
	RTT() float64
	GetLinkID() []byte
	Send(data []byte) any
	Resend(packet any) error
	SetPacketTimeout(packet any, callback func(any), timeout time.Duration)
	SetPacketDelivered(packet any, callback func(any))
	HandleInbound(pkt *packet.Packet) error
	ValidateLinkProof(pkt *packet.Packet, networkIface common.NetworkInterface) error
	// LinkedNetworkInterface returns the bound outbound iface, or nil if unknown.
	LinkedNetworkInterface() common.NetworkInterface
}

func (l *Link) GetRTT() float64 {
	l.mutex.RLock()
	defer l.mutex.RUnlock()
	return l.rtt.Seconds()
}

func (l *Link) RTT() float64 {
	return l.GetRTT()
}

func (l *Link) Resend(p any) error {
	if pkt, ok := p.(*packet.Packet); ok {
		t := GetTransportInstance()
		if t == nil {
			return fmt.Errorf("transport not initialized")
		}
		return t.SendPacket(pkt)
	}
	return fmt.Errorf("invalid packet type")
}

func (l *Link) SetPacketTimeout(p any, callback func(any), timeout time.Duration) {
	if pkt, ok := p.(*packet.Packet); ok {
		time.AfterFunc(timeout, func() {
			callback(pkt)
		})
	}
}

func (l *Link) SetPacketDelivered(p any, callback func(any)) {
	if pkt, ok := p.(*packet.Packet); ok {
		l.mutex.Lock()
		l.rtt = time.Since(time.Now())
		l.mutex.Unlock()
		callback(pkt)
	}
}

func (l *Link) GetStatus() int {
	l.mutex.RLock()
	defer l.mutex.RUnlock()
	return l.status
}

func CreateAnnouncePacket(destHash []byte, identity *identity.Identity, appData []byte, destName string, hops byte, config *common.ReticulumConfig) ([]byte, error) {
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Creating announce packet", "destName", destName)
	}
	if debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "Announce packet input", "destHash", debug.Hex(destHash[:8]), "appData_len", len(appData), "hops", hops)
	}

	headerByte := byte(
		(0 << 7) |
			(0 << 6) |
			(0 << 5) |
			(0 << 4) |
			(0 << 2) |
			PacketTypeAnnounce,
	)

	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Created header byte", "header", fmt.Sprintf("0x%02x", headerByte), "hops", hops)
	}
	packet := []byte{headerByte, hops}
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Initial packet size", "bytes", len(packet))
	}

	if len(destHash) > 16 {
		destHash = destHash[:16]
	}
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding destination hash (16 bytes)", "hash", debug.Hex(destHash))
	}
	packet = append(packet, destHash...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding destination hash", "bytes", len(packet))
	}

	pubKey := identity.GetPublicKey()
	encKey := pubKey[:32]
	signKey := pubKey[32:]
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Full public key", "key", debug.Hex(pubKey))
	}

	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding encryption key (32 bytes)", "key", debug.Hex(encKey))
	}
	packet = append(packet, encKey...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding encryption key", "bytes", len(packet))
	}

	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding signing key (32 bytes)", "key", debug.Hex(signKey))
	}
	packet = append(packet, signKey...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding signing key", "bytes", len(packet))
	}

	nameHash := sha256.Sum256([]byte(destName))
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding name hash", "destName", destName, "hash", debug.Hex(nameHash[:AnnounceNameHashSize]), "size", AnnounceNameHashSize)
	}
	packet = append(packet, nameHash[:AnnounceNameHashSize]...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding name hash", "bytes", len(packet))
	}

	randomBytes := make([]byte, AnnounceRandomBytesLen)
	_, err := rand.Read(randomBytes) // #nosec G104
	if err != nil {
		debug.Log(debug.DebugError, "Failed to read random bytes", "error", err)
		return nil, err
	}
	timeBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(timeBytes, uint64(time.Now().Unix())) // #nosec G115
	tsSlice := timeBytes[8-AnnounceTimestampBytesLen:]
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding random hash", "random", debug.Hex(randomBytes), "time", debug.Hex(tsSlice), "size", AnnounceRandomHashSize)
	}
	packet = append(packet, randomBytes...)
	packet = append(packet, tsSlice...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding random hash", "bytes", len(packet))
	}

	nameBytes := []byte(destName)
	if len(nameBytes) > MsgpackBin8MaxLen || len(appData) > MsgpackBin8MaxLen {
		debug.Log(debug.DebugError, "announce name or app data exceeds msgpack bin8 limit", "nameLen", len(nameBytes), "appLen", len(appData))
		return nil, errors.New("announce name or app data exceeds msgpack bin8 limit")
	}
	appDataMsg := []byte{MsgpackArray2}

	appDataMsg = append(appDataMsg, MsgpackBin8, byte(len(nameBytes))) // #nosec G115 -- lengths checked against MsgpackBin8MaxLen
	appDataMsg = append(appDataMsg, nameBytes...)

	appDataMsg = append(appDataMsg, MsgpackBin8, byte(len(appData))) // #nosec G115 -- lengths checked against MsgpackBin8MaxLen
	appDataMsg = append(appDataMsg, appData...)

	signData := make([]byte, 0, len(destHash)+len(appDataMsg))
	signData = append(signData, destHash...)
	signData = append(signData, appDataMsg...)
	signature, err := identity.Sign(signData)
	if err != nil {
		return nil, fmt.Errorf("sign announce: %w", err)
	}
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Adding signature (64 bytes)", "signature", debug.Hex(signature))
	}
	packet = append(packet, signature...)
	if debug.Enabled(debug.DebugAll) {
		debug.Log(debug.DebugAll, "Packet size after adding signature", "bytes", len(packet))
	}

	packet = append(packet, appDataMsg...)
	if debug.Enabled(debug.DebugTrace) {
		debug.Log(debug.DebugTrace, "Final packet size", "bytes", len(packet))
	}
	if debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "appDataMsg", "len", len(appDataMsg))
	}

	if len(packet) > announce.PacketMTU {
		return nil, fmt.Errorf("announce packet size %d exceeds MTU %d", len(packet), announce.PacketMTU)
	}

	return packet, nil
}

func (t *Transport) GetInterfaces() map[string]common.NetworkInterface {
	t.mutex.RLock()
	defer t.mutex.RUnlock()

	interfaces := make(map[string]common.NetworkInterface, len(t.interfaces))
	maps.Copy(interfaces, t.interfaces)

	return interfaces
}

func (t *Transport) GetConfig() *common.ReticulumConfig {
	return t.config
}

func (t *Transport) RegisterReceipt(receipt *packet.PacketReceipt) {
	t.receiptsMutex.Lock()
	defer t.receiptsMutex.Unlock()
	t.receipts = append(t.receipts, receipt)
	if h := receipt.GetHash(); len(h) == 32 {
		var key [32]byte
		copy(key[:], h)
		t.receiptsByHash[key] = receipt
	}
	if debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "Registered packet receipt", "hash", debug.Hex(receipt.GetHash()[:8]))
	}
}

func (t *Transport) UnregisterReceipt(receipt *packet.PacketReceipt) {
	t.receiptsMutex.Lock()
	defer t.receiptsMutex.Unlock()

	if h := receipt.GetHash(); len(h) == 32 {
		var key [32]byte
		copy(key[:], h)
		delete(t.receiptsByHash, key)
	}
	for i, r := range t.receipts {
		if r == receipt {
			t.receipts = append(t.receipts[:i], t.receipts[i+1:]...)
			debug.Log(debug.DebugPackets, "Unregistered packet receipt")
			return
		}
	}
}

func (t *Transport) handleProofPacket(pkt *packet.Packet, iface common.NetworkInterface) {
	if debug.Enabled(debug.DebugPackets) {
		debug.Log(debug.DebugPackets, "Processing proof packet", "size", len(pkt.Data), "context", fmt.Sprintf("0x%02x", pkt.Context))
	}
	if !t.applyPacketFilter(pkt, iface) {
		return
	}
	t.maybeRememberPacketHash(pkt)

	if pkt.Context == packet.ContextLRProof {
		linkID := pkt.DestinationHash
		if len(linkID) > 16 {
			linkID = linkID[:16]
		}

		debug.Log(debug.DebugVerbose, "Received link proof packet", "link_id", debug.Hex(linkID), "data_len", len(pkt.Data))

		linkKey := hash16FromSlice(linkID)

		t.mutex.RLock()
		link, exists := t.links[linkKey]
		t.mutex.RUnlock()

		if exists && link != nil {
			debug.Log(debug.DebugVerbose, "Found link for proof, validating", "link_id", debug.Hex(linkID), "interface", iface.GetName())
			startTime := time.Now()
			if err := link.ValidateLinkProof(pkt, iface); err != nil {
				debug.Log(debug.DebugError, "Link proof validation failed", "error", err, "link_id", debug.Hex(linkID), "elapsed", time.Since(startTime).Seconds())
			} else {
				debug.Log(debug.DebugVerbose, "Link proof validated successfully", "link_id", debug.Hex(linkID), "elapsed", time.Since(startTime).Seconds())
			}
			return
		}
		if t.validateAndForwardLRProof(pkt, iface) {
			return
		}
		debug.Log(debug.DebugVerbose, "No link found for proof packet", "link_id", debug.Hex(linkID))
		return
	}

	if pkt.Context == packet.ContextResourcePRF {
		linkID := pkt.DestinationHash
		if len(linkID) > 16 {
			linkID = linkID[:16]
		}
		linkKey := hash16FromSlice(linkID)
		t.mutex.RLock()
		linkObj, exists := t.links[linkKey]
		t.mutex.RUnlock()
		if exists && linkObj != nil {
			if err := linkObj.HandleInbound(pkt); err != nil {
				debug.Log(debug.DebugError, "Resource proof handling failed", "error", err, "link_id", debug.Hex(linkID))
			}
			return
		}
		if len(pkt.Raw) > 0 && t.forwardLinkData(linkID, pkt.Raw, iface) {
			debug.Log(debug.DebugVerbose, "Relayed resource proof via link table", "link_id", debug.Hex(linkID), "interface", iface.GetName())
			return
		}
		debug.Log(debug.DebugVerbose, "No link found for resource proof packet", "link_id", debug.Hex(linkID))
		return
	}

	// Receipt proofs for packets on a link are addressed to the link id
	// (Python Link.prove_packet). Transport._inbound forwards every
	// non-LRPROOF packet in the link table, then returns. The reverse
	// table is keyed by the proved packet's truncated hash, so it cannot
	// carry these. A direct link send otherwise waits out its receipt.
	if pkt.DestinationType == packet.DestinationLink && len(pkt.Raw) > 0 {
		linkID := pkt.DestinationHash
		if len(linkID) > 16 {
			linkID = linkID[:16]
		}
		if t.forwardLinkData(linkID, pkt.Raw, iface) {
			debug.Log(debug.DebugVerbose, "Relayed link-addressed proof via link table",
				"link_id", debug.Hex(linkID),
				"interface", iface.GetName())
			return
		}
	}

	_ = t.forwardReverseProof(pkt, iface)

	var proofHash []byte
	if len(pkt.Data) == packet.ExplicitLength {
		proofHash = pkt.Data[:identity.HashLength/8]
		if debug.Enabled(debug.DebugPackets) {
			debug.Log(debug.DebugPackets, "Explicit proof", "hash", debug.Hex(proofHash[:8]))
		}
	} else {
		debug.Log(debug.DebugPackets, "Implicit proof")
	}

	// Explicit proofs carry the full packet hash, so they resolve against
	// the hash index instead of scanning every outstanding receipt.
	if len(proofHash) == 32 {
		var key [32]byte
		copy(key[:], proofHash)
		t.receiptsMutex.RLock()
		receipt := t.receiptsByHash[key]
		t.receiptsMutex.RUnlock()
		if receipt != nil && receipt.ValidateProofPacket(pkt) {
			debug.Log(debug.DebugPackets, "Proof validated for receipt")
			t.UnregisterReceipt(receipt)
			return
		}
		debug.Log(debug.DebugPackets, "No matching receipt for proof")
		return
	}

	t.receiptsMutex.RLock()
	receipts := make([]*packet.PacketReceipt, len(t.receipts))
	copy(receipts, t.receipts)
	t.receiptsMutex.RUnlock()

	for _, receipt := range receipts {
		if receipt.ValidateProofPacket(pkt) {
			debug.Log(debug.DebugPackets, "Proof validated for receipt")
			t.UnregisterReceipt(receipt)
			return
		}
	}

	debug.Log(debug.DebugPackets, "No matching receipt for proof")
}
