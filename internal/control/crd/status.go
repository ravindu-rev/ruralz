// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// maxWrites is how many objects one pass of the status writer writes to
// before the conditions are derived anew, so a long list of objects gets
// those of the state then (target).
const maxWrites = 100

// writeStatus keeps the conditions of the source's objects at what the
// committed state says, until ctx ends. It looks again at every change of
// that state or of the objects, at most once per StatusInterval, and backs
// off while writes fail.
func (s *source) writeStatus(ctx context.Context) {
	var (
		w        = statusWriter{s: s}
		look     = true
		not      deadline // no pass before it
		again    deadline // a pass then, whatever happens
		failures int
		logged   string
	)
	for {
		changed := s.w.o.Store.Changed()
		if look && not.passed(s.w.o.Clock.Now()) {
			look, again = false, deadline{}
			more, nacks, err := w.pass(ctx)
			if ctx.Err() != nil {
				return
			}
			wait := StatusInterval
			switch {
			case err != nil:
				failures++
				wait = max(wait, s.w.backoff(failures))
				look = true
				// An object that changed meanwhile is only waited for.
				if text := err.Error(); !errors.Is(err, kube.ErrChanged) && text != logged {
					logged = text
					s.log.WarnContext(ctx, "kubernetes status not written, tried again", slog.String(catalog.KeyError, text))
				}
			case more:
				failures, look = 0, true
			default:
				failures, logged = 0, ""
			}
			not = at(s.w.o.Clock.Now().Add(wait))
			if nacks {
				again = at(s.w.o.Clock.Now().Add(NackInterval))
			}
		}
		next := again
		if look {
			next = not
		}
		timer := next.timer(s.w.o.Clock)
		select {
		case <-ctx.Done():
			timer.stop()
			return
		case <-s.set.look:
			look = true
		case <-changed:
			look = true
		case <-timer.c:
			look = true
		}
		timer.stop()
	}
}

// statusWriter writes the conditions of one source's objects.
type statusWriter struct {
	s *source
	// last is the object the last pass ended at: the next one starts after
	// it, so an object that fails every time keeps none waiting.
	last diag.ResourceID
}

// pass writes to up to maxWrites objects what they lack and reports
// whether it left others out, whether NACKs may come, and the first
// failure; kube.ErrChanged only when there is no other.
func (w *statusWriter) pass(ctx context.Context) (more, nacks bool, err error) {
	t, ok := w.s.current()
	if !ok || t.source.Ref == "" {
		return false, false, nil
	}
	j, err := w.s.judge(ctx, t)
	if err != nil || j.of == nil {
		return false, j.nacks, err
	}
	live := w.s.set.live()
	i, found := slices.BinarySearchFunc(live, w.last, func(e liveEntry, id diag.ResourceID) int { return compareIDs(e.id, id) })
	if found {
		i++
	}
	writes := 0
	refused := make([]bool, len(w.s.set.kinds))
	for _, e := range slices.Concat(live[i:], live[:i]) {
		// Conditions are about the set that was built: an object that
		// changed since waits for the next one.
		built := t.byID[e.id]
		if built == nil || built.sum != e.sum || refused[e.kind] {
			continue
		}
		want := e.conditions(j.of(built), w.s.w.o.Clock.Now())
		if want == nil {
			continue
		}
		if writes == maxWrites {
			return true, j.nacks, err
		}
		writes++
		w.last = e.id
		answer, failure := w.s.api.WriteConditions(ctx, w.s.set.kinds[e.kind].resource(), w.s.namespace, e.obj, want)
		switch {
		case failure == nil:
			w.s.set.wrote(e.kind, e.entry, answer)
		case ctx.Err() != nil:
			return false, false, ctx.Err()
		case errors.Is(failure, kube.ErrChanged):
			if err == nil {
				err = failure
			}
		default:
			if err == nil || errors.Is(err, kube.ErrChanged) {
				err = failure
			}
			// What fails for one object fails for the others of its kind,
			// but for a status the API server finds invalid.
			refused[e.kind] = !errors.Is(failure, kube.ErrInvalid)
		}
	}
	return false, j.nacks, err
}
