// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build tinygo

package interfaces

import (
	"fmt"

	"git.quad4.io/reticulum/Reticulum-Go/pkg/common"
)

func loadExternalInterface(name string, cfg *common.InterfaceConfig, ctx *FromConfigContext) (Interface, error) {
	_ = name
	_ = ctx
	typeName := ""
	if cfg != nil {
		typeName = cfg.Type
	}
	return nil, fmt.Errorf("unsupported interface type %q on TinyGo", typeName)
}

// RegisterExternalFactory is a no-op on TinyGo builds.
func RegisterExternalFactory(typeName string, factory ExternalFactory) {
	_ = typeName
	_ = factory
}
