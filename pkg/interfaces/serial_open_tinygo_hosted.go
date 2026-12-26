// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo && !baremetal

package interfaces

import (
	"fmt"
	"runtime"
)

func openHardwareSerial(opts SerialOptions) (SerialPort, error) {
	_ = opts
	return nil, fmt.Errorf("native serial open is not available on %s/%s", runtime.GOOS, runtime.GOARCH)
}
