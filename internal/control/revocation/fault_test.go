// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// breakingStore is a Control Store that a test has panic where it is read.
type breakingStore struct {
	Store
	used func()
}

// View implements Store.
func (s breakingStore) View(fn func(controlstore.View)) error {
	s.used()
	return s.Store.View(fn)
}

// TestRunFault has each loop of a replica panic in turn: the others end, and the panic
// goes on in Run.
func TestRunFault(t *testing.T) {
	for name, place := range map[string]string{
		"the copy of the feeds":   "(*Service).follow(",
		"what the Revisions hold": "(*Service).readHoldings(",
		"the leader's marks":      "(*Service).fetchLoop(",
	} {
		t.Run(name, func(t *testing.T) {
			c := newControl(t)
			breaks := goroutinetest.PanicIn(place)
			s := c.replica(breakingStore{Store: c.store, used: breaks})
			s.o.Clock = goroutinetest.OnUse(c.clk, breaks)
			s.o.SendStatus = func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"marks":[]}`), nil
			}
			goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { s.Run(t.Context()) })())
		})
	}
}

// TestLeadFault has each half of the leader's work panic: the other one ends, the panic
// goes on in Lead, and the replica does not lead any longer.
func TestLeadFault(t *testing.T) {
	for name, place := range map[string]string{"the marks": "(*Service).markLoop(", "the work on the feeds": "(*keeper).step("} {
		t.Run(name, func(t *testing.T) {
			c := newControl(t)
			s := c.replica(breakingStore{Store: c.store, used: goroutinetest.PanicIn(place)})
			goroutinetest.Check(t, goroutinetest.Run(t, "Lead", func() { s.Lead(t.Context()) })())
			if s.leading.Load() {
				t.Error("the replica still leads")
			}
		})
	}
}

// breakingSigner makes some signatures, panics at the next one, and is then out of
// reach.
type breakingSigner struct {
	signed.Signer
	after, asked atomic.Int64
}

// SignDigest implements signed.Signer.
func (s *breakingSigner) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	switch n := s.asked.Add(1) - 1; {
	case n == s.after.Load():
		goroutinetest.Panic()
	case n > s.after.Load():
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Signer.SignDigest(ctx, digest)
}

// unsigned returns n marks to sign.
func unsigned(n int) []signed.HighWaterMark {
	m := signed.HighWaterMark{Sequence: 1, Cluster: prod, StoreEpoch: signed.Time{Time: t0()}, IssueTime: signed.Time{Time: t0()}}
	return slices.Repeat([]signed.HighWaterMark{m}, n)
}

// TestSignAllFault has the signer panic while several signatures are made at once: the
// panic goes on in the caller, and no worker stays at work.
func TestSignAllFault(t *testing.T) {
	c, contents := newControl(t), unsigned(40)
	s := &breakingSigner{Signer: signed.KeySigner{Key: c.active.key}}
	s.after.Store(5)
	goroutinetest.Check(t, goroutinetest.Run(t, "signAll", func() { _, _ = signAll(t.Context(), s, contents) })())
	if n := s.asked.Load(); n > 5+signWorkers {
		t.Errorf("%d signatures were asked for, want none after the panic", n)
	}
}

// TestSignAllOfAnEndedCall returns no content as signed once its context ended.
func TestSignAllOfAnEndedCall(t *testing.T) {
	c := newControl(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	envs, err := signAll(ctx, signed.KeySigner{Key: c.active.key}, unsigned(3))
	if envs != nil || code(err) != "RZ-CP-014" || !errors.Is(err, context.Canceled) {
		t.Errorf("signAll = %v, %v, want RZ-CP-014 of the ended context", envs, err)
	}
}
