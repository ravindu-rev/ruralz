// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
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
	return Whole().BaseJSON(v, withBody)
}

// BaseJSON returns the part p of what the function BaseJSON returns, and makes nothing
// else: the claims of a token, say, are not looked at where p does not hold them.
func (p *Excerpt) BaseJSON(v *Vars, withBody bool) (map[string]any, error) {
	if v == nil {
		v = &Vars{}
	}
	return p.object([]string{"request", "source", "route", "consumer", "auth"}, func(name string, p *Excerpt) (any, error) {
		switch {
		case name == "request" && v.Request != nil:
			return requestJSON(v.Request, p, withBody)
		case name == "source" && v.Source != nil:
			return sourceJSON(v.Source, p)
		case name == "route" && v.Route != nil:
			return routeJSON(v.Route, p)
		case name == "consumer" && v.Consumer != nil:
			return consumerJSON(v.Consumer, p)
		case name == "auth" && v.Auth != nil:
			return authJSON(v.Auth, p)
		default:
			return nil, nil
		}
	})
}

// requestJSON is the part p of request as BaseJSON writes it.
func requestJSON(r *Request, p *Excerpt, withBody bool) (map[string]any, error) {
	names := []string{"method", "scheme", "host", "path", "pathParams", "rawPathParams", "query", "headers", "body"}
	if !withBody {
		names = names[:len(names)-1]
	}
	return p.object(names, func(name string, p *Excerpt) (any, error) {
		switch name {
		case "method":
			return r.Method, nil
		case "scheme":
			return r.Scheme, nil
		case "host":
			return r.Host, nil
		case "path":
			return r.Path, nil
		case "pathParams":
			return pathParams(r.PathParams, p, func(c *Param) string { return c.Value }), nil
		case "rawPathParams":
			return pathParams(r.PathParams, p, func(c *Param) string { return c.Raw }), nil
		case "query":
			return stringMap(r.Query(), p), nil
		case "headers":
			return requestHeaders(r.Header, p), nil
		default:
			if r.Body == nil {
				return nil, nil
			}
			body, err := treeOf(r.Body)
			if err != nil {
				return nil, fmt.Errorf("expr: request.body: %w", err)
			}
			return p.Of(body), nil
		}
	})
}

// sourceJSON is the part p of source as BaseJSON writes it.
func sourceJSON(s *Source, p *Excerpt) (map[string]any, error) {
	return p.object([]string{"ip", "port", "tlsVersion", "clientCertSubject"}, func(name string, _ *Excerpt) (any, error) {
		switch name {
		case "ip":
			return ipString(s), nil
		case "port":
			return json.Number(strconv.Itoa(s.Port)), nil
		case "tlsVersion":
			return tlsVersion(s.TLSVersion), nil
		default:
			return s.ClientCertSubject, nil
		}
	})
}

// routeJSON is the part p of route as BaseJSON writes it.
func routeJSON(r *Route, p *Excerpt) (map[string]any, error) {
	return p.object([]string{"name", "labels"}, func(name string, p *Excerpt) (any, error) {
		if name == "name" {
			return r.Name, nil
		}
		return stringMap(r.Labels, p), nil
	})
}

// consumerJSON is the part p of consumer as BaseJSON writes it.
func consumerJSON(c *Consumer, p *Excerpt) (map[string]any, error) {
	return p.object([]string{"name", "tier", "tags", "labels", "quotas"}, func(name string, p *Excerpt) (any, error) {
		switch name {
		case "name":
			return c.Name, nil
		case "tier":
			return c.Tier, nil
		case "tags":
			return p.Of(stringList(c.Tags)), nil
		case "labels":
			return stringMap(c.Labels, p), nil
		default:
			return p.Of(stringList(c.Quotas)), nil
		}
	})
}

// authJSON is the part p of auth as BaseJSON writes it: a method without claims has an
// empty object of them.
func authJSON(a *Auth, p *Excerpt) (map[string]any, error) {
	return p.object([]string{"method", "claims"}, func(name string, p *Excerpt) (any, error) {
		if name == "method" {
			return a.Method, nil
		}
		var claims any
		if a.Claims != nil {
			var err error
			if claims, err = treeOf(a.Claims); err != nil {
				return nil, fmt.Errorf("expr: auth.claims: %w", err)
			}
		}
		if claims == nil {
			return map[string]any{}, nil
		}
		return p.Of(claims), nil
	})
}

// treeOf returns v as a JSON tree for reading: the tree that it is made of, or
// else a new one.
func treeOf(v Value) (any, error) {
	if t, ok := v.(Tree); ok {
		return t.Tree(), nil
	}
	return v.Native()
}

// pathParams is the part p of the captures of the path, the text of each by value: of two
// with one name the first wins, as in CEL.
func pathParams(params []Param, p *Excerpt, value func(*Param) string) map[string]any {
	out := make(map[string]any, len(params))
	for i := range params {
		name := params[i].Name
		if _, dup := out[name]; !dup && p.Has(name) {
			out[name] = value(&params[i])
		}
	}
	return out
}

// requestHeaders is the part p of request.headers: lowercased names, each the field
// JoinedHeader reads, Host left out.
func requestHeaders(h http.Header, p *Excerpt) map[string]any {
	names := make([]string, 0, max(len(h), len(p.members)))
	for name := range p.members {
		if name == strings.ToLower(name) {
			names = append(names, name)
		}
	}
	if p.whole {
		names = names[:0]
		for k := range h {
			names = append(names, strings.ToLower(k))
		}
	}
	out := make(map[string]any, len(names))
	for _, name := range names {
		if val, ok := JoinedHeader(h, name); ok && name != "host" {
			out[name] = val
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

// stringMap is the part p of m as a JSON object; nil is the empty object.
func stringMap(m map[string]string, p *Excerpt) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if p.Has(k) {
			out[k] = v
		}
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
