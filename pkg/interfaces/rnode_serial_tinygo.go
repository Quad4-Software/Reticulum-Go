// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo && !js

package interfaces

func openRNodeSerial(opts SerialOptions) (SerialPort, error) {
	if opts.Speed <= 0 {
		opts.Speed = rnodeSerialSpeed
	}
	if opts.DataBits <= 0 {
		opts.DataBits = 8
	}
	if opts.StopBits <= 0 {
		opts.StopBits = 1
	}
	if opts.Parity == "" {
		opts.Parity = "N"
	}
	return openHardwareSerial(opts)
}
