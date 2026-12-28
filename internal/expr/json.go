// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// BaseJSON returns the base variables request, source, route, consumer and
// auth as JSON values, each as CEL reads it: the input of an authz.opa
// Policy, and the context of an authz.cedar one
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas").
// Values are map[string]any, []any, string, json.Number, bool or nil:
// consumer and auth are nil, JSON null, where CEL reads null; request.body
// is present only with withBody, as the decoded JSON body, null when the
// body is not available or not JSON. Headers have lowercased names, a
// repeated field joined by ", " and no Host, as request.headers; query
// parameters are percent-decoded with a repeated parameter joined by ",".
// The maps are new on every call, except those of the body and the claims: a
// Value that has its tree (Tree) is read in place, so that a large body is not
// there twice, and the caller never modifies what BaseJSON returns. An error is
// a Value that cannot be converted.
func BaseJSON(v *Vars, withBody bool) (map[string]any, error) {
	out := map[string]any{"request": nil, "source": nil, "route": nil, "consumer": nil, "auth": nil}
	if v == nil {
		return out, nil
	}
	if r := v.Request; r != nil {
		req, err := requestJSON(r, withBody)
		if err != nil {
			return nil, err
		}
		out["request"] = req
	}
	if s := v.Source; s != nil {
		out["source"] = map[string]any{
			"ip":                ipString(s),
			"port":              json.Number(fmt.Sprint(s.Port)),
			"tlsVersion":        tlsVersion(s.TLSVersion),
			"clientCertSubject": s.ClientCertSubject,
		}
	}
	if r := v.Route; r != nil {
		out["route"] = map[string]any{"name": r.Name, "labels": stringMap(r.Labels)}
	}
	if c := v.Consumer; c != nil {
		out["consumer"] = map[string]any{
			"name": c.Name, "tier": c.Tier, "tags": stringList(c.Tags), "labels": stringMap(c.Labels), "quotas": stringList(c.Quotas),
		}
	}
	if a := v.Auth; a != nil {
		claims := any(map[string]any{})
		if a.Claims != nil {
			n, err := treeOf(a.Claims)
			if err != nil {
				return nil, fmt.Errorf("expr: auth.claims: %w", err)
			}
			if n != nil {
				claims = n
			}
		}
		out["auth"] = map[string]any{"method": a.Method, "claims": claims}
	}
	return out, nil
}

// requestJSON is request as BaseJSON writes it.
func requestJSON(r *Request, withBody bool) (map[string]any, error) {
	params := make(map[string]any, len(r.PathParams))
	raw := make(map[string]any, len(r.PathParams))
	for _, p := range r.PathParams {
		// The first capture of a name wins, as in CEL.
		if _, dup := params[p.Name]; !dup {
			params[p.Name], raw[p.Name] = p.Value, p.Raw
		}
	}
	query := map[string]any{}
	for k, val := range r.Query() {
		query[k] = val
	}
	req := map[string]any{
		"method": r.Method, "scheme": r.Scheme, "host": r.Host, "path": r.Path,
		"pathParams": params, "rawPathParams": raw, "query": query, "headers": requestHeaders(r.Header),
	}
	if withBody {
		var body any
		if r.Body != nil {
			n, err := treeOf(r.Body)
			if err != nil {
				return nil, fmt.Errorf("expr: request.body: %w", err)
			}
			body = n
		}
		req["body"] = body
	}
	return req, nil
}

// treeOf returns v as a JSON tree for reading: the tree that it is made of, or
// else a new one.
func treeOf(v Value) (any, error) {
	if t, ok := v.(Tree); ok {
		return t.Tree(), nil
	}
	return v.Native()
}

// requestHeaders is request.headers: lowercased names in ascending byte
// order, each the field JoinedHeader reads, Host left out.
func requestHeaders(h http.Header) map[string]any {
	out := make(map[string]any, len(h))
	names := make([]string, 0, len(h))
	for k := range h {
		if n := strings.ToLower(k); n != "host" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range slices.Compact(names) {
		if val, ok := JoinedHeader(h, n); ok {
			out[n] = val
		}
	}
	return out
}

// ipString is source.ip: IPv4-mapped IPv6 unmapped, IPv6 in RFC 5952 form
// without a zone, "" for no address.
func ipString(s *Source) string {
	if !s.IP.IsValid() {
		return ""
	}
	return s.IP.Unmap().WithZone("").String()
}

// tlsVersion is source.tlsVersion: "1.2" or "1.3", "" on cleartext.
func tlsVersion(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "1.3"
	case tls.VersionTLS12:
		return "1.2"
	default:
		return ""
	}
}

// stringMap converts m to a JSON object; nil is the empty object.
func stringMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// stringList converts l to a JSON array; nil is the empty array.
func stringList(l []string) []any {
	out := make([]any, len(l))
	for i, v := range l {
		out[i] = v
	}
	return out
}
