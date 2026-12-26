// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package reticulumconfig

import (
	"bytes"
	"strings"
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/debug"
)

func TestInvalidConfigValuesWarnAndPreserveDefaults(t *testing.T) {
	var buf bytes.Buffer
	prevLevel := debug.GetDebugLevel()
	debug.SetExtraWriter(&buf)
	debug.SetDebugLevel(debug.DebugWarning)
	t.Cleanup(func() {
		debug.SetExtraWriter(nil)
		debug.SetDebugLevel(prevLevel)
	})

	b := true
	if setBool(&b, "notabool") || b != true {
		t.Fatalf("setBool modified default on invalid input")
	}
	n := 42
	if setInt("abc", &n) || n != 42 {
		t.Fatalf("setInt modified default on invalid input")
	}
	f := 1.5
	if setFloat("xyz", &f) || f != 1.5 {
		t.Fatalf("setFloat modified default on invalid input")
	}

	out := buf.String()
	if strings.Count(out, "Ignoring invalid config value") != 3 {
		t.Fatalf("expected 3 warnings, got: %q", out)
	}
	for _, want := range []string{"notabool", "abc", "xyz"} {
		if !strings.Contains(out, want) {
			t.Fatalf("warning missing offending value %q: %q", want, out)
		}
	}
}

func TestEmptyConfigValuesDoNotWarn(t *testing.T) {
	var buf bytes.Buffer
	prevLevel := debug.GetDebugLevel()
	debug.SetExtraWriter(&buf)
	debug.SetDebugLevel(debug.DebugWarning)
	t.Cleanup(func() {
		debug.SetExtraWriter(nil)
		debug.SetDebugLevel(prevLevel)
	})

	b := true
	n := 7
	f := 2.0
	if setBool(&b, "") || setInt("", &n) || setFloat("  ", &f) {
		t.Fatalf("empty values should never be applied")
	}
	if buf.Len() != 0 {
		t.Fatalf("empty values should not warn, got: %q", buf.String())
	}
}
