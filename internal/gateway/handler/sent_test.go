// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// hearing is a Forwarder that hears of what its client gets of each response.
type hearing struct {
	snapshot.Forwarder
	got bytes.Buffer
	// ends counts the ends of a whole body, and late what came behind one.
	ends, late int
}

// Forward implements snapshot.Forwarder.
func (h *hearing) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	u, err := h.Forwarder.Forward(ctx, o)
	if u != nil {
		u.Sent = h.sent
	}
	return u, err
}

// sent is the snapshot.UpstreamResponse.Sent of a response.
func (h *hearing) sent(b []byte, last bool) {
	if h.ends > 0 {
		h.late++
	}
	if h.got.Write(b); last {
		h.ends++
	}
}

// shortWriter is a client that is gone once it has got room bytes of a body.
type shortWriter struct {
	*httptest.ResponseRecorder
	room int
}

// Write implements http.ResponseWriter.
func (w *shortWriter) Write(p []byte) (int, error) {
	if w.room -= len(p); w.room < 0 {
		return 0, errors.New("connection reset by peer")
	}
	return w.ResponseRecorder.Write(p)
}

// TestSent: a leg hears of the bytes that the client gets of its response, as the
// Policies have left them, and of their end where that is the end of the response
// (snapshot.UpstreamResponse.Sent). Neither what the Node answers itself nor what a cache
// has stored is any news for it, nor what the Node says to the client about a stream that
// breaks off.
func TestSent(t *testing.T) {
	const events3 = "data: a\n\ndata: b\n\ndata: c\n\n"
	document := func(parts ...string) snapshot.Forwarder {
		return answer(func() *snapshot.UpstreamResponse {
			return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: &chunks{parts: parts}}
		})
	}
	louder := func() *snapshot.Policy {
		return onChunk(func(c filter.Chunk) filter.Result {
			_ = c.Replace(bytes.ToUpper(c.Data()))
			return filter.Next()
		})
	}
	set := func(b string) *snapshot.Policy {
		return handlertest.Policy("set", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			if err := x.Message().SetBody(ctx, []byte(b)); err != nil {
				t.Errorf("SetBody: %v", err)
			}
			return filter.Next()
		}), phase.OnResponse)
	}
	answers := func(ph phase.Phase, stored bool) *snapshot.Policy {
		return during(ph, phase.ClassCache, func(filter.Exchange) filter.Result {
			return filter.Reply(&filter.Response{Status: http.StatusOK, Header: eventHeader(), Body: []byte(events3), Cached: stored})
		})
	}
	ends := func(code string) *snapshot.Policy {
		return onEventB(func(c filter.Chunk) filter.Result {
			c.End(code)
			return filter.Next()
		})
	}
	for _, tt := range []struct {
		name     string
		forward  snapshot.Forwarder
		gate     bool
		policies []*snapshot.Policy
		room     int
		want     string
		whole    bool
	}{
		{name: "a document", forward: document("ab", "cd"), want: "abcd", whole: true},
		{name: "a document that a Policy has read and changed", forward: document("ab", "cd"), gate: true, policies: []*snapshot.Policy{set("ef")}, want: "ef", whole: true},
		{name: "a document whose client leaves", forward: document("ab", "cd"), room: 2, want: "ab"},
		{name: "a document that a gate has read, whose client leaves", forward: document("ab", "cd"), gate: true, policies: []*snapshot.Policy{set("ef")}, room: 1},
		{name: "a document that breaks off", forward: answer(func() *snapshot.UpstreamResponse {
			return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: &errReader{data: []byte("ab"), err: errors.New("reset")}}
		}), want: "ab"},
		{name: "a stream", forward: events(eventHeader(), nil, "data: a\n\nda", "ta: b\n\n"), want: "data: a\n\ndata: b\n\n", whole: true},
		{name: "a stream whose client leaves", forward: events(eventHeader(), nil, "data: a\n\n", "data: b\n\n"), room: 10, want: "data: a\n\n"},
		{name: "a stream that breaks off", forward: events(eventHeader(), errors.New("reset"), "data: a\n\n"), want: "data: a\n\n"},
		{name: "a stream that a Policy changes", forward: events(eventHeader(), nil, events3), policies: []*snapshot.Policy{louder()}, want: strings.ToUpper(events3), whole: true},
		{
			name: "a stream out of which a Policy takes an event", forward: events(eventHeader(), nil, events3),
			policies: []*snapshot.Policy{onEventB(func(c filter.Chunk) filter.Result {
				_ = c.Replace(nil)
				return filter.Next()
			})}, want: "data: a\n\ndata: c\n\n", whole: true,
		},
		{name: "a stream that a Policy ends", forward: events(eventHeader(), nil, events3), policies: []*snapshot.Policy{ends("")}, want: "data: a\n\ndata: b\n\n"},
		{name: "a stream that a Policy ends with a code", forward: events(eventHeader(), nil, events3), policies: []*snapshot.Policy{ends(codeGuardrail)}, want: "data: a\n\ndata: b\n\n"},
		{name: "a stream that a Policy changes, whose client leaves", forward: events(eventHeader(), nil, events3), policies: []*snapshot.Policy{louder()}, room: 10, want: "DATA: A\n\n"},
		{name: "a stream that a Policy changes, which breaks off", forward: events(eventHeader(), errors.New("reset"), "data: a\n\nda"), policies: []*snapshot.Policy{louder()}, want: "DATA: A\n\n"},
		{name: "a stream that was held", forward: linesOf("a\nb\n", true), gate: true, want: "a\nb\n", whole: true},
		{name: "a stream that was held, which a Policy changes", forward: linesOf("a\nb\n", true), gate: true, policies: []*snapshot.Policy{louder()}, want: "A\nB\n", whole: true},
		{name: "a stream of the API", forward: linesOf("a\nb\n", false), want: "a\nb\n", whole: true},
		{name: "an answer of the Node", forward: document("ab"), policies: []*snapshot.Policy{answers(phase.OnRequestBody, false)}},
		{name: "an answer that a cache has stored", forward: document("ab"), policies: []*snapshot.Policy{answers(phase.OnRequestBody, true)}},
		{name: "a stream that a cache has stored, which a Policy changes", forward: document("ab"), policies: []*snapshot.Policy{answers(phase.OnRequestBody, true), louder()}},
		{name: "an answer that takes the place of the provider's", forward: document("ab"), policies: []*snapshot.Policy{during(phase.OnResponse, phase.ClassTransform, func(x filter.Exchange) filter.Result {
			x.ReplaceResponse(&filter.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte("own")})
			return filter.Next()
		})}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			leg := &hearing{Forwarder: tt.forward}
			rt := apiRoute(&lineAPI{}, leg, tt.policies...)
			rt.Body.ResponseGate = tt.gate
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			w := &shortWriter{ResponseRecorder: httptest.NewRecorder(), room: 1 << 10}
			if tt.room > 0 {
				w.room = tt.room
			}
			func() {
				defer func() {
					if v := recover(); v != nil && v != any(http.ErrAbortHandler) {
						panic(v)
					}
				}()
				k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
			}()
			if got := leg.got.String(); got != tt.want || leg.late != 0 {
				t.Errorf("the leg has heard of %q, %d times too much, want %q", got, leg.late, tt.want)
			}
			if want := map[bool]int{true: 1}[tt.whole]; leg.ends != want {
				t.Errorf("the leg has heard %d times that the body is whole, want %d", leg.ends, want)
			}
			if tt.whole && w.Body.String() != tt.want || !strings.HasPrefix(w.Body.String(), tt.want) {
				t.Errorf("the client got %q, and the leg has heard of %q", w.Body.String(), tt.want)
			}
			if k.budget.Used() != 0 || k.units.InUse() != 0 {
				t.Errorf("%d bytes and %d units held after it", k.budget.Used(), k.units.InUse())
			}
		})
	}
}

// TestSentOfARequest: a leg that does not ask what its client gets, behind one that did on
// the same pooled request, tells nobody.
func TestSentOfARequest(t *testing.T) {
	k := newKit(t)
	first := &hearing{Forwarder: linesOf("a\n", false)}
	forwarders := []snapshot.Forwarder{first, linesOf("b\n", false), first.Forwarder}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{apiRoute(&lineAPI{}, handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		f := forwarders[0]
		forwarders = forwarders[1:]
		return f.Forward(ctx, o)
	}))}})
	for len(forwarders) > 0 {
		k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
	}
	if first.got.String() != "a\n" || first.ends != 1 {
		t.Errorf("the leg of the first request has heard of %q and of %d ends, want those of its own response", first.got.String(), first.ends)
	}
}
