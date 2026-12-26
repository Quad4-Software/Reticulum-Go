// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build darwin || freebsd || netbsd || openbsd

package backbone

import (
	"time"

	"golang.org/x/sys/unix"
)

func (p *kqueuePoller) Wake() error {
	if p == nil || p.wake == nil {
		return nil
	}
	p.wake.poke()
	return nil
}

// kqueueTimeout returns nil so kevent blocks until an event or Wake.
// A negative timeoutMs is infinite. Zero still polls without blocking.
func kqueueTimeout(timeoutMs int) *unix.Timespec {
	if timeoutMs < 0 {
		return nil
	}
	ts := unix.NsecToTimespec(int64(timeoutMs) * int64(time.Millisecond))
	return &ts
}
