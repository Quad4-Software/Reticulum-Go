// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package backbone

import "sync/atomic"

const (
	evRead = 1 << iota
	evWrite
	evHangup
)

// waitForever blocks inside poller.Wait until a descriptor is ready or Wake.
// A short timeout parks the runtime sysmon thread on its fast poll and turns
// one idle hub into about 1000 epoll_pwait calls per second.
const waitForever = -1

// pollWaitEntries counts entries into a kernel Wait. Idle-hub tests read it
// to prove the loop is blocked rather than spinning on a short timeout.
var pollWaitEntries atomic.Uint64

func notePollWait() {
	pollWaitEntries.Add(1)
}

type pollEvent struct {
	fd     int
	events int
}

type poller interface {
	Add(fd int, events int) error
	Mod(fd int, events int) error
	Del(fd int) error
	Wait(timeoutMs int) ([]pollEvent, error)
	// Wake unblocks a concurrent Wait so shutdown does not need a short timeout.
	Wake() error
	Close() error
}

func newPoller(backend Backend) (poller, error) {
	switch backend {
	case BackendUring:
		if p, err := newUringPoller(); err == nil {
			return p, nil
		}
		return newEpollPoller()
	case BackendEpoll:
		return newEpollPoller()
	case BackendKqueue:
		return newKqueuePoller()
	default:
		return newGoPoller(), nil
	}
}
