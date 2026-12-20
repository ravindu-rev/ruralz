// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestThrottle locks a user or source at its tenth failure within ten
// minutes, for ten minutes, and counts the minute's failures.
func TestThrottle(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))
	th := newThrottle(clk)
	alice := keysOf("alice", "10.0.0.1:5000")
	for range 9 {
		th.fail(alice)
	}
	if th.locked(alice) {
		t.Fatal("locked after nine failures")
	}
	th.fail(alice)
	if !th.locked(alice) || !th.locked(keysOf("bob", "10.0.0.1:6000")) || th.locked(keysOf("carol", "10.0.0.2:1")) {
		t.Error("the tenth failure did not lock the user and the source alone")
	}
	th.refused()
	if n := th.takeMinute(); n != 11 {
		t.Errorf("takeMinute = %d, want 11", n)
	}
	if n := th.takeMinute(); n != 0 {
		t.Errorf("a second takeMinute = %d", n)
	}
	clk.Advance(throttleLock)
	if th.locked(alice) {
		t.Error("the lock outlived ten minutes")
	}
	bob := keysOf("bob", "10.0.0.9:1")
	for range 9 {
		th.fail(bob)
	}
	clk.Advance(throttleWindow)
	th.fail(bob)
	if th.locked(bob) {
		t.Error("failures older than the window still counted")
	}
}

// TestProblem maps errors to their status, code and step-up flag.
func TestProblem(t *testing.T) {
	s := &Server{o: Options{}}
	s.o.Logger = discard()
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		stepUp bool
	}{
		"step-up":        {&stepUpError{}, http.StatusForbidden, access.CodeDenied, true},
		"not found":      {fmt.Errorf("%w: user x", access.ErrNotFound), http.StatusNotFound, access.CodeInvalid, false},
		"exists":         {fmt.Errorf("%w: user x", access.ErrExists), http.StatusConflict, access.CodeInvalid, false},
		"authentication": {errcode.Errorf(access.CodeAuthentication, "no"), http.StatusUnauthorized, access.CodeAuthentication, false},
		"no leader":      {controlstore.Errorf(controlstore.ErrNoLeader, "x"), http.StatusServiceUnavailable, controlstore.CodeNoLeader, false},
		"finalize":       {controlstore.Errorf(controlstore.ErrFinalize, "x"), http.StatusConflict, controlstore.CodeFinalize, false},
		"too large":      {&http.MaxBytesError{Limit: MaxBody}, http.StatusRequestEntityTooLarge, access.CodeInvalid, false},
		"invalid":        {fmt.Errorf("%w: x", controlstore.ErrInvalid), http.StatusBadRequest, access.CodeInvalid, false},
		"anything else":  {errors.New("boom"), http.StatusInternalServerError, controlstore.CodeNoLeader, false},
	} {
		rec := httptest.NewRecorder()
		s.problem(rec, "rid", 0, tc.err)
		var doc problemDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.status || doc.Code != tc.code || doc.StepUp != tc.stepUp || doc.RequestID != "rid" || rec.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s: %d %+v", name, rec.Code, doc)
		}
		if tc.status == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != challenge {
			t.Errorf("%s: no challenge", name)
		}
	}
}

// discard returns a logger that drops everything.
func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
