// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/health"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/stamps"
)

// LinkRelayEntry is one row in the transit link relay table (link_table).
type LinkRelayEntry struct {
	NextHop         []byte
	NextHopIface    common.NetworkInterface
	ReceivedIface   common.NetworkInterface
	RemainingHops   int
	TakenHops       int
	DestinationHash []byte
	Validated       bool
	ProofTimeout    time.Time
	Timestamp       time.Time
	OriginalLinkID  []byte
}

type linkRelayTable struct {
	mu      sync.RWMutex
	entries map[hash16]*LinkRelayEntry
}

func newLinkRelayTable() *linkRelayTable {
	return &linkRelayTable{entries: make(map[hash16]*LinkRelayEntry)}
}

// maxLinkRelayEntries bounds transit relay state. Without it a flood of
// forged link requests grows the table until proof timeouts catch up. On
// overflow the oldest unvalidated entry is evicted first. A table of only
// validated entries drops the new insert instead.
const maxLinkRelayEntries = 8192

// linkRelayEvictBatch is how many unvalidated entries are dropped each time
// the table overflows, amortizing the eviction scan over many inserts.
const linkRelayEvictBatch = 1024

func (lt *linkRelayTable) put(linkID []byte, entry *LinkRelayEntry) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if len(lt.entries) >= maxLinkRelayEntries {
		// Evict a batch of the oldest unvalidated entries in one sorted
		// pass. The previous scan ran O(n) on every put once full. Batching
		// keeps the table below the cap for thousands of inserts at a time.
		removed := evictOldestMapKeys(lt.entries,
			func(e *LinkRelayEntry) time.Time {
				if e == nil {
					return time.Time{}
				}
				return e.Timestamp
			},
			func(e *LinkRelayEntry) bool { return e == nil || !e.Validated },
			linkRelayEvictBatch)
		if removed == 0 {
			return
		}
	}
	lt.entries[hash16FromSlice(linkID)] = entry
}

func (lt *linkRelayTable) get(linkID []byte) (*LinkRelayEntry, bool) {
	lt.mu.RLock()
	defer lt.mu.RUnlock()
	e, ok := lt.entries[hash16FromSlice(linkID)]
	return e, ok
}

func (lt *linkRelayTable) markValidated(linkID []byte) bool {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	e, ok := lt.entries[hash16FromSlice(linkID)]
	if !ok || e == nil {
		return false
	}
	e.Validated = true
	e.Timestamp = time.Now()
	return true
}

func (lt *linkRelayTable) setRemainingHops(linkID []byte, hops int) bool {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	e, ok := lt.entries[hash16FromSlice(linkID)]
	if !ok || e == nil || e.Validated {
		return false
	}
	e.RemainingHops = hops
	e.Timestamp = time.Now()
	return true
}

func (lt *linkRelayTable) touch(linkID []byte) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if e, ok := lt.entries[hash16FromSlice(linkID)]; ok && e != nil {
		e.Timestamp = time.Now()
	}
}

func (lt *linkRelayTable) sweep(maxIdle time.Duration) (expiredUnvalidated []*LinkRelayEntry, removed int) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	now := time.Now()
	for k, e := range lt.entries {
		if e == nil {
			delete(lt.entries, k)
			removed++
			continue
		}
		if !e.Validated {
			if now.After(e.ProofTimeout) {
				expiredUnvalidated = append(expiredUnvalidated, e)
				delete(lt.entries, k)
				removed++
			}
			continue
		}
		if now.Sub(e.Timestamp) > maxIdle {
			delete(lt.entries, k)
			removed++
		}
	}
	return expiredUnvalidated, removed
}

func (lt *linkRelayTable) counts() (total, validated int) {
	lt.mu.RLock()
	defer lt.mu.RUnlock()
	for _, e := range lt.entries {
		if e == nil {
			continue
		}
		total++
		if e.Validated {
			validated++
		}
	}
	return total, validated
}

func (lt *linkRelayTable) removeEntriesReferencing(iface common.NetworkInterface) {
	if lt == nil || iface == nil {
		return
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()
	for k, e := range lt.entries {
		if e == nil {
			continue
		}
		if e.NextHopIface == iface || e.ReceivedIface == iface {
			delete(lt.entries, k)
		}
	}
}

func (t *Transport) transportEnabled() bool {
	if t.config != nil && t.config.ConnectedToSharedInstance {
		return false
	}
	if t.config == nil {
		return false
	}
	return t.config.EnableTransport
}

// mayRelayForSharedInstanceClient is true when transport is on or the
// packet is to or from a shared-instance local client.
func (t *Transport) mayRelayForSharedInstanceClient(sourceIface common.NetworkInterface, related ...common.NetworkInterface) bool {
	if t.transportEnabled() {
		return true
	}
	if isLocalClientInterface(sourceIface) {
		return true
	}
	return slices.ContainsFunc(related, isLocalClientInterface)
}

func (t *Transport) ourTransportID() []byte {
	if t.transportIdentity == nil {
		return nil
	}
	if len(t.transportIDCache) == 0 {
		t.transportIDCache = t.transportIdentity.Hash()
	}
	return t.transportIDCache
}

func rebuildHeaderType2(raw []byte, hops byte, nextHop []byte) ([]byte, error) {
	tail := identity.TruncatedHashLength/8 + 2
	if len(raw) < tail {
		return nil, errors.New("packet too short for HeaderType2 rewrite")
	}
	if len(nextHop) != identity.TruncatedHashLength/8 {
		return nil, fmt.Errorf("next hop must be %d bytes, got %d", identity.TruncatedHashLength/8, len(nextHop))
	}
	raw[1] = hops
	copy(raw[2:tail], nextHop)
	return raw, nil
}

// insertHeaderType2 upgrades a HeaderType1 wire packet to HeaderType2 by inserting the next-hop transport id after the hop byte.
func insertHeaderType2(raw []byte, hops byte, nextHop []byte) ([]byte, error) {
	hopLen := identity.TruncatedHashLength / 8
	if len(raw) < 2 {
		return nil, errors.New("packet too short for HeaderType2 insert")
	}
	if len(nextHop) != hopLen {
		return nil, fmt.Errorf("next hop must be %d bytes, got %d", hopLen, len(nextHop))
	}
	newFlags := byte(0)
	newFlags |= (packet.HeaderType2 << 6) & packet.HeaderMaskHeaderType
	newFlags |= (packet.PropagationTransport << 4) & packet.HeaderMaskTransportType
	newFlags |= raw[0] & (packet.HeaderMaskContextFlag | 0x0F)
	out := make([]byte, 0, len(raw)+hopLen)
	out = append(out, newFlags, hops)
	out = append(out, nextHop...)
	out = append(out, raw[2:]...)
	return out, nil
}

func stripHeaderType2(raw []byte, hops byte) ([]byte, error) {
	tail := identity.TruncatedHashLength/8 + 2
	if len(raw) < tail {
		return nil, errors.New("packet too short for HeaderType2 strip")
	}
	newFlags := byte(0)
	newFlags |= (packet.HeaderType1 << 6) & packet.HeaderMaskHeaderType
	newFlags |= (packet.PropagationBroadcast << 4) & packet.HeaderMaskTransportType
	newFlags |= raw[0] & 0x0F
	copy(raw[2:], raw[tail:])
	raw[0] = newFlags
	raw[1] = hops
	return raw[:len(raw)-(identity.TruncatedHashLength/8)], nil
}

func rewriteHopsInPlace(raw []byte, hops byte) []byte {
	if len(raw) >= 2 {
		raw[1] = hops
	}
	return raw
}

func rewriteHopsOnly(raw []byte, hops byte) []byte {
	if len(raw) < 2 {
		return raw
	}
	out := append([]byte(nil), raw...)
	out[1] = hops
	return out
}

func AccountInboundHops(wireHops byte, iface common.NetworkInterface) byte {
	if iface == nil {
		return wireHops
	}
	return linkRelayAccountedHops(wireHops, isLocalClientInterface(iface))
}

func linkRelayAccountedHops(wireHops byte, fromLocalClient bool) byte {
	if fromLocalClient {
		return wireHops
	}
	if wireHops < 0xFF {
		return wireHops + 1
	}
	return wireHops
}

// forwardTransportPacket relays HeaderType2 when TransportID matches
// ours. Returns true if handled (forwarded or dropped). False to fall
// through to local handling.
func (t *Transport) forwardTransportPacket(pkt *packet.Packet, raw []byte, sourceIface common.NetworkInterface) bool {
	if pkt == nil || pkt.HeaderType != packet.HeaderType2 || len(pkt.TransportID) == 0 {
		return false
	}
	ourID := t.ourTransportID()
	if ourID == nil {
		return false
	}
	if !bytes.Equal(pkt.TransportID, ourID) {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Transport packet not for us, ignoring",
				"transport_id", debug.Hex(pkt.TransportID),
				"our_id", debug.Hex(ourID))
		}
		return false
	}
	if !t.mayRelayForSharedInstanceClient(sourceIface) {
		debug.Log(debug.DebugInfo, common.MsgTransportLinkRelayDisabled,
			"dest_hash", debug.Hex(pkt.DestinationHash),
			"iface", sourceIface.GetName())
		return true
	}

	destHash := pkt.DestinationHash
	if len(destHash) > identity.TruncatedHashLength/8 {
		destHash = destHash[:identity.TruncatedHashLength/8]
	}
	destKey := hash16FromSlice(destHash)

	t.mutex.RLock()
	path, hasPath := t.paths[pathMapKey(destHash)]
	_, isLocal := t.destinations[destKey]
	t.mutex.RUnlock()

	if isLocal {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Transport packet absorbed (local destination)",
				"dest_hash", debug.Hex(destHash))
		}
		return false
	}
	if !hasPath || path == nil || path.Interface == nil {
		if allowNoPathLog(destHash, sourceIface.GetName()) {
			debug.Log(debug.DebugInfo, common.MsgTransportNoPathForLinkRelay,
				"dest_hash", debug.Hex(destHash),
				"iface", sourceIface.GetName(),
				"hint", "call Transport.AwaitPath before Link.Establish")
		}
		return true
	}
	if path.Interface == sourceIface {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Refusing to relay back onto receiving interface",
				"iface", sourceIface.GetName())
		}
		return true
	}
	if !t.ifacRelayAllowed(sourceIface, path.Interface) {
		t.noteIFACRelayDrop(sourceIface, path.Interface)
		return true
	}

	fromLocal := isLocalClientInterface(sourceIface)
	newHops := linkRelayAccountedHops(pkt.Hops, fromLocal)
	if newHops >= MaxHops {
		if debug.Enabled(debug.DebugInfo) && noPathLogRate.allow("mh|"+sourceIface.GetName()+"|"+string(destHash)) {
			debug.Log(debug.DebugInfo, "Transport packet exceeds MaxHops, dropping",
				"hops", newHops)
		}
		return true
	}

	// The reverse-table key is the packet's own truncated hash. stripHeaderType2
	// and rewriteHopsInPlace mutate raw in place, and pkt.Raw aliases it, so
	// capture the hash before the rewrite or the entry is keyed on the
	// rewritten (or truncated) bytes and proofs can never match.
	var revHash []byte
	if pkt.PacketType != packet.PacketTypeLinkReq && pkt.PacketType != packet.PacketTypeAnnounce {
		revHash = append([]byte(nil), pkt.TruncatedHash()...)
	}

	var out []byte
	var err error
	switch {
	case path.HopCount > 1:
		out, err = rebuildHeaderType2(raw, newHops, path.NextHop)
	case path.HopCount == 1:
		out, err = stripHeaderType2(raw, newHops)
	default:
		out = rewriteHopsInPlace(raw, newHops)
	}
	if err != nil {
		debug.Log(debug.DebugError, "Failed to rewrite transport packet",
			"error", err)
		return true
	}

	if pkt.PacketType == packet.PacketTypeLinkReq {
		out = clampRelayedLinkRequestMTU(out, pkt, sourceIface, path.Interface)
		t.recordLinkRelay(out, sourceIface, path, int(newHops))
	} else if pkt.PacketType != packet.PacketTypeAnnounce {
		t.recordReverseHash(revHash, sourceIface, path.Interface)
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Relaying transport packet",
			"dest_hash", debug.Hex(destHash),
			"out_iface", path.Interface.GetName(),
			"hops_remaining", path.HopCount,
			"new_hops", newHops)
	}
	if sendErr := sendOnInterface(path.Interface, out, ""); sendErr != nil {
		debug.Log(debug.DebugError, "Failed to relay transport packet",
			"error", sendErr,
			"out_iface", path.Interface.GetName())
	}
	return true
}

// forwardLocalClientPacket routes a packet received from a shared-instance
// local client to a non-local destination out through the path table. The
// server originates the wire transmission on the client's behalf: hops are
// unchanged (the local socket does not count as a wire hop, same accounting
// as client announces) and multi-hop paths get a HeaderType2 wrap with the
// next transport hop, matching SendPacket and relayBridgedLinkRequest.
// Non-announce packets record a reverse-table entry so proofs and replies
// can find their way back to the originating client.
func (t *Transport) forwardLocalClientPacket(pkt *packet.Packet, raw []byte, sourceIface common.NetworkInterface) bool {
	if pkt == nil || !isLocalClientInterface(sourceIface) {
		return false
	}
	destHash := pkt.DestinationHash
	if len(destHash) > identity.TruncatedHashLength/8 {
		destHash = destHash[:identity.TruncatedHashLength/8]
	}
	destKey := hash16FromSlice(destHash)

	t.mutex.RLock()
	path, hasPath := t.paths[pathMapKey(destHash)]
	_, isLocal := t.destinations[destKey]
	t.mutex.RUnlock()

	if isLocal {
		return false
	}
	if !hasPath || path == nil || path.Interface == nil {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "No path for local client packet",
				"dest_hash", debug.Hex(destHash))
		}
		return false
	}
	if path.Interface == sourceIface {
		return true
	}

	newHops := linkRelayAccountedHops(raw[1], true)
	if newHops >= MaxHops {
		if noPathLogRate.allow("mh|" + sourceIface.GetName() + "|" + string(destHash)) {
			debug.Log(debug.DebugInfo, "Local client packet exceeds MaxHops, dropping",
				"hops", newHops)
		}
		return true
	}

	out := rewriteHopsInPlace(raw, newHops)
	if path.HopCount > 1 && len(path.NextHop) > 0 && !bytes.Equal(path.NextHop, destHash) {
		wrapped, err := insertHeaderType2(raw, newHops, path.NextHop)
		if err != nil {
			debug.Log(debug.DebugError, "Failed to wrap local client packet for transport",
				"error", err)
			return true
		}
		out = wrapped
	}

	if pkt.PacketType != packet.PacketTypeAnnounce {
		t.recordReverseEntry(pkt, sourceIface, path.Interface)
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Forwarding packet from local client",
			"dest_hash", debug.Hex(destHash),
			"out_iface", path.Interface.GetName(),
			"hops", newHops,
			"path_hops", path.HopCount)
	}
	if err := sendOnInterface(path.Interface, out, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to forward local client packet", "error", err)
	}
	return true
}

// forwardInboundToLocalClient routes a packet received from the network to a
// destination owned by a shared-instance local client. Python marks such
// destinations in the path table with hops == 0 and the client interface as
// the next hop (Transport.py for_local_client), so an inbound packet for a
// non-local destination whose path entry has zero hops and points at a local
// client interface is forwarded there. The wire hop count is preserved: the
// local socket is not a wire hop, matching client-announce accounting.
func (t *Transport) forwardInboundToLocalClient(pkt *packet.Packet, raw []byte, sourceIface common.NetworkInterface) bool {
	if pkt == nil || pkt.PacketType == packet.PacketTypeAnnounce {
		return false
	}
	if sourceIface != nil && isLocalClientInterface(sourceIface) {
		return false
	}
	destHash := pkt.DestinationHash
	if len(destHash) > identity.TruncatedHashLength/8 {
		destHash = destHash[:identity.TruncatedHashLength/8]
	}
	destKey := hash16FromSlice(destHash)

	t.mutex.RLock()
	path, hasPath := t.paths[pathMapKey(destHash)]
	_, isLocal := t.destinations[destKey]
	t.mutex.RUnlock()

	if isLocal || !hasPath || path == nil || path.Interface == nil {
		return false
	}
	if path.HopCount != 0 || !isLocalClientInterface(path.Interface) {
		return false
	}
	if path.Interface == sourceIface {
		return true
	}

	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Forwarding inbound packet to local client",
			"dest_hash", debug.Hex(destHash),
			"client_iface", path.Interface.GetName())
	}
	out := append([]byte(nil), raw...)
	if err := sendOnInterface(path.Interface, out, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to forward inbound packet to local client", "error", err)
	}
	return true
}

func (t *Transport) recordLinkRelay(raw []byte, recvIface common.NetworkInterface, path *common.Path, takenHops int) {
	if t.linkTable == nil {
		return
	}
	// The caller's parsed packet aliases the inbound wire buffer, which is
	// rewritten in place during forwarding: the HeaderType2 strip shifts the
	// payload over the transport ID, so its hashed region and DestinationHash
	// slice no longer hold the responder-visible bytes. Derive both from the
	// forwarded packet, which is what the responder hashes and proves.
	fwd := &packet.Packet{Raw: raw}
	if err := fwd.Unpack(); err != nil {
		return
	}
	linkID := packet.LinkIDFromLinkRequest(fwd)
	if len(linkID) == 0 {
		return
	}
	now := time.Now()
	remaining := max(int(path.HopCount), 1)
	timeout := now.Add(LinkProofTimeoutPerHop*time.Duration(remaining) + ExtraLinkProofTimeout(path.Interface))
	entry := &LinkRelayEntry{
		NextHop:         path.NextHop,
		NextHopIface:    path.Interface,
		ReceivedIface:   recvIface,
		RemainingHops:   remaining,
		TakenHops:       takenHops,
		DestinationHash: append([]byte(nil), fwd.DestinationHash...),
		Validated:       false,
		ProofTimeout:    timeout,
		Timestamp:       now,
		OriginalLinkID:  append([]byte(nil), linkID...),
	}
	t.linkTable.put(linkID, entry)
	debug.Log(debug.DebugInfo, "Registered relayed link",
		"link_id", debug.Hex(linkID),
		"remaining_hops", remaining,
		"recv_iface", recvIface.GetName(),
		"next_hop_iface", path.Interface.GetName())
}

// forwardLinkData relays link traffic between the receiving interface and
// the recorded next-hop interface. linkID is the parsed destination hash
// from the packet header: deriving it from raw bytes by a fixed offset is
// wrong for HT2 packets where the link ID follows the transport ID.
func (t *Transport) forwardLinkData(linkID []byte, raw []byte, sourceIface common.NetworkInterface) bool {
	if t.linkTable == nil || len(raw) < identity.TruncatedHashLength/8+2 || len(linkID) == 0 {
		return false
	}
	if len(linkID) > identity.TruncatedHashLength/8 {
		linkID = linkID[:identity.TruncatedHashLength/8]
	}
	entry, ok := t.linkTable.get(linkID)
	if !ok {
		return false
	}
	if !t.mayRelayForSharedInstanceClient(sourceIface, entry.ReceivedIface, entry.NextHopIface) {
		debug.Log(debug.DebugInfo, common.MsgTransportLinkRelayDisabled,
			"link_id", debug.Hex(linkID),
			"iface", sourceIface.GetName())
		return true
	}

	fromLocal := isLocalClientInterface(sourceIface)
	accounted := linkRelayAccountedHops(raw[1], fromLocal)

	var outIface common.NetworkInterface
	switch {
	case entry.NextHopIface == entry.ReceivedIface:
		if int(accounted) != entry.RemainingHops && int(accounted) != entry.TakenHops {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Link relay hop mismatch on shared iface",
					"link_id", debug.Hex(linkID),
					"accounted_hops", accounted,
					"taken", entry.TakenHops,
					"remaining", entry.RemainingHops)
			}
			return true
		}
		outIface = entry.NextHopIface
	case sourceIface == entry.NextHopIface:
		if int(accounted) != entry.RemainingHops {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Link relay hop mismatch from next-hop iface",
					"link_id", debug.Hex(linkID),
					"accounted_hops", accounted,
					"remaining", entry.RemainingHops)
			}
			return true
		}
		outIface = entry.ReceivedIface
	case sourceIface == entry.ReceivedIface:
		if int(accounted) != entry.TakenHops {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Link relay hop mismatch from receive iface",
					"link_id", debug.Hex(linkID),
					"accounted_hops", accounted,
					"taken", entry.TakenHops)
			}
			return true
		}
		outIface = entry.NextHopIface
	default:
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Link relay: source iface unknown, dropping",
				"link_id", debug.Hex(linkID))
		}
		health.Inc("", health.KindLinkRelayUnknownIface)
		return true
	}
	if outIface == nil || !outIface.IsEnabled() {
		return true
	}
	if !t.ifacRelayAllowed(sourceIface, outIface) {
		t.noteIFACRelayDrop(sourceIface, outIface)
		return true
	}

	out := rewriteHopsOnly(raw, accounted)
	if debug.Enabled(debug.DebugVerbose) {
		debug.Log(debug.DebugVerbose, "Relaying link data packet",
			"link_id", debug.Hex(linkID),
			"out_iface", outIface.GetName(),
			"hops", accounted)
	}
	if err := sendOnInterface(outIface, out, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to relay link data packet",
			"error", err,
			"out_iface", outIface.GetName())
	}
	if !isLocalClientInterface(outIface) {
		t.linkTxB.Add(uint64(len(out)))
	}
	t.linkTable.touch(linkID)
	return true
}

// relayBridgedLinkRequest forwards a HeaderType1 link request across another
// interface when this node has a known path but is not the destination.
func (t *Transport) relayBridgedLinkRequest(pkt *packet.Packet, raw []byte, sourceIface common.NetworkInterface) bool {
	if pkt == nil {
		return false
	}
	if pkt.HeaderType == packet.HeaderType2 {
		stripped, err := stripHeaderType2(append([]byte(nil), raw...), pkt.Hops)
		if err != nil {
			debug.Log(debug.DebugInfo, "Bridged link request HT2 strip failed", "error", err)
			return false
		}
		pkt = &packet.Packet{Raw: stripped}
		if err := pkt.Unpack(); err != nil {
			debug.Log(debug.DebugInfo, "Bridged link request unpack after strip failed", "error", err)
			ifaceName := ""
			if sourceIface != nil {
				ifaceName = sourceIface.GetName()
			}
			health.Inc(ifaceName, health.KindUnpackFail)
			return false
		}
		raw = stripped
	}
	return t.relayBridgedLinkRequestHT1(pkt, raw, sourceIface)
}

func (t *Transport) relayBridgedLinkRequestHT1(pkt *packet.Packet, raw []byte, sourceIface common.NetworkInterface) bool {
	if !t.mayRelayForSharedInstanceClient(sourceIface) {
		debug.Log(debug.DebugInfo, common.MsgTransportLinkRelayDisabled,
			"dest_hash", debug.Hex(pkt.DestinationHash),
			"iface", sourceIface.GetName())
		return true
	}

	destHash := pkt.DestinationHash
	if len(destHash) > identity.TruncatedHashLength/8 {
		destHash = destHash[:identity.TruncatedHashLength/8]
	}
	destKey := hash16FromSlice(destHash)

	t.mutex.RLock()
	path, hasPath := t.paths[pathMapKey(destHash)]
	_, isLocal := t.destinations[destKey]
	t.mutex.RUnlock()
	if isLocal || !hasPath || path == nil || path.Interface == nil {
		if !isLocal && allowNoPathLog(destHash, sourceIface.GetName()) {
			debug.Log(debug.DebugInfo, common.MsgTransportNoPathForLinkRelay,
				"dest_hash", debug.Hex(destHash),
				"iface", sourceIface.GetName(),
				"has_path", hasPath,
				"hint", "call Transport.AwaitPath before Link.Establish")
		}
		return false
	}
	if path.Interface == sourceIface {
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Bridged link request dropped: ingress equals egress",
				"dest_hash", debug.Hex(destHash),
				"iface", sourceIface.GetName())
		}
		return true
	}
	if !t.ifacRelayAllowed(sourceIface, path.Interface) {
		t.noteIFACRelayDrop(sourceIface, path.Interface)
		return true
	}

	fromLocal := isLocalClientInterface(sourceIface)
	newHops := linkRelayAccountedHops(pkt.Hops, fromLocal)
	if newHops >= MaxHops {
		if noPathLogRate.allow("mh|" + sourceIface.GetName() + "|" + string(destHash)) {
			debug.Log(debug.DebugInfo, "Bridged link request exceeds MaxHops, dropping", "hops", newHops)
		}
		return true
	}

	out := rewriteHopsInPlace(raw, newHops)
	// Multi-hop paths need HeaderType2 with the next transport hop, matching
	// SendPacket and Python Transport outbound wrapping. Bare HT1 LRs are
	// dropped by mesh peers that only forward when transport_id matches.
	if path.HopCount > 1 && len(path.NextHop) > 0 && !bytes.Equal(path.NextHop, destHash) {
		wrapped, err := insertHeaderType2(raw, newHops, path.NextHop)
		if err != nil {
			debug.Log(debug.DebugError, "Failed to wrap bridged link request for transport",
				"error", err)
			return true
		}
		out = wrapped
	}
	t.recordLinkRelay(out, sourceIface, path, int(newHops))

	debug.Log(debug.DebugInfo, "Relaying bridged link request",
		"dest_hash", debug.Hex(destHash),
		"out_iface", path.Interface.GetName(),
		"hops", newHops,
		"path_hops", path.HopCount,
		"header_type", out[0]>>6,
		"from_local_client", fromLocal)
	if err := sendOnInterface(path.Interface, out, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to relay bridged link request", "error", err)
	}
	return true
}

func (t *Transport) discoveryFanoutIfaces(exclude common.NetworkInterface) []common.NetworkInterface {
	modeFilter := discoverySearchModeFilter(exclude)
	ifaces := make([]common.NetworkInterface, 0, 8)
	for _, e := range t.snapshotRegisteredInterfaces() {
		iface := e.iface
		if iface == exclude || !ifaceReadyForPathRequest(iface) {
			continue
		}
		if len(modeFilter) > 0 && !modeInFilter(iface.GetMode(), modeFilter) {
			continue
		}
		if iface.ShouldEgressLimitPR() {
			if debug.Enabled(debug.DebugVerbose) {
				debug.Log(debug.DebugVerbose, "Skipping path-request rebroadcast due to egress limiting",
					"iface", iface.GetName())
			}
			continue
		}
		if !t.ifacRelayAllowed(exclude, iface) {
			t.noteIFACRelayDrop(exclude, iface)
			continue
		}
		ifaces = append(ifaces, iface)
	}
	return ifaces
}

func (t *Transport) rebroadcastPathRequest(destHash, requestorTransportID, tag, ext []byte, exclude common.NetworkInterface) {
	if !t.transportEnabled() {
		return
	}
	ifaces := t.discoveryFanoutIfaces(exclude)
	if len(ifaces) == 0 {
		return
	}
	// Relayed PRs carry their ext payload as received. Unstamped requests
	// relayed by a stamp-aware node get the lenient 0xFF placeholder
	// (RNS 1.6.0 transition behaviour when STAMP_PRS is on).
	if ext == nil && t.StampPRs() {
		ext = append([]byte{stamps.ExtPayloadMarker, 0xFF}, make([]byte, stamps.StampLength)...)
	}
	// Python path_request relays reuse the received tag on every interface
	// ("to avoid potential loops") and never throttle relayed requests.
	// A nil tag would make requestPath mint a fresh one per call and hit
	// the per-destination PathRequestMI throttle after the first iface.
	if tag == nil {
		tag = make([]byte, identity.TruncatedHashLength/8)
		if _, err := rand.Read(tag); err != nil {
			debug.Log(debug.DebugError, "Failed to generate relayed path request tag", "error", err)
			return
		}
	}
	for _, iface := range ifaces {
		// Re-check at emit time (RNS 1.4.2 online gate). An iface may go
		// offline or lose bitrate while the discovery PR queue drains.
		if !ifaceReadyForPathRequest(iface) {
			continue
		}
		if err := t.requestPath(destHash, iface.GetName(), tag, ext, true); err != nil {
			debug.Log(debug.DebugVerbose, "Path-request rebroadcast failed",
				"iface", iface.GetName(), "error", err)
		}
	}
}

// ifaceReadyForPathRequest reports whether iface may emit a path request.
// Matches RNS 1.4.2 recursive-PR online gating. Go uniqueness: refuse
// receive-only interfaces, and interfaces that advertise a non-positive
// bitrate via GetBitrate() int (uninitialized radios) so PR emit cannot
// hit zero-rate timing math. GetBitrate() int64 on BaseInterface is the
// configured default and is not used as a readiness gate.
func ifaceReadyForPathRequest(iface common.NetworkInterface) bool {
	if iface == nil || !iface.IsEnabled() || !iface.IsOnline() {
		return false
	}
	if !common.InterfaceAllowsOutgoing(iface) {
		return false
	}
	switch br := iface.(type) {
	case interface{ GetBitrate() int }:
		if br.GetBitrate() <= 0 {
			return false
		}
	case interface{ GetBitrate() uint64 }:
		if br.GetBitrate() == 0 {
			return false
		}
	}
	return true
}

func modeInFilter(mode common.InterfaceMode, filter []common.InterfaceMode) bool {
	return slices.Contains(filter, mode)
}

func (t *Transport) queueDiscoveryPathRequest(destHash, tag, ext []byte, exclude common.NetworkInterface) {
	t.pendingDiscoveryPRMu.Lock()
	if len(t.pendingDiscoveryPRs) >= maxQueuedDiscoveryPRs {
		t.pendingDiscoveryPRMu.Unlock()
		if debug.Enabled(debug.DebugVerbose) {
			debug.Log(debug.DebugVerbose, "Discovery PR queue full, dropping",
				"dest_hash", debug.Hex(destHash))
		}
		return
	}
	// Copy: destHash, tag and ext alias a pooled inbound buffer recycled
	// after the packet job ends, long before the drainer rebroadcasts.
	t.pendingDiscoveryPRs = append(t.pendingDiscoveryPRs, pendingDiscoveryPR{
		destHash: append([]byte(nil), destHash...),
		tag:      append([]byte(nil), tag...),
		ext:      append([]byte(nil), ext...),
		exclude:  exclude,
	})
	shouldStart := !t.discoveryDraining.Load()
	if shouldStart {
		t.discoveryDraining.Store(true)
	}
	t.pendingDiscoveryPRMu.Unlock()

	if shouldStart {
		go t.drainDiscoveryPRs()
	}
}

func (t *Transport) drainDiscoveryPRs() {
	// discoveryDraining must be cleared while holding pendingDiscoveryPRMu:
	// clearing it unlocked lets an enqueue see draining==true while this
	// goroutine is between the final unlock and the deferred store,
	// permanently stalling the queue (no new drainer is ever started).
	clearDraining := func() {
		t.pendingDiscoveryPRMu.Lock()
		if len(t.pendingDiscoveryPRs) == 0 {
			t.pendingDiscoveryPRs = nil
		}
		t.discoveryDraining.Store(false)
		t.pendingDiscoveryPRMu.Unlock()
	}
	for {
		select {
		case <-t.done:
			clearDraining()
			return
		default:
		}
		t.pendingDiscoveryPRMu.Lock()
		if len(t.pendingDiscoveryPRs) == 0 {
			t.pendingDiscoveryPRs = nil
			t.discoveryDraining.Store(false)
			t.pendingDiscoveryPRMu.Unlock()
			return
		}
		entry := t.pendingDiscoveryPRs[0]
		t.pendingDiscoveryPRs[0] = pendingDiscoveryPR{}
		t.pendingDiscoveryPRs = t.pendingDiscoveryPRs[1:]
		t.pendingDiscoveryPRMu.Unlock()

		t.rebroadcastPathRequest(entry.destHash, nil, entry.tag, entry.ext, entry.exclude)
		select {
		case <-t.done:
			clearDraining()
			return
		case <-time.After(discoveryPRTxThrottle):
		}
	}
}
