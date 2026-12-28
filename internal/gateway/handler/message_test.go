// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// quoted is the Form of messages whose text is a JSON string of them. One that starts
// with ! has no text.
type quoted struct{ code string }

func (q quoted) WriteText(to *jsonval.Buffer, message []byte, _ int64) error {
	if bytes.HasPrefix(message, []byte("!")) {
		return explained{errcode.Errorf(q.code, "a message without a text"), "it starts with !"}
	}
	to.AppendText(strconv.Quote(string(message)))
	return to.Err()
}

func (q quoted) WriteMessage(to *jsonval.Buffer, _, text []byte, _ int64) error {
	s, err := strconv.Unquote(string(text))
	if err != nil {
		return explained{errcode.Errorf(q.code, "a text without a message"), "it is no string"}
	}
	to.AppendText(s)
	return to.Err()
}

// explained is an error that says detail to the client.
type explained struct {
	error
	detail string
}

func (e explained) Detail() string { return e.detail }
func (e explained) Unwrap() error  { return e.error }

// quotes returns the forms of a call of quoted messages, whose client speaks JSON when
// text is set.
func quotes(text bool) snapshot.Forms {
	return snapshot.Forms{Request: quoted{"RZ-RT-029"}, Reply: quoted{"RZ-UP-004"}, Text: text}
}

// unary returns a Server of unary calls: it gates the message that comes from in,
// passes it to upstream, whose reply it answers with, and notes what it had in got.
func unary(t *testing.T, got *unaryCall, f snapshot.Forms, in func() io.Reader, upstream func(sent string) *snapshot.UpstreamResponse) handlertest.ServerFunc {
	return func(ctx context.Context, c snapshot.Call) {
		gen, live := c.GateMessage(ctx, &snapshot.Message{Forms: f, Body: in(), Length: -1})
		if got.live = live; !live {
			if gen != nil {
				t.Errorf("GateMessage = %+v of a client that left, want nothing", gen)
			}
			return
		}
		if gen == nil {
			gen = c.Phase(ctx, phase.OnRequestBody)
		}
		if gen != nil {
			got.reply = c.Refuse(ctx, gen)
			c.Answer(ctx)
			return
		}
		got.sent = string(c.Outbound().Body.Buffered())
		got.reply, _ = c.Respond(ctx, upstream(got.sent))
		c.Answer(ctx)
	}
}

// unaryCall is what a Server of unary had.
type unaryCall struct {
	sent  string
	live  bool
	reply snapshot.Reply
}

// echoed is an Upstream that replies with the message it gets.
func echoed(sent string) *snapshot.UpstreamResponse { return textResp(http.StatusOK, sent) }

// louder is a Policy that turns the text of the message in ph into upper case.
func louder(ph phase.Phase) *snapshot.Policy {
	return handlertest.Policy("louder", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		b, err := x.Message().Body(ctx)
		if err == nil {
			err = x.Message().SetBody(ctx, bytes.ToUpper(b))
		}
		if err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	}), ph)
}

// TestCallGateMessage: the one message of a unary call is read whole, Policies work on
// its text and the Upstream gets the message. What the client sent is in the header
// section again once the call is over.
func TestCallGateMessage(t *testing.T) {
	for _, tt := range []struct {
		name  string
		text  bool
		in    string
		reply string
	}{
		{"a message", false, "pen", "PEN"},
		{"a text", true, `"pen"`, `"PEN"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var got unaryCall
			rt := callRoute(unary(t, &got, quotes(tt.text), func() io.Reader { return strings.NewReader(tt.in) }, echoed), louder(phase.OnRequestBody))
			rt.Body = snapshot.BodyNeeds{RequestGate: true}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			r := speakers()[0].call(t.Context())
			res := k.do(r)
			if res.Code != http.StatusOK || got.sent != "PEN" || !got.reply.Buffered || string(got.reply.Body) != tt.reply {
				t.Errorf("status %d, the Upstream got %q and the client %+v, want PEN and %q", res.Code, got.sent, got.reply, tt.reply)
			}
			if ct := r.Header.Get("Content-Type"); ct != "application/grpc" {
				t.Errorf("the records have the content type %q, want the client's", ct)
			}
			if k.budget.Used() != 0 {
				t.Errorf("%d bytes are held after the call", k.budget.Used())
			}
		})
	}
}

// TestCallGateMessageRefused: a message that cannot be had is refused with the code of
// why, and with what its form says for the client. The time of the request may end while
// the client is still sending; one that only stops sending gets no answer.
func TestCallGateMessageRefused(t *testing.T) {
	broken := func(k *kit, before func(k *kit)) io.Reader {
		return io.MultiReader(strings.NewReader("pe"), readerFunc(func([]byte) (int, error) {
			before(k)
			return 0, errors.New("reset")
		}))
	}
	for _, tt := range []struct {
		name   string
		in     func(k *kit) io.Reader
		text   bool
		limit  int64
		spend  bool
		status int
		code   string
		detail string
	}{
		{name: "it is none of the method", in: func(*kit) io.Reader { return strings.NewReader("!") }, status: 400, code: "RZ-RT-029", detail: "it starts with !"},
		{name: "a text that is none of the method", in: func(*kit) io.Reader { return strings.NewReader("pen") }, text: true, status: 400, code: "RZ-RT-029", detail: "it is no string"},
		{name: "it is too large", in: func(*kit) io.Reader { return strings.NewReader("pencil") }, limit: 5, status: 413, code: codeBodyTooLarge},
		{name: "there is no room", in: func(*kit) io.Reader { return strings.NewReader("pen") }, spend: true, status: 503, code: codeBudget},
		{name: "the client leaves", in: func(k *kit) io.Reader { return broken(k, func(*kit) {}) }},
		{name: "the Route's time is over", in: func(k *kit) io.Reader {
			return broken(k, func(k *kit) { k.clk.Advance(handlertest.DefaultTimeout) })
		}, status: 504, code: codeRouteTimeout},
		{name: "the request is ended", in: func(k *kit) io.Reader { return broken(k, func(k *kit) { k.ended(k.t.Context()) }) }, status: 503, code: codeDrain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			var got unaryCall
			rt := callRoute(unary(t, &got, quotes(tt.text), func() io.Reader { return tt.in(k) }, func(string) *snapshot.UpstreamResponse {
				t.Error("the call reached the Upstream")
				return echoed("")
			}), louder(phase.OnRequestBody))
			rt.Body = snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}
			k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxRequestBodyBytes: tt.limit}, Routes: []handlertest.Route{rt}})
			if tt.spend {
				var spent body.Account
				spent.Bind(k.budget, body.Gate, 0)
				defer spent.ReleaseAll()
				for spent.Reserve(body.Increment) == nil { //nolint:revive // the loop spends what gates may take
				}
			}
			res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
			if tt.code == "" {
				if got.live || !res.aborted || res.Body.Len() != 0 {
					t.Errorf("live %t, aborted %t with %q, want an abort that writes nothing", got.live, res.aborted, res.Body.String())
				}
				return
			}
			if doc := wantProblem(t, res, tt.status, tt.code); doc.Detail != tt.detail || got.reply.Detail != tt.detail {
				t.Errorf("the detail is %q, and %q for the Server, want %q", doc.Detail, got.reply.Detail, tt.detail)
			}
		})
	}
}

// readerFunc is a function as an io.Reader.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestCallUnary: the reply of a unary call is read whole, whether a Policy wants it or
// not, and a client that speaks JSON gets its text. One that has none, before the
// response Phases or after them, is the Upstream's fault.
func TestCallUnary(t *testing.T) {
	spoil := func(b string) *snapshot.Policy {
		return handlertest.Policy("spoil", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			if !x.Message().Generated() {
				_ = x.Message().SetBody(ctx, []byte(b))
			}
			return filter.Next()
		}), phase.OnResponse)
	}
	for _, tt := range []struct {
		name   string
		text   bool
		reply  string
		policy *snapshot.Policy
		want   snapshot.Reply
	}{
		{"a message", false, "pen", nil, snapshot.Reply{Status: 200, Buffered: true, Body: []byte("pen")}},
		{"a message without a text", false, "!", nil, snapshot.Reply{Status: 200, Buffered: true, Body: []byte("!")}},
		{"a text", true, "pen", nil, snapshot.Reply{Status: 200, Buffered: true, Body: []byte(`"pen"`)}},
		{"an edited text", true, "pen", louder(phase.OnResponse), snapshot.Reply{Status: 200, Buffered: true, Body: []byte(`"PEN"`)}},
		{"no text for its client", true, "!", nil, snapshot.Reply{Status: 502, Generated: true, Code: codeUpstreamReset, Detail: "it starts with !"}},
		{"no text any more", true, "pen", spoil(`"!"`), snapshot.Reply{Status: 502, Generated: true, Code: codeUpstreamReset, Detail: "it starts with !"}},
		{"a reply over its limit", false, "pencil", nil, snapshot.Reply{Status: 502, Generated: true, Code: "RZ-UP-010"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			up := newTracked(tt.reply)
			var ps []*snapshot.Policy
			if tt.policy != nil {
				ps = append(ps, tt.policy)
			}
			rt := callRoute(func(ctx context.Context, c snapshot.Call) {
				c.Unary(quotes(tt.text))
				r, live := c.Respond(ctx, &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: up})
				if !live || r.Status != tt.want.Status || r.Generated != tt.want.Generated || r.Buffered != tt.want.Buffered || r.Code != tt.want.Code || r.Detail != tt.want.Detail || !bytes.Equal(r.Body, tt.want.Body) {
					t.Errorf("Respond = %+v with %q, %t, want %+v with %q", r, r.Body, live, tt.want, tt.want.Body)
				}
				c.Answer(ctx)
			}, ps...)
			k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxResponseBodyBytes: 5}, Routes: []handlertest.Route{rt}})
			if res := k.get("/"); res.Code != tt.want.Status {
				t.Errorf("status = %d, want %d", res.Code, tt.want.Status)
			}
			if !up.closed || k.budget.Used() != 0 {
				t.Errorf("the reply is closed: %t, and %d bytes are held, want it closed and none", up.closed, k.budget.Used())
			}
		})
	}
	t.Run("the next request", func(t *testing.T) {
		k := newKit(t)
		calls := 0
		k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
			if calls++; calls == 1 {
				c.Unary(quotes(true))
			}
			if r, _ := c.Respond(ctx, textResp(http.StatusOK, "pen")); r.Buffered != (calls == 1) {
				t.Errorf("the response of request %d is read whole: %t", calls, r.Buffered)
			}
			c.Answer(ctx)
		})}})
		if first, second := k.get("/").Body.String(), k.get("/").Body.String(); first != `"pen"` || second != "pen" {
			t.Errorf("the answers are %q and %q, want the text and then the body itself", first, second)
		}
	})
}

// TestCallReplyCodes: a reply that is refused has the code of its error, or that of an
// Upstream whose answer nobody can use.
func TestCallReplyCodes(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{errUpstream("RZ-UP-010"), "RZ-UP-010"},
		{filter.ErrTooLarge, "RZ-UP-010"},
		{filter.ErrBudget, codeBudget},
		{errors.New("other"), codeUpstreamReset},
	} {
		if got := replyCode(tt.err); got != tt.want {
			t.Errorf("replyCode(%v) = %s, want %s", tt.err, got, tt.want)
		}
	}
}

// TestCallWithin: a call that says how much time it has gets that from the start of its
// request on, and never more than its Route gives it.
func TestCallWithin(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stream bool
		within time.Duration
		want   time.Duration
	}{
		{"less than the Route's", false, 2 * time.Second, 2 * time.Second},
		{"more than the Route's", false, time.Minute, 5 * time.Second},
		{"none", false, 0, 0},
		{"a stream with less than the Route's", true, time.Minute, time.Minute},
		{"a stream with more than the Route's", true, 2 * time.Hour, time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
				if tt.stream {
					if err := c.LongLived(snapshot.LongLived{}); err != nil {
						t.Fatal(err)
					}
				}
				c.Within(tt.within)
				if at := c.Outbound().Deadline; !at.Equal(epoch().Add(tt.want)) {
					t.Errorf("the legs have until %v after the start, want %v", at.Sub(epoch()), tt.want)
				}
				if tt.want > 0 {
					k.clk.Advance(tt.want - 1)
					if ctx.Err() != nil {
						t.Error("the request ended ahead of its time")
					}
					k.clk.Advance(1)
				}
				<-ctx.Done()
				if err := context.Cause(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("the request ended with %v, want its deadline", err)
				}
				c.Within(time.Hour)
				if at := c.Outbound().Deadline; !at.Equal(epoch().Add(tt.want)) {
					t.Errorf("the deadline moved to %v once it had passed", at.Sub(epoch()))
				}
				c.Abort()
			})}})
			k.get("/")
		})
	}
}

// TestCallStopReading: a Server that has its answer ends the read that still waits for
// the client. One of a body that is at its end is none, and there the deadline would end
// the wait for the client of an HTTP/1.1 connection to leave. The ending protocol sets
// deadlines of its own.
func TestCallStopReading(t *testing.T) {
	for _, tt := range []struct {
		name string
		// read reads the body to its end first, and end ends the request.
		read, end bool
		want      bool
	}{
		{name: "a body to come", want: true},
		{name: "a body at its end", read: true},
		{name: "an ended request", end: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			w := newRecordingWriter()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
				b := c.Request(ctx).Body
				if tt.read {
					if _, err := io.ReadAll(b); err != nil {
						t.Errorf("ReadAll: %v", err)
					}
				}
				if tt.end {
					k.ended(ctx)
				}
				before := len(w.reads)
				c.StopReading()
				c.StopReading()
				if set := len(w.reads) - before; set > 1 || (set == 1) != tt.want || tt.want && w.reads[before].After(epoch()) {
					t.Errorf("the read deadlines are %v, %d of them now, want one in the past: %t", w.reads, set, tt.want)
				}
				if _, err := b.Read(make([]byte, 1)); !errors.Is(err, errStopped) {
					t.Errorf("Read = %v, want that nobody reads on", err)
				}
				after := len(w.reads)
				if err := c.LongLived(snapshot.LongLived{}); err != nil {
					t.Fatal(err)
				}
				if len(w.reads) != after {
					t.Error("a new deadline of the request lets reads go on")
				}
				c.Abort()
			})}})
			defer func() { _ = recover() }()
			k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("message")))
		})
	}
}

// TestCallEndsInWords: a committed stream that the ending protocol ends is cut off,
// unless its Server says the end in the words of its protocol, which leaves it the time
// for them. That holds for its own request alone, and not for the next one on the state.
func TestCallEndsInWords(t *testing.T) {
	for _, words := range []bool{true, false} {
		t.Run(strconv.FormatBool(words), func(t *testing.T) {
			k := newKit(t)
			w := newRecordingWriter()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(ctx context.Context, c snapshot.Call) {
				before := c.Request(ctx).URL.Path == "/before"
				if words || before {
					if err := c.LongLived(snapshot.LongLived{Stays: true, Words: true}); err != nil {
						t.Fatal(err)
					}
				}
				c.Writer().WriteHeader(http.StatusOK)
				if before {
					return
				}
				k.ended(ctx)
				<-ctx.Done()
				if last := w.writes[len(w.writes)-1]; last.After(epoch()) != words {
					t.Errorf("the stream has until %v for its end, want time for it: %t", last, words)
				}
				if last := w.reads[len(w.reads)-1]; last.After(epoch()) {
					t.Errorf("the client may send until %v, want no more", last)
				}
				if code := c.EndCode(errAway); code != codeDrain {
					t.Errorf("EndCode = %s, want RZ-RT-016", code)
				}
			})}})
			k.get("/before")
			k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
		})
	}
}

// TestCallGoAway: a Server that has a function for it is told why to go away by a call of
// it, once and in the place of the signal, and not once it returned.
func TestCallGoAway(t *testing.T) {
	k := newKit(t)
	var told []string
	var s *snapshot.Snapshot
	s = k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
		if err := c.LongLived(snapshot.LongLived{Stays: true, GoAway: func(code string) { told = append(told, code) }}); err != nil {
			t.Fatal(err)
		}
		if c.Request(ctx).URL.Path == "/told" {
			k.streams.Drain(0)
			k.streams.Retire(&s.Streams)
			k.streams.Retire(&s.Streams)
		}
		select {
		case code := <-c.GoingAway():
			t.Errorf("the signal has %s as well", code)
		default:
		}
		c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
		c.Answer(ctx)
	})}})
	k.get("/untold")
	k.get("/told")
	k.streams.Retire(&s.Streams)
	if !slices.Equal(told, []string{codeGrace}) {
		t.Errorf("the Servers were told %q, want RZ-RT-014 once", told)
	}
}

// TestCanceledCall: a call whose client left before any answer has the status of one that
// was canceled in its record, since 0 is that of success. A status that its Server gave
// counts only behind an answer.
func TestCanceledCall(t *testing.T) {
	for _, tt := range []struct {
		name  string
		proto int
		want  int
	}{
		{"a call", emit.ProtoGRPC, 1},
		{"a request", emit.ProtoHTTP1, 0},
	} {
		k := newKit(t)
		k.serveOne(func(_ context.Context, c snapshot.Call) {
			c.CountAs(tt.proto)
			c.End(5, "")
			c.Abort()
		}, "")
		if rec := k.record(); rec.Status != tt.want {
			t.Errorf("%s: the record has the status %d, want %d", tt.name, rec.Status, tt.want)
		}
		if s := k.plan.RouteHandles("r").Requests.Statuses(); len(s) != 0 {
			t.Errorf("%s: the Route counts the statuses %v, want none", tt.name, s)
		}
	}
}
