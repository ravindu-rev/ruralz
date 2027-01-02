// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errUnanswered is the end of an Enroll call past enrollTimeout.
var errUnanswered = errors.New("no answer to Enroll within its deadline")

// want is why the Node enrolls.
type want uint8

const (
	// wantNone is a Node whose identity is fine as far as it knows.
	wantNone want = iota
	// wantAccepted is an identity that expired or that Ruralz Control
	// refused with RZ-CP-003; a stream established with it after all ends
	// the wish.
	wantAccepted
	// wantIdentity is a Node without an identity, or with one that only a
	// new Enrollment brings up to date.
	wantIdentity
)

// enroll asks for an Enrollment because of w.
func (s *Session) enroll(w want) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.want == wantNone {
		notify(s.enrollNow)
	}
	s.want = max(s.want, w)
}

// wanted reports whether the Node still has to enroll, for an attempt that
// starts now or later.
func (s *Session) wanted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	drain(s.enrollNow)
	return s.want != wantNone
}

// enrollments enrolls the Node whenever it has to, in the background: the
// Node keeps serving, and keeps dialing with the identity it has. Failed
// attempts wait by the redial backoff, and a SIGHUP cuts the wait short;
// the Enroller itself keeps a refused token from being offered over and
// over. The attempts of a Node without an identity, which opens no stream,
// find the address that serves it.
func (s *Session) enrollments(ctx context.Context) {
	b := controlstream.Backoff{Rand: s.cfg.Rand}
	var last [maxAddresses]string
	for ctx.Err() == nil && !s.stopping() {
		var fire <-chan time.Time
		stop := func() bool { return false }
		if s.wanted() {
			err := s.enrollOnce(ctx)
			if err == nil {
				b.Reset()
				last = [maxAddresses]string{}
				s.enrolled()
				continue
			}
			if ctx.Err() != nil {
				return
			}
			at := s.cfg.Addresses.current()
			last[at] = s.notEnrolled(ctx, at, err, last[at])
			wait := b.Next()
			if s.cfg.Store.Current() == nil {
				wait = s.cfg.Addresses.wait(wait)
			}
			t := s.clk.NewTimer(wait)
			fire, stop = t.C(), t.Stop
		}
		select {
		case <-ctx.Done():
		case <-s.stopped:
		case <-s.enrollNow:
		case <-fire:
		}
		stop()
	}
}

// enrollOnce makes one attempt, bounded by enrollTimeout.
func (s *Session) enrollOnce(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := s.clk.AfterFunc(enrollTimeout, func() { cancel(errUnanswered) })
	defer t.Stop()
	err := s.cfg.Enroller.Enroll(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}

// notEnrolled logs why an attempt at the address in the place at failed, a
// reason other than last, the one before it there, at WARN and the same again
// at DEBUG, and returns it.
func (s *Session) notEnrolled(ctx context.Context, at int, err error, last string) string {
	why, level := err.Error(), slog.LevelWarn
	switch {
	case why == last:
		level = slog.LevelDebug
	case errors.Is(err, enrollment.ErrNoCredential), errors.Is(err, enrollment.ErrTokenSpent):
		level = slog.LevelError // only the operator ends it
	}
	s.log.Log(ctx, level, "the Node could not enroll with Ruralz Control; it tries again",
		catalog.KeyAddress, s.cfg.Addresses.list[at].HostPort, catalog.KeyReason, why)
	return why
}

// enrolled opens a stream under the identity an Enrollment brought, at
// once, and ends the one opened under the identity before it.
func (s *Session) enrolled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.want = wantNone
	if s.stream != nil && !s.replaced(s.stream.id) {
		return // it was opened just now, under the new identity
	}
	notify(s.redial)
	if s.stream != nil {
		s.stream.leave()
	}
}
