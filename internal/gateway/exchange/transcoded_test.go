// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// transcoding is a snapshot.Transcoding whose legs send sent.
type transcoding struct{ sent *snapshot.Sent }

func (tr *transcoding) Request(context.Context, *snapshot.Outbound, string) (*snapshot.Sent, error) {
	return tr.sent, nil
}

func (tr *transcoding) Sent() *snapshot.Sent { return tr.sent }

func (*transcoding) Response(_ context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	return u
}

// legRequest returns the outgoing request of an attempt that sends s.
func legRequest(tb testing.TB, s *snapshot.Sent) *http.Request {
	tb.Helper()
	rd, err := s.Body.Open()
	if err != nil {
		tb.Fatal(err)
	}
	r, err := http.NewRequestWithContext(tb.Context(), s.Method, "http://10.0.0.1:8080"+s.Path+"?"+s.RawQuery, rd)
	if err != nil {
		tb.Fatal(err)
	}
	r.Header = s.Header.Clone()
	return r
}

// TestLegOfATranscodedRequest: on a Route that makes calls of HTTP requests, the
// Policies of an Upstream and the CEL of its legs see the call and the messages, and
// those of the Route the request of the client. What one of the leg writes is a message
// of its attempt alone.
func TestLegOfATranscodedRequest(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := serverRequest(http.MethodPut, "/v1/tags/pen?x=1", `{"note":"x"}`, jsonHeader())
	x := f.routed(r, testRoute("tags", snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}))
	if err := x.PrepareBody(ctx); err != nil {
		t.Fatal(err)
	}
	tr := &transcoding{sent: &snapshot.Sent{
		Method: http.MethodPost, Path: "/shop.Tags/Get", Header: http.Header{"Content-Type": {"application/json"}, "Shop": {"north"}},
		Body: body.NewMade([]byte("pen+x"), true), Unary: true, Forms: tags(false),
	}}
	x.Outbound().Transcoded = tr
	l := x.Leg("tags", "")
	attempt := func(n int, ph phase.Phase, resp *http.Response) (*http.Request, filter.Message) {
		out := legRequest(t, tr.sent)
		l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: n, Request: out, Response: resp})
		l.Enter(legPolicy(), ph, nil)
		return out, l.Exchange().Message()
	}
	out, m := attempt(1, phase.OnUpstreamRequest, nil)
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
		t.Errorf("Body() = %q, %v, want the text of the message", b, err)
	}
	req := l.Exchange().Vars().Request
	if req.Method != http.MethodPost || req.Path != "/shop.Tags/Get" || req.RawQuery() != "" || req.Header.Get("Shop") != "north" {
		t.Errorf("request is %s %s?%s with %v on the leg, want the call", req.Method, req.Path, req.RawQuery(), req.Header)
	}
	if !reflect.DeepEqual(nativeOf(t, req.Body), map[string]any{"tag": "pen"}) {
		t.Errorf("request.body is %v on the leg, want that of the message", nativeOf(t, req.Body))
	}
	if err := m.SetBody(ctx, []byte(`{"tag": "cap"}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if whole, ok := out.Body.(interface{ Message() []byte }); !ok || string(whole.Message()) != "cap+x" {
		t.Errorf("the body of the attempt is %T, want the edited message whole", out.Body)
	}
	if _, m = attempt(2, phase.OnUpstreamRequest, nil); m != nil {
		if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
			t.Errorf("Body() = %q, %v of the next attempt, want the message of the request again", b, err)
		}
	}
	resp, _ := upstreamResponse(http.StatusOK, "hat")
	_, m = attempt(2, phase.OnUpstreamResponseBody, resp)
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"hat"}` {
		t.Errorf("Body() = %q, %v, want the text of the reply", b, err)
	}
	refused, _ := upstreamResponse(http.StatusNotFound, "")
	defer func() { _ = refused.Body.Close() }()
	if _, m = attempt(3, phase.OnUpstreamResponseBody, refused); !errors.Is(m.SetBody(ctx, []byte(`{}`)), filter.ErrNotAvailable) {
		t.Error("SetBody() of an error of the Upstream is no ErrNotAvailable")
	}
	_ = resp.Body.Close()

	m = policy(x, phase.OnRoute)
	if b, err := m.Body(ctx); err != nil || string(b) != `{"note":"x"}` || m.Path() != "/v1/tags/pen" {
		t.Errorf("a Policy of the Route reads %q, %v of %s, want the request of the client", b, err, m.Path())
	}
	if x.Exchange().Vars().Request.Method != http.MethodPut {
		t.Error("the leg changed the request of the client")
	}
	l.Release()
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}
}

// TestLegOfATranscodedCall: on a Route that makes HTTP requests of calls, the Policies
// of an Upstream see the request and the response as HTTP has them, and those of the
// Route the texts of the messages.
func TestLegOfATranscodedCall(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{RequestGate: true, StrictJSON: true})
	tr := &transcoding{sent: &snapshot.Sent{
		Method: http.MethodPatch, Path: "/v1/tags", RawQuery: "a=1", Header: jsonHeader(), Body: body.NewMade([]byte(`{"note":"x"}`), false),
	}}
	msg := message("pen+x", tags(false))
	msg.Transcoded = tr
	if err := x.GateMessage(ctx, msg); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	if x.Outbound().Transcoded == nil {
		t.Fatal("the legs do not learn of the transcoding")
	}
	l := x.Leg("tags", "")
	defer l.Release()
	out := legRequest(t, tr.sent)
	l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: 1, Request: out})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	m := l.Exchange().Message()
	if b, err := m.Body(ctx); err != nil || string(b) != `{"note":"x"}` {
		t.Errorf("Body() = %q, %v, want the body of the request", b, err)
	}
	if req := l.Exchange().Vars().Request; req.Method != http.MethodPatch || req.Path != "/v1/tags" || req.RawQuery() != "a=1" ||
		!reflect.DeepEqual(nativeOf(t, req.Body), map[string]any{"note": "x"}) {
		t.Errorf("request is %s %s?%s with %v on the leg", req.Method, req.Path, req.RawQuery(), nativeOf(t, req.Body))
	}
	if err := m.SetBody(ctx, []byte(`{"note":"y"}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if _, whole := out.Body.(interface{ Message() []byte }); whole || readAll(t, out.Body) != `{"note":"y"}` {
		t.Errorf("the body of the attempt is %T, want the bytes that the Policy wrote", out.Body)
	}
	resp, _ := upstreamResponse(http.StatusNotFound, `{"why":"gone"}`)
	resp.Header.Set("Content-Type", "application/problem+json")
	l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: 1, Request: out, Response: resp})
	l.Enter(legPolicy(), phase.OnUpstreamResponseBody, nil)
	m = l.Exchange().Message()
	wantFields(t, "with the response", m.Header(), map[string][]string{"Content-Type": {"application/problem+json"}})
	if b, err := m.Body(ctx); err != nil || string(b) != `{"why":"gone"}` {
		t.Errorf("Body() = %q, %v, want the body of the response", b, err)
	}
	if err := m.SetBody(ctx, []byte(`{}`)); err != nil {
		t.Errorf("SetBody() of an error response = %v, want that of an HTTP Upstream", err)
	}
	_ = resp.Body.Close()
	if b, err := policy(x, phase.OnRoute).Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
		t.Errorf("a Policy of the Route reads %q, %v, want the text of the message", b, err)
	}
}

// meteredForm is a Form that reports a conversion for which less is charged than what it
// writes to has room for.
type meteredForm struct {
	tagForm
	tb   testing.TB
	used func() int64
}

func (f *meteredForm) WriteText(to *jsonval.Buffer, message []byte, limit int64) error {
	return f.metered(to, func() error { return f.tagForm.WriteText(to, message, limit) })
}

func (f *meteredForm) WriteMessage(to *jsonval.Buffer, was, text []byte, limit int64) error {
	return f.metered(to, func() error { return f.tagForm.WriteMessage(to, was, text, limit) })
}

// metered runs write, which writes to to.
func (f *meteredForm) metered(to *jsonval.Buffer, write func() error) error {
	before := f.used() - int64(cap(to.Bytes()))
	err := write()
	if used := f.used() - before; used < int64(cap(to.Bytes())) {
		f.tb.Errorf("%d bytes are charged for a text with room for %d", used, cap(to.Bytes()))
	}
	return err
}

// TestConversionsAreChargedFirst: the memory of a message and of its text comes out of
// the buffer budget before a conversion takes it, and a budget without room for that
// refuses it.
func TestConversionsAreChargedFirst(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("x", 40<<10)
	f := newFixtureBudget(t, 1<<20)
	form := func(code string) *meteredForm {
		return &meteredForm{tagForm: tagForm{code: code}, tb: t, used: f.bud.Used}
	}
	x := f.call(snapshot.BodyNeeds{RequestGate: true, ResponseGate: true})
	x.limits.MaxRequestBodyBytes = 1 << 20
	msg := message(`{"tag":"`+long+`"}`, snapshot.Forms{Request: form("RZ-RT-029"), Reply: form("RZ-UP-004"), Text: true})
	if err := x.GateMessage(ctx, msg); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	m := policy(x, phase.OnRequestBody)
	if b, err := m.Body(ctx); err != nil || len(b) != len(long)+len(`{"tag":""}`) {
		t.Errorf("Body() = %d bytes, %v", len(b), err)
	}
	if err := m.SetBody(ctx, []byte(`{"tag":"`+long+`y"}`)); err != nil {
		t.Errorf("SetBody() = %v", err)
	}
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}

	// The message has room, and its text does not.
	f = newFixtureBudget(t, 2*body.Increment)
	reply := form("RZ-UP-004")
	x = f.call(snapshot.BodyNeeds{RequestGate: true})
	x.limits.MaxRequestBodyBytes = 1 << 20
	if err := x.GateMessage(ctx, message(long, snapshot.Forms{Request: reply})); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	held := f.bud.Used()
	if _, err := policy(x, phase.OnRequestBody).Body(ctx); !errors.Is(err, filter.ErrBudget) || f.bud.Used() != held {
		t.Errorf("Body() = %v with %d bytes more charged, want filter.ErrBudget with none", err, f.bud.Used()-held)
	}
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}
}

// Transcode implements snapshot.Transcoder.
func (tr *transcoding) Transcode(_ context.Context, o *snapshot.Outbound) error {
	o.Transcoded = tr
	return nil
}

// TestUnreadBody: a body is whole for a Decoder or a signature that needs no value of
// it, and that of a call, and of a request that becomes one, on every Route. Where no CEL
// field and no Policy reads it, expressions that read something else have it neither
// converted nor decoded, on the request and on its legs, and nothing beside it is charged
// (docs/architecture/02-configuration-model.md "Body buffering and limits",
// docs/architecture/07-multi-protocol.md "Policies on calls").
func TestUnreadBody(t *testing.T) {
	ctx := context.Background()
	plain := func(f *fixture, needs snapshot.BodyNeeds) *Request {
		x := f.routed(serverRequest(http.MethodPost, "/", `{"tag":"pen"}`, jsonHeader()), testRoute("tags", needs))
		if err := x.PrepareBody(ctx); err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, tc := range []struct {
		name    string
		request func(f *fixture, needs snapshot.BodyNeeds) (*Request, snapshot.Form)
	}{
		{"a gated body", func(f *fixture, needs snapshot.BodyNeeds) (*Request, snapshot.Form) {
			return plain(f, needs), nil
		}},
		{"a body that the Decoder of the Route holds to strict JSON", func(f *fixture, needs snapshot.BodyNeeds) (*Request, snapshot.Form) {
			needs.StrictJSON, needs.DecodedJSON = false, needs.StrictJSON
			return plain(f, needs), nil
		}},
		{"a call", func(f *fixture, needs snapshot.BodyNeeds) (*Request, snapshot.Form) {
			x, forms := f.call(needs), tags(false)
			if err := x.GateMessage(ctx, message("pen", forms)); err != nil {
				t.Fatal(err)
			}
			return x, forms.Request
		}},
		{"a request that becomes a call", func(f *fixture, needs snapshot.BodyNeeds) (*Request, snapshot.Form) {
			forms := tags(false)
			tr := &transcoding{sent: &snapshot.Sent{
				Method: http.MethodPost, Path: "/shop.Tags/Get", Header: jsonHeader(), Body: body.NewMade([]byte("pen"), true), Unary: true, Forms: forms,
			}}
			rt := testRoute("tags", needs)
			rt.Transcoder = tr
			x := f.routed(serverRequest(http.MethodPut, "/v1/tags/pen", `{"tag":"pen"}`, jsonHeader()), rt)
			if err := x.PrepareBody(ctx); err != nil {
				t.Fatal(err)
			}
			if err := tr.Transcode(ctx, x.Outbound()); err != nil {
				t.Fatal(err)
			}
			return x, forms.Request
		}},
	} {
		for _, read := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s read %t", tc.name, read), func(t *testing.T) {
				f := newFixture(t)
				x, form := tc.request(f, snapshot.BodyNeeds{RequestGate: true, StrictJSON: read})
				defer f.pool.Put(x)
				held := f.bud.Used()
				x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
				onRequest := x.Exchange().Vars().Request
				l := x.Leg("tags", "")
				defer l.Release()
				l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: 1, Request: outRequest(t, x, "")})
				l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
				onLeg := l.Exchange().Vars().Request
				if read {
					for _, r := range []*expr.Request{onRequest, onLeg} {
						if got := nativeOf(t, r.Body); !reflect.DeepEqual(got, map[string]any{"tag": "pen"}) {
							t.Errorf("request.body is %v, want that of the message", got)
						}
					}
					return
				}
				texts := int64(0)
				if form != nil {
					texts = made(form)
				}
				if onRequest.Body != nil || onLeg.Body != nil || f.dec.n.Load() != 0 || texts != 0 || f.bud.Used() != held {
					t.Errorf("a body that nothing reads is %v and %v after %d texts and %d decodings, with %d bytes charged beside it",
						onRequest.Body, onLeg.Body, texts, f.dec.n.Load(), f.bud.Used()-held)
				}
				if b, err := l.Exchange().Message().Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
					t.Errorf("Body() = %q, %v, want the text for a Policy that asks for it", b, err)
				}
			})
		}
	}
}
