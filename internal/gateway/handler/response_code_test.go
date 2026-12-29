// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestResponseCode covers CEL response.code in onResponse
// (docs/architecture/02-configuration-model.md "Variables"), in a value and in a when: it
// is the code of an answer that the Node makes, whatever makes it and whatever the
// protocol of its Route, as the access record has it. It is empty for what an Upstream
// answers or the Response Cache keeps, and for an answer of the Node without a code. The
// Policies behind one that has put an error in the place of the response read the code of
// that error.
func TestResponseCode(t *testing.T) {
	to := func(name, upstream string, policies ...string) string {
		spec := "  match:\n    path:\n      prefix: /" + name + "/\n  upstreams:\n    - name: " + upstream + "\n"
		if len(policies) > 0 {
			spec += attached(policies...)
		}
		return resource("Route", name, spec)
	}
	n := newServed(t, nil, func(s sent) reply {
		switch s.uri {
		case "/any/busy":
			return reply{status: http.StatusServiceUnavailable, body: `{"code":"RZ-UP-003"}`}
		case "/any/gone":
			return reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
		default:
			return reply{status: http.StatusOK, header: http.Header{"Cache-Control": {"max-age=60"}}, body: "ok"}
		}
	})
	n.apply(
		nil, edge(attached("name", "mark")),
		policy("name", v1alpha1.PolicyTypeHeaders, `{response: {set: [{name: X-Code, valueExpression: "'<' + response.code + '>'"}]}}`, ""),
		policy("mark", v1alpha1.PolicyTypeHeaders, `{response: {set: [{name: X-Failed, valueExpression: response.code}]}}`, "  when: response.code != ''\n"),
		policy("key", v1alpha1.PolicyTypeAuthAPIKey, `{header: x-api-key}`, ""),
		policy("page", v1alpha1.PolicyTypeCORS, `{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`, ""),
		policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""),
		policy("fails", v1alpha1.PolicyTypeHeaders, `{response: {set: [{name: X-Fails, valueExpression: "response.headers['x-missing']"}]}}`, ""),
		resource("Upstream", "orders", "  protocol: http\n  endpoints:\n    - address: \"orders.example:80\"\n  retries:\n    attempts: 0\n"),
		resource("Upstream", "chat", "  protocol: websocket\n  endpoints:\n    - address: \"chat.example:80\"\n"),
		graphUpstream("shop", ""), graphRoute("graphql", ""),
		to("any", "orders"), to("chat", "chat"), to("keyed", "orders", "key"), to("page", "orders", "page"), to("kept", "orders", "keep"), to("failing", "orders", "fails"),
		resource("Route", "moved", "  match:\n    path:\n      prefix: /moved/\n  redirect:\n    path: /any/ok\n"),
	)
	preflight := []string{"Access-Control-Request-Method", http.MethodGet, "Origin"}
	for _, tt := range []struct {
		name, method, target, body string
		fields                     []string
		status                     int
		code                       string
		// sent is how many requests an Upstream gets, and kept waits first until the
		// Response Cache has the answer.
		sent int
		kept bool
	}{
		{name: "a response of the Upstream", target: "/any/ok", status: http.StatusOK, sent: 1},
		{name: "an error of the Upstream that names a code", target: "/any/busy", status: http.StatusServiceUnavailable, sent: 1},
		{name: "a response for the Response Cache", target: "/kept/ok", status: http.StatusOK, sent: 1},
		{name: "a response of the Response Cache", target: "/kept/ok", status: http.StatusOK, kept: true},
		{name: "a redirect", target: "/moved/", status: http.StatusFound},
		{name: "a preflight", method: http.MethodOptions, target: "/page/", fields: append(slices.Clone(preflight), "https://shop.example"), status: http.StatusNoContent},

		{name: "a refused preflight", method: http.MethodOptions, target: "/page/", fields: append(slices.Clone(preflight), "https://evil.example"), status: http.StatusForbidden, code: "RZ-RT-008"},
		{name: "a refusal of a Policy", target: "/keyed/", status: http.StatusUnauthorized, code: "RZ-AUTH-001"},
		{name: "an Upstream that nobody reaches", target: "/any/gone", status: http.StatusBadGateway, code: "RZ-UP-001", sent: 1},
		{name: "the error in the place of a response", target: "/failing/", status: http.StatusBadGateway, code: "RZ-RT-012", sent: 1},
		{name: "a GraphQL request without an operation", method: http.MethodPost, target: "/graphql", body: `{"query":"{"}`, fields: []string{"Content-Type", "application/json"}, status: http.StatusBadRequest, code: "RZ-RT-033"},
		{name: "a request that begins no session", target: "/chat/", status: http.StatusUpgradeRequired, code: "RZ-RT-030"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.kept {
				n.stored(tt.target)
			}
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			res := n.do(n.request(method, tt.target, tt.body, tt.fields...))
			var failed []string
			if tt.code != "" {
				failed = []string{tt.code}
			}
			got := res.Header()
			if res.Code != tt.status || !slices.Equal(got["X-Code"], []string{"<" + tt.code + ">"}) || !slices.Equal(got["X-Failed"], failed) {
				t.Errorf("answered %d %q with X-Code %q and X-Failed %q, want %d and the code %q", res.Code, res.Body, got["X-Code"], got["X-Failed"], tt.status, tt.code)
			}
			if rec := n.last(); rec.Code != tt.code || rec.Status != tt.status {
				t.Errorf("the access record has %d %q, want %d %q", rec.Status, rec.Code, tt.status, tt.code)
			}
			if sent := n.ups.take(); len(sent) != tt.sent {
				t.Errorf("an Upstream got %+v, want %d requests", sent, tt.sent)
			}
		})
	}
}
