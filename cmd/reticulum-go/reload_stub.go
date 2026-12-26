// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build windows || tinygo

package main

import "fmt"

func watchReloadSignal(r *Reticulum, opts daemonOptions) {
	_ = r
	_ = opts
}

func reexecDaemon() error {
	return fmt.Errorf("daemon re-exec is not supported on this platform")
}
