// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package destination

import "time"

const (
	In  = 0x01
	Out = 0x02

	Single = 0x00
	SINGLE = Single // FIXME: remove this when reticulum-mf is updated.
	Group  = 0x01
	Plain  = 0x02

	ProveNone = 0x00
	ProveAll  = 0x01
	ProveApp  = 0x02

	AllowNone = 0x00
	AllowAll  = 0x01
	AllowList = 0x02

	RatchetCount    = 512
	RatchetInterval = 1800

	// announceTimebaseDefer is the single retry delay for an announce that
	// lands in the same unix second as the previous emission.
	announceTimebaseDefer = 2500 * time.Millisecond

	// announceTimebaseMaxSkew is how far the stored unix second may sit
	// ahead of the wall clock before it is treated as a backward step.
	// One or two seconds still defer, matching the integer timebase.
	// A larger step emits one announce and the same-second rule applies
	// again, so a clock correction cannot mute the destination.
	announceTimebaseMaxSkew = 2
)
