// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io
//go:build !js && !rns_slim

package interfaces

import "testing"

// Fan-out on a server interface with zero connected peers is a no-op,
// matching TCPServerInterface and Python process_outgoing. An idle listener
// is a normal state, not a send error.
func TestServerFanoutZeroSessionsNoError(t *testing.T) {
	qs, err := NewQUICServerInterface("fanout_qs", "127.0.0.1", 0, QUICServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := qs.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = qs.Stop() }()

	ws, err := NewWebTransportServerInterface("fanout_ws", "127.0.0.1", 0, "", WebTransportServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Stop() }()

	hs, err := NewHTTPSServerInterface("fanout_hs", "127.0.0.1", 0, HTTPSServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := hs.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hs.Stop() }()

	servers := []struct {
		name string
		send func([]byte) error
	}{
		{"QUIC", func(b []byte) error { return qs.Send(b, "") }},
		{"WebTransport", func(b []byte) error { return ws.Send(b, "") }},
		{"HTTPS", func(b []byte) error { return hs.Send(b, "") }},
	}
	for _, s := range servers {
		if err := s.send([]byte{0x01, 0x02, 0x03}); err != nil {
			t.Errorf("%s server send with zero sessions: %v, want nil", s.name, err)
		}
	}
}
