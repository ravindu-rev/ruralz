// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Tests of a leg whose response is read as a stream: the leg goes on for its
// onChunk Policies, another goroutine can end its read, and the Upstream is
// asked for a response the Node can read.

// TestLegGoesOnForItsStream checks that a leg with an onChunk Policy ends
// with its response's stream, not with the call that ran it: after its body
// was read to its end the leg and the attempt's span, the parent of the
// onChunk spans, are still open, and whoever read the stream ends both, once.
func TestLegGoesOnForItsStream(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, "ok"))
	const refused = "127.0.0.1:1"
	f := newFixture(t, refused)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", refused, srv.addr)})
	h := &hooks{keep: true}
	r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), h), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if r.Leg == nil || r.Leg.Ended() {
		t.Fatal("the leg did not go on")
	}
	if b, err := io.ReadAll(r.Body); err != nil || string(b) != "ok" {
		t.Fatalf("body = %q, %v", b, err)
	}
	evs := h.list()
	if want := []string{"body 200", "keep 2 200 under 2"}; !slices.Equal(evs[len(evs)-2:], want) {
		t.Errorf("leg calls = %q, want them to end with %q", evs, want)
	}
	if spans := f.tracer.list(); len(spans) != 1 || spans[0].attrs.Attempt != 1 {
		t.Errorf("ended spans = %+v, want the first attempt's alone", spans)
	}
	r.Leg.End(t.Context())
	r.Leg.End(t.Context())
	if err := r.Body.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	evs = h.list()
	if spans := f.tracer.list(); evs[len(evs)-1] != "end" || len(spans) != 2 || spans[1].attrs.Attempt != 2 || spans[1].status != http.StatusOK {
		t.Errorf("leg calls = %q, ended spans = %+v", evs, spans)
	}
}

// TestLegEndsWithItsBody checks that closing the body ends a leg nobody read
// as a stream, before the request's header goes back to its pool: the leg's
// Policies may still read it. The replacement a body Phase put there does so
// too.
func TestLegEndsWithItsBody(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, "ok"))
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr)})
	for _, replaced := range []bool{false, true} {
		h := &hooks{keep: true}
		if replaced {
			h.onBody = func(leg *filter.Leg) *filter.Response {
				leg.Response.Body = io.NopCloser(bytes.NewReader([]byte("mine")))
				return nil
			}
		}
		r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), h), Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		leg := r.Leg
		if body := readAll(t, r); body != map[bool]string{false: "ok", true: "mine"}[replaced] {
			t.Errorf("body = %q", body)
		}
		if evs := h.list(); !leg.Ended() || evs[len(evs)-1] != "end" {
			t.Errorf("replaced %v: leg calls = %q, want the leg ended", replaced, evs)
		}
		_ = r.Body.Close() // a second Close ends nothing twice (legRun panics)
	}
	if spans := f.tracer.list(); len(spans) != 2 {
		t.Errorf("ended spans = %+v", spans)
	}
}

// TestLegIsAdmittedBeforeItsBodyPhase checks Outbound.Admit: it is asked about
// the final response of a plain leg alone, by its status and header section,
// before a body Phase reads it; one it refuses goes back unread, with the
// attempt still open, and no body Phase runs on it.
func TestLegIsAdmittedBeforeItsBodyPhase(t *testing.T) {
	const refused = "127.0.0.1:1"
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Kind", "stream")
		_, _ = io.WriteString(w, "ok")
	})
	f := newFixture(t, refused)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", refused, srv.addr)})
	for _, tc := range []struct {
		name    string
		step    string
		admit   bool
		asked   []string
		phase   bool
		unhooks bool
	}{
		{name: "admitted", admit: true, asked: []string{"200 stream"}, phase: true},
		{name: "refused", asked: []string{"200 stream"}},
		{name: "refused, without Policies", unhooks: true},
		{name: "a composition step", step: "s1", phase: true},
	} {
		h := &hooks{}
		o := outbound(exchange(http.MethodGet, "/"), h)
		if tc.unhooks {
			o.Hooks = nil
		}
		var asked []string
		o.Admit = func(status int, h http.Header) bool {
			asked = append(asked, fmt.Sprint(status, " ", h.Get("X-Kind")))
			return tc.admit
		}
		r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{Step: tc.step})
		if err != nil {
			t.Fatalf("%s: Leg: %v", tc.name, err)
		}
		if !slices.Equal(asked, tc.asked) {
			t.Errorf("%s: asked about %q, want %q", tc.name, asked, tc.asked)
		}
		if got := slices.Contains(h.list(), "body 200"); got != tc.phase {
			t.Errorf("%s: the body Phase ran: %t, want %t", tc.name, got, tc.phase)
		}
		if r.Generated != nil || r.Status != http.StatusOK || r.Header.Get("X-Kind") != "stream" {
			t.Errorf("%s: %+v, want the response as it arrived", tc.name, r)
		}
		before := len(f.tracer.list())
		if body := readAll(t, r); body != "ok" || len(f.tracer.list()) != before+1 {
			t.Errorf("%s: body %q, attempt ended with it: %t", tc.name, body, len(f.tracer.list()) == before+1)
		}
	}
}

// TestLegInterrupt checks that a stream which has to go away does not wait
// for its Upstream's next chunk: Interrupt ends the read in progress on
// another goroutine, with an error and never as the body's end, and an
// interrupted body stays so.
func TestLegInterrupt(t *testing.T) {
	release := make(chan struct{})
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: 1\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr)})
	for _, wrapped := range []bool{false, true} {
		h := &hooks{}
		if wrapped {
			// A body Phase that reads the Upstream's body through its own.
			h.onBody = func(leg *filter.Leg) *filter.Response {
				leg.Response.Body = io.NopCloser(leg.Response.Body)
				return nil
			}
		}
		r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), h), Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		b := make([]byte, 64)
		if n, err := r.Body.Read(b); err != nil || string(b[:n]) != "data: 1\n\n" {
			t.Fatalf("first read = %q, %v", b[:n], err)
		}
		done := make(chan error)
		go func() {
			_, err := r.Body.Read(make([]byte, 64))
			done <- err
		}()
		r.Body.(stream.Interrupter).Interrupt()
		if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
			t.Errorf("wrapped %v: the read in progress ended with %v", wrapped, err)
		}
		if _, err := r.Body.Read(b); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("wrapped %v: a later read ended with %v", wrapped, err)
		}
		_ = r.Body.Close()
		r.Body.(stream.Interrupter).Interrupt() // nothing to end any more
	}
}

// TestLegAsksForAReadableResponse checks that a leg whose response the Node
// reads asks for it whole, in no content coding and in no charset of the
// client's choice, whatever the client asked for, and that any other leg passes
// the client's fields through.
func TestLegAsksForAReadableResponse(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, "ok"))
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr)})
	client := http.Header{
		"Accept-Encoding": {"gzip, br", "zstd"}, "Accept-Charset": {"utf-16"}, "Range": {"bytes=0-"}, "If-Range": {`"v1"`}, "A-Im": {"vcdiff"},
		"Accept": {"text/plain"}, "If-None-Match": {`"v0"`},
	}
	both := http.Header{"Accept": {"text/plain"}, "If-None-Match": {`"v0"`}}
	for _, tc := range []struct {
		name     string
		client   http.Header
		readable bool
		want     http.Header
	}{
		{"what the client chose", client, true, http.Header{"Accept-Encoding": {"identity"}}},
		{"nothing chosen", nil, true, http.Header{"Accept-Encoding": {"identity"}}},
		{"a response nobody reads", client, false, client},
		{"nothing chosen, nobody reads", nil, false, http.Header{}},
	} {
		x := exchange(http.MethodGet, "/")
		for k, vs := range tc.client {
			x.Hdr[k] = slices.Clone(vs)
		}
		sent := x.Hdr.Clone()
		o := outbound(x, nil)
		o.Readable = tc.readable
		r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
		if err != nil {
			t.Fatalf("%s: Leg: %v", tc.name, err)
		}
		readAll(t, r)
		got := srv.last().Header
		for _, k := range []string{"Accept-Encoding", "Accept-Charset", "Range", "If-Range", "A-Im"} {
			if !slices.Equal(got[k], tc.want[k]) {
				t.Errorf("%s: %s = %q, want %q", tc.name, k, got[k], tc.want[k])
			}
		}
		for k, vs := range both {
			if tc.client != nil && !slices.Equal(got[k], vs) {
				t.Errorf("%s: %s = %q, want the client's %q", tc.name, k, got[k], vs)
			}
		}
		if !maps.EqualFunc(x.Hdr, sent, slices.Equal) {
			t.Errorf("%s: the client's header became %v", tc.name, x.Hdr)
		}
	}
}
