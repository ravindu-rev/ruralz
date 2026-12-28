// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// tagForm is the Form of messages that are a tag, whose text is {"tag":"<tag>"}.
// What stands behind a + in a message has no place in the text, so an edit keeps it.
// A message that starts with ! and a text without a tag do not convert, which has the
// code. It counts the texts it made.
type tagForm struct {
	code  string
	texts atomic.Int64
}

// tagText is the text of a message.
type tagText struct {
	Tag *string `json:"tag"`
}

func (f *tagForm) WriteText(to *jsonval.Buffer, message []byte, limit int64) error {
	f.texts.Add(1)
	tag, _, _ := bytes.Cut(message, []byte("+"))
	if bytes.HasPrefix(tag, []byte("!")) {
		return errcode.Errorf(f.code, "it starts with !")
	}
	text := "{}"
	if len(tag) > 0 {
		text = fmt.Sprintf(`{"tag":%q}`, tag)
	}
	if int64(len(text)) > limit {
		return errcode.Wrap(f.code, fmt.Errorf("the text: %w", filter.ErrTooLarge))
	}
	to.AppendText(text)
	return to.Err()
}

func (f *tagForm) WriteMessage(to *jsonval.Buffer, was, text []byte, limit int64) error {
	var t tagText
	if err := json.Unmarshal(text, &t); err != nil || t.Tag == nil {
		return errcode.Errorf(f.code, "no tag")
	}
	message := *t.Tag
	if _, rest, ok := bytes.Cut(was, []byte("+")); ok {
		message += "+" + string(rest)
	}
	if int64(len(message)) > limit {
		return errcode.Wrap(f.code, fmt.Errorf("the message: %w", filter.ErrTooLarge))
	}
	to.AppendText(message)
	return to.Err()
}

// tags returns the forms of a call whose messages are tags, for a client that gets
// the text of the reply when text is set.
func tags(text bool) snapshot.Forms {
	return snapshot.Forms{Request: &tagForm{code: "RZ-RT-029"}, Reply: &tagForm{code: "RZ-UP-004"}, Text: text}
}

// made returns how many texts f made.
func made(f snapshot.Form) int64 { return f.(*tagForm).texts.Load() }

// call returns a routed Request of a unary call that needs says how to treat, whose
// message is still to be read.
func (f *fixture) call(needs snapshot.BodyNeeds) *Request {
	r := serverRequest(http.MethodPost, "/shop.Tags/Get", "framed", http.Header{
		"Content-Type": {"application/grpc+proto"}, "Content-Encoding": {"identity"}, "Shop": {"north"},
	})
	return f.routed(r, testRoute("tags", needs))
}

// message returns the message of a call with the body b.
func message(b string, f snapshot.Forms) *snapshot.Message {
	return &snapshot.Message{Forms: f, Body: strings.NewReader(b), Length: -1}
}

// policy enters a Policy in ph and returns the message it sees.
func policy(x *Request, ph phase.Phase) filter.Message {
	x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), ph, nil)
	return x.Exchange().Message()
}

// upstreams returns what a leg reads of the request body.
func upstreams(tb testing.TB, x *Request) string {
	tb.Helper()
	rd, err := x.RequestBody().Open()
	if err != nil {
		tb.Fatalf("Open() = %v", err)
	}
	return readAll(tb, rd)
}

// wantFields reports where the fields of h are not those of want; nil is a field that
// h must not have.
func wantFields(tb testing.TB, what string, h http.Header, want map[string][]string) {
	tb.Helper()
	for k, v := range want {
		if !reflect.DeepEqual(h[k], v) {
			tb.Errorf("%s: %s is %q, want %q", what, k, h[k], v)
		}
	}
}

// TestGateMessage: the message of a unary call is read whole and forwarded byte for
// byte, while Policies and CEL read its text, made once and when the first of them
// asks, under the fields of a JSON body. The records of the request have the client's
// own fields again.
func TestGateMessage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{RequestGate: true})
	forms := tags(false)
	if err := x.GateMessage(ctx, message("pen+x", forms)); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	if n := made(forms.Request); n != 0 {
		t.Errorf("%d texts were made before anybody read the message", n)
	}
	wantFields(t, "for Policies", x.hdr, map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": nil, "Content-Length": nil, "Shop": {"north"}})
	m := policy(x, phase.OnRequestBody)
	for range 2 {
		if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
			t.Errorf("Body() = %q, %v, want the text", b, err)
		}
	}
	if v, err := m.Decoded(ctx); err != nil || !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "pen"}) {
		t.Errorf("Decoded() = %v, %v, want that of the text", nativeOf(t, v), err)
	}
	if v := x.Exchange().Vars().Request.Body; !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "pen"}) {
		t.Errorf("request.body is %v, want that of the text", nativeOf(t, v))
	}
	if n := made(forms.Request); n != 1 {
		t.Errorf("%d texts were made, want one for every reader", n)
	}
	if got := upstreams(t, x); got != "pen+x" || x.RequestBody().ContentLength() != 5 {
		t.Errorf("the Upstream gets %q, want the message", got)
	}
	x.Uncover()
	x.Uncover()
	wantFields(t, "in the records", x.hdr, map[string][]string{"Content-Type": {"application/grpc+proto"}, "Content-Encoding": {"identity"}, "Content-Length": nil})
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}
}

// TestGateMessageForms: which body the Upstream and the Policies get, and why a call is
// refused, by what the client sends and what the Route reads.
func TestGateMessageForms(t *testing.T) {
	limit := testLimits().MaxRequestBodyBytes
	gate, strict := snapshot.BodyNeeds{RequestGate: true}, snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}
	long := strings.Repeat("x", int(limit))
	broken := errors.New("the client left")
	for _, tc := range []struct {
		name  string
		needs snapshot.BodyNeeds
		forms snapshot.Forms
		sent  string
		// failing ends the message with broken.
		failing bool
		// up is what the Upstream gets, and shown what a Policy reads; none of
		// which there is with an error.
		up, shown string
		err       error
		code      string
	}{
		{name: "nobody reads it", forms: tags(false), sent: "pen", up: "pen"},
		{name: "nobody reads what is no message", forms: tags(false), sent: "!", up: "!"},
		{name: "no form", needs: gate, sent: "pen", up: "pen", shown: "pen"},
		{name: "an empty message", needs: strict, forms: tags(false), shown: "{}"},
		{name: "a Policy reads what is no message", needs: strict, forms: tags(false), sent: "!", code: "RZ-RT-029"},
		{name: "a client's text", needs: strict, forms: tags(true), sent: `{ "tag": "pen" }`, up: "pen", shown: `{"tag":"pen"}`},
		{name: "a client's text that nobody reads", forms: tags(true), sent: `{ "tag": "pen" }`, up: "pen"},
		{name: "a client's text that does not fit", forms: tags(true), sent: `{"cap": 1}`, code: "RZ-RT-029"},
		{name: "a message at the limit", forms: tags(false), sent: long, up: long},
		{name: "a message over the limit", forms: tags(false), sent: long + "x", err: filter.ErrTooLarge, code: "RZ-RT-003"},
		{name: "a client's text over the limit", forms: tags(true), sent: `{"tag":"` + long + `"}`, err: filter.ErrTooLarge, code: "RZ-RT-003"},
		{name: "a client that leaves", forms: tags(false), sent: "pe", failing: true, err: broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			x := f.call(tc.needs)
			defer f.pool.Put(x)
			m := message(tc.sent, tc.forms)
			if tc.failing {
				m.Body = &failingBody{b: m.Body, err: broken}
			}
			err := x.GateMessage(ctx, m)
			if tc.err != nil || tc.code != "" {
				got := code(err)
				if got == "" {
					got = body.Code(err, body.SideRequest)
				}
				if err == nil || tc.err != nil && !errors.Is(err, tc.err) || got != tc.code {
					t.Fatalf("GateMessage() = %v with the code %q, want %v with %q", err, got, tc.err, tc.code)
				}
				if _, err := policy(x, phase.OnRequestBody).Body(ctx); !errors.Is(err, filter.ErrNotAvailable) {
					t.Errorf("Body() = %v, want ErrNotAvailable of a refused call", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("GateMessage() = %v", err)
			}
			if got := upstreams(t, x); got != tc.up {
				t.Errorf("the Upstream gets %q, want %q", got, tc.up)
			}
			covered := tc.needs.RequestGate && tc.forms.Request != nil
			if ct := x.hdr.Get("Content-Type"); (ct == "application/json") != covered {
				t.Errorf("Content-Type is %q, want that of JSON: %t", ct, covered)
			}
			if !tc.needs.RequestGate {
				return
			}
			if b, err := policy(x, phase.OnRequestBody).Body(ctx); err != nil || string(b) != tc.shown {
				t.Errorf("Body() = %q, %v, want %q", b, err, tc.shown)
			}
		})
	}
	t.Run("no room", func(t *testing.T) {
		f := newFixtureBudget(t, 0)
		x := f.call(snapshot.BodyNeeds{})
		defer f.pool.Put(x)
		if err := x.GateMessage(context.Background(), message("pen", tags(false))); !errors.Is(err, filter.ErrBudget) {
			t.Errorf("GateMessage() = %v, want ErrBudget", err)
		}
	})
}

// TestMessageSetBody: what a Policy writes is the text of a message, which is made at
// once and keeps what the text had no place for. A text that is that of no message is an
// error without the RZ code of a refused request, since the Policy's failureMode
// decides, and leaves the message as it was.
func TestMessageSetBody(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{RequestGate: true})
	forms := tags(false)
	if err := x.GateMessage(ctx, message("pen+x", forms)); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	m := policy(x, phase.OnRequestBody)
	if _, err := m.Decoded(ctx); err != nil {
		t.Fatalf("Decoded() = %v", err)
	}
	if err := m.SetBody(ctx, []byte(`{"tag": "cap"}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	wantFields(t, "after an edit", x.hdr, map[string][]string{"Content-Type": {"application/json"}, "Content-Length": {"14"}})
	for _, tc := range []struct {
		name, text string
		err        error
	}{
		{"no JSON", "cap", nil},
		{"no text of a message", `{"cap": 1}`, nil},
		{"a message over the limit", `{"tag":"` + strings.Repeat("x", int(testLimits().MaxRequestBodyBytes)) + `"}`, filter.ErrTooLarge},
	} {
		err := m.SetBody(ctx, []byte(tc.text))
		if err == nil || tc.err != nil && !errors.Is(err, tc.err) || code(err) != "" {
			t.Errorf("%s: SetBody() = %v, want an error without an RZ code", tc.name, err)
		}
	}
	if v, err := m.Decoded(ctx); err != nil || !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "cap"}) {
		t.Errorf("Decoded() = %v, %v, want that of the first edit", nativeOf(t, v), err)
	}
	if got := upstreams(t, x); got != "cap+x" {
		t.Errorf("the Upstream gets %q, want the edited message", got)
	}
	x.FixBody()
	l := x.Leg("tags", "")
	l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: 1, Request: outRequest(t, x, "")})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	if err := l.Exchange().Message().SetBody(ctx, []byte(`{"tag":"hat"}`)); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("SetBody() on the leg of a stream = %v, want ErrNotAvailable", err)
	}
	l.Release()
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}
}

// reply makes b the reply of the Upstream to the call x, with the status.
func reply(x *Request, status int, b string) {
	x.SetResponse(&snapshot.UpstreamResponse{
		Status: status, Header: http.Header{"Content-Type": {"application/grpc+proto"}, "Shop": {"south"}},
		Body: io.NopCloser(strings.NewReader(b)), Upstream: "tags", Attempts: 1,
	})
}

// TestReplyForms: onResponse Policies and CEL read the text of a reply and write one,
// and the client gets the message, or the text when it speaks JSON.
func TestReplyForms(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		text bool
		// set is what a Policy writes, "" for nothing.
		set  string
		want string
	}{
		{"the message", false, "", "pen+x"},
		{"the text", true, "", `{"tag":"pen"}`},
		{"an edited message", false, `{"tag": "cap"}`, "cap+x"},
		{"an edited text", true, `{"tag": "cap"}`, `{"tag":"cap"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			x := f.call(snapshot.BodyNeeds{ResponseGate: true, ResponseJSON: true})
			x.SetForms(tags(tc.text))
			reply(x, http.StatusOK, "pen+x")
			if err := x.GateResponse(ctx); err != nil {
				t.Fatalf("GateResponse() = %v", err)
			}
			m := policy(x, phase.OnResponse)
			wantFields(t, "for Policies", m.Header(), map[string][]string{"Content-Type": {"application/json"}, "Shop": {"south"}})
			if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
				t.Errorf("Body() = %q, %v, want the text", b, err)
			}
			if v := x.Exchange().Vars().Response.Body; !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "pen"}) {
				t.Errorf("response.body is %v, want that of the text", nativeOf(t, v))
			}
			if tc.set != "" {
				if err := m.SetBody(ctx, []byte(tc.set)); err != nil {
					t.Fatalf("SetBody() = %v", err)
				}
				if err := m.SetBody(ctx, []byte(`{"cap":1}`)); err == nil || code(err) != "" {
					t.Errorf("SetBody() = %v of what is no text of a message, want an error without an RZ code", err)
				}
			}
			if err := x.ReadyReply(); err != nil {
				t.Fatalf("ReadyReply() = %v", err)
			}
			if r := x.Reply(); string(r.Body) != tc.want || !r.Buffered || r.Generated {
				t.Errorf("Reply() = %+v with %q, want %q", r, r.Body, tc.want)
			}
			f.pool.Put(x)
			if used := f.bud.Used(); used != 0 {
				t.Errorf("the budget holds %d bytes after Put, want none", used)
			}
		})
	}
}

// TestReplyWithoutText: a reply whose text cannot be made is refused for a client that
// gets the text, as the Upstream's fault, and passes for any other unless a Policy asks
// for it.
func TestReplyWithoutText(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("x", int(testLimits().MaxResponseBodyBytes))
	for _, tc := range []struct {
		name string
		text bool
		sent string
		code string
		err  error
	}{
		{"no message, for its client", true, "!", "RZ-UP-004", nil},
		{"no message, for any other", false, "!", "", nil},
		{"a text over the limit, for its client", true, long, "RZ-UP-010", filter.ErrTooLarge},
		{"a text over the limit, for any other", false, long, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			x := f.call(snapshot.BodyNeeds{})
			defer f.pool.Put(x)
			x.SetForms(tags(tc.text))
			reply(x, http.StatusOK, tc.sent)
			err := x.GateResponse(ctx)
			got := code(err)
			if got == "" && err != nil {
				got = body.Code(err, body.SideResponse)
			}
			if got != tc.code || tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("GateResponse() = %v with the code %q, want %q", err, got, tc.code)
			}
			if err != nil {
				if again := x.GateResponse(ctx); !errors.Is(again, err) {
					t.Errorf("a second GateResponse() = %v, want the first error", again)
				}
				return
			}
			if r := x.Reply(); string(r.Body) != tc.sent {
				t.Errorf("Reply() has %q, want the message", r.Body)
			}
			if _, err := policy(x, phase.OnResponse).Body(ctx); (err != nil) != (tc.sent == "!") || code(err) != "" {
				t.Errorf("Body() = %v, want an error without an RZ code for what is no message", err)
			}
		})
	}
}

// TestReplyWithoutMessage: an error of the Upstream has no message and no body to set,
// and the body of a response that a Policy or the Node made is no message: it goes out
// as it is, also to a client that gets texts.
func TestReplyWithoutMessage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{ResponseGate: true})
	defer f.pool.Put(x)
	forms := tags(true)
	x.SetForms(forms)
	reply(x, http.StatusNotFound, "")
	if err := x.GateResponse(ctx); err != nil {
		t.Fatalf("GateResponse() = %v", err)
	}
	m := policy(x, phase.OnResponse)
	wantFields(t, "of an error", m.Header(), map[string][]string{"Content-Type": {"application/grpc+proto"}})
	if b, err := m.Body(ctx); err != nil || len(b) != 0 {
		t.Errorf("Body() = %q, %v, want none", b, err)
	}
	if err := m.SetBody(ctx, []byte(`{"tag":"cap"}`)); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("SetBody() of an error = %v, want ErrNotAvailable", err)
	}

	x.SetGenerated(&filter.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("!")})
	m = policy(x, phase.OnResponse)
	if b, err := m.Body(ctx); err != nil || string(b) != "!" {
		t.Errorf("Body() = %q, %v, want what the Policy made", b, err)
	}
	if err := m.SetBody(ctx, []byte("!!")); err != nil {
		t.Errorf("SetBody() = %v", err)
	}
	if err := x.ReadyReply(); err != nil {
		t.Errorf("ReadyReply() = %v", err)
	}
	if r := x.Reply(); string(r.Body) != "!!" || !r.Generated {
		t.Errorf("Reply() = %+v with %q, want what the Policy made", r, r.Body)
	}
	if n := made(forms.Reply); n != 0 {
		t.Errorf("%d texts were made of what is no message", n)
	}
}

// TestCachedReply: the Response Cache keeps the message, so a hit has a text for the
// Policies and for its client like the reply that was stored.
func TestCachedReply(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{ResponseGate: true, ResponseTee: true})
	defer f.pool.Put(x)
	x.SetForms(tags(true))
	reply(x, http.StatusOK, "pen")
	if err := x.GateResponse(ctx); err != nil {
		t.Fatalf("GateResponse() = %v", err)
	}
	policy(x, phase.OnResponse)
	tee := x.Exchange().TeeResponse(1 << 10)
	if b, whole := tee.Result(); !whole || string(b) != "pen" {
		t.Errorf("the cache got %q, %t, want the message", b, whole)
	}

	x.SetGenerated(&filter.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/grpc+proto"}}, Body: []byte("pen"), Cached: true})
	m := policy(x, phase.OnResponse)
	wantFields(t, "of a hit", m.Header(), map[string][]string{"Content-Type": {"application/json"}})
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
		t.Errorf("Body() = %q, %v, want the text", b, err)
	}
	if err := x.ReadyReply(); err != nil {
		t.Fatalf("ReadyReply() = %v", err)
	}
	if r := x.Reply(); string(r.Body) != `{"tag":"pen"}` || !r.Cached {
		t.Errorf("Reply() = %+v with %q, want the text of the stored message", r, r.Body)
	}
}

// TestLegForms: Upstream-scope Policies read and write the texts of both messages as
// well. The message that one writes is that of its attempt alone, is handed over whole
// and signed with its prefix, and the reply that one writes is the client's.
func TestLegForms(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.call(snapshot.BodyNeeds{RequestGate: true, StrictJSON: true, ResponseJSON: true})
	forms := tags(false)
	if err := x.GateMessage(ctx, message("pen+x", forms)); err != nil {
		t.Fatalf("GateMessage() = %v", err)
	}
	l := x.Leg("tags", "")
	attempt := func(n int, ph phase.Phase, resp *http.Response) (*http.Request, filter.Message) {
		out := outRequest(t, x, "")
		l.SetLeg(&filter.Leg{Upstream: "tags", Attempt: n, Request: out, Response: resp})
		l.Enter(legPolicy(), ph, nil)
		return out, l.Exchange().Message()
	}
	out, m := attempt(1, phase.OnUpstreamRequest, nil)
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
		t.Errorf("Body() = %q, %v, want the text", b, err)
	}
	if err := m.SetBody(ctx, []byte(`{"tag": "cap"}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if whole, ok := out.Body.(interface{ Message() []byte }); !ok || string(whole.Message()) != "cap+x" || out.ContentLength != 5 {
		t.Errorf("the body of the attempt is %T of %d bytes, want the edited message whole", out.Body, out.ContentLength)
	}
	if signed, err := out.GetBody(); err != nil || readAll(t, signed) != "\x00\x00\x00\x00\x05cap+x" {
		t.Errorf("GetBody() = %v, want the message behind its prefix", err)
	}
	if v := l.Exchange().Vars().Request.Body; !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "cap"}) {
		t.Errorf("request.body is %v on the leg, want that of the edit", nativeOf(t, v))
	}
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"cap"}` {
		t.Errorf("Body() = %q, %v, want the text of the edit", b, err)
	}
	if err := m.SetBody(ctx, []byte("cap")); err == nil || code(err) != "" {
		t.Errorf("SetBody() = %v of what is no text, want an error without an RZ code", err)
	}
	if _, m = attempt(2, phase.OnUpstreamRequest, nil); m != nil {
		if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"pen"}` {
			t.Errorf("Body() = %q, %v of the next attempt, want the client's message again", b, err)
		}
	}
	if n := made(forms.Request); n != 2 {
		t.Errorf("%d texts were made, want one of each message", n)
	}

	resp, _ := upstreamResponse(http.StatusOK, "hat+y")
	resp.Header.Set("Content-Type", "application/grpc+proto")
	_, m = attempt(2, phase.OnUpstreamResponseHeaders, resp)
	wantFields(t, "with the header section", m.Header(), map[string][]string{"Content-Type": {"application/grpc+proto"}})
	_, m = attempt(2, phase.OnUpstreamResponseBody, resp)
	wantFields(t, "with the reply", m.Header(), map[string][]string{"Content-Type": {"application/json"}})
	if b, err := m.Body(ctx); err != nil || string(b) != `{"tag":"hat"}` {
		t.Errorf("Body() = %q, %v, want the text of the reply", b, err)
	}
	if v := l.Exchange().Vars().Response.Body; !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "hat"}) {
		t.Errorf("response.body is %v, want that of the text", nativeOf(t, v))
	}
	if err := m.SetBody(ctx, []byte(`{"tag":"tie"}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if v, err := m.Decoded(ctx); err != nil || !reflect.DeepEqual(nativeOf(t, v), map[string]any{"tag": "tie"}) {
		t.Errorf("Decoded() = %v, %v, want that of the edit", nativeOf(t, v), err)
	}
	if got := readAll(t, resp.Body); got != "tie+y" || resp.ContentLength != 5 {
		t.Errorf("the reply is %q of %d bytes, want the edited message", got, resp.ContentLength)
	}
	_ = resp.Body.Close()

	refused, _ := upstreamResponse(http.StatusNotFound, "")
	defer func() { _ = refused.Body.Close() }()
	if _, m = attempt(3, phase.OnUpstreamResponseBody, refused); !errors.Is(m.SetBody(ctx, []byte(`{"tag":"tie"}`)), filter.ErrNotAvailable) {
		t.Error("SetBody() of an error of the Upstream is no ErrNotAvailable")
	}
	l.Release()
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("the budget holds %d bytes after Put, want none", used)
	}
}
