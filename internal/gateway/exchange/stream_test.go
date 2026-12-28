// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// TestOpenStream checks that a request and its legs open their streams on the
// Node's budget, with chunks up to limits.maxChunkBytes, and that a Node
// without a budget, a spent one and a leg that was released refuse them.
func TestOpenStream(t *testing.T) {
	const maxChunk = 64 << 10
	begin := func(f *fixture) *Request {
		x := f.pool.Get()
		s := start("/")
		s.Limits.MaxChunkBytes = maxChunk
		x.Begin(serverRequest(http.MethodGet, "/", "", nil), s)
		return x
	}
	f := newFixture(t)
	x := begin(f)
	defer f.pool.Put(x)
	l := x.Leg("orders", "")
	for name, rs := range map[string]snapshot.RequestState{"request": x, "leg": l} {
		s, err := rs.OpenStream(nil, nil)
		if err != nil {
			t.Fatalf("%s: OpenStream() = %v", name, err)
		}
		if n := f.bud.Used(); n != stream.Reservation {
			t.Errorf("%s: an open stream holds %d bytes, want %d", name, n, stream.Reservation)
		}
		h := s.Half(stream.ToClient)
		if b, err := h.Read(t.Context(), strings.NewReader(strings.Repeat("x", maxChunk)), maxChunk); err != nil || len(b) != maxChunk {
			t.Errorf("%s: a chunk of the cap: %d bytes, %v", name, len(b), err)
		}
		h.Done()
		if _, err := h.Read(t.Context(), strings.NewReader(""), maxChunk+1); code(err) != "RZ-RT-013" {
			t.Errorf("%s: a chunk over the cap = %v, want RZ-RT-013", name, err)
		}
		s.Close()
		if n := f.bud.Used(); n != 0 {
			t.Errorf("%s: a closed stream holds %d bytes", name, n)
		}
	}
	l.Release()
	if _, err := l.OpenStream(nil, nil); code(err) != "RZ-RT-004" {
		t.Errorf("OpenStream() on a released leg = %v, want RZ-RT-004", err)
	}
	for name, f := range map[string]*fixture{"no budget": {pool: NewPool(Deps{})}, "a small budget": newFixtureBudget(t, stream.Reservation-1)} {
		x := begin(f)
		if _, err := x.OpenStream(nil, nil); code(err) != "RZ-RT-004" || !errors.Is(err, filter.ErrBudget) {
			t.Errorf("%s: OpenStream() = %v, want RZ-RT-004", name, err)
		}
		f.pool.Put(x)
	}
}

// code returns the RZ code of err, "" for none.
func code(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// TestChunkOfAView checks that a Filter sees the chunk of its call on the
// client view and on a leg's, and nothing outside of one.
func TestChunkOfAView(t *testing.T) {
	f := newFixture(t)
	x := f.begin(serverRequest(http.MethodGet, "/", "", nil))
	l := x.Leg("orders", "")
	c := &filtertest.Chunk{Bytes: []byte("x")}
	for name, tt := range map[string]struct{ on, other snapshot.RequestState }{"request": {x, l}, "leg": {l, x}} {
		tt.on.SetChunk(c)
		if tt.on.Exchange().Chunk() != filter.Chunk(c) || tt.other.Exchange().Chunk() != nil {
			t.Errorf("%s: Chunk() is not the one of its own call", name)
		}
		tt.on.SetChunk(nil)
		if tt.on.Exchange().Chunk() != nil {
			t.Errorf("%s: Chunk() is set after the call", name)
		}
	}
	x.SetChunk(c)
	l.SetChunk(c)
	view := l.Exchange()
	l.Release()
	f.pool.Put(x)
	l.SetChunk(c)
	if view.Chunk() != nil || x.Exchange().Chunk() != nil {
		t.Error("a chunk outlived its request")
	}
}

// TestReadableOutbound checks that the legs of a Route whose Policies read what
// an Upstream answers ask for a response the Node can read, and that a pooled
// request forgets it.
func TestReadableOutbound(t *testing.T) {
	f := newFixture(t)
	x := f.begin(serverRequest(http.MethodGet, "/", "", nil))
	defer f.pool.Put(x)
	for _, readable := range []bool{true, false, true} {
		x.SetRoute(testRoute("r", snapshot.BodyNeeds{Readable: readable}), nil)
		if got := x.Outbound().Readable; got != readable {
			t.Errorf("Body.Readable %t: Outbound.Readable = %t", readable, got)
		}
	}
	x.SetRoute(nil, nil)
	if x.Outbound().Readable {
		t.Error("the legs of an unmatched request ask for a readable response")
	}
}
