// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"maps"
	"sort"
	"sync"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
)

// ReverseEntry stores the return path for a transported DATA packet so
// receipt proofs can be forwarded back toward the originator.
type ReverseEntry struct {
	ReceivedIface common.NetworkInterface
	OutboundIface common.NetworkInterface
	Timestamp     time.Time
}

type reverseTable struct {
	mu      sync.Mutex
	entries map[hash16]*ReverseEntry
	limit   int
}

func newReverseTable(limit int) *reverseTable {
	return &reverseTable{entries: make(map[hash16]*ReverseEntry), limit: limit}
}

func reverseEntriesLimit(cfg *common.ReticulumConfig) int {
	if cfg == nil {
		return 0
	}
	return cfg.MaxReverseEntries
}

func (rt *reverseTable) maxEntries() int {
	if rt != nil && rt.limit != 0 {
		return rt.limit
	}
	return maxReverseEntries
}

// maxReverseEntries bounds the reverse-proof relay table. Entries live up
// to ReverseTimeout, so a flood of transported packets with unique hashes
// would otherwise grow the map unbounded. Oldest entries evict first.
const maxReverseEntries = 32768

// reverseEvictBatch is how many of the oldest entries are dropped each time
// the table overflows. Batching amortizes the O(n) oldest-entry scan over
// thousands of inserts instead of paying it on every put once full.
const reverseEvictBatch = 4096

func (rt *reverseTable) put(truncatedHash []byte, entry *ReverseEntry) {
	if rt == nil || entry == nil || len(truncatedHash) == 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if max := rt.maxEntries(); max > 0 && len(rt.entries) >= max {
		rt.evictOldestLocked()
	}
	rt.entries[hash16FromSlice(truncatedHash)] = entry
}

// evictOldestLocked removes the oldest reverseEvictBatch entries. Caller must
// hold rt.mu. The table only reaches this path when full, so the scan and
// sort run once per batch of inserts rather than once per insert.
func (rt *reverseTable) evictOldestLocked() {
	evictOldestMapKeys(rt.entries,
		func(e *ReverseEntry) time.Time {
			if e == nil {
				return time.Time{}
			}
			return e.Timestamp
		},
		func(e *ReverseEntry) bool { return e != nil },
		reverseEvictBatch)
}

// sparseMapMinPeak is the smallest map high-water mark that justifies a
// shrink rebuild.
const sparseMapMinPeak = 4096

// shrinkSparseMap rebuilds m when it has fallen below half of its
// observed peak: Go maps never release bucket memory on delete, so a map
// that peaked large keeps that allocation forever. peak tracks the
// high-water mark and must be a stable pointer owned by the caller.
func shrinkSparseMap[K comparable, V any](m map[K]V, peak *int) map[K]V {
	n := len(m)
	if n > *peak {
		*peak = n
		return m
	}
	if *peak >= sparseMapMinPeak && n < *peak/2 {
		nm := make(map[K]V, n*11/10+16)
		maps.Copy(nm, m)
		*peak = n
		return nm
	}
	return m
}

// evictOldestMapKeys deletes the n oldest entries of m according to the
// timestamp returned by at. eligible, when non-nil, restricts candidates
// (for example to unvalidated entries). Sorting once per call amortizes the
// O(n log n) scan over a whole eviction batch instead of paying an O(n)
// scan on every insert while the map sits at its cap.
func evictOldestMapKeys[K comparable, V any](m map[K]V, at func(V) time.Time, eligible func(V) bool, n int) int {
	if n <= 0 || len(m) == 0 {
		return 0
	}
	type candidate struct {
		k K
		t time.Time
	}
	all := make([]candidate, 0, len(m))
	for k, v := range m {
		if eligible != nil && !eligible(v) {
			continue
		}
		all = append(all, candidate{k: k, t: at(v)})
	}
	if len(all) == 0 {
		return 0
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	if n > len(all) {
		n = len(all)
	}
	for i := 0; i < n; i++ {
		delete(m, all[i].k)
	}
	return n
}

func (rt *reverseTable) pop(truncatedHash []byte) (*ReverseEntry, bool) {
	if rt == nil || len(truncatedHash) == 0 {
		return nil, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	k := hash16FromSlice(truncatedHash)
	e, ok := rt.entries[k]
	if !ok {
		return nil, false
	}
	delete(rt.entries, k)
	return e, true
}

// get reads an entry without consuming it. forwardReverseProof validates the
// receiving interface before popping so a wrong-interface or forged proof
// cannot consume the single-use entry meant for the real proof.
func (rt *reverseTable) get(truncatedHash []byte) (*ReverseEntry, bool) {
	if rt == nil || len(truncatedHash) == 0 {
		return nil, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	e, ok := rt.entries[hash16FromSlice(truncatedHash)]
	return e, ok
}

func (rt *reverseTable) sweep(maxAge time.Duration) int {
	if rt == nil {
		return 0
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	now := time.Now()
	removed := 0
	for k, e := range rt.entries {
		if e == nil || now.Sub(e.Timestamp) > maxAge {
			delete(rt.entries, k)
			removed++
		}
	}
	return removed
}

func (rt *reverseTable) removeEntriesReferencing(iface common.NetworkInterface) {
	if rt == nil || iface == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for k, e := range rt.entries {
		if e == nil {
			continue
		}
		if e.ReceivedIface == iface || e.OutboundIface == iface {
			delete(rt.entries, k)
		}
	}
}

func (t *Transport) recordReverseEntry(pkt *packet.Packet, recvIface, outIface common.NetworkInterface) {
	if t == nil || t.reverseTable == nil || pkt == nil || recvIface == nil || outIface == nil {
		return
	}
	th := pkt.TruncatedHash()
	if len(th) == 0 {
		return
	}
	t.recordReverseHash(th, recvIface, outIface)
}

// recordReverseHash records a reverse entry for an already-computed
// truncated hash. Relay paths that rewrite pkt.Raw in place must snapshot
// the hash before mutating and call this directly.
func (t *Transport) recordReverseHash(th []byte, recvIface, outIface common.NetworkInterface) {
	if t == nil || t.reverseTable == nil || len(th) == 0 || recvIface == nil || outIface == nil {
		return
	}
	t.reverseTable.put(th, &ReverseEntry{
		ReceivedIface: recvIface,
		OutboundIface: outIface,
		Timestamp:     time.Now(),
	})
}

// forwardReverseProof returns a receipt proof toward the originator when this
// node previously transported the corresponding DATA packet.
func (t *Transport) forwardReverseProof(pkt *packet.Packet, iface common.NetworkInterface) bool {
	if t == nil || t.reverseTable == nil || pkt == nil {
		return false
	}
	dest := pkt.DestinationHash
	if len(dest) > packet.TruncatedHashLength {
		dest = dest[:packet.TruncatedHashLength]
	}
	entry, ok := t.reverseTable.get(dest)
	if !ok || entry == nil {
		return false
	}
	proofForLocalClient := isLocalClientInterface(entry.ReceivedIface)
	if !t.transportEnabled() && !isLocalClientInterface(iface) && !proofForLocalClient {
		return false
	}
	if iface != entry.OutboundIface {
		debug.Log(debug.DebugInfo, "Proof received on wrong interface for reverse path",
			"dest_hash", debug.Hex(dest))
		return true
	}
	if entry.ReceivedIface == nil || !entry.ReceivedIface.IsEnabled() {
		return true
	}
	if !t.ifacRelayAllowed(iface, entry.ReceivedIface) {
		t.noteIFACRelayDrop(iface, entry.ReceivedIface)
		return true
	}
	// Everything matched. Consume the entry now that the proof is honored.
	if popped, ok := t.reverseTable.pop(dest); !ok || popped != entry {
		return true
	}
	// Account inbound hops on the receiving interface (wire+1 except
	// local-client ifaces), same as the forward relay path in lrproof.go.
	accounted := AccountInboundHops(pkt.Hops, iface)
	out := rewriteHopsOnly(pkt.Raw, accounted)
	debug.Log(debug.DebugInfo, "Transporting receipt proof via reverse table",
		"dest_hash", debug.Hex(dest),
		"out_iface", entry.ReceivedIface.GetName())
	if err := sendOnInterface(entry.ReceivedIface, out, ""); err != nil {
		debug.Log(debug.DebugError, "Failed to transport receipt proof", "error", err)
	}
	return true
}
