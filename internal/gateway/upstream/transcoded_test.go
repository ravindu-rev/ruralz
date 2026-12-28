// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// transcoding is a scripted snapshot.Transcoding.
type transcoding struct {
	sent *snapshot.Sent
	err  error
	// asked are the Upstreams that a request was asked for, and got the statuses of
	// what their legs returned, that of a Policy's response below zero.
	asked []string
	got   []int
}

func (tr *transcoding) Request(_ context.Context, _ *snapshot.Outbound, upstream string) (*snapshot.Sent, error) {
	tr.asked = append(tr.asked, upstream)
	return tr.sent, tr.err
}

func (tr *transcoding) Sent() *snapshot.Sent { return tr.sent }

func (tr *transcoding) Response(_ context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	if u.Generated != nil {
		tr.got = append(tr.got, -u.Generated.Status)
		return u
	}
	tr.got = append(tr.got, u.Status)
	b, _ := io.ReadAll(u.Body)
	_ = u.Body.Close()
	u.Status, u.Body = http.StatusAccepted, io.NopCloser(strings.NewReader("{"+string(b)+"}"))
	return u
}

// TestTranscodedCall checks that a leg sends the call that a request was transcoded
// to, on every attempt, that the client's method decides on a retry, and that the
// client gets what is made of the last attempt's reply.
func TestTranscodedCall(t *testing.T) {
	var messages []string
	var user []string
	first := func(*mockgrpc.Call) error {
		messages = append(messages, "first")
		return mockgrpc.Status(codeUnavailable, "warming up")
	}
	srvs := grpcServers(t, first, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		messages, user = append(messages, c.Procedure+" "+string(m)), c.Metadata["x-user"]
		return []byte("order 42"), nil
	}))
	f := newFixture(t)
	met := newMetrics()
	up := f.upstream(f.compile(nil, Config{Upstream: grpcUpstream(srvs[0].Addr(), srvs[1].Addr()), Metrics: met.m}), "orders")
	x := exchange(http.MethodGet, "/v1/orders/42")
	x.Hdr["X-User"] = []string{"client"}
	o := outbound(x, &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
		if req := leg.Request; req.Method != http.MethodPost || req.URL.Path != procedure || req.Header.Get("X-User") != "call" {
			t.Errorf("attempt %d shows its Policies %s %s with X-User %q", leg.Attempt, req.Method, req.URL.Path, req.Header.Get("X-User"))
		}
		return nil
	}})
	o.Messages.MaxBytes = 1 << 20
	tr := &transcoding{sent: &snapshot.Sent{
		Method: http.MethodPost, Path: procedure, Header: http.Header{"X-User": {"call"}, "Content-Type": {"application/json"}},
		Body: body.NewMade([]byte("id=42"), true), Unary: true,
	}}
	o.Transcoded = tr
	r, err := up.Leg(t.Context(), o, Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if b := readAll(t, r); r.Status != http.StatusAccepted || b != "{order 42}" || r.Attempts != 2 {
		t.Errorf("Leg = %d %q after %d attempts, want what the transcoding made of the reply to the second", r.Status, b, r.Attempts)
	}
	if want := []string{"first", procedure + " id=42"}; !slices.Equal(messages, want) || !slices.Equal(user, []string{"call"}) {
		t.Errorf("the servers got %q with x-user %q, want %q with that of the call", messages, user, want)
	}
	if !slices.Equal(tr.asked, []string{"orders"}) || !slices.Equal(tr.got, []int{http.StatusOK}) {
		t.Errorf("the transcoding was asked for %q and got %v, want one request and the last response", tr.asked, tr.got)
	}
	if x.Hdr.Get("X-User") != "client" {
		t.Error("the leg changed the header section of the client")
	}
}

// TestTranscodedRequest checks the leg of a call that was transcoded to an HTTP
// request: the request line, the header section and the body are those that were
// made, with the forwarding fields of the client.
func TestTranscodedRequest(t *testing.T) {
	var got string
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.RequestURI + " " + r.Header.Get("Content-Type") + " " + string(b)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `"id":1`)
	})
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr)}), "orders")
	x := exchange(http.MethodPost, procedure)
	x.Hdr = http.Header{"Content-Type": {"application/grpc"}, "Te": {"trailers"}}
	x.Msg.SetRawQuery("client=1")
	for _, tc := range []struct {
		name string
		sent snapshot.Sent
		want string
	}{
		{"with a body", snapshot.Sent{
			Method: http.MethodPatch, Path: "/v1/a%2Fb", RawQuery: "x=1&y=%20", Header: http.Header{"Content-Type": {"application/json"}},
			Body: body.NewMade([]byte(`{"n":1}`), false),
		}, `PATCH /v1/a%2Fb?x=1&y=%20 application/json {"n":1}`},
		{"without a body", snapshot.Sent{
			Method: http.MethodGet, Path: "/v1/carts", Header: http.Header{}, Body: body.NewMade(nil, false),
		}, "GET /v1/carts  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := outbound(x, nil)
			o.Body = gatedBody(t, "the message of the call")
			tr := &transcoding{sent: &tc.sent}
			o.Transcoded = tr
			r, err := up.Leg(t.Context(), o, Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			if b := readAll(t, r); r.Status != http.StatusAccepted || b != `{"id":1}` || !slices.Equal(tr.got, []int{http.StatusCreated}) {
				t.Errorf("Leg = %d %q of %v", r.Status, b, tr.got)
			}
			if got != tc.want {
				t.Errorf("the server got %q, want %q", got, tc.want)
			}
			if h := srv.last().Header; h.Get("X-Forwarded-For") != "203.0.113.7" || h.Get("Te") != "" {
				t.Errorf("the server got the header section %v", h)
			}
		})
	}
}

// told is an error that says detail to the client.
type told struct {
	error
	detail string
}

func (e told) Detail() string { return e.detail }
func (e told) Unwrap() error  { return e.error }

// TestTranscodedDetail checks that the error of a request that has no form for the
// Upstream says to the client what the transcoding says, and nothing where that says
// nothing.
func TestTranscodedDetail(t *testing.T) {
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: newUpstream("orders", "127.0.0.1:9")}), "orders")
	coded := errcode.Errorf("RZ-RT-029", "inside")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{{"told", told{coded, "no rule holds field 3"}, "no rule holds field 3"}, {"not told", coded, ""}} {
		o := outbound(exchange(http.MethodPost, procedure), nil)
		o.Transcoded = &transcoding{err: tc.err}
		r, err := up.Leg(t.Context(), o, Target{})
		var leg *LegError
		if r != nil || !errors.As(err, &leg) || leg.Detail != tc.want || codeOf(err) != "RZ-RT-029" {
			t.Errorf("%s: Leg = %v, %+v, want RZ-RT-029 with the detail %q", tc.name, r, leg, tc.want)
		}
	}
}

// TestTranscodedLegWithoutUpstream checks a leg that its Upstream does not answer: a
// request that has no form for the Upstream ends the leg with the code of that,
// before an attempt or a Policy, and the response of a Policy of the leg is made the
// client's like any other.
func TestTranscodedLegWithoutUpstream(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, ""))
	f := newFixture(t)
	met := newMetrics()
	up := f.upstream(f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr), Metrics: met.m}), "orders")
	h := &hooks{onRequest: func(*filter.Leg) *filter.Response { return &filter.Response{Status: http.StatusTeapot} }}
	o := outbound(exchange(http.MethodPost, procedure), h)
	unfit := errors.New("no rule carries the message")
	tr := &transcoding{err: errcode.Wrap("RZ-RT-029", unfit)}
	o.Transcoded = tr
	r, err := up.Leg(t.Context(), o, Target{})
	var leg *LegError
	if r != nil || !errors.As(err, &leg) || leg.Upstream != "orders" || leg.Attempts != 0 || !errors.Is(err, unfit) || codeOf(err) != "RZ-RT-029" {
		t.Errorf("Leg = %v, %v, want the error of the request", r, err)
	}
	if len(h.list()) != 0 || len(tr.got) != 0 || len(met.attempts.list()) != 0 {
		t.Errorf("events %v, responses %v, attempts %v, want none", h.list(), tr.got, met.attempts.list())
	}
	tr = &transcoding{sent: &snapshot.Sent{Method: http.MethodGet, Path: "/", Header: http.Header{}, Body: body.NewMade(nil, false)}}
	o.Transcoded = tr
	r, err = up.Leg(t.Context(), o, Target{})
	if err != nil || r.Generated == nil || !slices.Equal(tr.got, []int{-http.StatusTeapot}) || srv.hits.Load() != 0 {
		t.Errorf("Leg = %v, %v after %v with %d requests, want the response of the Policy", r, err, tr.got, srv.hits.Load())
	}
}
