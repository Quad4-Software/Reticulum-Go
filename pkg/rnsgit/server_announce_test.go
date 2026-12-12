// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package rnsgit

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
)

// TestStartAnnouncesPageNodeBeforeFirstTick checks that Start puts the
// nomadnetwork.node destination on the wire immediately. A 7 hour announce
// interval never ticks during this test so a startup announce that runs
// before the page node exists would leave that hash unseen.
func TestStartAnnouncesPageNodeBeforeFirstTick(t *testing.T) {
	capture, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	forwardPort := capture.LocalAddr().(*net.UDPAddr).Port

	listenConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	listenPort := listenConn.LocalAddr().(*net.UDPAddr).Port
	_ = listenConn.Close()

	rnsDir := t.TempDir()
	conf := fmt.Sprintf(`[reticulum]
enable_transport = no
share_instance = no
enable_sandbox = no
enable_seccomp = no

[interfaces]
  [[page_udp]]
    type = UDPInterface
    enabled = yes
    listen_ip = 127.0.0.1
    listen_port = %d
    forward_ip = 127.0.0.1
    forward_port = %d

[stamps]
destination_value = 1
`, listenPort, forwardPort)
	if err := os.WriteFile(filepath.Join(rnsDir, "config"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	id, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	node, err := NewNode(&ServerConfig{
		ConfigDir:        t.TempDir(),
		NodeName:         "page-announce-test",
		AnnounceInterval: 420,
		ServeNomadNet:    true,
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.Start(rnsDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Stop() })

	pageHash, err := hex.DecodeString(node.PageDestHash())
	if err != nil {
		t.Fatal(err)
	}
	reposHash, err := hex.DecodeString(node.ReposDestHash())
	if err != nil {
		t.Fatal(err)
	}

	var reposSeen, pageSeen bool
	deadline := time.Now().Add(20 * time.Second)
	buf := make([]byte, 2048)
	for time.Now().Before(deadline) {
		_ = capture.SetReadDeadline(time.Now().Add(time.Until(deadline)))
		nread, _, err := capture.ReadFromUDP(buf)
		if err != nil {
			break
		}
		pkt := buf[:nread]
		if bytes.Contains(pkt, pageHash) {
			pageSeen = true
		}
		if bytes.Contains(pkt, reposHash) {
			reposSeen = true
		}
		if pageSeen && reposSeen {
			return
		}
	}
	if !reposSeen {
		t.Fatal("startup did not announce the repositories destination")
	}
	t.Fatal("startup announced repositories but not the page node")
}
