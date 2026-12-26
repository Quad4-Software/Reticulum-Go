// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io
//go:build !js && !rns_slim

package transport

import (
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
)

type idleAnnounceServer interface {
	common.NetworkInterface
	Start() error
	Stop() error
	AnnounceQueueLen() int
}

// A stream server with no connected sessions still retransmits mesh
// announces, and its outgoing announce queue must drain at the pace
// announce_cap allows. At the inherited 1200 bps base default the cap
// window per announce is seconds to minutes, so the queue could only
// grow while idle.
func TestStreamServerIdleQueueDrains(t *testing.T) {
	servers := []struct {
		name string
		make func() (idleAnnounceServer, error)
	}{
		{"quic", func() (idleAnnounceServer, error) {
			return interfaces.NewQUICServerInterface("idle-qs", "127.0.0.1", 0, interfaces.QUICServerOptions{})
		}},
		{"webtransport", func() (idleAnnounceServer, error) {
			return interfaces.NewWebTransportServerInterface("idle-ws", "127.0.0.1", 0, "", interfaces.WebTransportServerOptions{})
		}},
		{"https", func() (idleAnnounceServer, error) {
			return interfaces.NewHTTPSServerInterface("idle-hs", "127.0.0.1", 0, interfaces.HTTPSServerOptions{})
		}},
	}
	for _, tc := range servers {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
			t.Cleanup(func() { _ = tr.Close() })

			in := &statsQueueIface{}
			in.Name = tc.name + "-in"
			in.Enabled = true
			in.Online = true
			in.Bitrate = 1_000_000
			in.Mode = common.IFModeFull

			srv, err := tc.make()
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Stop() })

			if err := tr.RegisterInterface(in.GetName(), in); err != nil {
				t.Fatal(err)
			}
			if err := tr.RegisterInterface(srv.GetName(), srv); err != nil {
				t.Fatal(err)
			}

			pkt := make([]byte, 300)
			pkt[1] = 1
			for i := 0; i < 40; i++ {
				dest := make([]byte, 16)
				dest[0] = byte(i + 1)
				copy(pkt[2:], dest)
				if err := tr.forwardAnnouncePacket(pkt, destKey(dest), dest, in, nil); err != nil {
					t.Fatal(err)
				}
			}

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if srv.AnnounceQueueLen() <= 2 {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
			t.Fatalf("idle %s server queue stuck at %d after 5s", tc.name, srv.AnnounceQueueLen())
		})
	}
}
