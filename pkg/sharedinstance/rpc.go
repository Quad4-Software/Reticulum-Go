// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package sharedinstance

import (
	"encoding/hex"
	"net"
	rdebug "runtime/debug"
	"strconv"
	"sync"
	"time"

	"git.quad4.io/libraries/msgpack/v5/pkg/msgpack"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/profiler"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/transport"
)

// RPCHandler serves shared-instance control requests.
type RPCHandler struct {
	Transport *transport.Transport
	// Manage, when set, serves the RNS 1.5.5 "manage" RPC path:
	// attach_interface, detach_interface and reload_interface by name.
	// It returns true, false, or nil exactly like Python rpc_return.
	Manage func(action, name string) any
}

func (h *RPCHandler) Handle(call map[string]any) any {
	if h == nil || h.Transport == nil {
		return nil
	}
	if get, ok := call["get"].(string); ok {
		switch get {
		case "path_table":
			var maxHops *int
			if mh, ok := call["max_hops"].(int64); ok {
				v := int(mh)
				maxHops = &v
			} else if mh, ok := call["max_hops"].(int); ok {
				maxHops = &mh
			}
			return h.Transport.GetPathTable(maxHops)
		case "interface_stats":
			return h.Transport.GetInterfaceStatsRPC()
		case "rate_table":
			return h.Transport.GetRateTableRPC()
		case "known_destinations":
			return h.Transport.GetKnownDestinationsRPC()
		case "next_hop_if_name":
			return h.Transport.GetNextHopIfNameRPC(decodeHash(call["destination_hash"]))
		case "next_hop":
			return h.Transport.GetNextHopRPC(decodeHash(call["destination_hash"]))
		case "first_hop_timeout":
			return h.Transport.GetFirstHopTimeoutRPC(decodeHash(call["destination_hash"]))
		case "lowest_interface_bitrate":
			return h.Transport.SlowestOnlineBitrate()
		case "medium_path_timeout":
			return h.Transport.MediumPathTimeout()
		case "link_distribution":
			return h.Transport.LinkDistributionRPC()
		case "link_count":
			return h.Transport.GetLinkCountRPC()
		case "active_link_count":
			return h.Transport.GetActiveLinkCountRPC()
		case "blackholed_identities":
			return h.Transport.GetBlackholedIdentitiesRPC()
		case "is_blackholed":
			return h.Transport.IsBlackholedRPC(decodeHash(call["identity_hash"]))
		case "profiling_results":
			return profiler.ResultsOrNil()
		case "memory_stats":
			return h.Transport.GetMemoryStatsRPC()
		}
	}
	// RNS 1.6.0 destination-type requirement calls (requester/signature
	// unchecked, matching upstream TODO).
	if fn, ok := call["wants_destination_type"].(string); ok {
		requester, _ := call["requester"].(string)
		return h.Transport.WantsDestinationTypeRPC(fn, requester)
	}
	if fn, ok := call["unwants_destination_type"].(string); ok {
		requester, _ := call["requester"].(string)
		return h.Transport.UnwantsDestinationTypeRPC(fn, requester)
	}
	if _, ok := call["unwants_all_destination_types"]; ok {
		requester, _ := call["requester"].(string)
		return h.Transport.UnwantsAllDestinationTypesRPC(requester)
	}
	if manage, ok := call["manage"].(string); ok {
		switch manage {
		case "attach_interface", "detach_interface", "reload_interface":
			if h.Manage == nil {
				return false
			}
			name, _ := call["name"].(string)
			return h.Manage(manage, name)
		}
	}
	if drop, ok := call["drop"].(string); ok {
		switch drop {
		case "path":
			return h.Transport.DropPathRPC(decodeHash(call["destination_hash"]))
		case "all_via":
			return h.Transport.DropAllViaRPC(decodeHash(call["destination_hash"]))
		case "announce_queues":
			return h.Transport.DropAnnounceQueuesRPC()
		}
	}
	if hash := decodeHash(call["blackhole_identity"]); hash != nil {
		until, _ := call["until"].(float64)
		reason, _ := call["reason"].(string)
		tab := h.Transport.BlackholeTable()
		if tab != nil {
			ok, _ := tab.Add(hash, until, reason)
			return ok
		}
		return false
	}
	if hash := decodeHash(call["unblackhole_identity"]); hash != nil {
		tab := h.Transport.BlackholeTable()
		if tab != nil {
			ok, _ := tab.Remove(hash)
			return ok
		}
		return false
	}
	return nil
}

func decodeHash(v any) []byte {
	switch h := v.(type) {
	case []byte:
		return h
	case string:
		b, err := hex.DecodeString(h)
		if err != nil {
			return nil
		}
		return b
	default:
		return nil
	}
}

// RPCServer listens for authenticated msgpack RPC calls from local clients.
type RPCServer struct {
	listener  net.Listener
	authkey   []byte
	handler   *RPCHandler
	wg        sync.WaitGroup
	done      chan struct{}
	closeOnce sync.Once
}

// StartRPCServer binds the instance control port and serves requests.
func StartRPCServer(cfg *common.ReticulumConfig, tr *transport.Transport) (*RPCServer, error) {
	if cfg == nil || tr == nil {
		return nil, nil
	}
	authkey := cfg.RPCKey
	if len(authkey) == 0 {
		authkey = tr.RPCAuthKey()
	}
	if len(authkey) == 0 {
		return nil, nil
	}
	var (
		ln  net.Listener
		err error
	)
	useUnix := common.SharedInstanceUsesUnix(cfg.SharedInstanceType)
	if useUnix {
		name := cfg.InstanceName
		if name == "" {
			name = "default"
		}
		ln, err = net.Listen("unix", "@"+"rns/"+name+"/rpc")
	} else {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.InstanceControlPort)))
	}
	if err != nil {
		return nil, err
	}
	s := &RPCServer{
		listener: ln,
		authkey:  authkey,
		handler:  &RPCHandler{Transport: tr},
		done:     make(chan struct{}),
	}

	s.wg.Add(1)
	go s.serve()
	debug.Log(debug.DebugInfo, "Shared instance RPC listening", "addr", ln.Addr().String())
	return s, nil
}

// SetManager installs the handler for the "manage" RPC path after server
// creation, letting the owning node wire interface attach/detach/reload.
func (s *RPCServer) SetManager(fn func(action, name string) any) {
	if s != nil && s.handler != nil {
		s.handler.Manage = fn
	}
}

func (s *RPCServer) serve() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		default:
		}
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			// A persistent accept failure (fd exhaustion, emfile) must not
			// spin the loop at full rate.
			select {
			case <-s.done:
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() { _ = c.Close() }()
			defer func() {
				if r := recover(); r != nil {
					debug.Log(debug.DebugCritical, "Shared instance RPC panic",
						"error", r, "stack", string(rdebug.Stack()))
				}
			}()
			// Bound the whole auth+request read: a client that connects and
			// stalls would otherwise hold this goroutine and fd forever.
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			if err := AuthenticateServer(c, s.authkey); err != nil {
				debug.Log(debug.DebugError, "Shared instance RPC auth failed", "error", err)
				return
			}
			payload, err := recvBytes(c, 1<<20)
			if err != nil {
				return
			}
			var call map[string]any
			if err := msgpack.Unmarshal(payload, &call); err != nil {
				return
			}
			resp := s.handler.Handle(call)
			out, err := msgpack.Marshal(resp)
			if err != nil {
				return
			}
			_ = sendBytes(c, out)
		}(conn)
	}
}

func (s *RPCServer) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		if s.listener != nil {
			_ = s.listener.Close()
		}
	})
	s.wg.Wait()
	return nil
}
