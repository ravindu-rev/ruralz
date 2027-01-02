// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// faultyStore is a Control Store whose next read panics once it is broken.
type faultyStore struct {
	Store
	broken *atomic.Bool
}

// View implements Store.
func (s faultyStore) View(fn func(controlstore.View)) error {
	if s.broken.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return s.Store.View(fn)
}

// TestRequestFault: a request whose operation panics is broken off and logged at
// error with the stack, counted and traced as one that failed, and holds nothing of
// what the server bounds; the next request is answered.
func TestRequestFault(t *testing.T) {
	r, spans, counted := tracedRig(t)
	r.define(t)
	eve := r.token(t, "eve", access.RoleViewer, "")
	log, records := goroutinetest.NewLog()
	var broken atomic.Bool
	r.o.Logger, r.o.Store = log, faultyStore{r.o.Store, &broken}
	const path = "/api/v1/environments/dev"

	broken.Store(true)
	fault := goroutinetest.Caught(func() { r.answered(t, asked(t, http.MethodGet, path, eve, nil)) })
	if fault == nil || fault.Value != any(http.ErrAbortHandler) {
		t.Errorf("the handler ends with %v, want http.ErrAbortHandler, by which net/http breaks the answer off", fault)
	}
	records.Fault(t, "request handling panic recovered")
	if span := spans.one(t); !span.Aborted || span.Operation != "environments.get" {
		t.Errorf("the span is told %+v, want that environments.get was broken off", span.RequestEnd)
	}
	if got := counted("environments.get"); got != "5xx" {
		t.Errorf("the request is counted as %q, want 5xx", got)
	}
	nothingHeld(t, r)

	if a := r.answered(t, asked(t, http.MethodGet, path, eve, nil)); a.status != http.StatusOK {
		t.Errorf("the next request is answered %d %s", a.status, a.body)
	}
	if told := records.Records("request handling panic recovered"); len(told) != 1 {
		t.Errorf("%d records tell of a panic, want 1", len(told))
	}
}

// TestRunFault: a panic of the goroutine that serves the forwarded requests goes on
// in Run, and the server then closes as any other one does.
func TestRunFault(t *testing.T) {
	r := newGitRig(t)
	ended := goroutinetest.Run(t, "Run", func() { r.Run(t.Context()) })
	r.fwd.Go(goroutinetest.Panic)
	goroutinetest.Check(t, ended())
	goroutinetest.Within(t, "Close", r.Close)
}
