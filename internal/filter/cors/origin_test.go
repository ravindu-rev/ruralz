// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cors

import (
	"maps"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for docs/architecture/07-multi-protocol.md "Pages of other origins".

// TestForeign covers which handshakes come from a page of another origin than the one
// that the client sent them to: scheme, host and port, of which a default port says
// nothing, and all of it as a trusted proxy got it from the client.
func TestForeign(t *testing.T) {
	outside := http.Header{"X-Forwarded-Proto": {"https"}, "X-Forwarded-Host": {"shop.example"}}
	for _, tt := range []struct {
		name string
		// at is what the Node got the handshake for, and origin the lines of its
		// Origin field.
		at     string
		origin []string
		// proxy has the forwarding fields, which came from a trusted peer or not.
		proxy   http.Header
		trusted bool
		want    bool
	}{
		{name: "no Origin", at: "https://shop.example"},
		{name: "the same over http", at: "http://shop.example", origin: []string{"http://shop.example"}},
		{name: "the same over https", at: "https://shop.example", origin: []string{"https://shop.example"}},
		{name: "the default port of http in Host", at: "http://shop.example:80", origin: []string{"http://shop.example"}},
		{name: "the default port of https in Host", at: "https://shop.example:443", origin: []string{"https://shop.example"}},
		{name: "the default port in Origin", at: "https://shop.example", origin: []string{"https://shop.example:443"}},
		{name: "the same port", at: "https://shop.example:8443", origin: []string{"https://shop.example:8443"}},
		{name: "in capitals", at: "https://Shop.Example", origin: []string{"HTTPS://shop.example"}},
		{name: "an address", at: "http://[2001:db8::1]:8080", origin: []string{"http://[2001:db8::1]:8080"}},
		{name: "http for https", at: "https://shop.example", origin: []string{"http://shop.example"}, want: true},
		{name: "https for http", at: "http://shop.example", origin: []string{"https://shop.example"}, want: true},
		{name: "https for http on the port of https", at: "http://shop.example:443", origin: []string{"https://shop.example"}, want: true},
		{name: "another host", at: "https://shop.example", origin: []string{"https://evil.example"}, want: true},
		{name: "a host below it", at: "https://shop.example", origin: []string{"https://blog.shop.example"}, want: true},
		{name: "the host above it", at: "https://api.shop.example", origin: []string{"https://shop.example"}, want: true},
		{name: "a host that begins like it", at: "https://shop.example", origin: []string{"https://shop.example.evil.example"}, want: true},
		{name: "a user before another host", at: "https://shop.example", origin: []string{"https://shop.example@evil.example"}, want: true},
		{name: "another port", at: "https://shop.example", origin: []string{"https://shop.example:8443"}, want: true},
		{name: "the default port of the other scheme", at: "https://shop.example", origin: []string{"https://shop.example:80"}, want: true},
		{name: "a path behind it", at: "https://shop.example", origin: []string{"https://shop.example/"}, want: true},
		{name: "the page of an extension", at: "https://shop.example", origin: []string{"chrome-extension://shop.example"}, want: true},
		{name: "null", at: "https://shop.example", origin: []string{"null"}, want: true},
		{name: "an empty Origin", at: "https://shop.example", origin: []string{""}, want: true},
		{name: "two lines", at: "https://shop.example", origin: []string{"https://shop.example", "https://evil.example"}, want: true},
		{name: "the same on two lines", at: "https://shop.example", origin: []string{"https://shop.example", "https://shop.example"}, want: true},
		{name: "two on one line", at: "https://shop.example", origin: []string{"https://shop.example https://evil.example"}, want: true},

		{name: "behind a trusted proxy that ends TLS", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, proxy: outside, trusted: true},
		{
			name: "behind one that says so in Forwarded", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, trusted: true,
			proxy: http.Header{"Forwarded": {"for=203.0.113.9;proto=https;host=shop.example"}},
		},
		{name: "another page behind it", at: "http://10.0.0.7:8080", origin: []string{"https://evil.example"}, proxy: outside, trusted: true, want: true},
		{name: "the address of the Node behind it", at: "http://10.0.0.7:8080", origin: []string{"http://10.0.0.7:8080"}, proxy: outside, trusted: true, want: true},
		{name: "the word of a peer that is not trusted", at: "http://10.0.0.7:8080", origin: []string{"https://shop.example"}, proxy: outside, want: true},
	} {
		h := http.Header{}
		if maps.Copy(h, tt.proxy); tt.origin != nil {
			h[fieldOrigin] = tt.origin
		}
		x := handshake(tt.at, nil)
		x.SourceV.PeerTrusted = tt.trusted
		if got := Foreign(x, h); got != tt.want {
			t.Errorf("%s: a page of %q at %s is one of another origin: %t, want %t", tt.name, tt.origin, tt.at, got, tt.want)
		}
	}
}

// handshake returns the opening handshake of a session with the request fields h, which
// a client sent to the origin at.
func handshake(at string, h http.Header) *filtertest.Exchange {
	x := request(http.MethodGet, h)
	scheme, host, _ := strings.Cut(at, "://")
	x.SchemeV, x.ReceivedV = scheme, filter.Received{Authority: host, Upgrade: true}
	x.SourceV.IP = netip.MustParseAddr("203.0.113.9")
	return x
}

// TestHandshakeOfAPage covers the handshake of a WebSocket session, which a browser sends
// for the page of any origin: the Policy refuses in onRequestHeaders, with the answer to
// a preflight that it rejects, each page that a browser would not let read the response to
// any other such request. That is one of an origin outside allowOrigins, one where
// allowMethods lacks GET, and one with credentials without allowCredentials. A page of the
// origin that the handshake was sent to needs no permission, and a client that is no page
// has none to ask for.
func TestHandshakeOfAPage(t *testing.T) {
	const api = "https://api.example"
	listed := func(origins ...string) *v1alpha1.CORSConfig {
		return &v1alpha1.CORSConfig{AllowOrigins: origins, AllowMethods: []string{http.MethodGet}}
	}
	trusting := func(origins ...string) *v1alpha1.CORSConfig {
		cfg, yes := listed(origins...), true
		cfg.AllowCredentials = &yes
		return cfg
	}
	posting := func(origins ...string) *v1alpha1.CORSConfig {
		return &v1alpha1.CORSConfig{AllowOrigins: origins, AllowMethods: []string{http.MethodPost, "get"}}
	}
	withCredentials := http.Header{fieldAllowOrigin: {shop}, fieldAllowCredentials: {"true"}}
	for _, tt := range []struct {
		name string
		cfg  *v1alpha1.CORSConfig
		h    http.Header
		// credentials says that the handshake has those of a user, and trusted that the
		// forwarding fields of h are those of a trusted proxy.
		credentials, trusted bool
		refused              bool
		// want has the CORS fields of the 101 for a page that passes.
		want http.Header
	}{
		{name: "no page", cfg: listed(shop)},
		{name: "no page, with credentials", cfg: listed(shop), credentials: true},
		{name: "no page, for another method", cfg: posting(shop)},
		{name: "an allowed page", cfg: listed(shop), h: http.Header{fieldOrigin: {shop}}, want: http.Header{fieldAllowOrigin: {shop}}},
		{name: "an allowed page with credentials", cfg: listed(shop), h: http.Header{fieldOrigin: {shop}}, credentials: true, refused: true},
		{name: "an allowed page, credentials allowed too", cfg: trusting(shop), h: http.Header{fieldOrigin: {shop}}, credentials: true, want: withCredentials},
		{name: "an allowed page that has none of the credentials it may", cfg: trusting(shop), h: http.Header{fieldOrigin: {shop}}, want: withCredentials},
		{name: "an allowed page, for another method", cfg: posting(shop), h: http.Header{fieldOrigin: {shop}}, refused: true},
		{name: "every page is allowed", cfg: listed("*"), h: http.Header{fieldOrigin: {other}}, want: http.Header{fieldAllowOrigin: {"*"}}},
		{name: "every page is allowed, with credentials", cfg: listed("*"), h: http.Header{fieldOrigin: {other}}, credentials: true, refused: true},
		{name: "every page is allowed, for another method", cfg: posting("*"), h: http.Header{fieldOrigin: {other}}, refused: true},
		{name: "the page without an origin is allowed", cfg: listed("null"), h: http.Header{fieldOrigin: {"null"}}, want: http.Header{fieldAllowOrigin: {"null"}}},
		{name: "the page without an origin is allowed, with credentials", cfg: listed("null"), h: http.Header{fieldOrigin: {"null"}}, credentials: true, refused: true},
		{name: "another page", cfg: listed(shop), h: http.Header{fieldOrigin: {other}}, refused: true},
		{name: "another page, credentials allowed", cfg: trusting(shop), h: http.Header{fieldOrigin: {other}}, credentials: true, refused: true},
		{name: "a page without an origin", cfg: listed(shop), h: http.Header{fieldOrigin: {"null"}}, refused: true},
		{name: "an empty origin", cfg: listed(shop), h: http.Header{fieldOrigin: {""}}, refused: true},
		{name: "an allowed page over http", cfg: listed(shop), h: http.Header{fieldOrigin: {"http://shop.example"}}, refused: true},
		{name: "an allowed page and another one", cfg: listed("*"), h: http.Header{fieldOrigin: {shop, other}}, refused: true},
		{name: "no page is allowed", cfg: &v1alpha1.CORSConfig{}, h: http.Header{fieldOrigin: {shop}}, refused: true},
		{name: "a page of the origin itself", cfg: listed(shop), h: http.Header{fieldOrigin: {api}}},
		{name: "a page of the origin itself with credentials", cfg: listed(shop), h: http.Header{fieldOrigin: {api}}, credentials: true},
		{name: "a page of the origin itself, for another method", cfg: posting(api), h: http.Header{fieldOrigin: {api}}},
		{name: "a page of the origin itself over http", cfg: listed(shop), h: http.Header{fieldOrigin: {"http://api.example"}}, refused: true},
		{
			name: "a page of the site behind a trusted proxy", cfg: listed(shop), credentials: true, trusted: true,
			h: http.Header{fieldOrigin: {"https://www.example"}, "X-Forwarded-Host": {"www.example"}},
		},
		{
			name: "a page of what a client says the site is", cfg: listed(shop), refused: true,
			h: http.Header{fieldOrigin: {"https://www.example"}, "X-Forwarded-Host": {"www.example"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := buildWith(t, tt.cfg)
			x := handshake(api, tt.h)
			x.ReceivedV.Credentials, x.SourceV.PeerTrusted = tt.credentials, tt.trusted
			if tt.refused {
				refused(t, f, x)
			} else if r := f.Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Continue {
				t.Fatalf("handshake = %+v, want Continue", r)
			}
			want := http.Header{fieldVary: {fieldOrigin}}
			maps.Copy(want, tt.want)
			fields(t, "answer", respond(t, f, x, http.Header{}), want)
		})
	}

	// The same request for anything but a session passes, and the browser judges.
	x := handshake(api, http.Header{fieldOrigin: {other}, "Upgrade": {"websocket"}})
	x.ReceivedV.Upgrade = false
	if r := build(t).Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Continue {
		t.Errorf("a request that the Route serves no session for = %+v, want Continue", r)
	}
}
