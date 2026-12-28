// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package clientaddr

import (
	"net/http"
	"net/netip"
	"slices"
	"testing"
)

// TestTarget checks where a client sent its request behind trusted proxies: what the
// first of them says of that in the field that gave the address of the client, else in
// X-Forwarded-Proto and X-Forwarded-Host, else what the Node saw itself, which was
// http and node.internal:8080 here.
func TestTarget(t *testing.T) {
	const own = "http node.internal:8080"
	sixteen := "for=1.1.1.1;proto=https" + ", " + list(16, func(int) string { return "for=10.0.0.9" })
	for _, tt := range []struct {
		name string
		h    http.Header
		want string
	}{
		{"no field", hdr("X-Forwarded-For", "1.1.1.1"), own},
		{"the scheme alone", hdr("X-Forwarded-For", "1.1.1.1", "X-Forwarded-Proto", "https"), "https node.internal:8080"},
		{"scheme and host", hdr("X-Forwarded-For", "1.1.1.1", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "shop.example"), "https shop.example"},
		{"a host with a port", hdr("X-Forwarded-Host", "shop.example:8443"), "http shop.example:8443"},
		{"in capitals", hdr("X-Forwarded-Proto", "HTTPS"), "https node.internal:8080"},
		{"the scheme of a WebSocket over TLS", hdr("X-Forwarded-Proto", "wss"), "https node.internal:8080"},
		{"the scheme of a plain WebSocket", hdr("X-Forwarded-Proto", "ws"), own},
		{"another scheme", hdr("X-Forwarded-Proto", "gopher"), own},
		{"an empty scheme", hdr("X-Forwarded-Proto", " "), own},
		{"a list, the first proxy first", hdr("X-Forwarded-Proto", "https, http", "X-Forwarded-Host", "shop.example, inner.example"), "https shop.example"},
		{"a list on two lines", hdr("X-Forwarded-Proto", ",", "X-Forwarded-Proto", "https", "X-Forwarded-Proto", "http"), "https node.internal:8080"},

		{"Forwarded", hdr("Forwarded", "for=1.1.1.1;proto=https;host=shop.example"), "https shop.example"},
		{"Forwarded before the others", hdr("Forwarded", "for=1.1.1.1;proto=https;host=shop.example", "X-Forwarded-Proto", "http", "X-Forwarded-Host", "inner.example"), "https shop.example"},
		{"what Forwarded does not say", hdr("Forwarded", "for=1.1.1.1;by=10.0.0.1", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "shop.example"), "https shop.example"},
		{"the element of the client", hdr("Forwarded", "for=1.1.1.1;proto=https;host=shop.example, for=10.0.0.2;proto=http;host=inner.example"), "https shop.example"},
		{"the element of the client on another line", hdr("Forwarded", "for=1.1.1.1;proto=https", "Forwarded", ", for=10.0.0.2;proto=http"), "https node.internal:8080"},
		{"not what the client itself says", hdr("Forwarded", "for=1.1.1.1;proto=https;host=evil.example, for=1.1.1.1;proto=http;host=shop.example"), "http shop.example"},
		{"nothing behind an element that nobody can read", hdr("Forwarded", "for=1.1.1.1;proto=https, for=unknown;proto=https"), own},
		{"nothing behind an open quote", hdr("Forwarded", `for="1.1.1.1;proto=https`), own},
		{"nothing past the sixteenth", hdr("Forwarded", sixteen), own},
		{"parameters in capitals, with space around them", hdr("Forwarded", " Proto=https ; Host=shop.example ; For=1.1.1.1 "), "https shop.example"},
		{"a quoted host", hdr("Forwarded", `for=1.1.1.1;host="shop.example:8443";proto="https"`), "https shop.example:8443"},
		{"a quoted host with an escape", hdr("Forwarded", `for=1.1.1.1;host="shop\.example"`), "http shop.example"},
		{"a scheme twice", hdr("Forwarded", "for=1.1.1.1;proto=https;proto=http;host=shop.example"), "http shop.example"},
	} {
		scheme, host := Target(netip.MustParseAddr("1.1.1.1"), tt.h, "http", "node.internal:8080")
		if got := scheme + " " + host; got != tt.want {
			t.Errorf("%s: the client sent its request to %q, want %q", tt.name, got, tt.want)
		}
	}
	if scheme, _ := Target(netip.MustParseAddr("1.1.1.1"), hdr("X-Forwarded-Proto", "http"), "https", "shop.example"); scheme != "http" {
		t.Errorf("a proxy that speaks TLS to the Node alone gives %s, want http", scheme)
	}
	// Without a scheme and a host of its own a caller gets what the proxies say alone.
	for _, tt := range []struct {
		h    http.Header
		want string
	}{
		{hdr("X-Forwarded-For", "1.1.1.1"), " "},
		{hdr("X-Forwarded-Proto", "gopher"), " "},
		{hdr("Forwarded", "for=1.1.1.1;proto=https"), "https "},
		{hdr("X-Forwarded-Proto", "http", "X-Forwarded-Host", "shop.example"), "http shop.example"},
	} {
		if scheme, host := Target(netip.MustParseAddr("1.1.1.1"), tt.h, "", ""); scheme+" "+host != tt.want {
			t.Errorf("the proxies say %q in %v, want %q", scheme+" "+host, tt.h, tt.want)
		}
	}
}

// TestTargetFollowsResolve checks that the element Target reads is the one that gave
// Resolve the address of the client, where all of them are of trusted proxies too.
func TestTargetFollowsResolve(t *testing.T) {
	h := hdr("Forwarded", "for=10.0.0.3;proto=https, for=10.0.0.2;proto=http")
	res := testTrusted().Resolve(netip.MustParseAddrPort("10.0.0.1:443"), h)
	if scheme, _ := Target(res.IP, h, "http", "shop.example"); !res.PeerTrusted || scheme != "https" {
		t.Errorf("behind %v the client used %s, want https", res, scheme)
	}
	if !slices.Equal(h["Forwarded"], hdr("Forwarded", "for=10.0.0.3;proto=https, for=10.0.0.2;proto=http")["Forwarded"]) {
		t.Error("the header is changed")
	}
}
