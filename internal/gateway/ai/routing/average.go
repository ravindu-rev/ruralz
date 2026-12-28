// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"math"
	"time"
)

// halfLife is how long it takes until a time to first token counts half of what it
// did (docs/architecture/06-ai-llm-gateway.md "Model routing").
const halfLife = 5 * time.Minute

// average is the mean of durations, in which a younger one counts more: each has
// lost half of its weight after every halfLife. It takes the same room however many
// there were, and does not change while none comes in, so what is known of a
// candidate that nobody asks stays the best guess, and the first sample after a
// long time takes its place nearly alone.
type average struct {
	// sum is that of the durations, each times its weight, and weight that of their
	// weights, both as they were at the time at.
	sum, weight float64
	at          time.Time
}

// add adds the duration d that was measured at the time now.
func (a *average) add(d time.Duration, now time.Time) {
	if age := now.Sub(a.at); a.weight > 0 && age > 0 {
		left := math.Exp2(-float64(age) / float64(halfLife))
		a.sum, a.weight = a.sum*left, a.weight*left
	}
	if a.weight == 0 || now.After(a.at) {
		a.at = now
	}
	a.sum += float64(max(d, 0))
	a.weight++
}

// value returns the mean, and false where nothing was added.
func (a *average) value() (time.Duration, bool) {
	if a.weight == 0 {
		return 0, false
	}
	return time.Duration(a.sum / a.weight), true
}
