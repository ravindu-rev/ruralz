// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"sync"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// captureShare is the part of the budget that captured text may hold, a
// sixteenth: 32 MiB (target) by default.
const captureShare = 16

// capture counts the text of prompts and answers that spans hold until they
// are exported (docs/architecture/10-observability.md "Content capture"). Such a
// text is short and many of them are held at a time, so they share increments,
// which takes a lock; only a sampled request whose AIModel asks for its text
// comes here.
type capture struct {
	mu sync.Mutex
	// bytes are those reserved and held the increments taken for them.
	bytes, held int64
}

// ReserveCapture reserves n bytes of the general budget for captured text, or
// nothing and ErrBudget where they do not fit. All such text together holds at
// most a sixteenth of the budget, however long its spans wait for a collector
// that does not answer: telemetry never costs a request its buffers. The gauge
// records the change on stripe s. The caller returns the same n with
// ReleaseCapture.
func (b *Budget) ReserveCapture(n int64, s emit.Stripe) error {
	if n <= 0 {
		return nil
	}
	c := &b.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if n > b.Effective()/captureShare-c.bytes {
		return ErrBudget
	}
	need := increments(c.bytes+n) - c.held
	if !b.reserve(Gate, need, s) {
		return ErrBudget
	}
	c.bytes, c.held = c.bytes+n, c.held+need
	return nil
}

// ReleaseCapture returns n bytes of what ReserveCapture reserved, from any
// goroutine, recorded on stripe s.
func (b *Budget) ReleaseCapture(n int64, s emit.Stripe) {
	if n <= 0 {
		return
	}
	c := &b.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bytes -= min(n, c.bytes)
	free := c.held - increments(c.bytes)
	b.release(Gate, free, s)
	c.held -= free
}
