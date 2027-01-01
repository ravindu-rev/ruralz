// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
)

// Call is one logged call and what became of it. Header is a copy owned by
// the log; Body holds at most Config.MaxLoggedBody bytes.
//
// A leak scan over the log is complete only when Stats().LogEvicted is 0 and
// no Call has BodyTruncated set.
type Call struct {
	// Operation and Endpoint name what was called, Endpoint as "POST
	// /model/{modelId}/converse"; both are "" for a call of no endpoint.
	Operation Operation
	Endpoint  string
	// Model is the provider model the call named, Stream whether it asked for
	// a stream.
	Model  string
	Stream bool
	// Method, Host, URI (the request target as received) and Proto describe
	// the request line.
	Method, Host, URI, Proto string
	// Header are the header fields as received.
	Header http.Header
	// Body is the first Config.MaxLoggedBody bytes of the body, and
	// BodyTruncated reports that the body was longer.
	Body          []byte
	BodyTruncated bool
	// Auth is how the call authenticated, Signature what a signed call was
	// signed with.
	Auth      Auth
	Signature awssig.Signature
	// Problem says why the mock refused the call, or why it could not send
	// the answer it was scripted; "" for a call that got that answer.
	Problem string
	// Status is the status of the answer; 0 while none was sent.
	Status int
	// Stored are the IDs of stored state that the answer carried, in the
	// order they were made: a response, its output items, a container, an
	// audio.
	Stored []string
	// Signed is what signs the reasoning in the answer, "" for none.
	Signed string
	// Outcome says how the answer ended.
	Outcome Outcome
}

// Outcome is how the answer to a call ended.
type Outcome string

// The outcomes.
const (
	// Pending is an answer that has not ended.
	Pending Outcome = ""
	// Finished is an answer sent to its last byte.
	Finished Outcome = "finished"
	// Faulted is an answer that its Fault broke.
	Faulted Outcome = "faulted"
	// Abandoned is an answer whose client left before its end, or which the
	// end of the Server cut.
	Abandoned Outcome = "abandoned"
)

// callLog is a bounded ring of calls and the counts of all of them.
type callLog struct {
	mu   sync.Mutex
	ring []Call
	// received and ended count every call, those that left the ring too. The
	// call n, counted from 0, is at ring[n % len(ring)] while it is one of the
	// newest len(ring).
	received, ended int
	notify          chan struct{} // nil until a waiter asks; closed on the next change
}

func newCallLog(size int) *callLog { return &callLog{ring: make([]Call, max(size, 0))} }

// changed wakes the waiters. The caller holds l.mu.
func (l *callLog) changed() {
	if l.notify != nil {
		close(l.notify)
		l.notify = nil
	}
}

// add logs c and returns its number.
func (l *callLog) add(c *Call) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.received
	l.received++
	if len(l.ring) > 0 {
		l.ring[n%len(l.ring)] = *c
	}
	l.changed()
	return n
}

// update changes the call n, unless newer ones took its place.
func (l *callLog) update(n int, change func(*Call)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n+len(l.ring) >= l.received && len(l.ring) > 0 {
		change(&l.ring[n%len(l.ring)])
	}
}

// end closes the call n with the outcome o.
func (l *callLog) end(n int, o Outcome) {
	l.update(n, func(c *Call) { c.Outcome = o })
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended++
	l.changed()
}

// counts returns the calls received, those ended and those dropped from the
// full ring, and a channel closed at the next change.
func (l *callLog) counts() (received, ended, evicted int, change <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.notify == nil {
		l.notify = make(chan struct{})
	}
	return l.received, l.ended, l.dropped(), l.notify
}

// dropped counts the logged calls that newer ones replaced. The caller holds
// l.mu.
func (l *callLog) dropped() int {
	if len(l.ring) == 0 {
		return 0
	}
	return max(l.received-len(l.ring), 0)
}

// Calls returns the logged calls, oldest first (at most Config.LogSize, the
// newest kept; Stats().LogEvicted counts the older ones dropped).
func (s *Server) Calls() []Call {
	l := s.log
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Call
	for n := l.dropped(); n < l.received && len(l.ring) > 0; n++ {
		c := l.ring[n%len(l.ring)]
		c.Header, c.Body, c.Stored = c.Header.Clone(), slices.Clone(c.Body), slices.Clone(c.Stored)
		out = append(out, c)
	}
	return out
}

// Stats counts calls.
type Stats struct {
	// Received counts the calls whose body has been read, Ended those whose
	// answer ended.
	Received, Ended int
	// LogEvicted counts the logged calls that newer ones replaced.
	LogEvicted int
}

// Stats returns the counters.
func (s *Server) Stats() Stats {
	received, ended, evicted, _ := s.log.counts()
	return Stats{Received: received, Ended: ended, LogEvicted: evicted}
}

// WaitCalls waits until n calls in total have been received (their bodies
// read). It returns an error that wraps ctx's error when ctx ends first, or
// ErrClosed when the Server closed with fewer.
func (s *Server) WaitCalls(ctx context.Context, n int) error {
	return s.waitFor(ctx, n, "received", func(received, _ int) int { return received })
}

// WaitEnded waits until the answers to n calls in total have ended, so the
// Outcome of each is known. It returns the errors of WaitCalls.
func (s *Server) WaitEnded(ctx context.Context, n int) error {
	return s.waitFor(ctx, n, "ended", func(_, ended int) int { return ended })
}

func (s *Server) waitFor(ctx context.Context, n int, what string, of func(received, ended int) int) error {
	for {
		received, ended, _, change := s.log.counts()
		have := of(received, ended)
		if have >= n {
			return nil
		}
		select {
		case <-change:
		case <-s.drained:
			received, ended, _, _ = s.log.counts()
			if have = of(received, ended); have >= n {
				return nil
			}
			return fmt.Errorf("mockai: waiting for %d calls %s (have %d): %w", n, what, have, ErrClosed)
		case <-ctx.Done():
			return fmt.Errorf("mockai: waiting for %d calls %s (have %d): %w", n, what, have, ctx.Err())
		}
	}
}
