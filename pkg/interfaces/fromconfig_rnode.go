// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

func rnodeAirtimeFromConfig(value float64, set bool) *float64 {
	if !set {
		return nil
	}
	v := value
	return &v
}
