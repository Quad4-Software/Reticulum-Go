// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build linux && !tinygo

package backbone

import "errors"

func newKqueuePoller() (poller, error) {
	return nil, errors.New("kqueue is not available on Linux")
}
