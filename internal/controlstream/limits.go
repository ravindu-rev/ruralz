// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"math/rand/v2"
	"time"
)

// Bounds of the protocol, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Heartbeat and
// backpressure" and "Rollout plan, batches and gates").
const (
	// MaxMessageBytes caps a message.
	MaxMessageBytes = 2 << 20
	// MaxEnrollBytes caps an EnrollRequest.
	MaxEnrollBytes = 16 << 10
	// MaxChunkBytes caps a Snapshot's chunk, and the encoded change a
	// Delta may carry.
	MaxChunkBytes = 1 << 20
	// MaxNackDetail caps a Nack's detail.
	MaxNackDetail = 4 << 10
	// NonceBytes is a nonce's length.
	NonceBytes = 16
	// HeartbeatInterval is how often a Node sends a Heartbeat.
	HeartbeatInterval = 15 * time.Second
	// MissedHeartbeats is how many missed heartbeats mean a Node is
	// disconnected.
	MissedHeartbeats = 3
	// AckTimeout is how long a Node has to answer a configuration message,
	// from its last byte sent, and AckRetries how often it is sent again
	// before the Node lags.
	AckTimeout = 60 * time.Second
	AckRetries = 3
	// MarkInterval is how often Ruralz Control sends a high-water mark.
	MarkInterval = 10 * time.Second
	// RedialBase and RedialCap bound the redial backoff.
	RedialBase = time.Second
	RedialCap  = 60 * time.Second
)

// Dead peers are found by HTTP/2 pings, as a stream has no read or write
// timeout: one is sent after pingAfter without a frame, and the connection
// closes when pingTimeout passes without an answer (target).
const (
	pingAfter   = 15 * time.Second
	pingTimeout = 10 * time.Second
)

// Backoff is the redial backoff: exponential with full jitter, base 1 s,
// cap 60 s (target). The zero value is ready; it is not safe for
// concurrent use.
type Backoff struct {
	// Rand returns a number in [0, 1); nil uses math/rand/v2.
	Rand func() float64

	attempt int
}

// Next returns how long to wait before the next dial.
func (b *Backoff) Next() time.Duration {
	limit := RedialCap
	if b.attempt < 6 {
		limit = min(RedialBase<<b.attempt, RedialCap)
		b.attempt++
	}
	return b.Jitter(limit)
}

// Jitter returns a uniformly random duration up to d, as a Node waits
// after a Reconnect's retry_after too.
func (b *Backoff) Jitter(d time.Duration) time.Duration {
	r := b.Rand
	if r == nil {
		r = rand.Float64
	}
	return time.Duration(r() * float64(d))
}

// Reset starts over after a stream that lasted.
func (b *Backoff) Reset() { b.attempt = 0 }
