// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// http3Listener returns the handlertest listener with http3 advertised by
// value.
func http3Listener(value string) *snapshot.Listener {
	l := handlertest.HTTPListener(handlertest.ListenerName)
	l.HTTP3, l.AltSvc = true, []string{value}
	return l
}

// overVersion returns r as a request over HTTP/major.minor.
func overVersion(r *http.Request, major, minor int) *http.Request {
	r.Proto, r.ProtoMajor, r.ProtoMinor = fmt.Sprintf("HTTP/%d.%d", major, minor), major, minor
	return r
}

// TestAltSvc checks the Alt-Svc field of a listener with http3: on every
// HTTP/1.1 and HTTP/2 response, whoever made it and whatever an Upstream or a
// Policy says of the field, and on no HTTP/3 response.
func TestAltSvc(t *testing.T) {
	const own = `h3=":443"; ma=3600`
	other := http.Header{"Alt-Svc": {`h2="upstream.example:443"`, "clear"}}
	forwarded := func(ps ...*snapshot.Policy) handlertest.Route {
		return route("r", handlertest.Respond("orders", http.StatusOK, other, "hello"), ps...)
	}
	onResponse := func(edit func(h http.Header)) *snapshot.Policy {
		return handlertest.Policy("hdr", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			edit(x.Message().Header())
			return filter.Next()
		}), phase.OnResponse)
	}
	tests := []struct {
		name   string
		full   bool // no in-flight unit is free
		route  handlertest.Route
		target string
		status int
	}{
		{"the Upstream names its own", false, forwarded(), "/", http.StatusOK},
		{"a Policy removes it", false, forwarded(onResponse(func(h http.Header) { h.Del("Alt-Svc") })), "/", http.StatusOK},
		{"a Policy sets it", false, forwarded(onResponse(func(h http.Header) { h.Set("Alt-Svc", "clear") })), "/", http.StatusOK},
		{"a Policy answers", false, forwarded(handlertest.Policy("auth", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			return filter.Reply(&filter.Response{Status: http.StatusUnauthorized, Code: "RZ-AUTH-001"})
		}), phase.OnRequestHeaders)), "/", http.StatusUnauthorized},
		{"the leg fails", false, route("r", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			return nil, errUpstream("RZ-UP-005")
		})), "/", http.StatusServiceUnavailable},
		{"no Route", false, handlertest.Route{Name: "r", Forward: ok(), Match: &v1alpha1.RouteMatch{Path: &v1alpha1.PathMatch{Exact: "/only"}}}, "/", http.StatusNotFound},
		{"a refused path", false, forwarded(), "/a%00b", http.StatusBadRequest},
		{"no unit free", true, forwarded(), "/", http.StatusServiceUnavailable},
		{"a protocol Server commits", false, callRoute(func(ctx context.Context, c snapshot.Call) {
			u := textResp(http.StatusOK, "")
			u.Header.Set("Alt-Svc", "clear")
			r, _ := c.Respond(ctx, u)
			c.Commit(r)
			c.Writer().WriteHeader(http.StatusOK)
		}), "/", http.StatusOK},
		{"a protocol library answers", false, callRoute(func(_ context.Context, c snapshot.Call) {
			c.Writer().WriteHeader(http.StatusUnsupportedMediaType)
		}), "/", http.StatusUnsupportedMediaType},
	}
	for _, tt := range tests {
		for _, v := range []struct {
			major, minor int
			want         []string
		}{{1, 1, []string{own}}, {2, 0, []string{own}}, {3, 0, nil}} {
			t.Run(fmt.Sprintf("%s over HTTP %d", tt.name, v.major), func(t *testing.T) {
				k := newKit(t, func(o *kitOptions) {
					if tt.full {
						o.units = 0
					}
				})
				k.publish(handlertest.Spec{Listeners: []*snapshot.Listener{http3Listener(own)}, Routes: []handlertest.Route{tt.route}})
				res := k.do(overVersion(httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.target, strings.NewReader("")), v.major, v.minor))
				if res.Code != tt.status {
					t.Fatalf("status = %d, want %d: %s", res.Code, tt.status, res.Body)
				}
				if got := res.Header().Values("Alt-Svc"); !slices.Equal(got, v.want) {
					t.Errorf("Alt-Svc = %q, want %q", got, v.want)
				}
			})
		}
	}
}

// TestAltSvcFollowsTheRevision checks that the field changes with the Revision
// that serves a request, on connections that stay open: another
// http3AdvertisedPort shows at once, and without http3 the field stops at once
// and an Upstream's passes, over any HTTP version.
func TestAltSvcFollowsTheRevision(t *testing.T) {
	const upstreams = `h3=":9443"`
	k := newKit(t)
	fwd := handlertest.Respond("orders", http.StatusOK, http.Header{"Alt-Svc": {upstreams}}, "hello")
	for _, step := range []struct {
		name string
		l    *snapshot.Listener
		want string
	}{
		{"without http3", handlertest.HTTPListener(handlertest.ListenerName), upstreams},
		{"turned on", http3Listener(`h3=":8443"; ma=3600`), `h3=":8443"; ma=3600`},
		{"another port advertised", http3Listener(`h3=":443"; ma=3600`), `h3=":443"; ma=3600`},
		{"turned off", handlertest.HTTPListener(handlertest.ListenerName), upstreams},
	} {
		k.publish(handlertest.Spec{Canonical: step.name, Listeners: []*snapshot.Listener{step.l}, Routes: []handlertest.Route{route("r", fwd)}})
		if got := k.get("/").Header().Values("Alt-Svc"); !slices.Equal(got, []string{step.want}) {
			t.Errorf("%s: Alt-Svc = %q, want %q", step.name, got, step.want)
		}
	}
	res := k.do(overVersion(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), 3, 0))
	if got := res.Header().Get("Alt-Svc"); got != upstreams {
		t.Errorf("a listener without http3 answers Alt-Svc %q, want the Upstream's", got)
	}
}

// TestAltSvcUnknownListener answers requests whose listener has no record:
// without a connection record, and on a listener the active snapshot lacks.
func TestAltSvcUnknownListener(t *testing.T) {
	for _, units := range []int64{0, 1} {
		for name, prepare := range map[string]func(k *kit){
			"no connection record": func(*kit) {},
			"no such listener":     func(k *kit) { k.conn.Name = "gone" },
			"no snapshot":          func(*kit) {},
		} {
			t.Run(fmt.Sprintf("%s, %d units", name, units), func(t *testing.T) {
				k := newKit(t, func(o *kitOptions) { o.units, o.noConn = units, name == "no connection record" })
				prepare(k)
				if name != "no snapshot" {
					k.publish(handlertest.Spec{Listeners: []*snapshot.Listener{http3Listener(`h3=":443"; ma=3600`)}, Routes: []handlertest.Route{route("r", ok())}})
				}
				if res := k.get("/"); len(res.Header().Values("Alt-Svc")) != 0 || res.Code < http.StatusBadRequest {
					t.Errorf("status %d with Alt-Svc %q, want a refusal without the field", res.Code, res.Header().Values("Alt-Svc"))
				}
			})
		}
	}
}
