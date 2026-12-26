// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package rnsgit

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mockBatchLink struct {
	rtt float64
}

func (m mockBatchLink) GetRTT() float64 { return m.rtt }

type mockBatchTransport struct {
	bitrate int64
}

func (m mockBatchTransport) SlowestOnlineBitrate() int64 { return m.bitrate }

func TestServeGitRemoteObjectFormatOption(t *testing.T) {
	c := &Client{}
	var out bytes.Buffer
	in := strings.NewReader("capabilities\noption object-format true\noption verbosity 1\n")
	if err := c.serveGitRemote(context.Background(), in, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "object-format\n") {
		t.Fatalf("capabilities missing object-format: %q", text)
	}
	if !strings.Contains(text, "\nok\n") {
		t.Fatalf("object-format option not accepted: %q", text)
	}
	if !c.objectFormat {
		t.Fatal("object-format true did not stick")
	}
	if !strings.Contains(text, "unsupported\n") {
		t.Fatalf("unknown option should be unsupported: %q", text)
	}
}

func TestServeGitRemoteListsSha256AfterObjectFormat(t *testing.T) {
	sha256 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb refs/heads/main\n"
	c := &Client{
		repoPath: "repo",
		requestHook: func(ctx context.Context, path string, payload any, timeout time.Duration) ([]byte, error) {
			if path != PathList {
				t.Fatalf("path = %q, want %q", path, PathList)
			}
			return append([]byte{ResOK}, sha256...), nil
		},
	}
	var out bytes.Buffer
	in := strings.NewReader("capabilities\noption object-format true\nlist\n")
	if err := c.serveGitRemote(context.Background(), in, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, ":object-format sha256\n"+sha256) {
		t.Fatalf("list missing sha256 object-format header: %q", text)
	}

	refused := &Client{
		repoPath: "repo",
		requestHook: func(ctx context.Context, path string, payload any, timeout time.Duration) ([]byte, error) {
			return append([]byte{ResOK}, sha256...), nil
		},
	}
	out.Reset()
	err := refused.serveGitRemote(context.Background(), strings.NewReader("list\n"), &out, io.Discard)
	if err == nil {
		t.Fatal("sha256 list without object-format must fail")
	}
}

func TestGitCloneSha256ViaObjectFormat(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	src := t.TempDir()
	gitIn := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- test git
		cmd.Env = GitCleanEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitIn(src, "init", "--object-format=sha256", "-b", "main")
	gitIn(src, "config", "user.email", "t@example.com")
	gitIn(src, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(src, "add", "f")
	gitIn(src, "commit", "-m", "init")
	oidCmd := exec.Command("git", "-C", src, "rev-parse", "HEAD") // #nosec G204 -- test git
	oidCmd.Env = GitCleanEnv()
	oidOut, err := oidCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.TrimSpace(string(oidOut))
	if len(oid) != 64 {
		t.Fatalf("source oid length %d, want 64", len(oid))
	}

	binDir := t.TempDir()
	script := filepath.Join(binDir, "git-remote-rnstest")
	body := "#!/usr/bin/env python3\n" +
		"import os, subprocess, sys, tempfile\n" +
		"src = " + strconvQuote(src) + "\n" +
		"oid = " + strconvQuote(oid) + "\n" +
		"def emit(*lines):\n" +
		"    sys.stdout.write(''.join(line + '\\n' for line in lines))\n" +
		"    sys.stdout.flush()\n" +
		"for line in sys.stdin:\n" +
		"    line = line.rstrip('\\r\\n')\n" +
		"    if line == 'capabilities':\n" +
		"        emit('list', 'fetch', 'option', 'object-format', '')\n" +
		"    elif line == 'option object-format true':\n" +
		"        emit('ok')\n" +
		"    elif line.startswith('option '):\n" +
		"        emit('unsupported')\n" +
		"    elif line == 'list' or line.startswith('list '):\n" +
		"        emit(':object-format sha256', oid + ' refs/heads/main', '@refs/heads/main HEAD', '')\n" +
		"    elif line.startswith('fetch '):\n" +
		"        bundle = tempfile.mktemp(prefix='rnsgit-')\n" +
		"        env = {k: v for k, v in os.environ.items() if k not in ('GIT_DIR', 'GIT_WORK_TREE')}\n" +
		"        subprocess.check_call(['git', '-C', src, 'bundle', 'create', bundle, 'refs/heads/main'], env=env, stdout=subprocess.DEVNULL)\n" +
		"        subprocess.check_call(['git', 'bundle', 'unbundle', bundle], stdout=subprocess.DEVNULL)\n" +
		"        os.remove(bundle)\n" +
		"        emit('')\n" +
		"    elif line == '':\n" +
		"        emit('')\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil { // #nosec G306 -- test helper
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "clone")
	clone := exec.Command("git", "clone", "rnstest::"+src, dest) // #nosec G204 -- test git
	clone.Env = append(GitCleanEnv(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	fmtCmd := exec.Command("git", "-C", dest, "rev-parse", "--show-object-format") // #nosec G204 -- test git
	fmtCmd.Env = GitCleanEnv()
	fmtOut, err := fmtCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(fmtOut)) != "sha256" {
		t.Fatalf("clone object format %q", strings.TrimSpace(string(fmtOut)))
	}
	show := exec.Command("git", "-C", dest, "show", "HEAD:f") // #nosec G204 -- test git
	show.Env = GitCleanEnv()
	file, err := show.Output()
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	if string(file) != "hi\n" {
		t.Fatalf("cloned file %q", file)
	}
}

func strconvQuote(s string) string {
	return "'" + strings.ReplaceAll(s, `\`, `\\`) + "'"
}

func TestDynamicRefBatchRTT(t *testing.T) {
	base := 25
	slow := dynamicRefBatch(base, mockBatchLink{rtt: 3.0}, nil)
	if slow != 12 {
		t.Fatalf("slow RTT batch = %d, want 12", slow)
	}
	fast := dynamicRefBatch(base, mockBatchLink{rtt: 0.1}, nil)
	if fast != 50 {
		t.Fatalf("fast RTT batch = %d, want 50", fast)
	}
}

func TestDynamicRefBatchBitrate(t *testing.T) {
	base := 16
	low := dynamicRefBatch(base, nil, mockBatchTransport{bitrate: 1200})
	if low != 8 {
		t.Fatalf("low bitrate batch = %d, want 8", low)
	}
	high := dynamicRefBatch(base, nil, mockBatchTransport{bitrate: 20_000_000})
	if high != 32 {
		t.Fatalf("high bitrate batch = %d, want 32", high)
	}
}

func TestDynamicRefBatchCap(t *testing.T) {
	got := dynamicRefBatch(40, mockBatchLink{rtt: 0.05}, mockBatchTransport{bitrate: 50_000_000})
	if got != 64 {
		t.Fatalf("capped batch = %d, want 64", got)
	}
}

func TestParsePermsGetBody(t *testing.T) {
	body := PermsGetResponse("alice: admin\n")
	got, err := ParsePermsGetBody(body)
	if err != nil {
		t.Fatal(err)
	}
	if got != "alice: admin\n" {
		t.Fatalf("content = %q", got)
	}
}
