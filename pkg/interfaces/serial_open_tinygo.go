// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo && baremetal

package interfaces

import (
	"fmt"
	"machine"
	"os"
	"sync"
	"time"
)

type uartTimeoutError struct{}

func (uartTimeoutError) Error() string   { return "serial read timeout" }
func (uartTimeoutError) Timeout() bool   { return true }
func (uartTimeoutError) Temporary() bool { return true }

type tinygoUARTPort struct {
	uart serialTransport
	mu   sync.Mutex
}

type serialTransport interface {
	Buffered() int
	ReadByte() (byte, error)
	Write(data []byte) (n int, err error)
}

func configureSerialPort(u any, cfg machine.UARTConfig) error {
	switch t := u.(type) {
	case interface {
		Configure(machine.UARTConfig) error
	}:
		return t.Configure(cfg)
	case interface {
		Configure(machine.UARTConfig)
	}:
		t.Configure(cfg)
		return nil
	default:
		return nil
	}
}

func openHardwareSerial(opts SerialOptions) (SerialPort, error) {
	uart := machine.Serial
	if uart == nil {
		return nil, fmt.Errorf("tinygo UART is not available")
	}
	baud := uint32(opts.Speed)
	if baud == 0 {
		baud = uint32(serialDefaultSpeed)
	}
	if err := configureSerialPort(uart, machine.UARTConfig{BaudRate: baud}); err != nil {
		return nil, err
	}
	return &tinygoUARTPort{uart: uart}, nil
}

func (p *tinygoUARTPort) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	deadline := time.Now().Add(50 * time.Millisecond)
	n := 0
	for n < len(b) {
		if p.uart.Buffered() == 0 {
			if n > 0 {
				return n, nil
			}
			if time.Now().After(deadline) {
				return 0, uartTimeoutError{}
			}
			time.Sleep(time.Millisecond)
			continue
		}
		v, err := p.uart.ReadByte()
		if err != nil {
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		b[n] = v
		n++
	}
	return n, nil
}

func (p *tinygoUARTPort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.uart.Write(b)
}

func (p *tinygoUARTPort) Close() error {
	_ = os.ErrClosed
	return nil
}
