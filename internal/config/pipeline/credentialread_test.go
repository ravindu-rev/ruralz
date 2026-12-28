// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"strings"
	"testing"
)

// TestStageJCredentialReads covers the CEL half of RZ-CFG-057: a CEL field
// of a Policy on an ai Upstream that reads a credential header from
// request.headers by a constant name, however it reads it and in any
// letter case, is one finding per field and name at the PolicyRef, with the
// field as a related location. Any other header, a computed name and a
// response header are no finding; nor is a field that does not check, which
// has its own.
func TestStageJCredentialReads(t *testing.T) {
	// header returns a headers Policy whose one valueExpression is at line
	// 11, column 28 of p.yaml.
	header := func(value string) string {
		return policyDoc("p", "headers", "  config:\n    request:\n      set:\n        - name: x-tenant\n          valueExpression: '"+value+"'\n")
	}
	finding := func(ptype, name, field string) string {
		return `u.yaml:15:14 error RZ-CFG-057 Upstream/llm spec.policies[name=p]: Policy "p" (` + ptype + `) reads the credential header "` + name +
			`" on an ai Upstream (an AIProvider's credentials alone authenticate to it) (read in p.yaml:` + field + `)`
	}
	tests := []struct {
		name, policy string
		want         []string
	}{
		{"index", header(`request.headers["authorization"]`), []string{finding("headers", "authorization", "11:28")}},
		{"selection in another letter case", header(`request.headers.Authorization`), []string{finding("headers", "Authorization", "11:28")}},
		{"an AWS header", header(`request.headers["X-Amz-Security-Token"]`), []string{finding("headers", "X-Amz-Security-Token", "11:28")}},
		{"a presence test", header(`has(request.headers.authorization) ? "a" : "b"`), []string{finding("headers", "authorization", "11:28")}},
		{
			"in, in the condition of a Policy", policyDoc("p", "headers", "  when: '\"x-api-key\" in request.headers'\n  config:\n    request:\n      remove: [x-a]\n"),
			[]string{finding("headers", "x-api-key", "7:9")},
		},
		{
			"several fields and names", policyDoc("p", "transform.request", "  when: request.headers[\"authorization\"] != \"\"\n  config:\n    set:\n"+
				"      - {target: header, name: x-a, valueExpression: 'request.headers[\"x-goog-api-key\"] + request.headers[\"x-api-key\"]'}\n"+
				"      - {target: body, name: user, valueExpression: 'request.headers[\"authorization\"]'}\n"),
			[]string{
				finding("transform.request", "authorization", "11:53"),
				finding("transform.request", "authorization", "7:9"),
				finding("transform.request", "x-api-key", "10:54"),
				finding("transform.request", "x-goog-api-key", "10:54"),
			},
		},
		{"a response header", policyDoc("p", "headers", "  when: response.headers[\"authorization\"] == \"\"\n  config:\n    response:\n      remove: [x-a]\n"), nil},
		{"another header", header(`request.headers["x-tenant-of"]`), nil},
		{"a computed name", header(`request.headers["x-" + request.method]`), nil},
		{"no header", header(`consumer == null ? "none" : consumer.name`), nil},
		{"a Policy that no Phase runs", policyDoc("p", "headers", "  when: request.headers[\"authorization\"] != \"\"\n  config: {}\n"), []string{finding("headers", "authorization", "7:9")}},
		{
			"a field that does not check", header(`request.headers["authorization"] + 1`),
			[]string{`p.yaml:11:62 error RZ-CFG-014 Policy/p spec.config.request.set[name=x-tenant].valueExpression: CEL headers config.request.set[].valueExpression: found no matching overload for '_+_' applied to '(string, int)' (attached at u.yaml:15:14)`},
		},
	}
	p := newPipeline(t, Options{})
	ai := strings.Replace(modelDocs, "  ai: {surface", "  policies: [{name: p}]\n  ai: {surface", 1)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, p, bundle(map[string]string{
				"ruralz.yaml": gatewayDoc,
				"u.yaml":      docs(upstreamDoc("orders"), ai),
				"p.yaml":      tc.policy,
				"r.yaml":      routeDoc("chat", "llm", ""),
			}), Request{})
			wantTexts(t, tc.name, res.Diagnostics, tc.want...)
		})
	}
}

// reader returns the ai Upstream name, which attaches the Policy p.
func reader(name string) string {
	upstream, _, _ := strings.Cut(modelDocs, "---")
	return strings.Replace(strings.Replace(upstream, "  ai: {surface", "  policies: [{name: p}]\n  ai: {surface", 1), "name: llm", "name: "+name, 1)
}

// TestStageJCredentialReadsByUpstream covers which attachments the CEL half
// of RZ-CFG-057 reads: every ai Upstream that attaches the Policy, a Route
// reaching it or not, and no http Upstream, Route or Gateway, where a
// Policy may read what the client sent.
func TestStageJCredentialReadsByUpstream(t *testing.T) {
	reads := policyDoc("p", "headers", "  config:\n    request:\n      set:\n        - name: x-tenant\n          valueExpression: request.headers[\"authorization\"]\n")
	res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
		"ruralz.yaml": gatewayDoc + "  policies:\n    - name: p\n",
		"ai.yaml":     modelDocs,
		"u.yaml":      docs(reader("reached"), reader("unreached"), upstreamDoc("orders")+"  policies:\n    - name: p\n"),
		"p.yaml":      reads,
		"r.yaml":      docs(routeDoc("chat", "reached", ""), routeDoc("a", "orders", ""), routeDoc("plain", "llm", "")),
	}), Request{})
	const tail = `spec.policies[name=p]: Policy "p" (headers) reads the credential header "authorization" on an ai Upstream (an AIProvider's credentials alone authenticate to it) (read in p.yaml:11:28)`
	wantTexts(t, "run", res.Diagnostics, "u.yaml:6:14 error RZ-CFG-057 Upstream/reached "+tail, "u.yaml:14:14 error RZ-CFG-057 Upstream/unreached "+tail)
}

// TestStageJCredentialReadsOncePerRun covers a Policy that many ai
// Upstreams attach: its fields are read once per run, so the work of the
// rule grows with the Bundle and not with Upstreams times Policy size.
func TestStageJCredentialReadsOncePerRun(t *testing.T) {
	policy := policyDoc("p", "headers", "  config:\n    request:\n      set:\n        - name: x-tenant\n          valueExpression: request.headers[\"x-tenant-of\"]\n")
	c := &countingCEL{Compiler: newPipeline(t, Options{}).cel}
	p := newPipeline(t, Options{CEL: c, Workers: 1})
	upstreams := make([]string, 50)
	for i := range upstreams {
		upstreams[i] = reader("llm-" + string(rune('a'+i/26)) + string(rune('a'+i%26)))
	}
	res := run(t, p, bundle(map[string]string{"ruralz.yaml": gatewayDoc, "ai.yaml": modelDocs, "u.yaml": docs(upstreams...), "p.yaml": policy}), Request{})
	wantClean(t, "run", res.Diagnostics)
	if n := c.n.Load(); n != 1 {
		t.Errorf("the one CEL field was read %d times, want once", n)
	}
}
