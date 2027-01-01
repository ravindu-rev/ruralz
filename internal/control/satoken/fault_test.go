// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// breakingLocal is the replica's own API server, whose answer with the keys panics once
// the test lets it.
type breakingLocal struct {
	issuer        string
	asked, answer chan struct{}
}

// Issuer implements Local.
func (l breakingLocal) Issuer() (string, error) { return l.issuer, nil }

// Keys implements Local.
func (l breakingLocal) Keys(context.Context) (*http.Response, error) {
	l.asked <- struct{}{}
	<-l.answer
	goroutinetest.Panic()
	return nil, nil
}

// TestFetchFault has the fetch of an issuer's keys panic, for which two Nodes wait: it
// goes on in the call that made the fetch, the other one is told that the keys are
// unavailable, and the keys are fetched again once a failed fetch may be.
func TestFetchFault(t *testing.T) {
	o := newOIDC(t, "es256")
	l := breakingLocal{issuer: o.srv.URL, asked: make(chan struct{}, 1), answer: make(chan struct{})}
	v, clk := verifier(o.entry())
	v.local = l
	token := mint(t, "es256", claims(o.srv.URL, nil))
	verify := func() error {
		_, err := v.Verify(t.Context(), token)
		return err
	}
	ended := goroutinetest.Run(t, "the call that fetches", func() { _ = verify() })
	<-l.asked
	waits := make(chan error, 1)
	go func() { waits <- verify() }()
	close(l.answer)
	goroutinetest.Check(t, ended())
	if err := <-waits; !errors.Is(err, ErrUnavailable) {
		t.Errorf("the call that waits = %v, want %v", err, ErrUnavailable)
	}
	v.local = nil
	clk.Advance(RetryInterval)
	if err := verify(); err != nil {
		t.Errorf("a call after it = %v", err)
	}
}

// TestVerifyFault has each use of the clock panic in turn: the next token of the issuer
// is verified all the same, or told that the keys are unavailable, and never waits for
// what the panic left behind.
func TestVerifyFault(t *testing.T) {
	o := newOIDC(t, "es256")
	token := mint(t, "es256", claims(o.srv.URL, nil))
	goroutinetest.EachUse(t, func(use func()) {
		clk := clocktest.New(start())
		v := New(Options{Entries: func() []config.ServiceAccount { return []config.ServiceAccount{o.entry()} }, Clock: goroutinetest.OnUse(clk, use)})
		defer goroutinetest.Within(t, "the next call", func() {
			v.clock = clk
			if _, err := v.Verify(t.Context(), token); err != nil && !errors.Is(err, ErrUnavailable) {
				t.Errorf("the next call = %v", err)
			}
		})
		_, _ = v.Verify(t.Context(), token)
	})
}
