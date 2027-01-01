// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingresstest

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

// Runner is a request handler in memory: an ingress.Runner that answers 200 to
// every message until it is told otherwise. Its methods are safe for concurrent
// use.
type Runner struct {
	mu       sync.Mutex
	changed  chan struct{}
	answer   func(ctx context.Context, a *ingress.Arrival) ingress.Ending
	arrivals []ingress.Arrival
}

// NewRunner returns a runner.
func NewRunner() *Runner {
	r := &Runner{changed: make(chan struct{})}
	r.Answer(func(context.Context, *ingress.Arrival) ingress.Ending {
		return ingress.Ending{Status: http.StatusOK, Reached: true}
	})
	return r
}

// Answer makes f run every attempt from now on. It may block.
func (r *Runner) Answer(f func(ctx context.Context, a *ingress.Arrival) ingress.Ending) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = f
}

// Run implements ingress.Runner. An attempt whose context has ended by the time
// that it is answered is one that was cut off.
func (r *Runner) Run(ctx context.Context, a *ingress.Arrival) ingress.Ending {
	r.mu.Lock()
	r.arrivals = append(r.arrivals, *a)
	answer := r.answer
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
	end := answer(ctx, a)
	if ctx.Err() != nil {
		return ingress.Ending{Reached: end.Reached}
	}
	return end
}

// Arrivals returns the attempts that began so far, in order.
func (r *Runner) Arrivals() []ingress.Arrival {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.arrivals)
}

// Await waits until n attempts have begun, and returns all that have.
func (r *Runner) Await(t testing.TB, n int) []ingress.Arrival {
	t.Helper()
	for over := time.After(patience); ; {
		r.mu.Lock()
		got, changed := slices.Clone(r.arrivals), r.changed
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		select {
		case <-changed:
		case <-over:
			t.Fatalf("%d attempts began, want %d", len(got), n)
		}
	}
}
