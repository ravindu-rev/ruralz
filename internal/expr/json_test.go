// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// jsonValue is a Value over a decoded JSON tree, as the CEL
// implementation's are.
type jsonValue struct {
	tree any
	err  error
}

func (v jsonValue) IsNull() bool                          { return v.tree == nil }
func (v jsonValue) AppendBody(dst []byte) ([]byte, error) { return dst, nil }
func (v jsonValue) Native() (any, error)                  { return v.tree, v.err }

// document is a jsonValue that gives its tree for reading in place, and counts
// how often it is copied.
type document struct {
	jsonValue
	copies *int
}

func (d document) Tree() any { return d.tree }

func (d document) Native() (any, error) {
	*d.copies++
	return d.jsonValue.Native()
}

// tree decodes text as the CEL implementation does, numbers as
// json.Number.
func tree(t *testing.T, text string) any {
	t.Helper()
	var v any
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestBaseJSON covers the JSON form of the base variables: every field as
// CEL reads it, request.body only with withBody, null consumer and auth.
func TestBaseJSON(t *testing.T) {
	r := &Request{
		Method: "POST", Scheme: "https", Host: "api.shop.example", Path: "/v1/orders/42",
		PathParams: []Param{{Name: "id", Value: "42", Raw: "42"}, {Name: "id", Value: "x", Raw: "x"}, {Name: "q", Value: "a b", Raw: "a%20b"}},
		Header:     http.Header{"X-Tenant": {"acme", "beta"}, "Host": {"api.shop.example"}, "x-lower": {"1"}},
		Body:       jsonValue{tree: tree(t, `{"amount": 250}`)},
	}
	r.SetRawQuery("a=1&a=2&b=x%20y")
	v := &Vars{
		Request:  r,
		Source:   &Source{IP: netip.MustParseAddr("::ffff:192.0.2.1"), Port: 443, TLSVersion: tls.VersionTLS13, ClientCertSubject: "CN=a"},
		Route:    &Route{Name: "orders", Labels: map[string]string{"team": "core"}},
		Consumer: &Consumer{Name: "acme", Tier: "gold", Tags: []string{"beta"}, Quotas: []string{"daily"}},
		Auth:     &Auth{Method: "jwt", Claims: jsonValue{tree: tree(t, `{"sub": "u1", "n": 1.5}`)}},
	}
	got, err := BaseJSON(v, true)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"request": map[string]any{
			"method": "POST", "scheme": "https", "host": "api.shop.example", "path": "/v1/orders/42",
			"pathParams":    map[string]any{"id": "42", "q": "a b"},
			"rawPathParams": map[string]any{"id": "42", "q": "a%20b"},
			"query":         map[string]any{"a": "1,2", "b": "x y"},
			"headers":       map[string]any{"x-tenant": "acme, beta", "x-lower": "1"},
			"body":          map[string]any{"amount": json.Number("250")},
		},
		"source":   map[string]any{"ip": "192.0.2.1", "port": json.Number("443"), "tlsVersion": "1.3", "clientCertSubject": "CN=a"},
		"route":    map[string]any{"name": "orders", "labels": map[string]any{"team": "core"}},
		"consumer": map[string]any{"name": "acme", "tier": "gold", "tags": []any{"beta"}, "labels": map[string]any{}, "quotas": []any{"daily"}},
		"auth":     map[string]any{"method": "jwt", "claims": map[string]any{"sub": "u1", "n": json.Number("1.5")}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BaseJSON =\n%#v\nwant\n%#v", got, want)
	}

	// Without the body, request.body is absent; a body that is not
	// available reads as null.
	got, _ = BaseJSON(v, false)
	if _, ok := got["request"].(map[string]any)["body"]; ok {
		t.Error("request.body is present without withBody")
	}
	r.Body = nil
	got, _ = BaseJSON(v, true)
	if b, ok := got["request"].(map[string]any)["body"]; !ok || b != nil {
		t.Errorf("request.body = %v, %v, want null", b, ok)
	}

	// Before auth, consumer and auth are null; no variables at all are
	// all null.
	got, _ = BaseJSON(&Vars{Request: r}, false)
	if got["consumer"] != nil || got["auth"] != nil || got["source"] != nil || got["route"] != nil {
		t.Errorf("BaseJSON before auth = %v", got)
	}
	got, _ = BaseJSON(nil, true)
	if len(got) != 5 || got["request"] != nil {
		t.Errorf("BaseJSON(nil) = %v", got)
	}

	// A method without claims has the empty claims map; a Value that does
	// not convert is the error.
	got, _ = BaseJSON(&Vars{Auth: &Auth{Method: "api-key"}}, false)
	if c := got["auth"].(map[string]any)["claims"]; !reflect.DeepEqual(c, map[string]any{}) {
		t.Errorf("claims = %v, want {}", c)
	}
	// The trees of a body and of claims that give them are read in place, so that
	// they are not there twice.
	copies := 0
	body, claims := map[string]any{"a": "b"}, map[string]any{"sub": "u"}
	got, err = BaseJSON(&Vars{
		Request: &Request{Body: document{jsonValue{tree: body}, &copies}},
		Auth:    &Auth{Method: "jwt", Claims: document{jsonValue{tree: claims}, &copies}},
	}, true)
	if err != nil || copies != 0 {
		t.Errorf("BaseJSON = %v after %d copies, want none", err, copies)
	}
	body["probe"], claims["probe"] = true, true
	if got["request"].(map[string]any)["body"].(map[string]any)["probe"] != true || got["auth"].(map[string]any)["claims"].(map[string]any)["probe"] != true {
		t.Errorf("BaseJSON = %v, want the trees themselves", got)
	}
	bad := errors.New("bad value")
	if _, err := BaseJSON(&Vars{Auth: &Auth{Method: "jwt", Claims: jsonValue{err: bad}}}, false); !errors.Is(err, bad) {
		t.Errorf("BaseJSON = %v, want the claims' error", err)
	}
}
