// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"crypto/rand"
	"encoding/hex"
	mathrand "math/rand/v2"
	"time"
)

// newID returns a random ID: of a deployment, a term, a request or a stream.
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // It never fails.
	return hex.EncodeToString(b[:])
}

// randomPart returns a random duration below d.
func randomPart(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(mathrand.Int64N(int64(d))) //nolint:gosec // G404: the jitter of a wait needs a uniform draw, not an unpredictable one.
}
