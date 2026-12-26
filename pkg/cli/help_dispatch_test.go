// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package cli

import (
	"bytes"
	"strings"
	"testing"
)

// help <subcommand> must behave exactly like <subcommand> --help.
func TestMainHelpSubcommand(t *testing.T) {
	for _, sub := range rootCommandNames {
		if sub == CmdDaemon {
			continue
		}
		t.Run(sub, func(t *testing.T) {
			var helpOut, directOut bytes.Buffer
			helpCode := Main([]string{"help", sub}, Options{Stdout: &helpOut, Stderr: &helpOut, VersionLine: "test"})
			directCode := Main([]string{sub, "--help"}, Options{Stdout: &directOut, Stderr: &directOut, VersionLine: "test"})
			if helpCode != directCode {
				t.Fatalf("help %s: code=%d, %s --help: code=%d", sub, helpCode, sub, directCode)
			}
			if helpOut.String() != directOut.String() {
				t.Fatalf("help %s output differs from %s --help:\nhelp:\n%s\ndirect:\n%s", sub, sub, helpOut.String(), directOut.String())
			}
			if helpOut.Len() == 0 {
				t.Fatalf("help %s printed nothing", sub)
			}
		})
	}
}

func TestMainHelpUnknownSubcommand(t *testing.T) {
	var out bytes.Buffer
	code := Main([]string{"help", "zzzzzz"}, Options{Stdout: &out, Stderr: &out, VersionLine: "test"})
	if code != 2 {
		t.Fatalf("code=%d want 2", code)
	}
	if !strings.Contains(out.String(), `unknown command "zzzzzz"`) {
		t.Fatalf("missing unknown-command error: %s", out.String())
	}
}

func TestMainHelpBareStillPrintsRoot(t *testing.T) {
	var out bytes.Buffer
	code := Main([]string{"help"}, Options{Stdout: &out, Stderr: &out, VersionLine: "test"})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if !strings.Contains(out.String(), "pageserver") {
		t.Fatalf("bare help missing root usage: %s", out.String())
	}
}

func TestSuggestCommand(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"statsu", "status"},
		{"prob", "probe"},
		{"zzzzzz", ""},
		{"status", "status"},
		{"snpshot", "snapshot"},
		{"speed", ""},
	}
	for _, tt := range tests {
		if got := suggestCommand(tt.in); got != tt.want {
			t.Fatalf("suggestCommand(%q) = %q want %q", tt.in, got, tt.want)
		}
	}
}

func TestMainUnknownCommandSuggests(t *testing.T) {
	var out bytes.Buffer
	code := Main([]string{"statsu"}, Options{Stdout: &out, Stderr: &out, VersionLine: "test"})
	if code != 2 {
		t.Fatalf("code=%d want 2", code)
	}
	if !strings.Contains(out.String(), `did you mean "status"`) {
		t.Fatalf("missing suggestion: %s", out.String())
	}

	out.Reset()
	code = Main([]string{"zzzzzz"}, Options{Stdout: &out, Stderr: &out, VersionLine: "test"})
	if code != 2 {
		t.Fatalf("code=%d want 2", code)
	}
	if strings.Contains(out.String(), "did you mean") {
		t.Fatalf("unexpected suggestion: %s", out.String())
	}
}
