// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package destination

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.quad4.io/libraries/msgpack/v5/pkg/msgpack"
	"git.quad4.io/reticulum/Reticulum-Go/internal/storage"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/announce"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/cryptography"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/securemem"
)

// PacketCallback handles plaintext delivered to a destination.
type PacketCallback = common.PacketCallback

// ProofRequestedCallback is invoked when the stack requests an app-level proof.
type ProofRequestedCallback = common.ProofRequestedCallback

// LinkEstablishedCallback is invoked when an inbound or outbound link is ready.
type LinkEstablishedCallback = common.LinkEstablishedCallback

// ResponseGeneratorFunc builds a request-handler response payload.
type ResponseGeneratorFunc func(path string, data []byte, requestID []byte, linkID []byte, remoteIdentity *identity.Identity, requestedAt int64) any

// RequestHandler binds a path to a response generator and allow policy.
type RequestHandler struct {
	Path              string
	ResponseGenerator ResponseGeneratorFunc
	AllowMode         byte
	AllowedList       [][]byte
	AutoCompress      bool
}

// Transport is the subset of transport.Transport needed by Destination.
type Transport interface {
	GetConfig() *common.ReticulumConfig
	GetInterfaces() map[string]common.NetworkInterface
	RegisterDestination(hash []byte, dest any)
}

// IncomingLinkHandler builds a link from an inbound link-request packet.
type IncomingLinkHandler func(pkt *packet.Packet, dest *Destination, transport any, networkIface common.NetworkInterface) (any, error)

var incomingLinkHandler IncomingLinkHandler

// RegisterIncomingLinkHandler installs the package-level inbound link handler.
// Pass nil to clear it (tests and destinations without link support).
func RegisterIncomingLinkHandler(handler IncomingLinkHandler) {
	incomingLinkHandler = handler
}

// Destination is a named Reticulum endpoint bound to an identity.
type Destination struct {
	identity  *identity.Identity
	direction byte
	destType  byte
	appName   string
	aspects   []string
	hashValue []byte
	transport Transport

	acceptsLinks  bool
	proofStrategy byte

	packetCallback PacketCallback
	proofCallback  ProofRequestedCallback
	linkCallback   LinkEstablishedCallback

	ratchetsEnabled   bool
	ratchetPath       string
	ratchetCount      int
	ratchetInterval   int
	enforceRatchets   bool
	latestRatchetTime time.Time
	latestRatchetID   []byte
	ratchets          []*securemem.Buf
	ratchetFileLock   sync.Mutex

	groupKey *securemem.Buf

	defaultAppData []byte
	mutex          sync.RWMutex

	// RNS 1.6.0 destination stamps (set_value / _link_cost / stamp fields).
	targetValue float64
	linkCost    float64
	linkCostSet bool
	stamp       []byte
	stampValue  float64
	stampGenMu  sync.Mutex

	announceTimebase int64
	timebaseDeferred bool
	// timebaseGen invalidates a deferred retry when a backward clock step
	// already emitted the one announce that step is allowed to send.
	timebaseGen uint64

	stampWarming atomic.Bool

	requestHandlers map[string]*RequestHandler

	// maxRequestSize limits accepted inbound request plaintext size when set
	// (RNS 1.4.1). Negative means unset (unlimited).
	maxRequestSize int
	maxRequestSet  bool
}

// New creates a Destination for appName and optional aspects.
// Direction In requires a non-nil transport so inbound packets can register.
func New(id *identity.Identity, direction byte, destType byte, appName string, transport Transport, aspects ...string) (*Destination, error) {
	debug.Log(debug.DebugVerbose, "Creating new destination", "app", appName, "type", destType, "direction", direction)

	if id == nil && destType != Plain {
		debug.Log(debug.DebugError, "Cannot create destination: identity is nil for non-Plain destination")
		return nil, errors.New("identity cannot be nil for non-Plain destination")
	}
	if err := ValidateNameParts(appName, aspects...); err != nil {
		return nil, err
	}
	if (direction&In) != 0 && transport == nil {
		return nil, common.ErrDestTransportRequiredForIn
	}

	// accept_link_requests defaults to True in Python RNS Destination.__init__
	// (RNS 1.5.x). The flag is enforced at link request dispatch, so
	// destinations that must refuse links call AcceptsLinks(false).
	d := &Destination{
		identity:        id,
		direction:       direction,
		destType:        destType,
		appName:         appName,
		aspects:         aspects,
		transport:       transport,
		acceptsLinks:    true,
		proofStrategy:   ProveNone,
		ratchetCount:    RatchetCount,
		ratchetInterval: RatchetInterval,
		requestHandlers: make(map[string]*RequestHandler),
	}

	// Generate destination hash
	d.hashValue = d.calculateHash()
	debug.Log(debug.DebugVerbose, "Created destination with hash", "hash", fmt.Sprintf("%x", d.hashValue))

	// Load a persisted destination stamp (RNS 1.6.0) when stamping is on.
	d.loadDestinationStamp(d.stampsSettingsLocked())

	// Auto-register with transport if direction is In
	if (direction & In) != 0 {
		transport.RegisterDestination(d.hashValue, d)
		debug.Log(debug.DebugVerbose, "Destination auto-registered with transport", "hash", fmt.Sprintf("%x", d.hashValue))
	}

	return d, nil
}

// FromHash creates a destination from a known hash (e.g., from an announce).
// This is used by clients to create destination objects for servers they've discovered.
func FromHash(hash []byte, id *identity.Identity, destType byte, transport Transport) (*Destination, error) {
	debug.Log(debug.DebugVerbose, "Creating destination from hash", "hash", fmt.Sprintf("%x", hash))

	if id == nil && destType != Plain {
		debug.Log(debug.DebugError, "Cannot create destination: identity is nil for non-Plain destination")
		return nil, errors.New("identity cannot be nil for non-Plain destination")
	}

	d := &Destination{
		identity:        id,
		direction:       Out,
		destType:        destType,
		hashValue:       hash,
		transport:       transport,
		acceptsLinks:    true,
		proofStrategy:   ProveNone,
		ratchetCount:    RatchetCount,
		ratchetInterval: RatchetInterval,
		requestHandlers: make(map[string]*RequestHandler),
	}

	debug.Log(debug.DebugVerbose, "Created destination from hash", "hash", fmt.Sprintf("%x", hash))
	return d, nil
}

func (d *Destination) calculateHash() []byte {
	return Hash(d.identity, d.appName, d.aspects...)
}

// ExpandAppName builds the dotted destination name used in hashing.
func ExpandAppName(appName string, aspects ...string) string {
	return identity.ExpandAppName(appName, aspects...)
}

// ValidateNameParts rejects dots in app names and aspects, matching Python
// RNS.Destination. Dots would otherwise make expand_name / ParseName ambiguous.
func ValidateNameParts(appName string, aspects ...string) error {
	if appName == "" {
		return errors.New("app name required")
	}
	if strings.Contains(appName, ".") {
		return errors.New("dots can't be used in app names")
	}
	for _, aspect := range aspects {
		if strings.Contains(aspect, ".") {
			return errors.New("dots can't be used in aspects")
		}
	}
	return nil
}

// ParseName splits a dotted destination name into app name and aspects.
func ParseName(full string) (appName string, aspects []string, err error) {
	return identity.ParseDestinationName(full)
}

// Hash computes a 16-byte destination hash from identity and app name aspects.
func Hash(id *identity.Identity, appName string, aspects ...string) []byte {
	return identity.DestinationHash(id, appName, aspects...)
}

// HashFromIdentityHash computes a destination hash from a 16-byte identity
// hash and app name aspects. Python Destination.hash accepts either an
// Identity or a truncated identity hash.
func HashFromIdentityHash(identityHash []byte, appName string, aspects ...string) []byte {
	return identity.HashFromIdentityHash(identityHash, appName, aspects...)
}

// HashFromNameAndIdentity hashes a dotted name such as
// rnstransport.remote.management with a truncated identity hash, matching
// Python Destination.hash_from_name_and_identity.
func HashFromNameAndIdentity(fullName string, identityHash []byte) []byte {
	return identity.HashFromNameAndIdentity(fullName, identityHash)
}

// ExpandName returns appName joined with aspects using dots.
func (d *Destination) ExpandName() string {
	return ExpandAppName(d.appName, d.aspects...)
}

// sameSecondAnnounce defers or drops a non-path-response announce that
// would reuse the unix second already written into the last random hash.
// Caller holds d.mutex. On a defer or a drop the mutex is released and
// the caller returns nil. One timer retries the deferred announce.
func (d *Destination) sameSecondAnnounce(pathResponse bool, tag []byte, attached common.NetworkInterface) bool {
	now := time.Now().Unix()
	if !pathResponse && d.announceTimebase != 0 && now < d.announceTimebase && d.announceTimebase-now > announceTimebaseMaxSkew {
		// The stored second is in the future. Drop any retry that was
		// waiting on it and let this call emit once under the new clock.
		d.timebaseGen++
		d.timebaseDeferred = false
		d.announceTimebase = 0
		debug.Log(debug.DebugVerbose, "Announce timebase reset after backward clock step", "name", d.ExpandName())
	}
	if pathResponse || d.announceTimebase == 0 || now > d.announceTimebase {
		return false
	}
	name := d.ExpandName()
	if d.timebaseDeferred {
		d.mutex.Unlock()
		debug.Log(debug.DebugWarning, "Timebase-equivalent announce emission with already deferred announce attempted, dropping", "name", name)
		return true
	}
	d.timebaseGen++
	gen := d.timebaseGen
	d.timebaseDeferred = true
	tagCopy := append([]byte(nil), tag...)
	d.mutex.Unlock()
	debug.Log(debug.DebugVerbose, "Deferring timebase-equivalent announce", "name", name)
	time.AfterFunc(announceTimebaseDefer, func() {
		d.mutex.Lock()
		if d.timebaseGen != gen {
			d.mutex.Unlock()
			return
		}
		d.timebaseDeferred = false
		d.mutex.Unlock()
		if err := d.Announce(false, tagCopy, attached); err != nil {
			debug.Log(debug.DebugError, "Deferred announce failed", "error", err, "name", name)
		}
	})
	return true
}

// Announce builds and sends an announce packet on registered interfaces.
// Returns ErrDestTransportNotSet, ErrDestAnnounceRequiresIn,
// ErrDestAnnounceNoInterfaces, or ErrDestAnnounceNoWritable when no usable
// outbound path exists. Access-point interfaces are skipped on unattached
// local origin, same as Python Transport.outbound.
func (d *Destination) Announce(pathResponse bool, tag []byte, attachedInterface common.NetworkInterface) error {
	// Build the signed packet under the lock, but send after releasing it:
	// a wedged interface write must not stall every other destination op.
	d.mutex.Lock()

	debug.Log(debug.DebugVerbose, "Announcing destination", "name", d.ExpandName(), "path_response", pathResponse)

	if d.destType != Single {
		d.mutex.Unlock()
		return errors.New("only SINGLE destination types can be announced")
	}
	if d.direction&In == 0 {
		d.mutex.Unlock()
		return common.ErrDestAnnounceRequiresIn
	}

	if d.transport == nil {
		d.mutex.Unlock()
		return common.ErrDestTransportNotSet
	}
	if d.sameSecondAnnounce(pathResponse, tag, attachedInterface) {
		return nil
	}

	appData := d.defaultAppData

	var ratchetPub []byte
	if d.ratchetsEnabled {
		if err := d.rotateRatchetsLocked(); err != nil {
			d.mutex.Unlock()
			return err
		}
		ratchetPub = d.currentRatchetPublicLocked()
		if len(ratchetPub) > 0 {
			identity.RememberRatchet(append([]byte(nil), d.hashValue...), ratchetPub)
		}
	}

	// RNS 1.6.0 destination stamps: when stamping is enabled and no stamp
	// exists yet, defer emission to the background stamper so Announce()
	// does not block on generation.
	settings := d.stampsSettingsLocked()
	var announceStamp []byte
	var announceLRCost float64
	if settings.StampDestinations {
		if len(d.stamp) == 0 {
			d.mutex.Unlock()
			// tag can alias a pooled inbound packet buffer that is recycled
			// once the packet job completes. The deferred emit needs its own
			// copy.
			if enqueueStampedAnnounce(stampJob{dest: d, pathResponse: pathResponse, tag: append([]byte(nil), tag...), attachedIface: attachedInterface}) {
				return nil
			}
			// Stamper queue full: fall through to inline generation.
			d.mutex.Lock()
		}
		d.mutex.Unlock()
		ok := d.awaitStamp(context.Background(), settings)
		d.mutex.Lock()
		if !ok {
			d.mutex.Unlock()
			return errors.New("could not generate destination stamp, announce emission cancelled")
		}
		announceStamp = append([]byte(nil), d.stamp...)
		announceLRCost = d.getLinkCostLocked(settings)
	}

	// Create announce packet using announce package
	announceObj, err := announce.New(d.identity, d.hashValue, d.ExpandName(), appData, pathResponse, d.transport.GetConfig())
	if err != nil {
		d.mutex.Unlock()
		return fmt.Errorf("failed to create announce: %w", err)
	}
	announceObj.SetRatchetPublic(ratchetPub)
	if len(announceStamp) > 0 {
		announceObj.SetStamp(announceStamp, announceLRCost)
	}

	packet, err := announceObj.GetPacket()
	if err != nil {
		d.mutex.Unlock()
		return fmt.Errorf("failed to create announce packet: %w", err)
	}
	d.announceTimebase = time.Now().Unix()
	transport := d.transport
	d.mutex.Unlock()

	if pathResponse && tag != nil {
		debug.Log(debug.DebugVerbose, "Sending path response announce", "tag", fmt.Sprintf("%x", tag))
	}

	var lastErr error
	sent := 0
	if attachedInterface != nil {
		if localAnnounceAllowed(attachedInterface, attachedInterface) && transportAllowsLocalIFAC(transport, attachedInterface) {
			debug.Log(debug.DebugVerbose, "Sending announce to attached interface", "name", attachedInterface.GetName())
			if err := attachedInterface.Send(packet, ""); err != nil {
				debug.Log(debug.DebugError, "Failed to send announce on attached interface", "error", err)
				lastErr = err
			} else {
				sent++
			}
		} else if !transportAllowsLocalIFAC(transport, attachedInterface) {
			debug.Log(debug.DebugVerbose, "ifac_only skipped announce on an interface without IFAC", "name", attachedInterface.GetName())
		} else if !common.InterfaceAllowsOutgoing(attachedInterface) {
			debug.Log(debug.DebugVerbose, "Skipping announce on receive-only attached interface", "name", attachedInterface.GetName())
		}
	} else {
		interfaces := transport.GetInterfaces()
		if len(interfaces) == 0 {
			return common.ErrDestAnnounceNoInterfaces
		}
		for name, iface := range interfaces {
			if !localAnnounceAllowed(iface, nil) {
				if iface != nil && !common.InterfaceAllowsOutgoing(iface) {
					debug.Log(debug.DebugVerbose, "Skipping announce on receive-only interface", "name", name)
				} else if iface != nil && iface.GetMode() == common.IFModeAccessPoint {
					debug.Log(debug.DebugVerbose, "Skipping announce on access-point interface", "name", name)
				}
				continue
			}
			if !transportAllowsLocalIFAC(transport, iface) {
				debug.Log(debug.DebugVerbose, "ifac_only skipped announce on an interface without IFAC", "name", name)
				continue
			}
			debug.Log(debug.DebugVerbose, "Sending announce to interface", "name", name)
			if err := iface.Send(packet, ""); err != nil {
				debug.Log(debug.DebugError, "Failed to send announce on interface", "name", name, "error", err)
				lastErr = err
				continue
			}
			sent++
		}
	}

	if lastErr != nil {
		return lastErr
	}
	if sent == 0 {
		return common.ErrDestAnnounceNoWritable
	}
	return nil
}

func localAnnounceAllowed(iface, attached common.NetworkInterface) bool {
	if iface == nil {
		return false
	}
	if attached != nil && iface != attached {
		return false
	}
	if !iface.IsEnabled() || !iface.IsOnline() {
		return false
	}
	if !common.InterfaceAllowsOutgoing(iface) {
		return false
	}
	if attached == nil && iface.GetMode() == common.IFModeAccessPoint {
		return false
	}
	return true
}

type localIFACGate interface {
	AllowLocalIFACEgress(common.NetworkInterface) bool
}

func transportAllowsLocalIFAC(tr Transport, iface common.NetworkInterface) bool {
	gate, ok := tr.(localIFACGate)
	if !ok || gate == nil {
		return true
	}
	return gate.AllowLocalIFACEgress(iface)
}

// AcceptsLinks marks whether this destination should accept incoming links.
// AcceptsLinks(true) registers the destination with transport if one is set.
// Direction In already auto-registers in New. AcceptsLinks(false) makes the
// destination silently drop inbound link requests. It clears the flag only
// and does not unregister the destination from transport, which also routes
// inbound data packets.
func (d *Destination) AcceptsLinks(accepts bool) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.acceptsLinks = accepts

	if accepts && d.transport != nil {
		d.transport.RegisterDestination(d.hashValue, d)
		debug.Log(debug.DebugVerbose, "Destination registered with transport for link requests", "hash", fmt.Sprintf("%x", d.hashValue))
		return
	}
	if !accepts {
		debug.Log(debug.DebugWarning, common.MsgDestAcceptsLinksFalseOnly)
	}
}

func (d *Destination) SetLinkEstablishedCallback(callback common.LinkEstablishedCallback) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.linkCallback = callback
}

func (d *Destination) GetLinkCallback() common.LinkEstablishedCallback {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.linkCallback
}

func (d *Destination) HandleIncomingLinkRequest(pkt any, transport any, networkIface common.NetworkInterface) error {
	debug.Log(debug.DebugVerbose, "Handling incoming link request for destination", "hash", fmt.Sprintf("%x", d.GetHash()))

	pktObj, ok := pkt.(*packet.Packet)
	if !ok {
		return errors.New("invalid packet type")
	}

	// Python RNS Destination.incoming_link_request drops the request when
	// accept_link_requests is False. Drop silently like upstream rather than
	// erroring, so a refused destination is not a per-packet error log source.
	d.mutex.RLock()
	accepts := d.acceptsLinks
	d.mutex.RUnlock()
	if !accepts {
		debug.Log(debug.DebugVerbose, "Destination does not accept link requests. Dropping",
			"hash", fmt.Sprintf("%x", d.GetHash()))
		return nil
	}

	if incomingLinkHandler == nil {
		return common.ErrDestNoIncomingLinkHandler
	}

	_, err := incomingLinkHandler(pktObj, d, transport, networkIface)
	if err != nil {
		return fmt.Errorf("failed to handle link request: %w", err)
	}

	// Note: For responders, the link established callback is now handled
	// within the Link lifecycle (in handleRTTPacket) to ensure the link
	// is actually active before the application is notified.

	return nil
}

func (d *Destination) SetPacketCallback(callback common.PacketCallback) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.packetCallback = callback
}

func (d *Destination) Receive(pkt *packet.Packet, iface common.NetworkInterface) bool {
	if pkt != nil && pkt.PacketType == packet.PacketTypeLinkReq {
		debug.Log(debug.DebugVerbose, "Received link request for destination")
		if err := d.HandleIncomingLinkRequest(pkt, d.transport, iface); err != nil {
			debug.Log(debug.DebugError, "Failed to handle incoming link request", "error", err)
		}
		return false
	}

	d.mutex.RLock()
	callback := d.packetCallback
	d.mutex.RUnlock()

	if callback == nil {
		debug.Log(debug.DebugVerbose, common.MsgDestNoPacketCallback, "hash", fmt.Sprintf("%x", d.GetHash()))
		return false
	}

	plaintext, err := d.Decrypt(pkt.Data)
	if err != nil {
		debug.Log(debug.DebugWarning, "Failed to decrypt packet data", "error", err)
		return false
	}

	debug.Log(debug.DebugVerbose, "Destination received packet", "bytes", len(plaintext))

	callback(plaintext, iface)
	return true
}

func (d *Destination) SetProofRequestedCallback(callback common.ProofRequestedCallback) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.proofCallback = callback
}

func (d *Destination) SetProofStrategy(strategy byte) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.proofStrategy = strategy
}

// SetMaxRequestSize sets the maximum accepted inbound request size in bytes
// (RNS 1.4.1 Destination.set_max_request_size). Zero allows empty requests only.
func (d *Destination) SetMaxRequestSize(maxRequestSize int) error {
	if maxRequestSize < 0 {
		return errors.New("maximum request size cannot be negative")
	}
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.maxRequestSize = maxRequestSize
	d.maxRequestSet = true
	return nil
}

// MaxRequestSize returns the configured limit and whether one was set.
func (d *Destination) MaxRequestSize() (int, bool) {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	if !d.maxRequestSet {
		return 0, false
	}
	return d.maxRequestSize, true
}

// ProofStrategy returns the configured proof strategy.
func (d *Destination) ProofStrategy() byte {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.proofStrategy
}

// ProofRequestedCallback returns the app proof callback, if any.
func (d *Destination) ProofRequestedCallback() common.ProofRequestedCallback {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.proofCallback
}

// CreateKeys generates a 64-byte GROUP Token key. Matches Python Destination.create_keys.
func (d *Destination) CreateKeys() error {
	if d.destType == Plain {
		return errors.New("a plain destination does not hold any keys")
	}
	if d.destType == Single {
		return errors.New("a single destination holds keys through an Identity instance")
	}
	if d.destType != Group {
		return errors.New("unsupported destination type for create keys")
	}
	key, err := cryptography.GenerateTokenKey()
	if err != nil {
		return err
	}
	defer securemem.WipeBytes(key)
	return d.storeGroupKey(key)
}

// LoadPrivateKey loads a 32-byte or 64-byte GROUP Token key.
// Matches Python Destination.load_private_key.
func (d *Destination) LoadPrivateKey(key []byte) error {
	if d.destType == Plain {
		return errors.New("a plain destination does not hold any keys")
	}
	if d.destType == Single {
		return errors.New("a single destination holds keys through an Identity instance")
	}
	if d.destType != Group {
		return errors.New("unsupported destination type for load private key")
	}
	if len(key) != cryptography.TokenKeySize && len(key) != cryptography.TokenKeySize128 {
		return errors.New("token key must be 32 or 64 bytes")
	}
	return d.storeGroupKey(key)
}

// GetPrivateKey returns a copy of the GROUP Token key.
// Matches Python Destination.get_private_key.
func (d *Destination) GetPrivateKey() ([]byte, error) {
	if d.destType == Plain {
		return nil, errors.New("a plain destination does not hold any keys")
	}
	if d.destType == Single {
		return nil, errors.New("a single destination holds keys through an Identity instance")
	}
	key := d.groupKeyCopy()
	if len(key) == 0 {
		return nil, errors.New("no private key held by GROUP destination. Did you create or load one?")
	}
	return key, nil
}

func (d *Destination) storeGroupKey(key []byte) error {
	buf, err := securemem.New(len(key))
	if err != nil {
		return err
	}
	if err := buf.CopyFrom(key); err != nil {
		_ = buf.Close()
		return err
	}
	d.mutex.Lock()
	old := d.groupKey
	d.groupKey = buf
	d.mutex.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (d *Destination) groupKeyCopy() []byte {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	if d.groupKey == nil {
		return nil
	}
	return d.groupKey.CopyOut()
}

func (d *Destination) EnableRatchets(path string) bool {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	if path == "" {
		debug.Log(debug.DebugError, "No ratchet file path specified")
		return false
	}

	d.ratchetsEnabled = true
	d.ratchetPath = path
	d.latestRatchetTime = time.Time{} // Zero time to force rotation

	// Load or initialize ratchets. A present but unreadable file means lost
	// forward secrecy material, not a fresh start. Refusing to overwrite it
	// keeps the corrupt file for recovery instead of wiping the keys.
	if err := d.reloadRatchets(); err != nil {
		debug.Log(debug.DebugError, "Failed to load ratchets", "error", err)
		if _, statErr := os.Stat(d.ratchetPath); statErr == nil {
			return false
		}
		d.ratchets = make([]*securemem.Buf, 0)
		if err := d.persistRatchets(); err != nil {
			debug.Log(debug.DebugError, "Failed to create initial ratchet file", "error", err)
			return false
		}
	}

	debug.Log(debug.DebugInfo, "Ratchets enabled", "path", path)
	return true
}

// EnableRatchetsInMemory enables forward-secrecy ratchets without writing to
// disk. Suitable for InMemoryStorage and ephemeral embedders.
func (d *Destination) EnableRatchetsInMemory() bool {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	d.ratchetsEnabled = true
	d.ratchetPath = ""
	d.latestRatchetTime = time.Time{}
	d.ratchets = make([]*securemem.Buf, 0)

	debug.Log(debug.DebugInfo, "Ratchets enabled in memory")
	return true
}

func (d *Destination) EnforceRatchets() {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.enforceRatchets = true
}

func (d *Destination) SetRetainedRatchets(count int) bool {
	if count < 1 {
		return false
	}

	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.ratchetCount = count
	return true
}

func (d *Destination) SetRatchetInterval(interval int) bool {
	if interval < 1 {
		return false
	}

	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.ratchetInterval = interval
	return true
}

func (d *Destination) SetDefaultAppData(data []byte) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.defaultAppData = data
}

func (d *Destination) ClearDefaultAppData() {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.defaultAppData = nil
}

func (d *Destination) RegisterRequestHandler(path string, responseGen func(string, []byte, []byte, []byte, *identity.Identity, int64) []byte, allow byte, allowedList [][]byte) error {
	wrapped := func(p string, data []byte, requestID []byte, linkID []byte, remoteIdentity *identity.Identity, requestedAt int64) any {
		out := responseGen(p, data, requestID, linkID, remoteIdentity, requestedAt)
		if out == nil {
			return nil
		}
		return out
	}
	return d.RegisterRequestHandlerAny(path, wrapped, allow, allowedList)
}

func (d *Destination) RegisterRequestHandlerAny(path string, responseGen ResponseGeneratorFunc, allow byte, allowedList [][]byte) error {
	if path == "" {
		return errors.New("path cannot be empty")
	}

	if allow != AllowNone && allow != AllowAll && allow != AllowList {
		return errors.New("invalid allow mode")
	}

	if allow == AllowList && len(allowedList) == 0 {
		return errors.New("allowed list required for AllowList mode")
	}

	d.mutex.Lock()
	defer d.mutex.Unlock()

	d.requestHandlers[path] = &RequestHandler{
		Path:              path,
		ResponseGenerator: responseGen,
		AllowMode:         allow,
		AllowedList:       allowedList,
	}

	return nil
}

func (d *Destination) DeregisterRequestHandler(path string) bool {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	if _, exists := d.requestHandlers[path]; exists {
		delete(d.requestHandlers, path)
		return true
	}
	return false
}

// HasRequestHandlers reports whether any request handlers are registered.
func (d *Destination) HasRequestHandlers() bool {
	if d == nil {
		return false
	}
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return len(d.requestHandlers) > 0
}

func (d *Destination) GetRequestHandler(pathHash []byte) func([]byte, []byte, []byte, []byte, *identity.Identity, time.Time) any {
	d.mutex.RLock()
	defer d.mutex.RUnlock()

	for _, handler := range d.requestHandlers {
		handlerPathHash := identity.TruncatedHash([]byte(handler.Path))
		if string(handlerPathHash) == string(pathHash) {
			return func(pathHash []byte, data []byte, requestID []byte, linkID []byte, remoteIdentity *identity.Identity, requestedAt time.Time) any {
				allowed := false
				if handler.AllowMode == AllowAll {
					allowed = true
				} else if handler.AllowMode == AllowList && remoteIdentity != nil {
					remoteHash := remoteIdentity.Hash()
					for _, allowedHash := range handler.AllowedList {
						if string(remoteHash) == string(allowedHash) {
							allowed = true
							break
						}
					}
				}

				if !allowed {
					return nil
				}

				return handler.ResponseGenerator(handler.Path, data, requestID, linkID, remoteIdentity, requestedAt.Unix())
			}
		}
	}
	return nil
}

func (d *Destination) HandleRequest(path string, data []byte, requestID []byte, linkID []byte, remoteIdentity *identity.Identity, requestedAt int64) []byte {
	d.mutex.RLock()
	handler, exists := d.requestHandlers[path]
	d.mutex.RUnlock()

	if !exists {
		debug.Log(debug.DebugVerbose, common.MsgDestNoRequestHandler, "path", path)
		return []byte(">Not Found\n\nThe requested resource was not found.")
	}

	allowed := false
	if handler.AllowMode == AllowAll {
		allowed = true
	} else if handler.AllowMode == AllowList && remoteIdentity != nil {
		remoteHash := remoteIdentity.Hash()
		for _, allowedHash := range handler.AllowedList {
			if string(remoteHash) == string(allowedHash) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		debug.Log(debug.DebugVerbose, "Request denied by allow mode", "path", path)
		return []byte(">Not Found\n\nThe requested resource was not found.")
	}

	debug.Log(debug.DebugVerbose, "Calling request handler", "path", path)
	result := handler.ResponseGenerator(path, data, requestID, linkID, remoteIdentity, requestedAt)
	if result == nil {
		return []byte(">Not Found\n\nThe requested resource was not found.")
	}
	if b, ok := result.([]byte); ok {
		return b
	}
	encoded, err := msgpack.Marshal(result)
	if err != nil {
		debug.Log(debug.DebugError, "Failed to msgpack-encode handler response", "path", path, "error", err)
		return []byte(">Not Found\n\nThe requested resource was not found.")
	}
	return encoded
}

func (d *Destination) Encrypt(plaintext []byte) ([]byte, error) {
	if d.destType == Plain {
		debug.Log(debug.DebugVerbose, "Using plaintext transmission for Plain destination")
		return plaintext, nil
	}

	if d.identity == nil {
		debug.Log(debug.DebugWarning, "Cannot encrypt: no identity available")
		return nil, errors.New("no identity available for encryption")
	}

	debug.Log(debug.DebugVerbose, "Encrypting bytes for destination", "bytes", len(plaintext), "destType", d.destType)

	switch d.destType {
	case Single:
		var ratchetBuf [identity.RatchetSize / 8]byte
		n := identity.CopyRatchet(d.hashValue, ratchetBuf[:])
		if n > 0 {
			selectedRatchet := ratchetBuf[:n]
			rid := d.identity.GetRatchetID(selectedRatchet)
			d.setLatestRatchetID(rid)
			debug.Log(debug.DebugVerbose, "Encrypting for single recipient with ratchet", "ratchet_id", fmt.Sprintf("%x", rid))
			return d.identity.Encrypt(plaintext, selectedRatchet)
		}
		debug.Log(debug.DebugVerbose, "Encrypting for single recipient with identity key")
		return d.identity.Encrypt(plaintext, nil)
	case Group:
		key := d.groupKeyCopy()
		if len(key) == 0 {
			return nil, errors.New("no private key held by GROUP destination. Did you create or load one?")
		}
		defer securemem.WipeBytes(key)
		debug.Log(debug.DebugVerbose, "Encrypting for group destination")
		return cryptography.EncryptToken(key, plaintext)
	default:
		debug.Log(debug.DebugWarning, "Unsupported destination type for encryption", "destType", d.destType)
		return nil, errors.New("unsupported destination type for encryption")
	}
}

func (d *Destination) Decrypt(ciphertext []byte) ([]byte, error) {
	if d.destType == Plain {
		return ciphertext, nil
	}

	if d.destType == Group {
		key := d.groupKeyCopy()
		if len(key) == 0 {
			return nil, errors.New("no private key held by GROUP destination. Did you create or load one?")
		}
		defer securemem.WipeBytes(key)
		return cryptography.DecryptToken(key, ciphertext)
	}

	if d.identity == nil {
		return nil, errors.New("no identity available for decryption")
	}

	ratchetReceiver := &common.RatchetIDReceiver{}
	d.mutex.RLock()
	enforceRatchets := d.enforceRatchets
	ratchets := d.ratchetViewsLocked()
	if len(ratchets) == 0 {
		d.mutex.RUnlock()
		plaintext, err := d.identity.Decrypt(ciphertext, nil, enforceRatchets, ratchetReceiver)
		if err != nil {
			return nil, err
		}
		d.setLatestRatchetID(ratchetReceiver.LatestRatchetID)
		return plaintext, nil
	}
	plaintext, err := d.identity.Decrypt(ciphertext, ratchets, enforceRatchets, ratchetReceiver)
	d.mutex.RUnlock()
	if err != nil {
		debug.Log(debug.DebugWarning, "Decryption with ratchets failed, reloading ratchets from storage and retrying", "error", err)
		d.mutex.Lock()
		reloadErr := d.reloadRatchets()
		d.mutex.Unlock()
		if reloadErr != nil {
			debug.Log(debug.DebugError, "Failed to reload ratchets for retry", "error", reloadErr)
			return nil, err
		}
		ratchets = d.GetRatchets()
		plaintext, err = d.identity.Decrypt(ciphertext, ratchets, enforceRatchets, ratchetReceiver)
		if err != nil {
			return nil, err
		}
		debug.Log(debug.DebugVerbose, "Decryption succeeded after ratchet reload")
	}

	d.setLatestRatchetID(ratchetReceiver.LatestRatchetID)
	return plaintext, nil
}

// setLatestRatchetID records the ratchet ID used by the most recent successful
// decryption, or clears it when identity-key decryption was used instead.
func (d *Destination) setLatestRatchetID(id []byte) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.latestRatchetID = id
}

func (d *Destination) Sign(data []byte) ([]byte, error) {
	if d.identity == nil {
		return nil, errors.New("no identity available")
	}
	return d.identity.Sign(data)
}

func (d *Destination) GetPublicKey() []byte {
	if d.identity == nil {
		return nil
	}
	return d.identity.GetPublicKey()
}

func (d *Destination) GetIdentity() *identity.Identity {
	return d.identity
}

func (d *Destination) GetType() byte {
	return d.destType
}

func (d *Destination) GetHash() []byte {
	d.mutex.RLock()
	if d.hashValue != nil {
		h := d.hashValue
		d.mutex.RUnlock()
		return h
	}
	d.mutex.RUnlock()

	d.mutex.Lock()
	defer d.mutex.Unlock()
	if d.hashValue == nil {
		d.hashValue = d.calculateHash()
	}
	return d.hashValue
}

func (d *Destination) persistRatchets() error {
	d.ratchetFileLock.Lock()
	defer d.ratchetFileLock.Unlock()

	if !d.ratchetsEnabled {
		return errors.New("ratchets not enabled")
	}
	if d.ratchetPath == "" {
		return nil
	}

	debug.Log(debug.DebugPackets, "Persisting ratchets", "count", len(d.ratchets), "path", d.ratchetPath)

	raw := make([][]byte, 0, len(d.ratchets))
	for _, buf := range d.ratchets {
		if buf == nil {
			continue
		}
		raw = append(raw, buf.CopyOut())
	}
	defer func() {
		for _, b := range raw {
			securemem.WipeBytes(b)
		}
	}()

	packedRatchets, err := msgpack.Marshal(raw)
	if err != nil {
		return fmt.Errorf("failed to pack ratchets: %w", err)
	}

	// Sign the packed ratchets
	signature, err := d.Sign(packedRatchets)
	if err != nil {
		return fmt.Errorf("failed to sign ratchets: %w", err)
	}

	// Create structure
	persistedData := map[string][]byte{
		"signature": signature,
		"ratchets":  packedRatchets,
	}

	// Pack the entire structure
	finalData, err := msgpack.Marshal(persistedData)
	if err != nil {
		return fmt.Errorf("failed to pack ratchet data: %w", err)
	}

	// Atomic write at 0600: ratchets are private X25519 keys and os.Create
	// would leave them world-readable under a typical umask.
	if err := storage.AtomicWriteFile(d.ratchetPath, finalData, 0o600); err != nil {
		return fmt.Errorf("failed to write ratchet file: %w", err)
	}

	debug.Log(debug.DebugPackets, "Ratchets persisted successfully")
	return nil
}

func (d *Destination) reloadRatchets() error {
	d.ratchetFileLock.Lock()
	defer d.ratchetFileLock.Unlock()

	if d.ratchetPath == "" {
		if d.ratchets == nil {
			d.ratchets = make([]*securemem.Buf, 0)
		}
		return nil
	}

	if _, err := os.Stat(d.ratchetPath); os.IsNotExist(err) {
		debug.Log(debug.DebugVerbose, "No existing ratchet data found, initializing new ratchet file")
		d.ratchets = make([]*securemem.Buf, 0)
		return nil
	}

	file, err := os.Open(d.ratchetPath) // #nosec G304
	if err != nil {
		return fmt.Errorf("failed to open ratchet file: %w", err)
	}
	defer func() { _ = file.Close() }()

	// Read all data
	fileData, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("failed to read ratchet file: %w", err)
	}

	// Unpack outer structure
	var persistedData map[string][]byte
	if err := msgpack.Unmarshal(fileData, &persistedData); err != nil {
		return fmt.Errorf("failed to unpack ratchet data: %w", err)
	}

	signature, hasSignature := persistedData["signature"]
	packedRatchets, hasRatchets := persistedData["ratchets"]

	if !hasSignature || !hasRatchets {
		return fmt.Errorf("invalid ratchet file format")
	}

	// Verify signature
	if !d.identity.Verify(packedRatchets, signature) {
		return fmt.Errorf("invalid ratchet file signature")
	}

	// Unpack ratchet list into locked buffers
	var raw [][]byte
	if err := msgpack.Unmarshal(packedRatchets, &raw); err != nil {
		return fmt.Errorf("failed to unpack ratchet list: %w", err)
	}
	for _, old := range d.ratchets {
		if old != nil {
			_ = old.Close()
		}
	}
	d.ratchets = make([]*securemem.Buf, 0, len(raw))
	for _, r := range raw {
		buf, err := securemem.New(len(r))
		if err != nil {
			securemem.WipeBytes(r)
			return err
		}
		if err := buf.CopyFrom(r); err != nil {
			_ = buf.Close()
			securemem.WipeBytes(r)
			return err
		}
		securemem.WipeBytes(r)
		d.ratchets = append(d.ratchets, buf)
	}

	debug.Log(debug.DebugVerbose, "Ratchets reloaded successfully", "count", len(d.ratchets))
	return nil
}

func (d *Destination) RotateRatchets() error {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	return d.rotateRatchetsLocked()
}

func (d *Destination) rotateRatchetsLocked() error {
	if !d.ratchetsEnabled {
		return errors.New("ratchets not enabled")
	}

	now := time.Now()
	if !d.latestRatchetTime.IsZero() && now.Before(d.latestRatchetTime.Add(time.Duration(d.ratchetInterval)*time.Second)) {
		debug.Log(debug.DebugTrace, "Ratchet rotation interval not reached")
		return nil
	}

	debug.Log(debug.DebugVerbose, "Rotating ratchets", "destination", d.ExpandName())

	newRatchet := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, newRatchet); err != nil {
		return fmt.Errorf("failed to generate new ratchet: %w", err)
	}
	buf, err := securemem.New(len(newRatchet))
	if err != nil {
		securemem.WipeBytes(newRatchet)
		return err
	}
	if err := buf.CopyFrom(newRatchet); err != nil {
		_ = buf.Close()
		securemem.WipeBytes(newRatchet)
		return err
	}

	d.ratchets = append([]*securemem.Buf{buf}, d.ratchets...)
	d.latestRatchetTime = now

	ratchetPub, err := cryptography.PublicKeyFromPrivate(newRatchet)
	securemem.WipeBytes(newRatchet)
	if err == nil {
		d.latestRatchetID = d.identity.GetRatchetID(ratchetPub)
	}

	d.cleanRatchets()

	if err := d.persistRatchets(); err != nil {
		debug.Log(debug.DebugError, "Failed to persist ratchets after rotation", "error", err)
		return err
	}

	debug.Log(debug.DebugVerbose, "Ratchet rotation completed", "total_ratchets", len(d.ratchets))
	return nil
}

func (d *Destination) cleanRatchets() {
	if len(d.ratchets) > d.ratchetCount {
		debug.Log(debug.DebugTrace, "Cleaning old ratchets", "before", len(d.ratchets), "keeping", d.ratchetCount)
		for _, old := range d.ratchets[d.ratchetCount:] {
			if old != nil {
				_ = old.Close()
			}
		}
		d.ratchets = d.ratchets[:d.ratchetCount]
	}
}

func (d *Destination) GetRatchets() [][]byte {
	d.mutex.RLock()
	defer d.mutex.RUnlock()

	if !d.ratchetsEnabled {
		return nil
	}

	ratchetsCopy := make([][]byte, 0, len(d.ratchets))
	for _, buf := range d.ratchets {
		if buf != nil {
			ratchetsCopy = append(ratchetsCopy, buf.CopyOut())
		}
	}
	return ratchetsCopy
}

func (d *Destination) ratchetViewsLocked() [][]byte {
	if !d.ratchetsEnabled {
		return nil
	}
	views := make([][]byte, 0, len(d.ratchets))
	for _, buf := range d.ratchets {
		if buf != nil {
			views = append(views, buf.Bytes())
		}
	}
	return views
}

// RatchetsEnabled reports whether this destination has ratchets turned on.
func (d *Destination) RatchetsEnabled() bool {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.ratchetsEnabled
}

// LatestRatchetID returns the ratchet ID from the last encrypt or decrypt
// that used a ratchet, or nil.
func (d *Destination) LatestRatchetID() []byte {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	if len(d.latestRatchetID) == 0 {
		return nil
	}
	return append([]byte(nil), d.latestRatchetID...)
}

// CurrentRatchetPublic returns the public key of the latest local ratchet,
// or nil if ratchets are disabled or none have been rotated yet.
func (d *Destination) CurrentRatchetPublic() []byte {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.currentRatchetPublicLocked()
}

func (d *Destination) currentRatchetPublicLocked() []byte {
	if !d.ratchetsEnabled || len(d.ratchets) == 0 || d.ratchets[0] == nil {
		return nil
	}
	priv := d.ratchets[0].CopyOut()
	defer securemem.WipeBytes(priv)
	pub, err := identity.RatchetPublicBytes(priv)
	if err != nil {
		return nil
	}
	return pub
}
