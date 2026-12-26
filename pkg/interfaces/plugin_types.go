// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package interfaces

import "git.quad4.io/reticulum/Reticulum-Go/pkg/common"

// ExternalFactory builds a custom interface for an unknown config type.
// Embedders register factories for in-process drivers. Operators can also
// drop manifests or executables under {config_dir}/interfaces/.
type ExternalFactory func(name string, cfg *common.InterfaceConfig, ctx *FromConfigContext) (Interface, error)
