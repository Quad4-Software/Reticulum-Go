// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build !linux || tinygo

package sandbox

func applyChildRlimits(pid int) {}
