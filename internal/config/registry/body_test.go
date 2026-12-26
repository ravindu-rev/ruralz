// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"errors"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for TransformBody, GatesRequest and GatesResponse: which
// attachments gate the body they act on
// (docs/architecture/03-data-plane.md "Transform Policies",
// docs/architecture/02-configuration-model.md "Body buffering and limits")
// and which run while it streams on.

// fakeRefs answers References from a table of sources and records every
// site it was asked at.
type fakeRefs struct {
	refs  map[string]expr.Refs
	errs  map[string]error
	sites []expr.Site
}

func (f *fakeRefs) References(site expr.Site, src string) (expr.Refs, error) {
	f.sites = append(f.sites, site)
	if err := f.errs[src]; err != nil {
		return expr.Refs{}, err
	}
	return f.refs[src], nil
}

// bodyRefs returns a fakeRefs where readsReq reads request.body and
// readsResp reads response.body.
func bodyRefs() *fakeRefs {
	return &fakeRefs{
		refs: map[string]expr.Refs{
			"readsReq":  {Vars: expr.VarRequest, RequestBody: true},
			"readsResp": {Vars: expr.VarResponse, ResponseBody: true},
			"plain":     {Vars: expr.VarRequest},
		},
		errs: map[string]error{"broken": errors.New("does not compile")},
	}
}

// TestTransformBodyNeeds checks every gate trigger of a transform config
// and the transforms that run ungated.
func TestTransformBodyNeeds(t *testing.T) {
	req, resp := v1alpha1.PolicyTypeTransformRequest, v1alpha1.PolicyTypeTransformResponse
	cases := []struct {
		name  string
		typ   v1alpha1.PolicyType
		scope phase.Scope
		js    string
		want  bool
	}{
		{"request body", req, rt, `{"body":"plain"}`, true},
		{"request arrayOps", req, gw, `{"arrayOps":[{"op":"delete","from":"a"}]}`, true},
		{"request replace without path", req, ups, `{"replace":[{"pattern":"a"}]}`, true},
		{"request replace with path", req, rt, `{"replace":[{"path":"a","pattern":"a"}]}`, true},
		{"request set with target body", req, rt, `{"set":[{"target":"body","name":"a","valueExpression":"plain"}]}`, true},
		{"request remove with target body", req, rt, `{"remove":[{"target":"body","name":"a"}]}`, true},
		{"request header set reading request.body", req, rt, `{"set":[{"target":"header","name":"x","valueExpression":"readsReq"}]}`, true},
		{"request query set reading request.body", req, gw, `{"set":[{"target":"query","name":"q","valueExpression":"readsReq"}]}`, true},
		{"request path set reading request.body", req, rt, `{"set":[{"target":"path","valueExpression":"readsReq"}]}`, true},
		{"request header set reading request.body at Upstream", req, ups, `{"set":[{"target":"header","name":"x","valueExpression":"readsReq"}]}`, true},
		{"request header, query and path without a body read", req, rt, `{"set":[{"target":"header","name":"x","valueExpression":"plain"},{"target":"query","name":"q","valueExpression":"plain"},{"target":"path","valueExpression":"plain"}],"remove":[{"target":"header","name":"y"},{"target":"query","name":"z"}]}`, false},
		{"request contentType only", req, rt, `{"contentType":"text/plain"}`, false},
		{"request empty", req, rt, `{}`, false},
		{"request CEL that does not compile", req, rt, `{"set":[{"target":"header","name":"x","valueExpression":"broken"}]}`, false},
		{"response body", resp, rt, `{"body":"plain"}`, true},
		{"response arrayOps at Upstream", resp, ups, `{"arrayOps":[{"op":"move","from":"a","to":"b"}]}`, true},
		{"response set with target body", resp, gw, `{"set":[{"target":"body","name":"a","valueExpression":"plain"}]}`, true},
		{"response remove with target body", resp, rt, `{"remove":[{"target":"body","name":"a"}]}`, true},
		{"response replace", resp, rt, `{"replace":[{"pattern":"a","literal":true}]}`, true},
		{"response header set reading response.body", resp, rt, `{"set":[{"target":"header","name":"x","valueExpression":"readsResp"}]}`, true},
		{"response header set reading only request.body", resp, rt, `{"set":[{"target":"header","name":"x","valueExpression":"readsReq"}]}`, false},
		{"response header operations without a body read", resp, ups, `{"set":[{"target":"header","name":"x","valueExpression":"plain"}],"remove":[{"target":"header","name":"y"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New().TransformBody(Attachment{Policy: policy("tr", tc.typ), Config: decode(t, tc.typ, tc.js), Scope: tc.scope}, bodyRefs())
			if err != nil || got != tc.want {
				t.Errorf("TransformBody = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestTransformBodySites checks the site each valueExpression is asked
// at: its type's value place, the attachment's scope and the string result
// of a header, query or path entry.
func TestTransformBodySites(t *testing.T) {
	refs := bodyRefs()
	cfg := decode(t, v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"query","name":"q","valueExpression":"plain"}]}`)
	if _, err := New().TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: cfg, Scope: ups}, refs); err != nil {
		t.Fatal(err)
	}
	want := expr.Site{Place: expr.PlaceTransformRequestValue, Scope: ups, PolicyType: v1alpha1.PolicyTypeTransformRequest, Result: expr.ResultString}
	if len(refs.sites) != 1 || refs.sites[0].Place != want.Place || refs.sites[0].Scope != want.Scope ||
		refs.sites[0].PolicyType != want.PolicyType || refs.sites[0].Result != want.Result {
		t.Errorf("sites = %+v, want one %+v", refs.sites, want)
	}
	refs = bodyRefs()
	cfg = decode(t, v1alpha1.PolicyTypeTransformResponse, `{"set":[{"target":"header","name":"x","valueExpression":"plain"}]}`)
	if _, err := New().TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformResponse), Config: cfg, Scope: rt}, refs); err != nil {
		t.Fatal(err)
	}
	if len(refs.sites) != 1 || refs.sites[0].Place != expr.PlaceTransformResponseValue || refs.sites[0].Scope != rt {
		t.Errorf("response sites = %+v", refs.sites)
	}
}

// TestTransformBodyWithCompiler checks TransformBody against the CEL
// compiler itself, which implements CELRefs.
func TestTransformBodyWithCompiler(t *testing.T) {
	c := celtest.Compiler(t)
	for js, want := range map[string]bool{
		`{"set":[{"target":"header","name":"x","valueExpression":"string(request.body.total)"}]}`:       true,
		`{"set":[{"target":"header","name":"x","valueExpression":"request.headers[\"x-a\"]"}]}`:         false,
		`{"set":[{"target":"path","valueExpression":"\"/v2\" + request.path"}]}`:                        false,
		`{"set":[{"target":"query","name":"u","valueExpression":"upstream.name + request.body.kind"}]}`: true,
	} {
		cfg := decode(t, v1alpha1.PolicyTypeTransformRequest, js)
		got, err := New().TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: cfg, Scope: ups}, c)
		if err != nil || got != want {
			t.Errorf("TransformBody(%s) at Upstream scope = %v, %v; want %v", js, got, err, want)
		}
	}
}

// TestTransformBodyErrors checks the programming errors: a CEL field to
// ask without CELRefs, a type that is not a transform, an unregistered
// type, a config of another type, a nil Policy and the zero scope.
func TestTransformBodyErrors(t *testing.T) {
	reg := New()
	withCEL := decode(t, v1alpha1.PolicyTypeTransformRequest, `{"set":[{"target":"header","name":"x","valueExpression":"plain"}]}`)
	if _, err := reg.TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: withCEL, Scope: rt}, nil); !errors.Is(err, ErrNoCELRefs) {
		t.Errorf("TransformBody without CELRefs = %v, want ErrNoCELRefs", err)
	}
	// Without a CEL field to ask, no CELRefs is needed.
	rewrites := decode(t, v1alpha1.PolicyTypeTransformRequest, `{"remove":[{"target":"body","name":"a"}]}`)
	if got, err := reg.TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: rewrites, Scope: rt}, nil); err != nil || !got {
		t.Errorf("TransformBody of a body rewrite without CELRefs = %v, %v; want true", got, err)
	}
	for name, a := range map[string]Attachment{
		"headers type":     {Policy: policy("h", v1alpha1.PolicyTypeHeaders), Scope: rt},
		"unknown type":     {Policy: policy("u", "transform.bogus"), Scope: rt},
		"other config":     {Policy: policy("tr", v1alpha1.PolicyTypeTransformResponse), Config: withCEL, Scope: rt},
		"nil Policy":       {Scope: rt},
		"no scope":         {Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: withCEL},
		"typed nil config": {Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Config: (*v1alpha1.TransformResponseConfig)(nil), Scope: rt},
	} {
		if _, err := reg.TransformBody(a, bodyRefs()); err == nil {
			t.Errorf("%s: TransformBody succeeded", name)
		}
	}
	if _, err := reg.TransformBody(Attachment{Policy: policy("u", "transform.bogus"), Scope: rt}, bodyRefs()); !errors.Is(err, ErrUnknownType) {
		t.Errorf("unknown type: %v, want ErrUnknownType", err)
	}
	// A nil config reads as an empty one.
	if got, err := reg.TransformBody(Attachment{Policy: policy("tr", v1alpha1.PolicyTypeTransformRequest), Scope: rt}, nil); err != nil || got {
		t.Errorf("TransformBody of a nil config = %v, %v; want false", got, err)
	}
}

// gated is an attachment of a type and config at a scope, the Phases it
// runs in and whether it reads a body whole.
type gated struct {
	name   string
	typ    v1alpha1.PolicyType
	scope  phase.Scope
	js     string // spec.config, "" for a nil one
	when   string
	phases phase.Set
	want   bool
}

func (g gated) attachment(t *testing.T) Attachment {
	t.Helper()
	p := policy("p", g.typ)
	p.Spec.When = g.when
	a := Attachment{Policy: p, Scope: g.scope}
	if g.js != "" {
		a.Config = decode(t, g.typ, g.js)
	}
	return a
}

// TestGatesRequest covers which attachments read the request body whole: a
// transform.request whose config needs it, at every scope and whatever its
// Phase; an auth.upstream-sigv4 that signs its payload, which is the
// default; and every other Policy that runs in onRequestBody, and no other.
func TestGatesRequest(t *testing.T) {
	const plainHeader = `{"set":[{"target":"header","name":"x","valueExpression":"plain"}]}`
	body, upReq := phase.Of(phase.OnRequestBody), phase.Of(phase.OnUpstreamRequest)
	for _, tc := range []gated{
		{"transform.request with a body", v1alpha1.PolicyTypeTransformRequest, rt, `{"body":"plain"}`, "", body, true},
		{"transform.request with a body at Upstream", v1alpha1.PolicyTypeTransformRequest, ups, `{"body":"plain"}`, "", upReq, true},
		{
			"transform.request reading the body into a header", v1alpha1.PolicyTypeTransformRequest, gw,
			`{"set":[{"target":"header","name":"x","valueExpression":"readsReq"}]}`, "", body, true,
		},
		{"transform.request of a header, in onRequestBody", v1alpha1.PolicyTypeTransformRequest, rt, plainHeader, "", body, false},
		{"auth.upstream-sigv4 by default", v1alpha1.PolicyTypeAuthUpstreamSigV4, ups, `{}`, "", upReq, true},
		{"auth.upstream-sigv4 without a config", v1alpha1.PolicyTypeAuthUpstreamSigV4, ups, "", "", upReq, true},
		{"auth.upstream-sigv4 signed", v1alpha1.PolicyTypeAuthUpstreamSigV4, ups, `{"payload":"signed"}`, "", upReq, true},
		{"auth.upstream-sigv4 unsigned", v1alpha1.PolicyTypeAuthUpstreamSigV4, ups, `{"payload":"unsigned"}`, "", upReq, false},
		{"validation.json-schema", v1alpha1.PolicyTypeValidationJSONSchema, rt, `{}`, "", body, true},
		{"plugin in onRequestBody", v1alpha1.PolicyTypePlugin, rt, "", "", body, true},
		{"plugin in onRequestHeaders", v1alpha1.PolicyTypePlugin, rt, "", "", phase.Of(phase.OnRequestHeaders), false},
		{"plugin in onChunk", v1alpha1.PolicyTypePlugin, rt, "", "", phase.Of(phase.OnChunk), false},
		{"transform.response with a body", v1alpha1.PolicyTypeTransformResponse, rt, `{"body":"plain"}`, "", phase.Of(phase.OnResponse), false},
		{"headers", v1alpha1.PolicyTypeHeaders, ups, `{}`, "", upReq, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New().GatesRequest(tc.attachment(t), tc.phases, bodyRefs())
			if err != nil || got != tc.want {
				t.Errorf("GatesRequest = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestGatesResponse covers which attachments read a response body whole: a
// transform.response whose config needs it or whose spec.when reads it, an
// auth.jwt-sign, and every other Policy that runs in
// onUpstreamResponseBody, and no other.
func TestGatesResponse(t *testing.T) {
	const plainHeader = `{"set":[{"target":"header","name":"x","valueExpression":"plain"}]}`
	resp, upResp := phase.Of(phase.OnResponse), phase.Of(phase.OnUpstreamResponseBody)
	for _, tc := range []gated{
		{"transform.response with a body", v1alpha1.PolicyTypeTransformResponse, rt, `{"body":"plain"}`, "", resp, true},
		{"transform.response with a body at Upstream", v1alpha1.PolicyTypeTransformResponse, ups, `{"body":"plain"}`, "", upResp, true},
		{
			"transform.response reading the body into a header", v1alpha1.PolicyTypeTransformResponse, gw,
			`{"set":[{"target":"header","name":"x","valueExpression":"readsResp"}]}`, "", resp, true,
		},
		{"transform.response of a header", v1alpha1.PolicyTypeTransformResponse, rt, plainHeader, "", resp, false},
		{"transform.response of a header, in onUpstreamResponseBody", v1alpha1.PolicyTypeTransformResponse, ups, plainHeader, "", upResp, false},
		{"transform.response whose when reads the body", v1alpha1.PolicyTypeTransformResponse, rt, plainHeader, "readsResp", resp, true},
		{"transform.response whose when reads the request body", v1alpha1.PolicyTypeTransformResponse, rt, plainHeader, "readsReq", resp, false},
		{"transform.response whose when does not compile", v1alpha1.PolicyTypeTransformResponse, rt, plainHeader, "broken", resp, false},
		{"auth.jwt-sign", v1alpha1.PolicyTypeAuthJWTSign, rt, `{}`, "", resp, true},
		{"plugin in onUpstreamResponseBody", v1alpha1.PolicyTypePlugin, ups, "", "", upResp, true},
		{"plugin in onResponse", v1alpha1.PolicyTypePlugin, rt, "", "", resp, false},
		{"plugin in onChunk", v1alpha1.PolicyTypePlugin, rt, "", "", phase.Of(phase.OnChunk), false},
		{"transform.request with a body", v1alpha1.PolicyTypeTransformRequest, rt, `{"body":"plain"}`, "", phase.Of(phase.OnRequestBody), false},
		{"headers whose when reads the body", v1alpha1.PolicyTypeHeaders, rt, `{}`, "readsResp", resp, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New().GatesResponse(tc.attachment(t), tc.phases, bodyRefs())
			if err != nil || got != tc.want {
				t.Errorf("GatesResponse = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestGatesResponseSite checks the site GatesResponse asks a spec.when at,
// against the CEL compiler itself: the when place, the attachment's scope,
// the type, and the first Phase it runs in, which tells what it may read.
func TestGatesResponseSite(t *testing.T) {
	refs := bodyRefs()
	g := gated{typ: v1alpha1.PolicyTypeTransformResponse, scope: rt, js: `{}`, when: "plain"}
	if _, err := New().GatesResponse(g.attachment(t), phase.Of(phase.OnResponse), refs); err != nil {
		t.Fatal(err)
	}
	if len(refs.sites) != 1 || refs.sites[0].Place != expr.PlacePolicyWhen || refs.sites[0].Scope != rt ||
		refs.sites[0].PolicyType != g.typ || refs.sites[0].FirstPhase != phase.OnResponse || !refs.sites[0].AI {
		t.Errorf("sites = %+v, want one at the when of a transform.response in onResponse", refs.sites)
	}
	c := celtest.Compiler(t)
	for when, want := range map[string]bool{`response.body.ok == true`: true, `response.status == 200`: false, `size(request.path) > 1`: false} {
		g.when = when
		if got, err := New().GatesResponse(g.attachment(t), phase.Of(phase.OnResponse), c); err != nil || got != want {
			t.Errorf("GatesResponse with when %q = %v, %v; want %v", when, got, err, want)
		}
	}
}

// TestGatesErrors covers the errors of GatesRequest and GatesResponse: a nil
// Policy, those of TransformBody, and a field to ask without CELRefs, a
// spec.when included, which no other type needs.
func TestGatesErrors(t *testing.T) {
	reg := New()
	if _, err := reg.GatesRequest(Attachment{Scope: rt}, 0, bodyRefs()); err == nil {
		t.Error("GatesRequest of a nil Policy succeeded")
	}
	if _, err := reg.GatesResponse(Attachment{Scope: rt}, 0, bodyRefs()); err == nil {
		t.Error("GatesResponse of a nil Policy succeeded")
	}
	const header = `{"set":[{"target":"header","name":"x","valueExpression":"plain"}]}`
	request := gated{typ: v1alpha1.PolicyTypeTransformRequest, scope: rt, js: header}
	response := gated{typ: v1alpha1.PolicyTypeTransformResponse, scope: rt, js: header}
	when := gated{typ: v1alpha1.PolicyTypeTransformResponse, scope: rt, js: `{}`, when: "plain"}
	if _, err := reg.GatesRequest(request.attachment(t), phase.Of(phase.OnRequestBody), nil); !errors.Is(err, ErrNoCELRefs) {
		t.Errorf("GatesRequest without CELRefs = %v, want ErrNoCELRefs", err)
	}
	for _, g := range []gated{response, when} {
		if _, err := reg.GatesResponse(g.attachment(t), phase.Of(phase.OnResponse), nil); !errors.Is(err, ErrNoCELRefs) {
			t.Errorf("GatesResponse of %+v without CELRefs = %v, want ErrNoCELRefs", g, err)
		}
	}
	other := gated{typ: v1alpha1.PolicyTypeHeaders, scope: rt, js: `{}`, when: "readsResp"}
	if got, err := reg.GatesResponse(other.attachment(t), phase.Of(phase.OnResponse), nil); err != nil || got {
		t.Errorf("GatesResponse of a headers Policy without CELRefs = %v, %v; want false", got, err)
	}
	wrong := request.attachment(t)
	wrong.Config = &v1alpha1.TransformResponseConfig{}
	if _, err := reg.GatesRequest(wrong, phase.Of(phase.OnRequestBody), bodyRefs()); err == nil {
		t.Error("GatesRequest of a config of another type succeeded")
	}
	wrong = response.attachment(t)
	wrong.Config = &v1alpha1.TransformRequestConfig{}
	if _, err := reg.GatesResponse(wrong, phase.Of(phase.OnResponse), bodyRefs()); err == nil {
		t.Error("GatesResponse of a config of another type succeeded")
	}
}
