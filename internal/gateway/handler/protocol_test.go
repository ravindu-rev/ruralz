// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for a Route whose Decoder knows more of its protocol than the request:
// how it tells of an error (snapshot.Problems), and which responses are streams of
// messages (snapshot.Replayer).

// lineType is the media type of the streams of lineAPI.
const lineType = "application/x-ndjson"

// lineAPI is the Decoder of an API whose streams are lines, and whose errors name
// their code in the header section too.
type lineAPI struct {
	// value and refused are what Decode returns.
	value   any
	refused *filter.Response
}

// Decode implements snapshot.Decoder.
func (a *lineAPI) Decode(context.Context, filter.Exchange) (any, *filter.Response) {
	return a.value, a.refused
}

// Problem implements snapshot.Problems.
func (*lineAPI) Problem(x filter.Exchange, p problem.Problem) (http.Header, []byte) {
	return http.Header{"X-Api-Error": {p.Code}}, fmt.Appendf(nil, "%v: %d %s %s", x.Protocol(), p.Status, p.Code, p.Detail)
}

// Streams implements snapshot.Replayer.
func (*lineAPI) Streams(_ filter.Exchange, h http.Header) bool {
	return h.Get("Content-Type") == lineType
}

// Replay implements snapshot.Replayer.
func (*lineAPI) Replay(_ filter.Exchange, _ http.Header, body []byte) stream.Source {
	return &lines{r: bytes.NewReader(body)}
}

// lines is a stream of messages that each take a line.
type lines struct{ r io.Reader }

func (l *lines) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	return h.Scan(ctx, l.r, lineEnd{})
}
func (*lines) Sent([]byte)                          {}
func (*lines) Value(stream.Direction, []byte) any   { return nil }
func (*lines) Tail(stream.Direction, []byte) string { return "" }
func (*lines) End(e stream.End) []byte              { return []byte("end " + e.Code + "\n") }

// lineEnd cuts the first line off.
type lineEnd struct{}

func (lineEnd) Split(data []byte, _ bool) (stream.Cut, error) {
	return stream.Cut{N: bytes.IndexByte(data, '\n') + 1}, nil
}

// linesOf answers 200 with the lines of in: through a Source, or as the stream
// that the Forwarder has read whole when held is set.
func linesOf(in string, held bool) snapshot.Forwarder {
	return answer(func() *snapshot.UpstreamResponse {
		b := newTracked(in)
		u := &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"Content-Type": {lineType}}, Body: b, Held: held}
		if !held {
			u.Source = &lines{r: b}
		}
		return u
	})
}

// apiRoute returns the Route of api named "r" that forwards to f.
func apiRoute(api *lineAPI, f snapshot.Forwarder, ps ...*snapshot.Policy) handlertest.Route {
	rt := route("r", f, ps...)
	rt.Protocol, rt.Decoder, rt.Body.RequestGate = v1alpha1.UpstreamProtocolAI, api, true
	return rt
}

// during returns a Policy that answers what f returns in ph.
func during(ph phase.Phase, class phase.Class, f func(x filter.Exchange) filter.Result) *snapshot.Policy {
	return handlertest.Policy("p", class, v1alpha1.PolicyTypeHeaders, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		return f(x)
	}), ph)
}

// TestErrorsOfAnAPI checks the errors that the Node itself answers on a Route
// whose API has words of its own for them: each has its shape and its header
// fields, whoever refuses the request and however early, with what the Decoder
// made of the request once it did.
func TestErrorsOfAnAPI(t *testing.T) {
	deny := func(status int, code string) func(filter.Exchange) filter.Result {
		return func(filter.Exchange) filter.Result { return filter.Deny(status, code, http.Header{"X-Policy": {"1"}}) }
	}
	fails := func(err error) snapshot.Forwarder {
		return handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) { return nil, err })
	}
	refused := func(*lineAPI) snapshot.Forwarder { return fails(errors.New("unreachable")) }
	tests := []struct {
		name    string
		forward func(api *lineAPI) snapshot.Forwarder
		policy  *snapshot.Policy
		// change is made before the request comes, and body is what that has.
		change func(k *kit, rt *handlertest.Route)
		body   string
		status int
		code   string
		// says is what the body says beside the status and the code: what the
		// Decoder made of the request before them, and the detail behind them.
		decoded any
		detail  string
	}{
		{name: "a Policy before the decode", forward: refused, policy: during(phase.OnRequestHeaders, phase.ClassAuth, deny(http.StatusUnauthorized, "RZ-AUTH-001")), status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
		{name: "a body over the limit", forward: refused, body: strings.Repeat("x", 101), status: http.StatusRequestEntityTooLarge, code: codeBodyTooLarge},
		{
			name: "the Decoder", status: http.StatusBadRequest, code: "RZ-AI-002", decoded: "request", detail: "no messages",
			forward: func(api *lineAPI) snapshot.Forwarder {
				api.refused = &filter.Response{Status: http.StatusBadRequest, Code: "RZ-AI-002", Detail: "no messages"}
				return refused(api)
			},
		},
		{name: "a Policy behind the decode", forward: refused, policy: during(phase.OnRequestBody, phase.ClassAdmission, deny(http.StatusTooManyRequests, "RZ-RL-001")), status: http.StatusTooManyRequests, code: "RZ-RL-001", decoded: "request"},
		{name: "a failed leg", forward: func(*lineAPI) snapshot.Forwarder { return fails(errUpstream(codeUpstreamTimeout)) }, status: http.StatusGatewayTimeout, code: codeUpstreamTimeout, decoded: "request"},
		{
			name: "the Forwarder", status: http.StatusBadRequest, code: "RZ-AI-012", decoded: "request", detail: "blocked",
			forward: func(*lineAPI) snapshot.Forwarder {
				return answer(func() *snapshot.UpstreamResponse {
					g := &filter.Response{Status: http.StatusBadRequest, Code: "RZ-AI-012", Detail: "blocked"}
					return &snapshot.UpstreamResponse{Status: g.Status, Generated: g}
				})
			},
		},
		{name: "no room for a stream", forward: func(*lineAPI) snapshot.Forwarder { return linesOf("a\n", false) }, change: func(k *kit, _ *handlertest.Route) {
			if !k.units.TryAcquire(1) || !k.units.EnterLongLived(100) {
				k.t.Error("the share of long-lived operations was full before")
			}
		}, status: http.StatusServiceUnavailable, code: codeFull, decoded: "request"},
		{
			name: "no room for a stream read whole", status: http.StatusServiceUnavailable, code: codeBudget, decoded: "request",
			forward: func(*lineAPI) snapshot.Forwarder { return linesOf("a\n", true) },
			policy:  pass(),
			change: func(k *kit, rt *handlertest.Route) {
				rt.Body.ResponseGate = true
				rt.Policies = append(rt.Policies, during(phase.OnResponse, phase.ClassTransform, func(filter.Exchange) filter.Result {
					for {
						s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
						if err != nil {
							return filter.Next()
						}
						k.t.Cleanup(s.Close)
					}
				}))
			},
		},
		{
			name: "a Policy of the response", status: http.StatusBadGateway, code: codePlugin, decoded: "request",
			forward: func(*lineAPI) snapshot.Forwarder { return ok() },
			policy:  during(phase.OnResponse, phase.ClassCustom, func(filter.Exchange) filter.Result { return filter.Undecided("", errors.New("trap")) }),
		},
		{
			name: "a fault of the Node", status: http.StatusInternalServerError, code: codeFault, decoded: "request",
			forward: func(*lineAPI) snapshot.Forwarder {
				return handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) { panic("fault") })
			},
		},
		{name: "the end of a request", forward: func(*lineAPI) snapshot.Forwarder { return ok() }, change: func(k *kit, rt *handlertest.Route) {
			rt.Policies = append(rt.Policies, during(phase.OnResponse, phase.ClassTransform, func(filter.Exchange) filter.Result {
				k.ended(k.t.Context())
				return filter.Next()
			}))
		}, status: http.StatusServiceUnavailable, code: codeDrain, decoded: "request"},
	}
	for _, tt := range tests {
		for _, method := range []string{http.MethodPost, http.MethodHead} {
			t.Run(tt.name+" "+method, func(t *testing.T) {
				if method == http.MethodHead && strings.Contains(tt.name, "stream") {
					t.Skip("a response to HEAD has no messages")
				}
				k := newKit(t, func(o *kitOptions) { o.units = 2 })
				api := &lineAPI{value: "request"}
				rt := apiRoute(api, tt.forward(api))
				if tt.policy != nil {
					rt.Policies = append(rt.Policies, tt.policy)
				}
				if tt.change != nil {
					tt.change(k, &rt)
				}
				k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxRequestBodyBytes: 100, MaxLongLivedPercent: 50}, Routes: []handlertest.Route{rt}})
				res := k.do(httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader(tt.body)))
				want := fmt.Sprintf("%v: %d %s %s", tt.decoded, tt.status, tt.code, tt.detail)
				if n := res.Header().Get("Content-Length"); n != strconv.Itoa(len(want)) {
					t.Errorf("Content-Length = %s, want that of %q", n, want)
				}
				if method == http.MethodHead {
					want = ""
				}
				if res.aborted || res.Code != tt.status || res.Body.String() != want {
					t.Errorf("aborted %t, the client got %d %q, want %d %q", res.aborted, res.Code, res.Body.String(), tt.status, want)
				}
				h := res.Header()
				if h.Get("X-Api-Error") != tt.code || h.Get("Content-Type") != problem.ContentType || h.Get("Cache-Control") != noStore {
					t.Errorf("header = %v, want that of the API's problem document", h)
				}
				if denied := tt.policy != nil && tt.status/100 == 4; denied != (h.Get("X-Policy") == "1") {
					t.Errorf("header = %v, want the fields of the Policy that refused", h)
				}
				if tt.code == codeFault {
					// No record tells of a state that a fault left.
					return
				}
				if rec := k.record(); rec.Code != tt.code || rec.Status != tt.status {
					t.Errorf("record = %d %s, want %d %s", rec.Status, rec.Code, tt.status, tt.code)
				}
			})
		}
	}
}

// TestErrorsBesideAnAPI checks what a Decoder does not word: the body that a
// Policy gives itself, and the refusal of a request that no Route has matched.
func TestErrorsBesideAnAPI(t *testing.T) {
	k := newKit(t)
	rt := apiRoute(&lineAPI{}, ok(), during(phase.OnRequestHeaders, phase.ClassAdmission, func(filter.Exchange) filter.Result {
		return filter.Reply(&filter.Response{Status: http.StatusForbidden, Code: "RZ-RL-004", Body: []byte("own")})
	}))
	rt.Match = &v1alpha1.RouteMatch{Path: &v1alpha1.PathMatch{Exact: "/r"}}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
	if res := k.get("/r"); res.Code != http.StatusForbidden || res.Body.String() != "own" || res.Header().Get("X-Api-Error") != "" {
		t.Errorf("the client got %d %q %v, want the body of the Policy", res.Code, res.Body.String(), res.Header())
	}
	res := k.get("/other")
	if wantProblem(t, res, http.StatusNotFound, codeNoRoute); res.Header().Get("X-Api-Error") != "" {
		t.Errorf("header = %v without a Route", res.Header())
	}
}

// TestRefusedRequestIsDecoded checks a request that its Decoder refuses: what
// came of it is there for the Policies of the response, as that of any other.
func TestRefusedRequestIsDecoded(t *testing.T) {
	k := newKit(t)
	var got any
	api := &lineAPI{value: "request", refused: &filter.Response{Status: http.StatusNotFound, Code: "RZ-AI-001"}}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{apiRoute(api, ok(), during(phase.OnResponse, phase.ClassTransform, func(x filter.Exchange) filter.Result {
		got = x.Protocol()
		return filter.Next()
	}))}})
	if res := k.get("/"); res.Code != http.StatusNotFound || got != "request" {
		t.Errorf("status %d, the Policy of the response saw %v, want 404 and the request", res.Code, got)
	}
}

// TestOutboundGone checks that a Forwarder learns whether its client has left:
// not where the request ends for any other reason.
func TestOutboundGone(t *testing.T) {
	tests := []struct {
		name string
		// end ends the request, nil for one that goes on.
		end  func(k *kit, leave func())
		want bool
	}{
		{"there", nil, false},
		{"gone", func(_ *kit, leave func()) { leave() }, true},
		{"the time of the Route is over", func(k *kit, _ func()) { k.clk.Advance(handlertest.DefaultTimeout) }, false},
		{"gone when the time was over", func(k *kit, leave func()) {
			k.clk.Advance(handlertest.DefaultTimeout)
			leave()
		}, false},
		{"the Node ends the request", func(k *kit, _ func()) { k.ended(k.t.Context()) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				if tt.end == nil {
					if o.Gone() {
						t.Error("the client is gone before anything ended")
					}
					return textResp(http.StatusOK, ""), nil
				}
				tt.end(k, leave)
				<-ctx.Done()
				if o.Gone() != tt.want {
					t.Errorf("Gone = %t, want %t", o.Gone(), tt.want)
				}
				return nil, errcode.Wrap(codeUpstreamTimeout, context.Cause(ctx))
			}))}})
			if res := k.do(httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)); res.aborted != tt.want {
				t.Errorf("aborted %t, want %t", res.aborted, tt.want)
			}
		})
	}
}

// TestDocumentGate checks a Route with a Policy that reads a stream event by
// event and any other response whole: a document is whole when onResponse runs,
// and a stream goes to the client as it comes, with no body for onResponse.
func TestDocumentGate(t *testing.T) {
	type seen struct {
		body string
		err  error
	}
	build := func(k *kit, f snapshot.Forwarder, got *seen) {
		reads := handlertest.Policy("g", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			b, err := x.Message().Body(ctx)
			*got = seen{string(b), err}
			return filter.Next()
		}), phase.OnResponse)
		rt := apiRoute(&lineAPI{}, f, pass(), reads)
		rt.Body.DocumentGate = true
		k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxResponseBodyBytes: 5}, Routes: []handlertest.Route{rt}})
	}
	t.Run("a document", func(t *testing.T) {
		k := newKit(t)
		var got seen
		build(k, ok(), &got)
		if res := k.get("/"); got != (seen{body: "hello"}) || res.Body.String() != "hello" || res.Header().Get("Content-Length") != "5" {
			t.Errorf("onResponse saw %+v, the client got %q %v, want the document", got, res.Body.String(), res.Header())
		}
		if k.budget.Used() != 0 {
			t.Errorf("%d bytes held after it", k.budget.Used())
		}
	})
	t.Run("a document over the limit", func(t *testing.T) {
		k := newKit(t)
		var got seen
		build(k, handlertest.Respond("orders", http.StatusOK, http.Header{}, "hello!"), &got)
		if res := k.get("/"); res.Code != http.StatusBadGateway || res.Header().Get("X-Api-Error") != "RZ-UP-010" {
			t.Errorf("the client got %d %v, want 502 RZ-UP-010", res.Code, res.Header())
		}
	})
	for name, media := range map[string]string{"a stream": lineType, "an event stream": "text/event-stream"} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			var got seen
			up := newLive()
			build(k, handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				u, err := up.forward(http.Header{"Content-Type": {media}}).Forward(ctx, o)
				if media == lineType {
					u.Source = &lines{r: up}
				}
				return u, err
			}), &got)
			c := k.live("/")
			c.began()
			if !errors.Is(got.err, filter.ErrNotAvailable) {
				t.Errorf("onResponse saw %+v, want no body", got)
			}
			// A stream is as long as it wants to be.
			message := "data: a\n\n"
			for range 3 {
				up.parts <- message
				if s := c.next(); !strings.HasPrefix(message, s) || s == "" {
					t.Fatalf("the client got %q, want each message at once", s)
				}
				if media == lineType {
					// The second line.
					c.next()
				}
			}
			close(up.parts)
			if _, aborted := c.ends(); aborted {
				t.Error("the stream aborted")
			}
		})
	}
}

// TestHeldStream checks a stream of an API that the Forwarder itself has read
// whole, on a Route that gates its streams: the onChunk Policies of the client
// chain see its messages as onResponse has left them, and it counts as a stream.
func TestHeldStream(t *testing.T) {
	k := newKit(t)
	var order []string
	seen := onChunk(func(c filter.Chunk) filter.Result {
		order = append(order, string(c.Data()))
		_ = c.Replace(bytes.ToUpper(c.Data()))
		return filter.Next()
	})
	set := handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		b, err := x.Message().Body(ctx)
		if err == nil {
			err = x.Message().SetBody(ctx, append(slices.Clone(b), "c\n"...))
		}
		if order = append(order, "onResponse "+string(b)); err != nil {
			t.Errorf("the body of the held stream: %v", err)
		}
		return filter.Next()
	}), phase.OnResponse)
	rt := apiRoute(&lineAPI{}, linesOf("a\nb\n", true), seen, set)
	rt.Body.ResponseGate = true
	k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
	res := k.get("/")
	if res.aborted || res.Body.String() != "A\nB\nC\n" {
		t.Errorf("aborted %t, the client got %q, want what the Policies left", res.aborted, res.Body.String())
	}
	if want := []string{"onResponse a\nb\n", "a\n", "b\n", "c\n"}; !slices.Equal(order, want) {
		t.Errorf("the Policies saw %q, want %q", order, want)
	}
	if rec := k.record(); rec.Protocol != protoSSE || !rec.Messages || rec.MessagesOut != 3 {
		t.Errorf("record = %+v, want a stream with 3 messages out", rec)
	}
	if k.budget.Used() != 0 || k.units.LongLived() != 0 {
		t.Errorf("%d bytes and %d long-lived units held after it", k.budget.Used(), k.units.LongLived())
	}
}

// TestStreamsOfAnAPI checks a stream in the framing of its API: whatever that is,
// it counts as an event stream in every signal, and ends in the words of its
// Source where its Upstream fails.
func TestStreamsOfAnAPI(t *testing.T) {
	stored := handlertest.Policy("cache", phase.ClassCache, v1alpha1.PolicyTypeCache, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		return filter.Reply(&filter.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {lineType}}, Body: []byte("a\nb\n"), Cached: true})
	}), phase.OnRequestHeaders)
	failing := answer(func() *snapshot.UpstreamResponse {
		b := &partBody{parts: []string{"a\nb"}, err: errors.New("reset")}
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"Content-Type": {lineType}}, Body: b, Source: &lines{r: b}}
	})
	tests := []struct {
		name     string
		forward  snapshot.Forwarder
		policies []*snapshot.Policy
		want     string
		code     string
		messages int64
	}{
		{"live", linesOf("a\nb\n", false), nil, "a\nb\n", "", 2},
		{"stored", ok(), []*snapshot.Policy{stored, onChunk(func(c filter.Chunk) filter.Result {
			_ = c.Replace(bytes.ToUpper(c.Data()))
			return filter.Next()
		})}, "A\nB\n", "", 2},
		{"stored, for nobody", ok(), []*snapshot.Policy{stored}, "a\nb\n", "", 0},
		{"failing", failing, nil, "a\nend RZ-UP-009\n", codeAfterCommit, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{apiRoute(&lineAPI{}, tt.forward, tt.policies...)}})
			res := k.get("/")
			if res.aborted || res.Code != http.StatusOK || res.Body.String() != tt.want {
				t.Errorf("aborted %t, the client got %d %q, want %q", res.aborted, res.Code, res.Body.String(), tt.want)
			}
			rec := k.record()
			if rec.Protocol != protoSSE || rec.Code != tt.code || rec.MessagesOut != tt.messages {
				t.Errorf("record = %s %q with %d messages out, want sse %q with %d", rec.Protocol, rec.Code, rec.MessagesOut, tt.code, tt.messages)
			}
			lh, rh := k.plan.ListenerHandles(handlertest.ListenerName), k.plan.RouteHandles("r")
			if s, d := lh.Sessions[emit.ProtoSSE].Values(), rh.Duration.Values(); len(s) != 1 || len(d) != 0 {
				t.Errorf("%d session and %d request durations, want that of one session", len(s), len(d))
			}
			if ev := lh.Requests.Events(); len(ev) != 1 || ev[0].Protocol != emit.ProtoSSE {
				t.Errorf("listener requests = %+v, want one sse request", ev)
			}
		})
	}
	t.Run("a document", func(t *testing.T) {
		k := newKit(t)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{apiRoute(&lineAPI{}, ok(), pass())}})
		k.get("/")
		if rec := k.record(); rec.Protocol != protoHTTP1 || rec.Messages {
			t.Errorf("record = %+v, want an http1 request without messages", rec)
		}
	})
}

// TestStreamOfAnAPIGoesAway checks a stream in the framing of its API whose
// snapshot retires: its Source says so to the client, which cannot go on with an
// answer that stopped, so the record has the code that the client got.
func TestStreamOfAnAPIGoesAway(t *testing.T) {
	k := newKit(t)
	up := newLive()
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{apiRoute(&lineAPI{}, handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		u, err := up.forward(http.Header{"Content-Type": {lineType}}).Forward(ctx, o)
		u.Source = &lines{r: up}
		return u, err
	}))}})
	c := k.live("/")
	c.began()
	up.parts <- "a\n"
	c.next()
	k.streams.Retire(&s.Streams)
	if body, aborted := c.ends(); aborted || body != "a\nend "+codeGrace+"\n" {
		t.Errorf("aborted %t, the client got %q, want the end in the words of the Source", aborted, body)
	}
	if rec := k.record(); rec.Status != http.StatusOK || rec.Code != codeGrace {
		t.Errorf("record = %d %q, want 200 %s", rec.Status, rec.Code, codeGrace)
	}
}
