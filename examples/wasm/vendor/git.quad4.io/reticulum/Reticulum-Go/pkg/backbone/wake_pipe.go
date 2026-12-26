// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build linux || darwin || freebsd || netbsd || openbsd

package backbone

import "golang.org/x/sys/unix"

// wakePipe is registered on the poller so Close can interrupt a blocking Wait.
// The read end stays level-triggered. Drain it or the next Wait returns at once.
type wakePipe struct {
	r int
	w int
}

func newWakePipe() (*wakePipe, error) {
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		return nil, err
	}
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		if err := unix.SetNonblock(fd, true); err != nil {
			_ = unix.Close(fds[0])
			_ = unix.Close(fds[1])
			return nil, err
		}
	}
	return &wakePipe{r: fds[0], w: fds[1]}, nil
}

func armWake(p interface{ Add(int, int) error }) (*wakePipe, error) {
	w, err := newWakePipe()
	if err != nil {
		return nil, err
	}
	if err := p.Add(w.r, evRead); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *wakePipe) poke() {
	if w == nil || w.w < 0 {
		return
	}
	var b [1]byte
	_, _ = unix.Write(w.w, b[:])
}

func (w *wakePipe) drain() {
	if w == nil || w.r < 0 {
		return
	}
	var buf [128]byte
	for {
		_, err := unix.Read(w.r, buf[:])
		if err != nil {
			return
		}
	}
}

func (w *wakePipe) close() {
	if w == nil {
		return
	}
	if w.r >= 0 {
		_ = unix.Close(w.r)
		w.r = -1
	}
	if w.w >= 0 {
		_ = unix.Close(w.w)
		w.w = -1
	}
}

func dropWake(events []pollEvent, w *wakePipe) []pollEvent {
	if w == nil || len(events) == 0 {
		return events
	}
	n := 0
	woke := false
	for _, ev := range events {
		if ev.fd == w.r {
			woke = true
			continue
		}
		events[n] = ev
		n++
	}
	if woke {
		w.drain()
	}
	return events[:n]
}
