// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interop

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestHarnessReadLineTimeoutWrapper(t *testing.T) {
	r, w := io.Pipe()
	br := bufio.NewReader(r)
	go func() {
		_, _ = io.WriteString(w, "wrapper\n")
		_ = w.Close()
	}()
	line, err := readLineTimeout(context.Background(), br, time.Second)
	if err != nil {
		t.Fatalf("harness read: %v", err)
	}
	if strings.TrimSpace(line) != "wrapper" {
		t.Fatalf("got %q", line)
	}
}
