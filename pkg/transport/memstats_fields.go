// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !tinygo

package transport

import "runtime"

func memStatsStackInuse(ms runtime.MemStats) uint64 {
	return ms.StackInuse
}

func memStatsPauseTotalNs(ms runtime.MemStats) uint64 {
	return ms.PauseTotalNs
}
