// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
)

// The bodies of the test Policies: a prompt that joins text of the client to
// pieces of JSON, and one that builds a map.
const (
	textBody = `'{"model": "chat", "messages": [{"role": "user", "content": "' + request.body.question + '"}]}'`
	mapBody  = `{"model": "chat", "messages": [{"role": "user", "content": request.body.question}]}`
)

// transform returns a transform.request Policy document named name with the
// CEL expression body, none when it is "", and the YAML of config members
// after it, indented by four spaces.
func transform(name, body, tail string) string {
	doc := "  config:\n"
	if body != "" {
		doc += "    body: " + strconv.Quote(body) + "\n"
	}
	return policy(name, "transform.request", doc+tail)
}

// stepRoute returns a Route document named compare for POST requests whose
// composition has the steps steps, each a flow mapping, and that attaches
// policies.
func stepRoute(steps []string, policies ...string) string {
	doc := `apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: compare
spec:
  match:
    path: {exact: /compare}
    methods: [POST, PUT]
  composition:
    mode: aggregate
    steps:
`
	for _, s := range steps {
		doc += "      - " + s + "\n"
	}
	if len(policies) > 0 {
		doc += "  policies:\n"
	}
	for _, p := range policies {
		doc += "    - name: " + p + "\n"
	}
	return doc
}

// TestPromptRawText: a transform.request that writes text of a client as it
// is into the request of a model is a warning at its body or its replace
// entry, once for each, wherever the Policy is attached.
func TestPromptRawText(t *testing.T) {
	const (
		harm    = `, so text of a client can add messages to the prompt`
		body    = `Policy/ask spec.config.body: Policy "ask" writes as text what Route "chat" sends to ai Upstream "llm"` + harm + ` (a body that builds a map writes each value as one JSON value)`
		replace = `: Policy "ask" replaces matches in the raw body that Route "chat" sends to ai Upstream "llm"` + harm + ` (with path, only the string at that path changes)`
		byRoute = ` (attached to Route "chat" in ruralz.yaml)`
	)
	models := []string{aiProvider("eu", "eu"), aiModel("chat", "", candidate{"only", "eu", ""}), aiModel("other", "", candidate{"only", "eu", ""}), aiUpstream("other", "other")}
	llm, chat := aiUpstream("llm", "chat"), aiRoute("chat", "llm", "ask")
	attached := llm + "  policies: [{name: ask}]\n"
	tests := []struct {
		name    string
		gateway string
		docs    []string
		want    []string
	}{
		{
			name: "a text body on a Route", docs: []string{llm, chat, transform("ask", textBody, "")},
			want: []string{body + byRoute},
		},
		{
			name: "a text body on an ai Upstream", docs: []string{attached, aiRoute("chat", "llm"), transform("ask", textBody, "")},
			want: []string{body + ` (attached to Upstream "llm" in ruralz.yaml)`},
		},
		{
			name: "a text body on the Gateway", gateway: "  policies: [{name: ask}]\n",
			docs: []string{llm, aiRoute("chat", "llm"), transform("ask", textBody, "")},
			want: []string{body + ` (attached to Gateway "edge" in ruralz.yaml)`},
		},
		{
			name: "a text body on the Gateway that the Route excludes", gateway: "  policies: [{name: ask}]\n",
			docs: []string{llm, aiRoute("chat", "llm") + "  excludePolicies: [{name: ask}]\n", transform("ask", textBody, "")},
		},
		{
			name: "a body that builds a map", docs: []string{llm, chat, transform("ask", mapBody, "")},
		},
		{
			name: "a text body without text of a client", docs: []string{llm, chat, transform("ask", `'{"model": "chat", "messages": []}'`, "")},
		},
		{
			name: "a text in one branch",
			docs: []string{llm, chat, transform("ask", `has(request.body.question) ? dyn(`+textBody+`) : request.body`, "")},
			want: []string{body + byRoute},
		},
		{
			name: "entries that write JSON values",
			docs: []string{llm, chat, transform("ask", "", `    set:
      - {target: body, name: messages.0.content, valueExpression: '"Explain " + request.body.topic'}
      - {target: header, name: x-topic, valueExpression: string(request.body.topic)}
    remove: [{target: body, name: topic}]
`)},
		},
		{
			name: "a replacement in the raw body", docs: []string{llm, chat, transform("ask", "", "    replace: [{pattern: QUESTION, replacement: answer, literal: true}]\n")},
			want: []string{`Policy/ask spec.config.replace[0]` + replace + byRoute},
		},
		{
			name: "a replacement at a path",
			docs: []string{llm, chat, transform("ask", "", "    replace: [{path: messages.0.content, pattern: QUESTION, replacement: answer}]\n")},
		},
		{
			name: "a body and replacements",
			docs: []string{llm, chat, transform("ask", textBody, `    replace:
      - {pattern: a, replacement: b}
      - {path: model, pattern: a, replacement: b}
      - {pattern: c, replacement: d}
`)},
			want: []string{
				body + byRoute, `Policy/ask spec.config.replace[0]` + replace + byRoute, `Policy/ask spec.config.replace[2]` + replace + byRoute,
			},
		},
		{
			name: "a map and a replacement in what it writes",
			docs: []string{llm, chat, transform("ask", mapBody, "    replace: [{pattern: a, replacement: b}]\n")},
			want: []string{`Policy/ask spec.config.replace[0]` + replace + byRoute},
		},
		{
			name: "a Policy on several Routes",
			docs: []string{llm, aiRoute("talk", "llm", "ask"), chat, transform("ask", textBody, "")},
			want: []string{body + byRoute},
		},
		{
			name: "two Policies",
			docs: []string{llm, aiRoute("chat", "llm", "ask", "ask-again"), transform("ask", textBody, ""), transform("ask-again", "", "    replace: [{pattern: a, replacement: b}]\n")},
			want: []string{body + byRoute, strings.ReplaceAll(`Policy/ask spec.config.replace[0]`+replace, "ask", "ask-again") + byRoute},
		},
		{
			name: "a Policy that nothing attaches", docs: []string{llm, aiRoute("chat", "llm"), transform("ask", textBody, "")},
		},
		{
			name: "a Policy in front of another Upstream",
			docs: []string{llm, aiRoute("chat", "llm"), orders(), route("orders", "  policies: [{name: ask}]\n"), transform("ask", textBody, "    replace: [{pattern: a, replacement: b}]\n")},
		},
		{
			name: "a response that is written as text",
			docs: []string{llm, chat, policy("ask", "transform.response", "  config: {body: \"'{\\\"model\\\": \\\"' + request.path + '\\\"}'\", replace: [{pattern: a, replacement: b}]}\n")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			docs := append([]string{gateway(tc.gateway)}, models...)
			got := unplaced(audited(t, append(docs, tc.docs...)...), RuleAIPromptRawText)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ai-prompt-raw-text findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestPromptRawTextInSteps: a Policy of a Route with a composition is in
// front of the ai Upstream of a step that sends the client's body, and one of
// an ai Upstream in front of that, whatever the step sends.
func TestPromptRawTextInSteps(t *testing.T) {
	const small, large, stock = `{name: small, upstream: small, path: /v1/chat/completions?, group: small}`,
		`{name: large, upstream: large, path: /v1/chat/completions?, group: large}`, `{name: stock, upstream: orders, path: /stock, group: stock}`
	method := func(step, m string) string { return strings.TrimSuffix(step, "}") + ", method: " + m + "}" }
	tests := []struct {
		name string
		// largePolicies are those of the Upstream large.
		largePolicies string
		route         string
		// upstream and owner are what the finding names, none without one.
		upstream, owner string
	}{
		{name: "on the Route", route: stepRoute([]string{stock, large, small}, "ask"), upstream: "large", owner: `Route "compare"`},
		{name: "on the Route, a step with a method of its own", route: stepRoute([]string{method(large, "GET"), small}, "ask"), upstream: "small", owner: `Route "compare"`},
		{name: "on the Route, a step with a method of the client", route: stepRoute([]string{method(large, "PUT"), stock}, "ask"), upstream: "large", owner: `Route "compare"`},
		{name: "on the Route, no step sends the body to a model", route: stepRoute([]string{method(large, "GET"), stock}, "ask")},
		{
			name: "on an Upstream", largePolicies: "  policies: [{name: ask}]\n", route: stepRoute([]string{stock, small, large}),
			upstream: "large", owner: `Upstream "large"`,
		},
		{
			name: "on an Upstream, a step with a method of its own", largePolicies: "  policies: [{name: ask}]\n", route: stepRoute([]string{stock, method(large, "GET")}),
			upstream: "large", owner: `Upstream "large"`,
		},
		{name: "on an Upstream that no step calls", largePolicies: "  policies: [{name: ask}]\n", route: stepRoute([]string{stock, small})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := unplaced(audited(t, gateway(""), aiProvider("eu", "eu"), aiModel("chat", "", candidate{"only", "eu", ""}), orders(),
				aiUpstream("small", "chat"), aiUpstream("large", "chat")+tc.largePolicies, tc.route, transform("ask", textBody, "")), RuleAIPromptRawText)
			var want []string
			if tc.upstream != "" {
				want = []string{`Policy/ask spec.config.body: Policy "ask" writes as text what Route "compare" sends to ai Upstream "` + tc.upstream +
					`", so text of a client can add messages to the prompt (a body that builds a map writes each value as one JSON value) (attached to ` + tc.owner + ` in ruralz.yaml)`}
			}
			if !slices.Equal(got, want) {
				t.Errorf("ai-prompt-raw-text findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestPromptRawTextLocations: a finding is at the body or the entry it is
// about, and its related location is at the entry that attaches the Policy.
func TestPromptRawTextLocations(t *testing.T) {
	const entry = "{pattern: a, replacement: b}"
	docs := []string{
		gateway(""), aiProvider("eu", "eu"), aiModel("chat", "", candidate{"only", "eu", ""}), aiUpstream("llm", "chat"),
		aiRoute("chat", "llm", "ask"), transform("ask", textBody, "    replace:\n      - "+entry+"\n"),
	}
	var got []diag.Location
	for _, f := range audited(t, docs...) {
		if f.Rule != RuleAIPromptRawText {
			continue
		}
		got = append(got, f.Location)
		if want := placeOf(t, docs, "policies:\n    - ", "name: ask"); len(f.Related) != 1 || f.Related[0].Location != want {
			t.Errorf("%s\nrelates to %+v, want %+v", f.AppendText(nil), f.Related, want)
		}
	}
	if want := []diag.Location{placeOf(t, docs, "    body: ", strconv.Quote(textBody)), placeOf(t, docs, "    replace:\n      - ", entry)}; !slices.Equal(got, want) {
		t.Errorf("the findings are at %+v, want %+v", got, want)
	}
}
