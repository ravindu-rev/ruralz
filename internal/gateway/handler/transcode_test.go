// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// transcoded returns a Route whose Transcoder is by, with the Policies ps.
func transcoded(by handlertest.TranscoderFunc, f snapshot.Forwarder, ps ...*snapshot.Policy) handlertest.Spec {
	return handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolGRPC, Transcoder: by, Forward: f, Body: snapshot.BodyNeeds{RequestGate: true}, Policies: ps,
	}}}
}

// madeCall is a Transcoding that its tests know by its name.
type madeCall struct{ name string }

func (madeCall) Request(context.Context, *snapshot.Outbound, string) (*snapshot.Sent, error) {
	return nil, nil
}
func (madeCall) Sent() *snapshot.Sent { return nil }
func (madeCall) Response(_ context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	return u
}

// TestTranscoder checks where a Route's Transcoder makes a call of the request: as the
// last onRequestBody Policy left it, its path, its query and its whole body, and before
// onRoute. The Forwarder gets the call, and no request the one of another
// (docs/architecture/07-multi-protocol.md "Transcoded requests").
func TestTranscoder(t *testing.T) {
	var order []string
	by := handlertest.TranscoderFunc(func(_ context.Context, o *snapshot.Outbound) error {
		if o.Transcoded != nil {
			t.Errorf("the request has the call %v before its own was made", o.Transcoded)
		}
		path, query := filter.Target(o.X)
		order = append(order, "transcode "+path+"?"+query+" "+string(o.Body.Buffered()))
		o.Transcoded = madeCall{name: string(o.Body.Buffered())}
		return nil
	})
	forward := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		c, _ := o.Transcoded.(madeCall)
		order = append(order, "forward "+c.name)
		return textResp(http.StatusOK, "hello"), nil
	})
	rewrite := filterFunc(func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		order = append(order, p.String())
		switch p {
		case phase.OnRequestHeaders:
			x.Message().SetPath("/v2" + x.Path())
			x.Message().SetRawQuery("view=full")
		case phase.OnRequestBody:
			if err := x.Message().SetBody(ctx, []byte("changed")); err != nil {
				t.Errorf("SetBody: %v", err)
			}
		default:
		}
		return filter.Next()
	})
	k := newKit(t)
	k.publish(transcoded(by, forward, handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, rewrite,
		phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute)))
	for range 2 {
		order = nil
		if res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/carts", strings.NewReader("sent"))); res.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", res.Code, res.Body.String())
		}
		want := []string{"onRequestHeaders", "onRequestBody", "transcode /v2/carts?view=full changed", "onRoute", "forward changed"}
		if !slices.Equal(order, want) {
			t.Errorf("order = %v, want %v", order, want)
		}
	}
}

// TestTranscoderRefuses checks a request that is no call: the answer is the problem
// document of the error's code, with what the error says for the client, and it goes
// through onResponse. Neither onRoute nor the Forwarder runs.
func TestTranscoderRefuses(t *testing.T) {
	says := func(code string) error {
		return explained{errcode.Errorf(code, "a request that is no call"), "field \"qty\" takes a number"}
	}
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
		detail string
	}{
		{"no rule", says("RZ-RT-001"), http.StatusNotFound, "RZ-RT-001", `field "qty" takes a number`},
		{"misfit", says("RZ-RT-029"), http.StatusBadRequest, "RZ-RT-029", `field "qty" takes a number`},
		{"no strict JSON", says("RZ-RT-028"), http.StatusBadRequest, "RZ-RT-028", `field "qty" takes a number`},
		{"nothing for the client", errcode.Errorf("RZ-RT-029", "of the Node alone"), http.StatusBadRequest, "RZ-RT-029", ""},
		{"message over the limit", body.ErrTooLarge, http.StatusRequestEntityTooLarge, codeBodyTooLarge, ""},
		{"no memory left", filter.ErrBudget, http.StatusServiceUnavailable, "RZ-RT-004", ""},
		{"a fault", errors.New("a fault"), http.StatusInternalServerError, codeFault, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var phases []string
			forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				t.Error("the Forwarder ran on a request that is no call")
				return textResp(http.StatusOK, ""), nil
			})
			k := newKit(t)
			k.publish(transcoded(func(context.Context, *snapshot.Outbound) error { return tc.err }, forward,
				handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "p"), phase.OnRequestHeaders, phase.OnRoute, phase.OnResponse)))
			res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{")))
			if d := wantProblem(t, res, tc.status, tc.code); d.Detail != tc.detail {
				t.Errorf("detail = %q, want %q", d.Detail, tc.detail)
			}
			if want := []string{"p onRequestHeaders", "p onResponse"}; !slices.Equal(phases, want) {
				t.Errorf("Phases ran = %v, want %v", phases, want)
			}
		})
	}
}

// TestTranscodedReplyWhole checks that the reply to a transcoded request is read
// before the response Phases, though no Policy reads it: one with no form for the
// client is a 502 then, and no response that breaks off.
func TestTranscodedReplyWhole(t *testing.T) {
	broken := &errReader{data: []byte(`{"id":`), err: explained{errcode.Errorf("RZ-UP-004", "a reply without a form"), "the reply has no form"}}
	forward := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: broken, Upstream: "cart", Attempts: 1}, nil
	})
	k := newKit(t)
	k.publish(transcoded(func(context.Context, *snapshot.Outbound) error { return nil }, forward))
	res := k.get("/")
	if d := wantProblem(t, res, http.StatusBadGateway, "RZ-UP-004"); d.Detail != "the reply has no form" {
		t.Errorf("detail = %q, want that of the reply", d.Detail)
	}
}

// TestLegErrorDetail checks the answer to a request that has no form for the Upstream
// that was picked for it: what the leg says for the client is in it, and of no other
// error of a leg is anything.
func TestLegErrorDetail(t *testing.T) {
	for _, tc := range []struct{ name, detail string }{{"for the client", "no rule holds field 3"}, {"for nobody", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				return nil, &upstream.LegError{Upstream: "orders", Err: errcode.Errorf("RZ-RT-029", "inside"), Detail: tc.detail}
			}))}})
			if d := wantProblem(t, k.get("/"), http.StatusBadRequest, "RZ-RT-029"); d.Detail != tc.detail {
				t.Errorf("detail = %q, want %q", d.Detail, tc.detail)
			}
		})
	}
}
