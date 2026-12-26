// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

package debug

import (
	"encoding/hex"
	"log/slog"
)

// Hex is a lazy hexadecimal representation for structured log fields.
// Converting a byte slice to Hex does not copy or allocate. The string is
// encoded only when the log record is emitted, unlike fmt.Sprintf("%x", b),
// which allocates before Log can filter the record.
type Hex []byte

// LogValue implements slog.LogValuer.
func (h Hex) LogValue() slog.Value {
	return slog.StringValue(h.String())
}

// String implements fmt.Stringer for non-slog use.
// When redaction is on, hashes longer than four bytes keep a prefix only.
func (h Hex) String() string {
	if redactHashes.Load() && len(h) > 4 {
		return hex.EncodeToString(h[:4]) + ".."
	}
	return hex.EncodeToString(h)
}
