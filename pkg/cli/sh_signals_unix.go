// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build unix && !tinygo

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

func notifyShellSignals(sig chan os.Signal) {
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGWINCH)
}

func shellSignalWinch(s os.Signal, onWinch func()) bool {
	if s == syscall.SIGWINCH {
		onWinch()
		return true
	}
	return false
}

func startResizePoll(<-chan struct{}, func()) {}
