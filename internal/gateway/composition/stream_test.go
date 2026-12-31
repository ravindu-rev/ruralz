// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// streamHooks is a request's LegHooks that readies every response it gets
// with whole and records its Upstream.
type streamHooks struct {
	whole func(u *snapshot.UpstreamResponse)

	mu   sync.Mutex
	seen []string
}

func (*streamHooks) BeginLeg(context.Context, string, string) snapshot.LegRun { return nil }

func (*streamHooks) Events(*snapshot.LegStream, stream.Codec) (*stream.Stream, error) {
	return nil, nil
}

func (*streamHooks) BeginSubscription(context.Context) *filter.Response { return nil }

func (h *streamHooks) Whole(_ context.Context, u *snapshot.UpstreamResponse) {
	h.mu.Lock()
	h.seen = append(h.seen, u.Upstream)
	h.mu.Unlock()
	if h.whole != nil {
		h.whole(u)
	}
}

// ending is a body of the bytes of a string that ends in err.
type ending struct {
	trackedBody
	interrupted bool
}

func (b *ending) Interrupt() { b.interrupted = true }

// endsIn returns a body of s that ends in err.
func endsIn(s string, err error) *ending {
	return &ending{trackedBody: trackedBody{Reader: io.MultiReader(strings.NewReader(s), errReader{err})}}
}

// errReader fails every Read.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// events returns an event stream whose body is b.
func events(b io.ReadCloser) *snapshot.UpstreamResponse {
	return &snapshot.UpstreamResponse{Status: 200, Header: http.Header{"Content-Type": {sse.MediaType}}, Body: b}
}

// readLater is a sequential composition whose step a a later one reads, but
// which ends with a's own response.
func readLater() *v1alpha1.Composition {
	b := stepTo("b", "b", "/b")
	b.When = `steps.a.body != null`
	return composition(v1alpha1.CompositionModeSequential, stepTo("a", "a", "/a"), b)
}

// TestGatedStepReadsTheStream: a step that gates its body reads it as the
// onChunk Policies of its leg leave it, and asks for it only when it reads
// one at all.
func TestGatedStepReadsTheStream(t *testing.T) {
	const doc = `{"a":1}`
	aggregate := composition(v1alpha1.CompositionModeAggregate, stepTo("a", "a", "/a"))
	big := func() *snapshot.UpstreamResponse {
		u := events(newBody(doc))
		u.Header.Set("Content-Length", "65537")
		return u
	}
	tests := []struct {
		name string
		c    *v1alpha1.Composition
		resp func() *snapshot.UpstreamResponse
		seen []string
	}{
		{"merged", aggregate, func() *snapshot.UpstreamResponse { return jsonResp(200, doc) }, []string{"a"}},
		{"read by a later step", readLater(), func() *snapshot.UpstreamResponse { return events(newBody(doc)) }, []string{"a"}},
		{"read by a later step, with an error status", readLater(), func() *snapshot.UpstreamResponse { return respWith(500, http.Header{}, doc) }, []string{"a"}},
		{"streamed", composition(v1alpha1.CompositionModeConditional, stepTo("a", "a", "/a")), func() *snapshot.UpstreamResponse { return events(newBody(doc)) }, nil},
		{"merged with an error status", aggregate, func() *snapshot.UpstreamResponse { return jsonResp(500, doc) }, nil},
		{"over maxBodyBytes by its length", aggregate, big, nil},
		{"without content", aggregate, func() *snapshot.UpstreamResponse { return respWith(204, http.Header{}, "") }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			f.leg("a").fn = answer(tt.resp)
			h := &streamHooks{}
			o := f.outbound(exchange(http.MethodGet, "/v1", ""), "")
			o.Hooks = h
			resp, _ := f.compile(tt.c).Forward(t.Context(), o)
			if !slices.Equal(h.seen, tt.seen) {
				t.Errorf("Whole ran for %q, want %q", h.seen, tt.seen)
			}
			read(t, resp)
		})
	}
	t.Run("what it reads", func(t *testing.T) {
		f := newFixture(t, "a")
		up := newBody("as it arrived")
		f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
			u := jsonResp(200, "as it arrived")
			u.Body = up
			return u
		})
		o := f.outbound(exchange(http.MethodGet, "/v1", ""), "")
		o.Hooks = &streamHooks{whole: func(u *snapshot.UpstreamResponse) {
			delete(u.Header, "Content-Length")
			u.Body = struct {
				io.Reader
				io.Closer
			}{strings.NewReader(`{"left":true}`), u.Body}
		}}
		resp, err := f.compile(aggregate).Forward(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, resp); got != `{"left":true}` || !up.closed.Load() {
			t.Errorf("merged %s, Upstream body closed: %t", got, up.closed.Load())
		}
	})
}

// TestGatedStreamEndsEarly: a stream that ends with a code fails its step
// with it, 502 for a code without a status of its own, and one a Filter ended
// on purpose is whole with what came, but nothing may store it.
func TestGatedStreamEndsEarly(t *testing.T) {
	cause := errors.New("cause")
	for _, tt := range []struct {
		name   string
		body   func() *ending
		refuse *filter.Response
		status int
		code   string
	}{
		{"a closed failure", func() *ending { return endsIn("x", errcode.Wrap("RZ-PLG-001", cause)) }, nil, 502, "RZ-PLG-001"},
		{"a message over the cap", func() *ending { return endsIn("x", errcode.Wrap("RZ-RT-013", filter.ErrTooLarge)) }, nil, 502, "RZ-RT-013"},
		{"no budget for what a Policy wrote", func() *ending { return endsIn("x", errcode.Wrap("RZ-RT-004", filter.ErrBudget)) }, nil, 503, "RZ-RT-004"},
		{"refused", func() *ending { return endsIn("", io.EOF) }, &filter.Response{Status: 503, Code: "RZ-RT-004"}, 503, "RZ-RT-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []*v1alpha1.Composition{
				composition(v1alpha1.CompositionModeAggregate, stepTo("a", "a", "/a")), readLater(),
			} {
				f := newFixture(t, "a", "b")
				b := tt.body()
				f.leg("a").fn = answer(func() *snapshot.UpstreamResponse { return events(b) })
				o := f.outbound(exchange(http.MethodGet, "/v1", ""), "")
				o.Hooks = &streamHooks{whole: func(u *snapshot.UpstreamResponse) {
					if tt.refuse != nil {
						_ = u.Body.Close()
						u.Body, u.Status, u.Generated = nil, tt.refuse.Status, tt.refuse
					}
				}}
				resp, err := f.compile(mode).Forward(t.Context(), o)
				if err != nil || resp.Generated == nil || resp.Status != tt.status || resp.Generated.Code != tt.code || resp.Upstream != "a" {
					t.Errorf("%s: %+v, %v; want %d %s", mode.Mode, resp, err, tt.status, tt.code)
				}
				if !b.closed.Load() || f.budget.Used() != 0 {
					t.Errorf("%s: closed %t, %d bytes held", mode.Mode, b.closed.Load(), f.budget.Used())
				}
			}
		})
	}
	t.Run("on purpose", func(t *testing.T) {
		f := newFixture(t, "a", "b")
		f.leg("a").fn = answer(func() *snapshot.UpstreamResponse { return events(endsIn("data: 1\n\n", stream.ErrEnd)) })
		o := f.outbound(exchange(http.MethodGet, "/v1", ""), "")
		o.Hooks = &streamHooks{}
		resp, err := f.compile(readLater()).Forward(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if b, err := io.ReadAll(resp.Body); string(b) != "data: 1\n\n" || !errors.Is(err, stream.ErrEnd) {
			t.Errorf("read %q, %v; want it to end in ErrEnd", b, err)
		}
	})
}

// source is a Source of pieces.
type source struct {
	stream.Source
	pieces []string
}

func (s *source) Next(context.Context, *stream.Half) (stream.Piece, error) {
	if len(s.pieces) == 0 {
		return stream.Piece{}, io.EOF
	}
	p := s.pieces[0]
	s.pieces = s.pieces[1:]
	return stream.Piece{Data: []byte(p)}, nil
}

// TestFinalStepKeepsItsStream: the response of a final step that streams goes
// back with what goes on with its messages: its leg, its Source, which ends
// with RZ-UP-009 where its pieces pass maxBodyBytes, and a body another
// goroutine can end a read of.
func TestFinalStepKeepsItsStream(t *testing.T) {
	f := newFixture(t, "a")
	leg, b := snapshot.NewLegStream(nil, nil), endsIn("", io.EOF)
	f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
		u := events(b)
		u.Leg, u.Source = leg, &source{pieces: []string{"12345", "12345", "1", "never"}}
		return u
	})
	st := stepTo("a", "a", "/a")
	st.MaxBodyBytes = ptr(v1alpha1.ByteSize(10))
	resp, err := f.forward(f.compile(composition(v1alpha1.CompositionModeConditional, st)))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Leg != leg || resp.Source == nil {
		t.Fatalf("Leg %p, want %p; Source %v", resp.Leg, leg, resp.Source)
	}
	var got []string
	for {
		var p stream.Piece
		if p, err = resp.Source.Next(t.Context(), nil); err != nil {
			break
		}
		got = append(got, string(p.Data))
	}
	if !slices.Equal(got, []string{"12345", "12345"}) || codeOf(err) != CodeAfterCommit {
		t.Errorf("pieces %q, then %v; want the first 10 bytes and RZ-UP-009", got, err)
	}
	resp.Body.(stream.Interrupter).Interrupt()
	if !b.interrupted {
		t.Error("the leg's body was not interrupted")
	}
	read(t, resp)
	if !b.closed.Load() {
		t.Error("the leg's body is open")
	}
}
