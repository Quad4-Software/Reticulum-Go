// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package rnsgit

import (
	"strings"
	"testing"
)

func TestParseRNSURL(t *testing.T) {
	dest, group, repo, err := ParseRNSURL("rns://0123456789abcdef0123456789abcdef/public/demo")
	if err != nil {
		t.Fatal(err)
	}
	if dest != "0123456789abcdef0123456789abcdef" || group != "public" || repo != "demo" {
		t.Fatalf("got %s %s %s", dest, group, repo)
	}
}

func TestSanRef(t *testing.T) {
	if SanRef("refs/heads/main") == "" {
		t.Fatal("expected valid ref")
	}
	if SanRef("../bad") != "" {
		t.Fatal("expected invalid ref")
	}
	if SanRef("HEAD") != "" {
		t.Fatal("HEAD must fail SanRef (no slash). Clients expand it first")
	}
}

func TestExpandSymbolicRefHEAD(t *testing.T) {
	// Tag and commit checkouts leave HEAD detached, where there is no
	// symbolic name to expand. The property under test only holds when
	// HEAD is a symbolic ref.
	if err := localGitCmd("symbolic-ref", "-q", "HEAD").Run(); err != nil {
		t.Skip("HEAD is detached, no symbolic ref to expand")
	}
	full, err := ExpandSymbolicRef("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if SanRef(full) == "" {
		t.Fatalf("expanded %q still fails SanRef", full)
	}
	if !strings.HasPrefix(full, "refs/") {
		t.Fatalf("want refs/... got %q", full)
	}
}

func TestFormatGitRefListObjectFormat(t *testing.T) {
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/main\n@refs/heads/main HEAD\n"
	got, err := formatGitRefList(sha1, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, ":object-format sha1\n") {
		t.Fatalf("sha1 list: %q", got)
	}
	plain, err := formatGitRefList(sha1, false)
	if err != nil {
		t.Fatal(err)
	}
	if plain != sha1 {
		t.Fatalf("sha1 without the option should pass through, got %q", plain)
	}

	sha256 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb refs/heads/main\n"
	got, err = formatGitRefList(sha256, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, ":object-format sha256\n"+sha256) {
		t.Fatalf("sha256 list: %q", got)
	}
	if _, err := formatGitRefList(sha256, false); err == nil {
		t.Fatal("sha256 without object-format must be refused")
	}
}

func TestWriteGitListPayloadTerminates(t *testing.T) {
	var buf strings.Builder
	WriteGitListPayload(&buf, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/main\n")
	got := buf.String()
	if !strings.HasSuffix(got, "\n\n") {
		t.Fatalf("list must end with blank line, got %q", got)
	}
	WriteGitListPayload(&buf, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb refs/heads/dev")
	if !strings.Contains(buf.String(), "refs/heads/dev\n\n") {
		t.Fatalf("payload without trailing newline still needs blank line: %q", buf.String())
	}
}

func TestEncodeMixedRequestForPush(t *testing.T) {
	b, err := EncodeMixedRequest(map[any]any{
		IdxRepository: "public/demo",
		"bundle":      []byte{1, 2, 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := DecodeRequest(b)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := RepoFromRequest(req); !ok || got != "public/demo" {
		t.Fatalf("repo %q ok=%v", got, ok)
	}
}

func TestEncodeFetchRefsRoundTrip(t *testing.T) {
	b, err := EncodeMixedRequest(map[any]any{
		IdxRepository: "public/demo",
		"refs": []map[string]string{
			{"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "ref": "refs/heads/main"},
		},
		"have": []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := DecodeRequest(b)
	if err != nil {
		t.Fatal(err)
	}
	refsAny, ok := req["refs"]
	if !ok {
		t.Fatal("missing refs")
	}
	refsList, ok := refsAny.([]any)
	if !ok {
		t.Fatalf("refs type %T", refsAny)
	}
	if len(refsList) != 1 {
		t.Fatalf("refs len %d", len(refsList))
	}
}

func TestOKMetadataPacked(t *testing.T) {
	packed := OKMetadataPacked()
	code, ok := MetadataResultCodeRaw(packed)
	if !ok || code != ResOK {
		t.Fatalf("code=%d ok=%v", code, ok)
	}
}
