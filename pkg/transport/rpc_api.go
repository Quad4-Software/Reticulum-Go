// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/cryptography"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/health"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/packet"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/protect"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/securemem"

	"git.quad4.io/libraries/msgpack/v5/pkg/msgpack"
)

// PathTableEntry is one path-table row for shared-instance RPC.
type PathTableEntry struct {
	Hash      []byte  `msgpack:"hash"`
	Timestamp float64 `msgpack:"timestamp"`
	Via       []byte  `msgpack:"via"`
	Hops      uint8   `msgpack:"hops"`
	Expires   float64 `msgpack:"expires"`
	Interface string  `msgpack:"interface"`
	// RNS 1.6.0: path entries gained value (recall stamp value), used
	// (last-use timestamp), lr_cost (announced link cost).
	Value  *float64 `msgpack:"value"`
	Used   float64  `msgpack:"used"`
	LRCost *float64 `msgpack:"lr_cost"`
	// RNS 1.6.1: interface hash and path state (Python STATE_* int).
	InterfaceHash []byte `msgpack:"interface_hash"`
	State         byte   `msgpack:"state"`
}

// InterfaceStat is the per-interface stats subset used by status tools.
type InterfaceStat struct {
	Name                      string   `msgpack:"name"`
	ShortName                 string   `msgpack:"short_name"`
	Hash                      []byte   `msgpack:"hash"`
	Type                      string   `msgpack:"type"`
	RXB                       uint64   `msgpack:"rxb"`
	TXB                       uint64   `msgpack:"txb"`
	RXS                       float64  `msgpack:"rxs"`
	TXS                       float64  `msgpack:"txs"`
	IncomingAnnounceFrequency float64  `msgpack:"incoming_announce_frequency"`
	OutgoingAnnounceFrequency float64  `msgpack:"outgoing_announce_frequency"`
	IncomingPRFrequency       float64  `msgpack:"incoming_pr_frequency"`
	OutgoingPRFrequency       float64  `msgpack:"outgoing_pr_frequency"`
	HeldAnnounces             int      `msgpack:"held_announces"`
	AnnounceQueue             int      `msgpack:"announce_queue"`
	BurstActive               bool     `msgpack:"burst_active"`
	BurstActivated            float64  `msgpack:"burst_activated"`
	BurstCount                int      `msgpack:"burst_count"`
	PRBurstActive             bool     `msgpack:"pr_burst_active"`
	PRBurstActivated          float64  `msgpack:"pr_burst_activated"`
	PRBurstCount              int      `msgpack:"pr_burst_count"`
	Status                    bool     `msgpack:"status"`
	Mode                      byte     `msgpack:"mode"`
	MTU                       int      `msgpack:"mtu"`
	Gravity                   int      `msgpack:"gravity"`
	AnnouncesToInternal       bool     `msgpack:"announces_to_internal"`
	Clients                   *int     `msgpack:"clients"`
	TXDrops                   uint64   `msgpack:"txdrp"`
	TXDropBytes               uint64   `msgpack:"txdrb"`
	TXStalled                 bool     `msgpack:"txstalled"`
	TXBuffered                int      `msgpack:"txbuffered"`
	AnnounceRateTarget        *float64 `msgpack:"announce_rate_target"`
	AnnounceRateGrace         *int     `msgpack:"announce_rate_grace"`
	AnnounceRatePenalty       *float64 `msgpack:"announce_rate_penalty"`
	AutoconnectSource         *string  `msgpack:"autoconnect_source"`
	IFACSignature             []byte   `msgpack:"ifac_signature"`
	IFACSize                  *int     `msgpack:"ifac_size"`
	IFACNetname               *string  `msgpack:"ifac_netname"`
	Bitrate                   int64    `msgpack:"bitrate"`
	RTTMs                     *float64 `msgpack:"rtt_ms,omitempty"`
	BandwidthAvailable        *bool    `msgpack:"bandwidth_available,omitempty"`
	I2PConnectable            *bool    `msgpack:"i2p_connectable,omitempty"`
	I2PB32                    *string  `msgpack:"i2p_b32,omitempty"`
	TunnelState               *string  `msgpack:"tunnelstate,omitempty"`
	I2PLastError              *string  `msgpack:"i2p_last_error,omitempty"`
	IFACFail                  uint64   `msgpack:"ifac_fail"`
	HMACFail                  uint64   `msgpack:"hmac_fail"`
	AnnounceSigFail           uint64   `msgpack:"announce_sig_fail"`
	UnpackFail                uint64   `msgpack:"unpack_fail"`
	PaddingFail               uint64   `msgpack:"padding_fail"`
	ProofFail                 uint64   `msgpack:"proof_fail"`
	LRProofHopMismatch        uint64   `msgpack:"lrproof_hop_mismatch"`
	PathRebalance             uint64   `msgpack:"path_rebalance"`
	RequestSkewReject         uint64   `msgpack:"request_skew_reject"`
	BlackholeHit              uint64   `msgpack:"blackhole_hit"`
	LinkStaleClose            uint64   `msgpack:"link_stale_close"`
	KeepaliveTimeout          uint64   `msgpack:"keepalive_timeout"`
	ResourceStall             uint64   `msgpack:"resource_stall"`
	ResourceReq               uint64   `msgpack:"resource_req"`
	ResourceHMU               uint64   `msgpack:"resource_hmu"`
	ResourceComplete          uint64   `msgpack:"resource_complete"`
	RxOK                      uint64   `msgpack:"rx_ok"`
	AnnounceOK                uint64   `msgpack:"announce_ok"`
	AnnounceDup               uint64   `msgpack:"announce_dup"`
	AnnounceMalformed         uint64   `msgpack:"announce_malformed"`
	AnnounceDestType          uint64   `msgpack:"announce_dest_type"`
	AnnounceBlackholed        uint64   `msgpack:"announce_blackholed"`
	AnnounceKeyMismatch       uint64   `msgpack:"announce_key_mismatch"`
	AnnounceMaxHops           uint64   `msgpack:"announce_max_hops"`
	AnnounceHeld              uint64   `msgpack:"announce_held"`
	AnnounceSuppressed        uint64   `msgpack:"announce_suppressed"`
	EndpointDialFailures      uint64   `msgpack:"endpoint_dial_failures"`
	EndpointFlaps             uint64   `msgpack:"endpoint_flaps"`
	EndpointQuarantined       bool     `msgpack:"endpoint_quarantined"`
	EndpointQuarantineS       float64  `msgpack:"endpoint_quarantine_s"`
	PathRespSuppressed        uint64   `msgpack:"path_resp_suppressed"`
	PathReqDup                uint64   `msgpack:"path_req_dup"`
	PathReqNoCache            uint64   `msgpack:"path_req_no_cache"`
	PathRespQueuedSkip        uint64   `msgpack:"path_resp_queued_skip"`
	LinkRelayUnknownIface     uint64   `msgpack:"link_relay_unknown_iface"`
	IntegrityFailRate         float64  `msgpack:"integrity_fail_rate"`
	IntegritySamples60        uint64   `msgpack:"integrity_samples_60s"`
	StaleCloses               uint64   `msgpack:"stale_closes"`
	ActiveLinks               int      `msgpack:"active_links,omitempty"`
	BlockedIPs                *int     `msgpack:"blocked_ips,omitempty"`
	BlockedIPList             []string `msgpack:"blocked_ip_list,omitempty"`
	ARXB                      uint64   `msgpack:"arxb"`
	ATXB                      uint64   `msgpack:"atxb"`
	ARXC                      uint64   `msgpack:"arxc"`
	ATXC                      uint64   `msgpack:"atxc"`
	PRXB                      uint64   `msgpack:"prxb"`
	PTXB                      uint64   `msgpack:"ptxb"`
	PRXC                      uint64   `msgpack:"prxc"`
	PTXC                      uint64   `msgpack:"ptxc"`
	ARXS                      float64  `msgpack:"arxs"`
	ATXS                      float64  `msgpack:"atxs"`
	PRXS                      float64  `msgpack:"prxs"`
	PTXS                      float64  `msgpack:"ptxs"`
	ProtocolViolations        uint64   `msgpack:"protocol_violations"`
	IFACViolations            uint64   `msgpack:"ifac_violations"`
	PacketFilterHits          uint64   `msgpack:"packet_filter_hits"`
	FRXB                      uint64   `msgpack:"frxb"`
	FTXB                      uint64   `msgpack:"ftxb"`
	FRXS                      float64  `msgpack:"frxs"`
	FTXS                      float64  `msgpack:"ftxs"`
	AFRXC                     uint64   `msgpack:"afrxc"`
	TunnelID                  []byte   `msgpack:"tunnel_id,omitempty"`
	RemoteTransportID         []byte   `msgpack:"remote_transport_id,omitempty"`
	RemImpl                   *string  `msgpack:"rem_impl"`
	RemVers                   []int    `msgpack:"rem_vers"`
	RemIsTN                   *bool    `msgpack:"rem_is_tn"`
	RemDstCost                *float64 `msgpack:"rem_dst_cost"`
	RemPRCost                 *float64 `msgpack:"rem_pr_cost"`
}

// InterfaceStatsResponse is the top-level interface stats RPC payload.
type InterfaceStatsResponse struct {
	Interfaces         []InterfaceStat  `msgpack:"interfaces"`
	RXB                uint64           `msgpack:"rxb"`
	TXB                uint64           `msgpack:"txb"`
	RXS                float64          `msgpack:"rxs"`
	TXS                float64          `msgpack:"txs"`
	ARXB               uint64           `msgpack:"arxb"`
	ATXB               uint64           `msgpack:"atxb"`
	ARXS               float64          `msgpack:"arxs"`
	ATXS               float64          `msgpack:"atxs"`
	ARXF               float64          `msgpack:"arxf"`
	ATXF               float64          `msgpack:"atxf"`
	PRXB               uint64           `msgpack:"prxb"`
	PTXB               uint64           `msgpack:"ptxb"`
	PRXS               float64          `msgpack:"prxs"`
	PTXS               float64          `msgpack:"ptxs"`
	PRXF               float64          `msgpack:"prxf"`
	PTXF               float64          `msgpack:"ptxf"`
	RXQT               int              `msgpack:"rxqt"`
	RXQD               int              `msgpack:"rxqd"`
	RXQA               int              `msgpack:"rxqa"`
	RXQP               int              `msgpack:"rxqp"`
	RXQIL              int              `msgpack:"rxqil"`
	RXQTD              int              `msgpack:"rxqtd"`
	RXQDD              int              `msgpack:"rxqdd"`
	RXQAD              int              `msgpack:"rxqad"`
	RXQPD              int              `msgpack:"rxqpd"`
	RXQILD             int              `msgpack:"rxqild"`
	LRXB               uint64           `msgpack:"lrxb"`
	LTXB               uint64           `msgpack:"ltxb"`
	LRXS               float64          `msgpack:"lrxs"`
	LTXS               float64          `msgpack:"ltxs"`
	FRXB               uint64           `msgpack:"frxb"`
	FTXB               uint64           `msgpack:"ftxb"`
	FRXS               float64          `msgpack:"frxs"`
	FTXS               float64          `msgpack:"ftxs"`
	TQPressure         float64          `msgpack:"tqpressure"`
	DQPressure         float64          `msgpack:"dqpressure"`
	AQPressure         float64          `msgpack:"aqpressure"`
	PQPressure         float64          `msgpack:"pqpressure"`
	ILQPressure        float64          `msgpack:"ilqpressure"`
	TransportID        []byte           `msgpack:"transport_id"`
	NetworkID          []byte           `msgpack:"network_id,omitempty"`
	ProbeResponder     []byte           `msgpack:"probe_responder,omitempty"`
	TransportUptime    float64          `msgpack:"transport_uptime"`
	NetmonFlap         uint64           `msgpack:"netmon_flap"`
	ActiveLinks        int              `msgpack:"active_links"`
	Health             health.Snapshot  `msgpack:"health"`
	PathCount          int              `msgpack:"path_count"`
	PacketHashCount    int              `msgpack:"packet_hash_count"`
	AnnounceCacheCount int              `msgpack:"announce_cache_count"`
	SeenAnnounceCount  int              `msgpack:"seen_announce_count"`
	Protect            protect.Snapshot `msgpack:"protect"`
	RXPPS              float64          `msgpack:"rxpps"`
	TXPPS              float64          `msgpack:"txpps"`
	// RNS 1.6.0 packet/table counters surfaced via interface_stats.
	RXPackets  uint64 `msgpack:"rxpkts"`
	TXPackets  uint64 `msgpack:"txpkts"`
	ARXPackets uint64 `msgpack:"arxpkts"`
	ATXPackets uint64 `msgpack:"atxpkts"`
	PRXPackets uint64 `msgpack:"prxpkts"`
	PTXPackets uint64 `msgpack:"ptxpkts"`
	TLinks     int    `msgpack:"tlinks"`
	ALinks     int    `msgpack:"alinks"`
	PLinks     int    `msgpack:"plinks"`
	TPCount    int    `msgpack:"tpcount"`
	UnupCount  int    `msgpack:"unupcount"`
	ActpCount  int    `msgpack:"actpcount"`
}

// RateTableEntry is one rate-table row for shared-instance RPC.
type RateTableEntry struct {
	Hash           []byte    `msgpack:"hash"`
	Last           float64   `msgpack:"last"`
	RateViolations int       `msgpack:"rate_violations"`
	BlockedUntil   float64   `msgpack:"blocked_until"`
	Timestamps     []float64 `msgpack:"timestamps"`
}

func (t *Transport) SetConnectedToSharedInstance(v bool) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	if t.config != nil {
		t.config.ConnectedToSharedInstance = v
	}
}

func (t *Transport) ConnectedToSharedInstance() bool {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	if t.config == nil {
		return false
	}
	return t.config.ConnectedToSharedInstance
}

func (t *Transport) TransportIdentityHash() []byte {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	if t.transportIdentity == nil {
		return nil
	}
	return t.transportIdentity.Hash()
}

func (t *Transport) RPCAuthKey() []byte {
	t.mutex.RLock()
	id := t.rpcIdentity
	if id == nil {
		id = t.transportIdentity
	}
	t.mutex.RUnlock()
	if id == nil {
		return nil
	}
	priv, err := id.GetPrivateKey()
	if err != nil {
		return nil
	}
	sum := cryptography.Hash(priv)
	securemem.WipeBytes(priv)
	return sum
}

func (t *Transport) GetPathTable(maxHops *int) []PathTableEntry {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	now := time.Now()
	out := make([]PathTableEntry, 0, len(t.paths))
	truncLen := packet.TruncatedHashLength
	for key, path := range t.paths {
		if path == nil || pathExpired(path, now) {
			continue
		}
		hops := path.HopCount
		if maxHops != nil && int(hops) > *maxHops {
			continue
		}
		hash := append([]byte(nil), key[:truncLen]...)
		expires := float64(path.LastUpdated.Unix()) + float64(PathfinderE)
		if !path.Expires.IsZero() {
			expires = float64(path.Expires.Unix())
		}
		entry := PathTableEntry{
			Hash:      hash,
			Timestamp: float64(path.LastUpdated.Unix()),
			Via:       append([]byte(nil), path.NextHop...),
			Hops:      hops,
			Expires:   expires,
			Used:      float64(path.LastUpdated.Unix()),
		}
		if v, ok := identity.RecallStampValue(key[:]); ok && v > 0 {
			entry.Value = &v
		}
		if c, ok := identity.RecallLinkCost(key[:]); ok {
			entry.LRCost = &c
		}
		if path.Interface != nil {
			entry.Interface = path.Interface.GetName()
			if hasher, ok := path.Interface.(interface{ InterfaceHash() []byte }); ok {
				entry.InterfaceHash = hasher.InterfaceHash()
			}
		}
		entry.State = t.pathStates[key]
		out = append(out, entry)
	}
	return out
}

func (t *Transport) GetInterfaceStatsRPC() InterfaceStatsResponse {
	t.mutex.RLock()
	resp := InterfaceStatsResponse{
		Interfaces: make([]InterfaceStat, 0, len(t.interfaces)),
	}
	var rxTotal, txTotal uint64
	var rxsTotal, txsTotal float64
	var rxPackets, txPackets uint64
	for _, iface := range t.interfaces {
		if iface == nil {
			continue
		}
		if sampler, ok := iface.(interface{ SampleTraffic() }); ok {
			sampler.SampleTraffic()
		}
		rx := iface.GetRxBytes()
		tx := iface.GetTxBytes()
		rxTotal += rx
		txTotal += tx
		rxPackets += iface.GetRxPackets()
		txPackets += iface.GetTxPackets()
		st := InterfaceStat{
			Name:      iface.GetName(),
			ShortName: iface.GetName(),
			Type:      interfaceStatusType(iface),
			Status:    iface.IsOnline(),
			Mode:      byte(iface.GetMode()),
			MTU:       iface.GetMTU(),
			Gravity:   interfaceGravity(iface),
			RXB:       rx,
			TXB:       tx,
		}
		if i2 := iface.GetIFAC(); i2 != nil {
			sz := i2.Size()
			st.IFACSize = &sz
			if sh, ok := i2.(interface{ IdentityHash() []byte }); ok {
				st.IFACSignature = sh.IdentityHash()
			}
		}
		if v, ok := iface.(interface{ AnnouncesToInternalFlag() bool }); ok {
			st.AnnouncesToInternal = v.AnnouncesToInternalFlag()
		}
		if hasher, ok := iface.(interface{ InterfaceHash() []byte }); ok {
			st.Hash = hasher.InterfaceHash()
		}
		switch br := iface.(type) {
		case interface{ GetBitrate() int64 }:
			st.Bitrate = br.GetBitrate()
		case interface{ GetBitrate() int }:
			st.Bitrate = int64(br.GetBitrate())
		case interface{ GetBitrate() uint64 }:
			st.Bitrate = int64(br.GetBitrate()) // #nosec G115 -- bitrate display only
		}
		if clients, ok := iface.(interface{ Clients() int }); ok {
			n := clients.Clients()
			st.Clients = &n
		}
		if parent, ok := iface.(interface {
			Connectable() bool
			Base32() string
		}); ok {
			connectable := parent.Connectable()
			st.I2PConnectable = &connectable
			if b32 := parent.Base32(); b32 != "" {
				endpoint := b32 + ".b32.i2p"
				st.I2PB32 = &endpoint
			}
		}
		if blocked, ok := iface.(interface {
			BlockedIPCount() int
			BlockedIPs() []string
		}); ok {
			n := blocked.BlockedIPCount()
			st.BlockedIPs = &n
			if list := blocked.BlockedIPs(); len(list) > 0 {
				st.BlockedIPList = append([]string(nil), list...)
			}
		}
		if peer, ok := iface.(interface{ TunnelState() uint32 }); ok {
			label := i2pTunnelStateLabel(peer.TunnelState())
			st.TunnelState = &label
		}
		if peer, ok := iface.(interface{ LastError() string }); ok {
			if errText := peer.LastError(); errText != "" {
				st.I2PLastError = &errText
			}
		}
		if v, ok := iface.(interface{ IncomingAnnounceFrequency() float64 }); ok {
			st.IncomingAnnounceFrequency = v.IncomingAnnounceFrequency()
		}
		if v, ok := iface.(interface{ OutgoingAnnounceFrequency() float64 }); ok {
			st.OutgoingAnnounceFrequency = v.OutgoingAnnounceFrequency()
		}
		if v, ok := iface.(interface{ IncomingPRFrequency() float64 }); ok {
			st.IncomingPRFrequency = v.IncomingPRFrequency()
		}
		if v, ok := iface.(interface{ OutgoingPRFrequency() float64 }); ok {
			st.OutgoingPRFrequency = v.OutgoingPRFrequency()
		}
		if v, ok := iface.(interface{ PRBurstActive() bool }); ok {
			st.PRBurstActive = v.PRBurstActive()
		}
		if v, ok := iface.(interface{ PRBurstActivatedAt() float64 }); ok {
			st.PRBurstActivated = v.PRBurstActivatedAt()
		}
		if v, ok := iface.(interface{ PRBurstCount() int }); ok {
			st.PRBurstCount = v.PRBurstCount()
		}
		if v, ok := iface.(interface{ GetRxSpeed() float64 }); ok {
			st.RXS = v.GetRxSpeed()
			rxsTotal += st.RXS
		}
		if v, ok := iface.(interface{ GetTxSpeed() float64 }); ok {
			st.TXS = v.GetTxSpeed()
			txsTotal += st.TXS
		}
		if v, ok := iface.(interface{ GetRTT() time.Duration }); ok {
			if d := v.GetRTT(); d > 0 {
				ms := d.Seconds() * 1000
				st.RTTMs = &ms
			}
		}
		if v, ok := iface.(interface{ GetBandwidthAvailable() bool }); ok {
			avail := v.GetBandwidthAvailable()
			st.BandwidthAvailable = &avail
		}
		if t.ifaceStates != nil {
			if stt := t.ifaceStates.get(iface.GetName()); stt != nil {
				if stt.ingress != nil {
					st.HeldAnnounces = stt.ingress.HeldCount()
					st.BurstActive = stt.ingress.InBurst()
					st.BurstActivated = stt.ingress.BurstActivatedAt()
					st.BurstCount = stt.ingress.BurstCount()
				}
				if stt.egress != nil {
					target := stt.egress.Target()
					grace := stt.egress.Grace()
					penalty := stt.egress.Penalty()
					st.AnnounceRateTarget = &target
					st.AnnounceRateGrace = &grace
					st.AnnounceRatePenalty = &penalty
				}
			}
		}
		if q, ok := iface.(interface{ AnnounceQueueLen() int }); ok {
			st.AnnounceQueue = q.AnnounceQueueLen()
		}
		hs := health.Default.SnapshotIface(iface.GetName())
		st.IFACFail = hs.IFACFail.Total
		st.HMACFail = hs.HMACFail.Total
		st.AnnounceSigFail = hs.AnnounceSigFail.Total
		st.UnpackFail = hs.UnpackFail.Total
		st.PaddingFail = hs.PaddingFail.Total
		st.ProofFail = hs.ProofFail.Total
		st.LRProofHopMismatch = hs.LRProofHopMismatch.Total
		st.PathRebalance = hs.PathRebalance.Total
		st.RequestSkewReject = hs.RequestSkewReject.Total
		st.BlackholeHit = hs.BlackholeHit.Total
		st.LinkStaleClose = hs.LinkStaleClose.Total
		st.KeepaliveTimeout = hs.KeepaliveTimeout.Total
		st.ResourceStall = hs.ResourceStall.Total
		st.ResourceReq = hs.ResourceReq.Total
		st.ResourceHMU = hs.ResourceHMU.Total
		st.ResourceComplete = hs.ResourceComplete.Total
		st.RxOK = hs.RxOK.Total
		st.AnnounceOK = hs.AnnounceOK.Total
		st.AnnounceDup = hs.AnnounceDup.Total
		st.AnnounceMalformed = hs.AnnounceMalformed.Total
		st.AnnounceDestType = hs.AnnounceDestType.Total
		st.AnnounceBlackholed = hs.AnnounceBlackholed.Total
		st.AnnounceKeyMismatch = hs.AnnounceKeyMismatch.Total
		st.AnnounceMaxHops = hs.AnnounceMaxHops.Total
		st.AnnounceHeld = hs.AnnounceHeld.Total
		st.AnnounceSuppressed = hs.AnnounceSuppressed.Total
		st.PathRespSuppressed = hs.PathRespSuppressed.Total
		st.PathReqDup = hs.PathReqDup.Total
		st.PathReqNoCache = hs.PathReqNoCache.Total
		st.PathRespQueuedSkip = hs.PathRespQueuedSkip.Total
		st.LinkRelayUnknownIface = hs.LinkRelayUnknownIface.Total
		st.IntegrityFailRate = hs.IntegrityFailRate
		st.IntegritySamples60 = hs.IFACFail.Rate60 + hs.HMACFail.Rate60 + hs.UnpackFail.Rate60 + hs.PaddingFail.Rate60 + hs.RxOK.Rate60
		st.StaleCloses = hs.StaleCloses
		if ep, ok := iface.(interface {
			EndpointStatus() interfaces.EndpointStatus
		}); ok {
			if es := ep.EndpointStatus(); es.Tracked {
				st.EndpointDialFailures = es.DialFailures
				st.EndpointFlaps = es.Flaps
				st.EndpointQuarantined = es.Quarantined
				if es.Quarantined {
					st.EndpointQuarantineS = es.QuarantineRemaining.Seconds()
				}
			}
		}
		fillInterfaceAccounting(&st, iface)
		resp.Interfaces = append(resp.Interfaces, st)
	}
	resp.RXB = rxTotal
	resp.TXB = txTotal
	resp.RXS = rxsTotal
	resp.TXS = txsTotal
	resp.RXPackets = rxPackets
	lrxs, ltxs, frxs, ftxs := t.sampleFilteredAndLinkSpeeds()
	resp.LRXB = t.linkRxB.Load()
	resp.LTXB = t.linkTxB.Load()
	resp.LRXS = lrxs
	resp.LTXS = ltxs
	resp.FRXB = t.filteredRxB.Load()
	resp.FTXB = t.filteredTxB.Load()
	resp.FRXS = frxs
	resp.FTXS = ftxs
	resp.TXPackets = txPackets
	var arx, atx uint64
	for _, iface := range t.interfaces {
		if iface == nil {
			continue
		}
		if v, ok := iface.(interface{ AnnounceRXCount() uint64 }); ok {
			arx += v.AnnounceRXCount()
		}
		if v, ok := iface.(interface{ AnnounceTXCount() uint64 }); ok {
			atx += v.AnnounceTXCount()
		}
	}
	resp.ARXPackets = arx
	resp.ATXPackets = atx
	resp.PRXPackets = t.PRRxCount.Load()
	resp.PTXPackets = t.PRTxCount.Load()
	resp.TLinks, resp.ALinks = t.linkCountsLocked()
	resp.PLinks = resp.TLinks - resp.ALinks
	resp.TPCount = len(t.paths)
	resp.ActpCount = resp.TPCount
	resp.UnupCount = 0

	rxPPS, txPPS := t.updatePacketPPS(rxPackets, txPackets)
	resp.RXPPS = rxPPS
	resp.TXPPS = txPPS
	aggregateInterfaceStatsTotals(&resp)
	trHealth := health.Default.SnapshotTransport()
	resp.Health = trHealth
	resp.NetmonFlap = trHealth.NetmonFlap.Total
	total, heights, dropped := t.inboundQueueSnapshot()
	fillInboundQueueStats(&resp, total, heights, dropped, t.inboundQueueSizes)
	_, resp.ActiveLinks = t.linkCountsLocked()
	if t.transportIdentity != nil {
		resp.TransportID = t.transportIdentity.Hash()
	}
	if t.networkIdentity != nil {
		resp.NetworkID = t.networkIdentity.Hash()
	}
	if t.probeDestination != nil {
		resp.ProbeResponder = t.probeDestination.GetHash()
	}
	if !t.startTime.IsZero() {
		resp.TransportUptime = time.Since(t.startTime).Seconds()
	}
	ms := t.memoryStatsUnlocked()
	resp.PathCount = ms.Paths
	resp.PacketHashCount = ms.PacketHashes
	resp.AnnounceCacheCount = ms.AnnouncePacketCache
	resp.SeenAnnounceCount = ms.SeenAnnounces
	t.mutex.RUnlock()
	resp.Protect = protect.CurrentSnapshot()
	return resp
}

// GetMemoryStatsRPC returns Go runtime memory stats plus per-table entry
// counts for rgostatus --memory. Go-only: Python shared instances do not
// serve this key and clients must tolerate an empty or failed reply.
func (t *Transport) GetMemoryStatsRPC() map[string]any {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out := map[string]any{
		"heap_alloc":     ms.HeapAlloc,
		"heap_inuse":     ms.HeapInuse,
		"heap_idle":      ms.HeapIdle,
		"heap_released":  ms.HeapReleased,
		"heap_sys":       ms.HeapSys,
		"stack_inuse":    memStatsStackInuse(ms),
		"sys":            ms.Sys,
		"goroutines":     runtime.NumGoroutine(),
		"num_gc":         ms.NumGC,
		"pause_total_ns": memStatsPauseTotalNs(ms),
		"memlimit":       debug.SetMemoryLimit(-1),
	}
	if t == nil {
		return out
	}
	t.mutex.RLock()
	tables := t.memoryStatsUnlocked()
	t.mutex.RUnlock()
	out["paths"] = tables.Paths
	out["packet_hashes"] = tables.PacketHashes
	out["announce_cache"] = tables.AnnouncePacketCache
	out["seen_announces"] = tables.SeenAnnounces
	out["announce_table"] = tables.AnnounceTable
	out["held_announces"] = tables.HeldAnnounces
	return out
}

// updatePacketPPS refreshes transport-wide packet rates for rnstatus -p.
// sampleFilteredAndLinkSpeeds derives per-second filtered/link byte rates
// from the monotonic counters, mirroring Python's speed counters on
// Transport (link_speed_rx/tx, filtered_speed_rx/tx).
func (t *Transport) sampleFilteredAndLinkSpeeds() (lrxs, ltxs, frxs, ftxs float64) {
	t.ppsMu.Lock()
	defer t.ppsMu.Unlock()
	now := time.Now()
	if t.ppsSampleAt.IsZero() {
		t.ppsSampleAt = now
		return
	}
	td := now.Sub(t.ppsSampleAt).Seconds()
	if td <= 0 {
		return 0, 0, 0, 0
	}
	lrx, ltx := t.linkRxB.Load(), t.linkTxB.Load()
	frx, ftx := t.filteredRxB.Load(), t.filteredTxB.Load()
	lrxs = float64(lrx-t.ppsLastLinkRx) / td
	ltxs = float64(ltx-t.ppsLastLinkTx) / td
	frxs = float64(frx-t.ppsLastFilteredRx) / td
	ftxs = float64(ftx-t.ppsLastFilteredTx) / td
	t.ppsLastLinkRx, t.ppsLastLinkTx = lrx, ltx
	t.ppsLastFilteredRx, t.ppsLastFilteredTx = frx, ftx
	return
}

// Safe under concurrent GetInterfaceStatsRPC callers (own mutex).
func (t *Transport) updatePacketPPS(rxPackets, txPackets uint64) (rxPPS, txPPS float64) {
	now := time.Now()
	t.ppsMu.Lock()
	defer t.ppsMu.Unlock()
	if t.ppsSampleAt.IsZero() {
		t.ppsSampleAt = now
		t.ppsLastRxPackets = rxPackets
		t.ppsLastTxPackets = txPackets
		if !t.startTime.IsZero() {
			td := now.Sub(t.startTime).Seconds()
			if td > 0 {
				t.rxPPS = float64(rxPackets) / td
				t.txPPS = float64(txPackets) / td
			}
		}
		return t.rxPPS, t.txPPS
	}
	td := now.Sub(t.ppsSampleAt).Seconds()
	if td <= 0 {
		return t.rxPPS, t.txPPS
	}
	t.rxPPS = float64(rxPackets-t.ppsLastRxPackets) / td
	t.txPPS = float64(txPackets-t.ppsLastTxPackets) / td
	t.ppsSampleAt = now
	t.ppsLastRxPackets = rxPackets
	t.ppsLastTxPackets = txPackets
	return t.rxPPS, t.txPPS
}

func (t *Transport) countActiveLinksLocked() int {
	n := 0
	for _, l := range t.links {
		if l == nil {
			continue
		}
		if statuser, ok := l.(interface{ GetStatus() byte }); ok {
			// Link.StatusActive is 0x02 in pkg/link.
			if statuser.GetStatus() == 0x02 {
				n++
			}
		}
	}
	return n
}

func i2pTunnelStateLabel(state uint32) string {
	switch state {
	case 0x01:
		return "Tunnel Active"
	case 0x02:
		return "Tunnel Unresponsive"
	default:
		return "Creating Tunnel"
	}
}

func (t *Transport) GetRateTableRPC() []RateTableEntry {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	if t.ifaceStates == nil {
		return nil
	}
	out := make([]RateTableEntry, 0)
	for _, e := range t.ifaceStates.snapshot() {
		if e.state == nil || e.state.ingress == nil {
			continue
		}
		out = append(out, RateTableEntry{
			Hash: []byte(e.name),
			Last: float64(time.Now().Unix()),
		})
	}
	return out
}

// GetKnownDestinationsRPC answers the shared-instance "known_destinations"
// get request (RNS 1.6.1 Reticulum.get_known_destinations): a msgpack map of
// raw destination hashes to 8-field entries. Python split-mode clients fetch
// this over RPC when the shared database is not directly readable.
func (t *Transport) GetKnownDestinationsRPC() msgpack.RawMessage {
	blob, err := identity.MarshalKnownDestinationsRPC()
	if err != nil {
		return nil
	}
	return blob
}

func (t *Transport) DropPathRPC(destinationHash []byte) bool {
	if t == nil || len(destinationHash) != 16 {
		return false
	}
	had := t.HasPath(destinationHash)
	t.ExpirePath(destinationHash)
	return had
}

func (t *Transport) DropAllViaRPC(transportHash []byte) int {
	dropped := 0
	t.mutex.Lock()
	defer t.mutex.Unlock()
	for key, path := range t.paths {
		if path != nil && len(path.NextHop) == len(transportHash) {
			if string(path.NextHop) == string(transportHash) {
				delete(t.paths, key)
				dropped++
			}
		}
	}
	return dropped
}

// DropAnnounceQueuesRPC discards per-interface outgoing announce queues.
// Matches Python Transport.drop_announce_queues. It does not clear the
// pathfinder held-announce cache.
func (t *Transport) DropAnnounceQueuesRPC() int {
	n := 0
	for _, e := range t.snapshotRegisteredInterfaces() {
		if e.iface == nil {
			continue
		}
		if q, ok := e.iface.(interface{ DropAnnounceQueue() int }); ok {
			n += q.DropAnnounceQueue()
		}
	}
	return n
}

// interfaceStatusType returns the concrete Go type name, matching Python
// type(interface).__name__ (UDPInterface, TCPClientInterface, ...).
func interfaceStatusType(iface common.NetworkInterface) string {
	if iface == nil {
		return "Interface"
	}
	rt := reflect.TypeOf(iface)
	for rt != nil && rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt == nil {
		return "Interface"
	}
	if name := rt.Name(); name != "" {
		return name
	}
	return "Interface"
}

// linkCountsLocked returns total and validated link counts. The caller must
// hold t.mutex (read or write). It must not call back into a method that
// acquires t.mutex because Go RWMutex read locks are not reentrant once a
// writer is queued.
func (t *Transport) linkCountsLocked() (total, validated int) {
	if t.linkTable != nil {
		return t.linkTable.counts()
	}
	return len(t.links), t.countActiveLinksLocked()
}

func (t *Transport) GetLinkCountRPC() int {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	total, _ := t.linkCountsLocked()
	return total
}

func (t *Transport) GetActiveLinkCountRPC() int {
	t.mutex.RLock()
	defer t.mutex.RUnlock()
	_, validated := t.linkCountsLocked()
	return validated
}

func fillInterfaceAccounting(st *InterfaceStat, iface common.NetworkInterface) {
	if st == nil || iface == nil {
		return
	}
	if v, ok := iface.(interface{ ProtocolViolations() uint64 }); ok {
		st.ProtocolViolations = v.ProtocolViolations()
	}
	if v, ok := iface.(interface{ IFACViolations() uint64 }); ok {
		st.IFACViolations = v.IFACViolations()
	}
	if v, ok := iface.(interface{ PacketFilterHits() uint64 }); ok {
		st.PacketFilterHits = v.PacketFilterHits()
	}
	if v, ok := iface.(interface{ AnnounceRXBytes() uint64 }); ok {
		st.ARXB = v.AnnounceRXBytes()
	}
	if v, ok := iface.(interface{ AnnounceTXBytes() uint64 }); ok {
		st.ATXB = v.AnnounceTXBytes()
	}
	if v, ok := iface.(interface{ AnnounceRXCount() uint64 }); ok {
		st.ARXC = v.AnnounceRXCount()
	}
	if v, ok := iface.(interface{ AnnounceTXCount() uint64 }); ok {
		st.ATXC = v.AnnounceTXCount()
	}
	if v, ok := iface.(interface{ PathRequestRXBytes() uint64 }); ok {
		st.PRXB = v.PathRequestRXBytes()
	}
	if v, ok := iface.(interface{ PathRequestTXBytes() uint64 }); ok {
		st.PTXB = v.PathRequestTXBytes()
	}
	if v, ok := iface.(interface{ PathRequestRXCount() uint64 }); ok {
		st.PRXC = v.PathRequestRXCount()
	}
	if v, ok := iface.(interface{ PathRequestTXCount() uint64 }); ok {
		st.PTXC = v.PathRequestTXCount()
	}
	if v, ok := iface.(interface{ AnnounceRXSpeed() float64 }); ok {
		st.ARXS = v.AnnounceRXSpeed()
	}
	if v, ok := iface.(interface{ AnnounceTXSpeed() float64 }); ok {
		st.ATXS = v.AnnounceTXSpeed()
	}
	if v, ok := iface.(interface{ PathRequestRXSpeed() float64 }); ok {
		st.PRXS = v.PathRequestRXSpeed()
	}
	if v, ok := iface.(interface{ PathRequestTXSpeed() float64 }); ok {
		st.PTXS = v.PathRequestTXSpeed()
	}
	// RNS 1.6.1 filtered-traffic and tunnel metadata keys.
	if v, ok := iface.(interface{ FilteredRxB() uint64 }); ok {
		st.FRXB = v.FilteredRxB()
	}
	if v, ok := iface.(interface{ FilteredTxB() uint64 }); ok {
		st.FTXB = v.FilteredTxB()
	}
	if v, ok := iface.(interface{ FilteredRxSpeed() float64 }); ok {
		st.FRXS = v.FilteredRxSpeed()
	}
	if v, ok := iface.(interface{ FilteredTxSpeed() float64 }); ok {
		st.FTXS = v.FilteredTxSpeed()
	}
	if v, ok := iface.(interface{ FilteredAnnounceCount() uint64 }); ok {
		st.AFRXC = v.FilteredAnnounceCount()
	}
	if v, ok := iface.(interface{ LocalTunnelID() []byte }); ok {
		if id := v.LocalTunnelID(); len(id) > 0 {
			st.TunnelID = id
		}
	}
	if v, ok := iface.(interface{ RemoteTransportHash() []byte }); ok {
		if h := v.RemoteTransportHash(); len(h) > 0 {
			st.RemoteTransportID = h
		}
	}
	// rem_* keys are null on shared-medium interfaces like Python.
	var sharedMedium bool
	if v, ok := iface.(interface{ SharedMedium() bool }); ok {
		sharedMedium = v.SharedMedium()
	}
	if !sharedMedium {
		if v, ok := iface.(interface {
			RemoteTunnelMeta() (impl, vers string, isTN, ok bool, dstCost, prCost float64)
		}); ok {
			impl, vers, isTN, ok, dstCost, prCost := v.RemoteTunnelMeta()
			if ok {
				st.RemImpl = &impl
				st.RemVers = common.VersionTuple(vers)
				st.RemIsTN = &isTN
				st.RemDstCost = &dstCost
				st.RemPRCost = &prCost
			}
		}
	}
}

func inboundDroppedToInt(v uint64) int {
	if v > uint64(math.MaxInt) {
		return math.MaxInt
	}
	return int(v)
}

func fillInboundQueueStats(resp *InterfaceStatsResponse, total int, heights [inboundQueueCount]int, dropped [inboundQueueCount]uint64, sizes [inboundQueueCount]int) {
	if resp == nil {
		return
	}
	dql := queueSizeOrDefault(sizes[TCData], defaultInboundDataQueueLen)
	aql := queueSizeOrDefault(sizes[TCAnnounce], defaultInboundAnnounceQueueLen)
	pql := queueSizeOrDefault(sizes[TCPathRequest], defaultInboundPRQueueLen)
	ilql := queueSizeOrDefault(sizes[TCIngressLimited], defaultInboundILQueueLen)
	tql := dql + aql + pql + ilql

	resp.RXQT = total
	resp.RXQD = heights[TCData]
	resp.RXQA = heights[TCAnnounce]
	resp.RXQP = heights[TCPathRequest]
	resp.RXQIL = heights[TCIngressLimited]
	resp.RXQTD = inboundDroppedToInt(dropped[TCData] + dropped[TCAnnounce] + dropped[TCPathRequest] + dropped[TCIngressLimited])
	resp.RXQDD = inboundDroppedToInt(dropped[TCData])
	resp.RXQAD = inboundDroppedToInt(dropped[TCAnnounce])
	resp.RXQPD = inboundDroppedToInt(dropped[TCPathRequest])
	resp.RXQILD = inboundDroppedToInt(dropped[TCIngressLimited])
	if tql > 0 && total > 0 {
		resp.TQPressure = float64(total) / float64(tql)
	}
	if dql > 0 && heights[TCData] > 0 {
		resp.DQPressure = float64(heights[TCData]) / float64(dql)
	}
	if aql > 0 && heights[TCAnnounce] > 0 {
		resp.AQPressure = float64(heights[TCAnnounce]) / float64(aql)
	}
	if pql > 0 && heights[TCPathRequest] > 0 {
		resp.PQPressure = float64(heights[TCPathRequest]) / float64(pql)
	}
	if ilql > 0 && heights[TCIngressLimited] > 0 {
		resp.ILQPressure = float64(heights[TCIngressLimited]) / float64(ilql)
	}
}

func queueSizeOrDefault(size, def int) int {
	if size > 0 {
		return size
	}
	return def
}

func aggregateInterfaceStatsTotals(resp *InterfaceStatsResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Interfaces {
		st := &resp.Interfaces[i]
		resp.ARXB += st.ARXB
		resp.ATXB += st.ATXB
		resp.ARXS += st.ARXS
		resp.ATXS += st.ATXS
		resp.ARXF += st.IncomingAnnounceFrequency
		resp.ATXF += st.OutgoingAnnounceFrequency
		resp.PRXB += st.PRXB
		resp.PTXB += st.PTXB
		resp.PRXS += st.PRXS
		resp.PTXS += st.PTXS
		resp.PRXF += st.IncomingPRFrequency
		resp.PTXF += st.OutgoingPRFrequency
	}
}

func (t *Transport) GetNextHopRPC(destinationHash []byte) []byte {
	return t.NextHop(destinationHash)
}

func (t *Transport) GetNextHopIfNameRPC(destinationHash []byte) string {
	return t.NextHopInterface(destinationHash)
}

func (t *Transport) GetFirstHopTimeoutRPC(destinationHash []byte) float64 {
	return t.FirstHopTimeout(destinationHash)
}

func (t *Transport) IsBlackholedRPC(identityHash []byte) bool {
	tab := t.BlackholeTable()
	if tab == nil {
		return false
	}
	return tab.Has(identityHash)
}

func (t *Transport) GetBlackholedIdentitiesRPC() map[string]any {
	tab := t.BlackholeTable()
	if tab == nil {
		return map[string]any{}
	}
	snap := tab.Snapshot()
	out := make(map[string]any, len(snap))
	for _, e := range snap {
		// Blackhole maps are keyed by raw identity hash bytes. Msgpack map
		// keys that are binary decode as string in some clients, so use hex for
		// stable Go JSON tools and also include identity field in the value.
		key := string(e.Hash[:])
		out[key] = map[string]any{
			"until":  e.Entry.Until,
			"reason": e.Entry.Reason,
			"source": append([]byte(nil), e.Entry.Source...),
		}
	}
	return out
}
