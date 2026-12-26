// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo

package transport

import "runtime"

func memStatsStackInuse(ms runtime.MemStats) uint64 {
	_ = ms
	return 0
}

func memStatsPauseTotalNs(ms runtime.MemStats) uint64 {
	_ = ms
	return 0
}
