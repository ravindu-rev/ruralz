// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package clientaddr

import (
	"cmp"
	"net/http"
	"net/netip"
	"strings"
)

// Target returns the scheme, http or https, and the authority that the client of a
// request sent it to, for one that came from a trusted peer (Result.PeerTrusted) with
// the header h: what the trusted proxies say about that. client is the address of the
// client (Result.IP). scheme and host are those with which the Node got the request
// itself, and stand for what the proxies do not say; a caller that wants to know only
// what they do say gives "" for both. The rules are in the package documentation.
func Target(client netip.Addr, h http.Header, scheme, host string) (string, string) {
	e := elementOf(h[headerForwarded], client)
	switch strings.ToLower(cmp.Or(param(e, "proto"), leftmost(h[headerXForwardedProto]))) {
	case "http", "ws":
		scheme = "http"
	case "https", "wss":
		scheme = "https"
	}
	return scheme, cmp.Or(param(e, "host"), leftmost(h[headerXForwardedHost]), host)
}

// elementOf returns the element of the Forwarded field lines that gave Resolve the
// address client, "" for none: the first one with it from the right, among those that
// the walk of Resolve gets to.
func elementOf(lines []string, client netip.Addr) string {
	n := 0
	for li := len(lines) - 1; li >= 0; li-- {
		s := lines[li]
		for end := len(s); ; {
			start, bad := prevElement(s, end)
			if e := trimOWS(s[start:end]); bad || e != "" {
				a, ok := parseForwardedElement(e)
				switch {
				case bad || !ok:
					return ""
				case a == client:
					return e
				}
			}
			if n++; n == MaxEntries {
				return ""
			}
			if start == 0 {
				break
			}
			end = start - 1
		}
	}
	return ""
}

// param returns the value of the parameter name of e, a well-formed element of a
// Forwarded field, "" for one that is missing or repeated.
func param(e, name string) string {
	value, seen := "", false
	for e != "" {
		var pair string
		pair, e, _ = nextPair(e)
		k, v, _ := strings.Cut(trimOWS(pair), "=")
		if !strings.EqualFold(k, name) {
			continue
		}
		if seen {
			return ""
		}
		if value, seen = v, true; strings.HasPrefix(v, `"`) {
			value = unescape(v[1 : len(v)-1])
		}
	}
	return value
}

// leftmost returns the first value of a comma-separated list on field lines, "" for
// none.
func leftmost(lines []string) string {
	for _, l := range lines {
		for v := range strings.SplitSeq(l, ",") {
			if v = trimOWS(v); v != "" {
				return v
			}
		}
	}
	return ""
}
