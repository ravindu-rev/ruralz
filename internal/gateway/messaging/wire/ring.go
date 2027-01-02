// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// mostTold is how many addresses of a cluster are kept beside those of the
// Upstream (target).
const mostTold = 64

// Ring is the way through the addresses of a cluster: each try goes to the one
// after the last, and the first try to any of them, so that the Nodes spread
// over the brokers. One goroutine uses it.
type Ring struct {
	own, told []string
	last      string
	source    rand.Source
}

// NewRing returns the ring of addresses. A nil source is that of the system.
func NewRing(addresses []string, source rand.Source) *Ring {
	return &Ring{own: addresses, source: source}
}

// Learn takes the addresses that a broker tells in place of those that another
// told before.
func (r *Ring) Learn(addresses []string) {
	r.told = r.told[:0:0]
	for _, a := range addresses {
		if len(r.told) == mostTold {
			return
		}
		if !slices.Contains(r.own, a) && !slices.Contains(r.told, a) {
			r.told = append(r.told, a)
		}
	}
}

// Round calls try with each address until it succeeds, once at most. A refused
// sign-in ends the round, since a wrong password would be as wrong at the next
// broker and could lock its account there, and so does the end of ctx. The error
// of a round that failed is the one that got furthest.
func (r *Ring) Round(ctx context.Context, try func(ctx context.Context, address string) error) error {
	all := slices.Concat(r.own, r.told)
	at := slices.Index(all, r.last)
	if at < 0 {
		at = int(Draw(r.source) % uint64(len(all))) //nolint:gosec // G115: less than the number of addresses.
	}
	var furthest error
	for range all {
		at = (at + 1) % len(all)
		r.last = all[at]
		err := try(ctx, r.last)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if furthest == nil || distance(err) > distance(furthest) {
			furthest = err
		}
		if distance(err) == distance(messaging.Refused(messaging.ReasonSignIn, nil)) {
			break
		}
	}
	return furthest
}

// Draw returns a uniform draw from source, or from the system without one.
func Draw(source rand.Source) uint64 {
	if source == nil {
		return rand.Uint64() //nolint:gosec // G404: spreads tries, and nobody gains by knowing it.
	}
	return source.Uint64()
}

// distance is how far a try to connect got that ended with err.
func distance(err error) int {
	var e *messaging.Error
	if !errors.As(err, &e) {
		return 0
	}
	switch e.Kind {
	case resilience.KindRefused:
		if e.Reason == messaging.ReasonSignIn {
			return 4
		}
		return 3
	case resilience.KindTLS:
		return 2
	case resilience.KindReset, resilience.KindTimeout:
		return 1
	case resilience.KindConnect, resilience.KindNone:
	}
	return 0
}
