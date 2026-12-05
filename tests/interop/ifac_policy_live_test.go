// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

// Live IFAC policy checks against a local Python peer. RUN_LIVE_INTEROP=1.

package interop

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/destination"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/identity"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/ifac"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/interfaces"
	"git.quad4.io/reticulum/Reticulum-Go/pkg/transport"
)

func ifacPolicyConfig(policy string) *common.ReticulumConfig {
	cfg := interopPeerConfig()
	cfg.EnableTransport = true
	cfg.IFACPolicy = policy
	return cfg
}

func addPolicyUDP(t *testing.T, tr *transport.Transport, name string, pyListen, pyForward int, netname, netkey, prevKey string) {
	t.Helper()
	addr := "127.0.0.1:" + strconv.Itoa(pyForward)
	target := "127.0.0.1:" + strconv.Itoa(pyListen)
	iface, err := interfaces.NewUDPInterface(name, addr, target, true)
	if err != nil {
		t.Fatalf("udp %s: %v", name, err)
	}
	if netname != "" || netkey != "" {
		id, err := ifac.New(ifacInteropSize, netname, netkey)
		if err != nil {
			t.Fatalf("ifac %s: %v", name, err)
		}
		iface.SetIFAC(id)
		if prevKey != "" {
			prev, err := ifac.New(ifacInteropSize, netname, prevKey)
			if err != nil {
				t.Fatalf("previous ifac %s: %v", name, err)
			}
			iface.SetIFACPrevious(prev)
		}
	}
	if err := tr.RegisterInterface(name, iface); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	if err := iface.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
}

type pyPeer struct {
	cmd *exec.Cmd
	br  *bufio.Reader
}

func startPyPeer(t *testing.T, ctx context.Context, script string, env []string) *pyPeer {
	t.Helper()
	cmd := exec.CommandContext(ctx, pythonExe(), pyScript(t, script))
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start python: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return &pyPeer{cmd: cmd, br: bufio.NewReader(out)}
}

func (p *pyPeer) expectReady(t *testing.T, ctx context.Context) {
	t.Helper()
	line, err := readLineTimeout(ctx, p.br, 30*time.Second)
	if err != nil {
		t.Fatalf("wait READY: %v", err)
	}
	if strings.TrimSpace(line) != "READY" {
		t.Fatalf("expected READY, got %q", line)
	}
}

func (p *pyPeer) readHash(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	line, err := readLineTimeout(ctx, p.br, 5*time.Second)
	if err != nil {
		t.Fatalf("wait hash: %v", err)
	}
	b, err := hex.DecodeString(strings.TrimSpace(line))
	if err != nil || len(b) != 16 {
		t.Fatalf("bad hash %q: %v", line, err)
	}
	return b
}

func udpEnv(listen, forward int, extra ...string) []string {
	env := []string{
		"INTEROP_LISTEN_PORT=" + strconv.Itoa(listen),
		"INTEROP_FORWARD_PORT=" + strconv.Itoa(forward),
	}
	return append(env, extra...)
}

func TestLiveInteropIFACSegmentDoesNotReachClear(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	aListen, aForward := freeUDPPort(t), freeUDPPort(t)
	bListen, bForward := freeUDPPort(t), freeUDPPort(t)
	cListen, cForward := freeUDPPort(t), freeUDPPort(t)

	tr := transport.NewTransport(ifacPolicyConfig(common.IFACPolicySegment))
	t.Cleanup(func() { _ = tr.Close() })
	addPolicyUDP(t, tr, "ifac-a", aListen, aForward, ifacInteropNetname, ifacInteropNetkey, "")
	addPolicyUDP(t, tr, "ifac-b", bListen, bForward, ifacInteropNetname, ifacInteropNetkey, "")
	addPolicyUDP(t, tr, "clear", cListen, cForward, "", "", "")
	if err := tr.InitializePathRequestHandler(); err != nil {
		t.Fatal(err)
	}

	ann := startPyPeer(t, ctx, "ifac_peer.py", udpEnv(aListen, aForward,
		"INTEROP_NETNAME="+ifacInteropNetname,
		"INTEROP_NETKEY="+ifacInteropNetkey,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
	))
	ann.expectReady(t, ctx)
	pyHash := ann.readHash(t, ctx)
	if err := waitPath(ctx, tr, pyHash, 40*time.Second); err != nil {
		t.Fatalf("Go did not learn the IFAC announce: %v", err)
	}

	hashEnv := "INTEROP_GO_DEST_HASH=" + hex.EncodeToString(pyHash)
	ifacWait := startPyPeer(t, ctx, "ifac_wait_path.py", udpEnv(bListen, bForward,
		"INTEROP_NETNAME="+ifacInteropNetname,
		"INTEROP_NETKEY="+ifacInteropNetkey,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
		"INTEROP_WAIT_SECONDS=40",
		hashEnv,
	))
	clearWait := startPyPeer(t, ctx, "ifac_wait_path.py", udpEnv(cListen, cForward,
		"INTEROP_NO_IFAC=1",
		"INTEROP_EXPECT_ABSENT=1",
		"INTEROP_WAIT_SECONDS=18",
		hashEnv,
	))
	ifacWait.expectReady(t, ctx)
	clearWait.expectReady(t, ctx)

	ifacLine, err := readLineTimeout(ctx, ifacWait.br, 45*time.Second)
	if err != nil {
		t.Fatalf("IFAC peer did not answer: %v", err)
	}
	if strings.TrimSpace(ifacLine) != "OK" {
		t.Fatalf("IFAC peer line %q, want OK", ifacLine)
	}
	clearLine, err := readLineTimeout(ctx, clearWait.br, 25*time.Second)
	if err != nil {
		t.Fatalf("clear peer did not finish: %v", err)
	}
	if strings.TrimSpace(clearLine) != "ABSENT" {
		t.Fatalf("clear peer learned an IFAC path: %q", clearLine)
	}
}

func TestLiveInteropIFACOpenReachesClear(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	aListen, aForward := freeUDPPort(t), freeUDPPort(t)
	cListen, cForward := freeUDPPort(t), freeUDPPort(t)
	tr := transport.NewTransport(ifacPolicyConfig(common.IFACPolicyOpen))
	t.Cleanup(func() { _ = tr.Close() })
	addPolicyUDP(t, tr, "ifac-a", aListen, aForward, ifacInteropNetname, ifacInteropNetkey, "")
	addPolicyUDP(t, tr, "clear", cListen, cForward, "", "", "")
	if err := tr.InitializePathRequestHandler(); err != nil {
		t.Fatal(err)
	}

	ann := startPyPeer(t, ctx, "ifac_peer.py", udpEnv(aListen, aForward,
		"INTEROP_NETNAME="+ifacInteropNetname,
		"INTEROP_NETKEY="+ifacInteropNetkey,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
	))
	ann.expectReady(t, ctx)
	pyHash := ann.readHash(t, ctx)
	if err := waitPath(ctx, tr, pyHash, 40*time.Second); err != nil {
		t.Fatalf("Go did not learn the IFAC announce: %v", err)
	}

	clearWait := startPyPeer(t, ctx, "ifac_wait_path.py", udpEnv(cListen, cForward,
		"INTEROP_NO_IFAC=1",
		"INTEROP_WAIT_SECONDS=40",
		"INTEROP_GO_DEST_HASH="+hex.EncodeToString(pyHash),
	))
	clearWait.expectReady(t, ctx)
	line, err := readLineTimeout(ctx, clearWait.br, 45*time.Second)
	if err != nil {
		t.Fatalf("open policy did not reach the clear peer: %v", err)
	}
	if strings.TrimSpace(line) != "OK" {
		t.Fatalf("clear peer line %q, want OK", line)
	}
}

func TestLiveInteropIFACPreviousPassphrase(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	const (
		netName = "ifac-roll"
		current = "new-passphrase-value"
		old     = "old-passphrase-value"
	)
	aListen, aForward := freeUDPPort(t), freeUDPPort(t)
	bListen, bForward := freeUDPPort(t), freeUDPPort(t)
	cListen, cForward := freeUDPPort(t), freeUDPPort(t)

	tr := transport.NewTransport(ifacPolicyConfig(common.IFACPolicySegment))
	t.Cleanup(func() { _ = tr.Close() })
	addPolicyUDP(t, tr, "old-in", aListen, aForward, netName, current, old)
	addPolicyUDP(t, tr, "new-out", bListen, bForward, netName, current, old)
	addPolicyUDP(t, tr, "old-out", cListen, cForward, netName, current, old)
	if err := tr.InitializePathRequestHandler(); err != nil {
		t.Fatal(err)
	}

	ann := startPyPeer(t, ctx, "ifac_peer.py", udpEnv(aListen, aForward,
		"INTEROP_NETNAME="+netName,
		"INTEROP_NETKEY="+old,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
	))
	ann.expectReady(t, ctx)
	pyHash := ann.readHash(t, ctx)
	if err := waitPath(ctx, tr, pyHash, 40*time.Second); err != nil {
		t.Fatalf("previous passphrase was not accepted inbound: %v", err)
	}

	idGo, err := identity.New()
	if err != nil {
		t.Fatal(err)
	}
	destGo, err := destination.New(idGo, destination.In, destination.Single, ifacInteropApp, tr, "roll")
	if err != nil {
		t.Fatal(err)
	}
	destGo.AcceptsLinks(true)
	goHash := hex.EncodeToString(destGo.GetHash())

	newWait := startPyPeer(t, ctx, "ifac_wait_path.py", udpEnv(bListen, bForward,
		"INTEROP_NETNAME="+netName,
		"INTEROP_NETKEY="+current,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
		"INTEROP_WAIT_SECONDS=45",
		"INTEROP_GO_DEST_HASH="+goHash,
	))
	oldWait := startPyPeer(t, ctx, "ifac_wait_path.py", udpEnv(cListen, cForward,
		"INTEROP_NETNAME="+netName,
		"INTEROP_NETKEY="+old,
		"INTEROP_IFAC_SIZE="+strconv.Itoa(ifacInteropSize),
		"INTEROP_EXPECT_ABSENT=1",
		"INTEROP_WAIT_SECONDS=20",
		"INTEROP_GO_DEST_HASH="+goHash,
	))
	newWait.expectReady(t, ctx)
	oldWait.expectReady(t, ctx)

	deadline := time.Now().Add(40 * time.Second)
	var newLine string
	for time.Now().Before(deadline) {
		if err := destGo.Announce(false, nil, nil); err != nil && !errors.Is(err, common.ErrDestAnnounceThrottled) {
			t.Fatalf("announce: %v", err)
		}
		readCtx, readCancel := context.WithTimeout(ctx, 4*time.Second)
		line, err := readLineTimeout(readCtx, newWait.br, 4*time.Second)
		readCancel()
		if err == nil {
			newLine = strings.TrimSpace(line)
			break
		}
	}
	if newLine != "OK" {
		t.Fatalf("current passphrase peer line %q, want OK", newLine)
	}
	oldLine, err := readLineTimeout(ctx, oldWait.br, 25*time.Second)
	if err != nil {
		t.Fatalf("previous passphrase peer did not finish: %v", err)
	}
	if strings.TrimSpace(oldLine) != "ABSENT" {
		t.Fatalf("outbound announce was accepted by the previous passphrase: %q", oldLine)
	}
}
