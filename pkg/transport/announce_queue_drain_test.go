// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package transport

import (
	"testing"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
)

func TestProcessInterfaceAnnounceQueuesPopsUntilCap(t *testing.T) {
	tr := NewTransport(&common.ReticulumConfig{EnableTransport: true})
	t.Cleanup(func() { _ = tr.Close() })

	out := &statsQueueIface{}
	out.Name = "drain-out"
	out.Enabled = true
	out.Online = true
	out.Bitrate = 1_000_000_000_000
	out.Mode = common.IFModeFull
	if err := tr.RegisterInterface(out.GetName(), out); err != nil {
		t.Fatal(err)
	}

	const n = 12
	for i := 0; i < n; i++ {
		raw := make([]byte, 32)
		raw[1] = 1
		dest := make([]byte, 16)
		dest[0] = byte(i + 1)
		copy(raw[2:], dest)
		out.QueueOutgoingAnnounce(raw, dest, 1, uint32(i+1))
	}
	if got := out.AnnounceQueueLen(); got != n {
		t.Fatalf("queued %d, want %d", got, n)
	}

	tr.processInterfaceAnnounceQueues()
	if got := len(out.sent); got < 2 {
		t.Fatalf("one drain tick sent %d announces, want more than one on a fast interface", got)
	}
	if left := out.AnnounceQueueLen(); left >= n {
		t.Fatalf("queue stayed at %d after drain", left)
	}
}
