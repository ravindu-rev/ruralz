// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
)

// aiProvider returns an ollama AIProvider document named name with the
// region region, or without one when that is "".
func aiProvider(name, region string) string {
	doc := `apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata:
  name: ` + name + `
spec:
  dialect: ollama
  baseUrl: https://` + name + `.internal:11434
`
	if region != "" {
		doc += "  region: " + region + "\n"
	}
	return doc
}

// candidate is a candidate of a test AIModel; an empty when leaves it out.
type candidate struct{ name, provider, when string }

// aiModel returns an AIModel document named name with the candidates cands
// and the YAML of spec members after them, indented by two spaces.
func aiModel(name, tail string, cands ...candidate) string {
	var b strings.Builder
	b.WriteString(`apiVersion: ruralz/v1alpha1
kind: AIModel
metadata:
  name: ` + name + `
spec:
  strategy: fallback
  candidates:
`)
	for _, c := range cands {
		b.WriteString("    - name: " + c.name + "\n      provider: " + c.provider + "\n      model: example-model\n")
		if c.when != "" {
			b.WriteString("      when: " + strconv.Quote(c.when) + "\n")
		}
	}
	b.WriteString(tail)
	return b.String()
}

// aiUpstream returns an ai Upstream document named name that serves models.
func aiUpstream(name string, models ...string) string {
	doc := `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: ` + name + `
spec:
  protocol: ai
  ai:
    models:
`
	for _, m := range models {
		doc += "      - name: " + m + "\n"
	}
	return doc
}

// aiRoute returns a Route document named name to the ai Upstream upstream
// that attaches policies.
func aiRoute(name, upstream string, policies ...string) string {
	doc := `apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: ` + name + `
spec:
  match:
    path: {exact: /` + name + `/v1/chat/completions}
    methods: [POST]
  upstreams:
    - name: ` + upstream + `
`
	if len(policies) > 0 {
		doc += "  policies:\n"
	}
	for _, p := range policies {
		doc += "    - name: " + p + "\n"
	}
	return doc
}

// semanticCachePolicy returns an ai.semantic-cache Policy document named
// cache that embeds at the AIProvider eu.
func semanticCachePolicy() string {
	return policy("cache", "ai.semantic-cache", "  config:\n    embedding: {provider: eu, model: example-embed, dimensions: 768}\n")
}

// unplaced returns the text line of each finding of fs with the rule rule
// from its resource on, and with ruralz.yaml for every position in it, which
// TestAIFindingLocations holds.
func unplaced(fs []Finding, rule string) []string {
	position := regexp.MustCompile(`ruralz\.yaml:[0-9]+:[0-9]+`)
	var out []string
	for _, l := range ofRule(fs, rule) {
		_, rest, _ := strings.Cut(l, " warning "+rule+" ")
		out = append(out, position.ReplaceAllString(rest, "ruralz.yaml"))
	}
	return out
}

// placeOf returns the location of value where it follows before, once, in
// the Bundle that audited writes of docs.
func placeOf(t *testing.T, docs []string, before, value string) diag.Location {
	t.Helper()
	text := strings.Join(docs, "---\n")
	if n := strings.Count(text, before+value); n != 1 {
		t.Fatalf("the Bundle holds %q %d times, want once", before+value, n)
	}
	upTo := text[:strings.Index(text, before+value)+len(before)]
	return diag.Location{File: "ruralz.yaml", Line: strings.Count(upTo, "\n") + 1, Column: len(upTo) - strings.LastIndexByte(upTo, '\n')}
}

// The conditions of the test candidates.
const (
	whenEU    = `consumer != null && "eu" in consumer.tags`
	whenOther = `consumer != null && !("eu" in consumer.tags)`
	// whenMixed lets a header open the Region to every caller.
	whenMixed = `(consumer != null && "eu" in consumer.tags) || request.headers["x-region"] == "eu"`
)

// TestContentCapture: an AIModel with captureContent true is a warning at
// that field that says where its spans go, and one with false or without the
// field is none.
func TestContentCapture(t *testing.T) {
	const (
		tls       = "  telemetry:\n    otlp: {endpoint: \"https://otel.internal:4317\"}\n"
		cleartext = "  telemetry:\n    otlp: {endpoint: \"http://otel.internal:4317\"}\n"
		finding   = `AIModel/chat spec.captureContent: AIModel "chat" records prompts and completions on spans`
	)
	tests := []struct {
		name    string
		gateway string
		tail    string
		want    []string
	}{
		{name: "captureContent unset", gateway: tls},
		{name: "captureContent false", gateway: tls, tail: "  captureContent: false\n"},
		{
			name: "over TLS", gateway: tls, tail: "  captureContent: true\n",
			want: []string{finding + `, which reach the telemetry backend over TLS (telemetry.otlp.endpoint in ruralz.yaml)`},
		},
		{
			name: "in cleartext", gateway: cleartext, tail: "  captureContent: true\n",
			want: []string{finding + `, which reach the telemetry backend in cleartext http (telemetry.otlp.endpoint in ruralz.yaml)`},
		},
		{
			name: "without telemetry", tail: "  captureContent: true\n",
			want: []string{finding + `; telemetry.otlp.endpoint is not set, so no Node exports them`},
		},
		{
			name: "without OTLP export", gateway: "  telemetry: {traceSampling: 1}\n", tail: "  captureContent: true\n",
			want: []string{finding + `; telemetry.otlp.endpoint is not set, so no Node exports them`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := unplaced(audited(t, gateway(tc.gateway), aiProvider("local", ""), aiModel("chat", tc.tail, candidate{"only", "local", ""})), RuleAIContentCapture)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ai-content-capture findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestResidencyMixedTerm: a candidate whose residency term reads what may
// only narrow it is a warning at its when, where the candidates may be in
// more than one Region.
func TestResidencyMixedTerm(t *testing.T) {
	const mixed = `AIModel/chat spec.candidates[name=eu].when: a residency term of candidate "eu" also reads request.headers, which may only narrow it with &&`
	eu, us := aiProvider("eu", "eu"), aiProvider("us", "us")
	tests := []struct {
		name string
		docs []string
		want []string
	}{
		{
			name: "residency terms alone",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", whenEU}, candidate{"us", "us", whenOther})},
		},
		{
			name: "a narrowing term",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", whenEU + ` && request.headers["x-region"] == "eu"`}, candidate{"us", "us", whenOther})},
		},
		{
			name: "a condition without residency",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", `request.headers["x-region"] == "eu"`}, candidate{"us", "us", ""})},
		},
		{
			name: "a mixed term",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther})},
			want: []string{mixed},
		},
		{
			name: "a mixed term that reads several inputs",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", `consumer.tier == "gold" || region == "eu" || auth.claims.region == "eu"`}, candidate{"us", "us", ""})},
			want: []string{`AIModel/chat spec.candidates[name=eu].when: a residency term of candidate "eu" also reads auth.claims, region, which may only narrow it with &&`},
		},
		{
			name: "two candidates with mixed terms",
			docs: []string{eu, us, aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", `!(route.name == "eu" && ai.stream)`})},
			want: []string{
				mixed,
				`AIModel/chat spec.candidates[name=us].when: a residency term of candidate "us" also reads ai.stream, which may only narrow it with &&`,
			},
		},
		{
			name: "every candidate in one Region",
			docs: []string{eu, aiProvider("us", "eu"), aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther})},
		},
		{
			name: "one AIProvider without a region",
			docs: []string{aiProvider("eu", ""), aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "eu", whenOther})},
		},
		{
			name: "a second AIProvider without a region",
			docs: []string{eu, aiProvider("us", ""), aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther})},
			want: []string{mixed + ` (if every candidate is in one Region, set region on AIProvider "us" to say so)`},
		},
		{
			name: "no AIProvider with a region",
			docs: []string{
				aiProvider("eu", ""), aiProvider("us", ""),
				aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther}, candidate{"us-2", "us", ""}),
			},
			want: []string{mixed + ` (if every candidate is in one Region, set region on AIProviders "eu", "us" to say so)`},
		},
		{
			name: "two Regions and an AIProvider without one",
			docs: []string{
				eu, us, aiProvider("local", ""),
				aiModel("chat", "", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther}, candidate{"local", "local", ""}),
			},
			want: []string{mixed},
		},
		{
			name: "allowedRegions limit the model, not its candidates' terms",
			docs: []string{eu, us, aiModel("chat", "  allowedRegions: [eu, us]\n", candidate{"eu", "eu", whenMixed}, candidate{"us", "us", whenOther})},
			want: []string{mixed},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := unplaced(audited(t, append([]string{gateway("")}, tc.docs...)...), RuleAIResidencyMixedTerm)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ai-residency-mixed-term findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestResidencySemanticCache: an ai.semantic-cache on a Route that serves an
// AIModel whose candidates split on residency is a warning at the Policy's
// entry, unless every AIModel the Route serves sets allowedRegions.
func TestResidencySemanticCache(t *testing.T) {
	const (
		hint    = `with allowedRegions on every AIModel of the Route, embedding, lookup and store stay in listed Regions`
		finding = `Route/llm spec.policies[name=cache]: Route "llm" runs ai.semantic-cache Policy "cache" and serves AIModel "chat", whose candidates split on residency`
		limited = "  allowedRegions: [eu, us]\n"
	)
	providers := []string{aiProvider("eu", "eu"), aiProvider("us", "us")}
	split := func(tail string) string {
		return aiModel("chat", tail, candidate{"eu", "eu", whenEU}, candidate{"us", "us", whenOther})
	}
	plain := func(name, tail string) string { return aiModel(name, tail, candidate{"eu", "eu", ""}) }
	cache := semanticCachePolicy()
	tests := []struct {
		name string
		docs []string
		want []string
	}{
		{
			name: "a model that splits, without allowedRegions",
			docs: []string{split(""), aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm", "cache")},
			want: []string{finding + `, without allowedRegions (` + hint + `) (split by candidate "eu" in ruralz.yaml)`},
		},
		{
			name: "a model that splits, with allowedRegions",
			docs: []string{split(limited), aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm", "cache")},
		},
		{
			name: "every model with allowedRegions",
			docs: []string{split(limited), plain("other", limited), aiUpstream("llm", "chat", "other"), cache, aiRoute("llm", "llm", "cache")},
		},
		{
			name: "another model without allowedRegions",
			docs: []string{split(limited), plain("another", ""), aiUpstream("llm", "chat", "another"), cache, aiRoute("llm", "llm", "cache")},
			want: []string{finding + `, while AIModel "another" sets no allowedRegions (` + hint + `) (split by candidate "eu" in ruralz.yaml) ` +
				`(AIModel "another" in ruralz.yaml)`},
		},
		{
			name: "several models without allowedRegions",
			docs: []string{split(""), plain("another", ""), aiUpstream("llm", "chat", "another"), cache, aiRoute("llm", "llm", "cache")},
			want: []string{finding + `, without allowedRegions (` + hint + `) (split by candidate "eu" in ruralz.yaml)`},
		},
		{
			name: "no Semantic Cache",
			docs: []string{split(""), aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm")},
		},
		{
			name: "a Semantic Cache on the Route of another model",
			docs: []string{
				split(""), plain("other", ""), aiUpstream("llm", "chat"), aiUpstream("other", "other"), cache,
				aiRoute("llm", "llm"), aiRoute("cached", "other", "cache"),
			},
		},
		{
			name: "conditions without residency",
			docs: []string{
				aiModel("chat", "", candidate{"eu", "eu", `ai.estimatedInputTokens < 1000`}, candidate{"us", "us", ""}),
				aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm", "cache"),
			},
		},
		{
			name: "every candidate in one Region",
			docs: []string{
				aiModel("chat", "", candidate{"eu", "eu", whenEU}, candidate{"eu-2", "eu", whenOther}),
				aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm", "cache"),
			},
		},
		{
			name: "an AIProvider without a region",
			docs: []string{
				aiProvider("local", ""), aiModel("chat", "", candidate{"eu", "eu", whenEU}, candidate{"local", "local", whenOther}),
				aiUpstream("llm", "chat"), cache, aiRoute("llm", "llm", "cache"),
			},
			want: []string{finding + `, without allowedRegions (` + hint + `; if every candidate is in one Region, set region on AIProvider "local" to say so) ` +
				`(split by candidate "eu" in ruralz.yaml)`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			docs := append([]string{gateway("")}, providers...)
			got := unplaced(audited(t, append(docs, tc.docs...)...), RuleAIResidencySemanticCache)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ai-residency-semantic-cache findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestAIFindingLocations: an AI finding is at the field it is about, and its
// related locations are at what the message names besides, a resource at the
// marker its document starts with.
func TestAIFindingLocations(t *testing.T) {
	other := aiModel("other", "", candidate{"eu", "eu", ""})
	docs := []string{
		gateway("  telemetry:\n    otlp: {endpoint: \"https://otel.internal:4317\"}\n"), aiProvider("eu", "eu"), aiProvider("us", "us"),
		aiModel("chat", "  captureContent: true\n  allowedRegions: [eu, us]\n", candidate{"us", "us", whenOther}, candidate{"eu", "eu", whenMixed}), other,
		aiUpstream("llm", "chat", "other"), semanticCachePolicy(), aiRoute("llm", "llm", "cache"),
	}
	fs := audited(t, docs...)
	for _, tc := range []struct {
		rule    string
		at      diag.Location
		related []diag.Location
	}{
		{
			rule: RuleAIContentCapture, at: placeOf(t, docs, "captureContent: ", "true"),
			related: []diag.Location{placeOf(t, docs, "otlp: {endpoint: ", `"https://otel.internal:4317"`)},
		},
		{rule: RuleAIResidencyMixedTerm, at: placeOf(t, docs, "when: ", strconv.Quote(whenMixed))},
		{
			rule: RuleAIResidencySemanticCache, at: placeOf(t, docs, "policies:\n    - ", "name: cache"),
			related: []diag.Location{placeOf(t, docs, "when: ", strconv.Quote(whenOther)), placeOf(t, docs, "", "---\n"+other)},
		},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			i := slices.IndexFunc(fs, func(f Finding) bool { return f.Rule == tc.rule })
			if i < 0 {
				t.Fatalf("no %s finding in\n%s", tc.rule, strings.Join(lines(fs), "\n"))
			}
			var related []diag.Location
			for _, r := range fs[i].Related {
				related = append(related, r.Location)
			}
			if fs[i].Location != tc.at || !slices.Equal(related, tc.related) {
				t.Errorf("%s\nis at %v with %v, want %v with %v", fs[i].AppendText(nil), fs[i].Location, related, tc.at, tc.related)
			}
		})
	}
}
