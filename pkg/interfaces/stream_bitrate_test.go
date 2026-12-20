// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io
//go:build !js && !rns_slim

package interfaces

import "testing"

// Stream network interfaces must not inherit the 1200 bps base default:
// announce_cap paces rebroadcasts by tx_time/announce_cap, so a 1200 bps
// QUIC uplink waits ~100 s per announce and the outgoing queue hoards
// entries while idle. Python assigns BITRATE_GUESS (10 Mbps) to TCP-class
// interfaces for this reason.
func TestStreamInterfaceBitrateGuess(t *testing.T) {
	quicClient, err := NewQUICClientInterface("br_qc", "127.0.0.1", 1, false, QUICClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	quicServer, err := NewQUICServerInterface("br_qs", "127.0.0.1", 0, QUICServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wtClient, err := NewWebTransportClientInterfaceWithRetries("br_wc", "127.0.0.1", 1, "", false, 0, WebTransportClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wtServer, err := NewWebTransportServerInterface("br_ws", "127.0.0.1", 0, "", WebTransportServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	httpsClient, err := NewHTTPSClientInterfaceWithRetries("br_hc", "127.0.0.1", 1, false, 0, HTTPSClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	httpsServer, err := NewHTTPSServerInterface("br_hs", "127.0.0.1", 0, HTTPSServerOptions{})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		got  int64
	}{
		{"QUICClient", quicClient.GetBitrate()},
		{"QUICServer", quicServer.GetBitrate()},
		{"WebTransportClient", wtClient.GetBitrate()},
		{"WebTransportServer", wtServer.GetBitrate()},
		{"HTTPSClient", httpsClient.GetBitrate()},
		{"HTTPSServer", httpsServer.GetBitrate()},
	}
	for _, c := range cases {
		if c.got != BitrateGuess {
			t.Errorf("%s bitrate=%d want %d", c.name, c.got, BitrateGuess)
		}
	}
}
