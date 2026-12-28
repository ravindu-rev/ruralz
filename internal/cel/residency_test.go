// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"slices"
	"testing"
)

// TestResidency: which candidate conditions hold a residency term, one that
// reads consumer.tags, consumer.tier or route, and what else such a term
// reads other than as a term of its own that narrows it. The tree decides,
// so parentheses change nothing.
func TestResidency(t *testing.T) {
	const eu = `"eu" in consumer.tags`
	tests := []struct {
		name   string
		when   string
		term   bool
		others []string
	}{
		// What makes a residency term.
		{name: "a Consumer tag", when: eu, term: true},
		{name: "the Tier", when: `consumer.tier == "gold"`, term: true},
		{name: "a presence test of the Tier", when: `has(consumer.tier)`, term: true},
		{name: "the Route's name", when: `route.name.startsWith("eu-")`, term: true},
		{name: "a Route label", when: `route.labels["region"] == "eu"`, term: true},
		{name: "the Route as a whole", when: `type(route) == string`, term: true},

		// Conditions without one.
		{name: "no residency: the size of the request", when: `ai.estimatedInputTokens < 100000`},
		{name: "no residency: a claim", when: `auth != null && auth.claims.region == "eu"`},
		{name: "no residency: an || of other things", when: `ai.stream || request.method == "POST"`},
		{name: "no residency: a constant", when: `true`},
		{name: "the null guard alone is no residency term", when: `consumer != null`},
		{name: "another field of the Consumer is no residency term", when: `consumer.labels["region"] == "eu"`},
		{name: "a local named like a variable is not the variable", when: `["eu"].exists(route, route == "eu") && ["x"].exists(consumer, consumer == "x")`},

		// Terms that narrow with &&.
		{name: "narrowed by request", when: eu + ` && request.headers["x-beta"] == "1"`, term: true},
		{name: "narrowed by auth.claims", when: `auth.claims.plan == "pro" && ` + eu, term: true},
		{name: "narrowed by ai", when: eu + ` && ai.estimatedInputTokens < 100000`, term: true},
		{name: "narrowed by region", when: eu + ` && region == "eu-central-1"`, term: true},
		{name: "narrowed by source and now", when: `source.port > 0 && ` + eu + ` && now > timestamp("2026-01-01T00:00:00Z")`, term: true},
		{name: "narrowed by an || without residency", when: eu + ` && (ai.stream || request.method == "POST")`, term: true},
		{name: "a null guard", when: `consumer != null && ` + eu, term: true},
		{name: "the document's candidate of another class", when: `consumer != null && !(` + eu + `) && ai.estimatedInputTokens < 100000`, term: true},

		// Parentheses are not in the tree.
		{name: "a term in parentheses", when: `((` + eu + `)) && ((request.method == "POST"))`, term: true},
		{name: "a chain in parentheses", when: `(consumer != null && (` + eu + ` && ai.stream))`, term: true},

		// !
		{name: "a negated term", when: `!(` + eu + `)`, term: true},
		{name: "a negated || is an &&", when: `!(ai.stream || !(` + eu + `))`, term: true},
		{name: "a doubly negated && is an &&", when: `!!(` + eu + ` && ai.stream)`, term: true},
		{name: "a negated && is an ||", when: `!(` + eu + ` && ai.stream)`, term: true, others: []string{"ai.stream"}},
		{name: "a term that negates both", when: `!(!(` + eu + `) || !ai.stream)`, term: true},

		// ||
		{name: "an || of residency terms", when: eu + ` || "eea" in consumer.tags || route.name == "eu"`, term: true},
		{name: "an || with a side that reads a header", when: eu + ` || request.headers["x-region"] == "eu"`, term: true, others: []string{"request.headers"}},
		{name: "an || with sides that read claims and ai", when: `auth.claims.region == "eu" || ` + eu + ` || ai.stream`, term: true, others: []string{"ai.stream", "auth.claims"}},
		{name: "an || with a side that reads region", when: `region == "eu" || ` + eu, term: true, others: []string{"region"}},
		{name: "an || whose sides are narrowed", when: `consumer.tier == "gold" || (` + eu + ` && ai.stream)`, term: true},
		{name: "an || with a side of narrowing terms only", when: eu + ` || (consumer != null && ai.stream && request.method == "POST")`, term: true, others: []string{"ai.stream", "request.method"}},
		{name: "an || within a side of an ||", when: `consumer.tier == "gold" || (ai.stream && (` + eu + ` || source.port == 1))`, term: true, others: []string{"source.port"}},
		{name: "an || beside a residency term", when: eu + ` && (consumer.tier == "gold" || ai.stream)`, term: true, others: []string{"ai.stream"}},
		{name: "an || that lets anonymous requests in", when: `consumer == null || ` + eu, term: true},
		{name: "an || with a constant", when: eu + ` || true`, term: true},

		// Ternaries.
		{name: "a ternary with false after the colon is an &&", when: `request.method == "POST" ? ` + eu + ` : false`, term: true},
		{name: "a ternary with false before the colon is an &&", when: `request.method == "GET" ? false : ` + eu, term: true},
		{name: "a ternary with true after the colon is an ||", when: `request.method == "POST" ? ` + eu + ` : true`, term: true, others: []string{"request.method"}},
		{name: "a ternary with true before the colon is an ||", when: eu + ` ? true : request.headers["x-region"] == "eu"`, term: true, others: []string{"request.headers"}},
		{name: "a ternary that guards against null", when: `consumer != null ? ` + eu + ` : false`, term: true},
		{name: "a ternary that lets anonymous requests in", when: `consumer != null ? ` + eu + ` : true`, term: true},
		{name: "a ternary with a negated constant", when: `ai.stream ? ` + eu + ` : !true`, term: true},
		{name: "a negated ternary swaps its constants", when: `!(ai.stream ? !(` + eu + `) : true)`, term: true},
		{name: "a negated ternary with false is an ||", when: `!(ai.stream ? ` + eu + ` : false)`, term: true, others: []string{"ai.stream"}},
		{name: "a ternary of two constants is its condition", when: eu + ` ? true : false`, term: true},
		{name: "a ternary without a constant is one term", when: `ai.stream ? ` + eu + ` : consumer.tier == "gold"`, term: true, others: []string{"ai.stream"}},
		{name: "a ternary of residency terms is one term", when: `consumer != null ? ` + eu + ` : route.name == "eu"`, term: true},
		{name: "a ternary that a residency term decides is one term", when: eu + ` ? ai.stream : request.method == "POST"`, term: true, others: []string{"ai.stream", "request.method"}},

		// Macros.
		{name: "a macro over the tags", when: `consumer.tags.exists(t, t.startsWith("eu-"))`, term: true},
		{name: "a macro that asks for a tag", when: `["eu", "eea"].exists(t, t in consumer.tags)`, term: true},
		{name: "a macro whose predicate reads a header", when: `consumer.tags.exists(t, t == request.headers["x-region"])`, term: true, others: []string{"request.headers"}},
		{name: "a macro whose predicate narrows is one term", when: `consumer.tags.exists(t, t == "eu" && ai.stream)`, term: true, others: []string{"ai.stream"}},
		{name: "a macro over a header", when: `request.headers["x-tags"].split(",").all(t, t in consumer.tags)`, term: true, others: []string{"request.headers"}},
		{name: "a macro beside a narrowing term", when: `consumer.tags.exists(t, t == "eu") && ai.stream`, term: true},
		{name: "a macro without residency", when: `request.query.exists(k, k == "x")`},
		{name: "a macro in a macro", when: `consumer.tags.exists(t, ["eu"].exists(ai, ai == t))`, term: true},

		// One term that reads both.
		{name: "a header among the tags", when: `request.headers["x-region"] in consumer.tags`, term: true, others: []string{"request.headers"}},
		{name: "a Route label that a header names", when: `route.labels[request.headers["x"]] == "eu"`, term: true, others: []string{"request.headers"}},
		{name: "a comparison of two conditions", when: `(` + eu + `) == (region == "eu")`, term: true, others: []string{"region"}},
		{name: "another field of the Consumer beside a tag", when: `consumer.name + "-eu" in consumer.tags || consumer.quotas.size() > 0`, term: true, others: []string{"consumer.name", "consumer.quotas"}},
		{name: "the Consumer as a whole", when: `[consumer].exists(c, "eu" in c.tags)`, term: true, others: []string{"consumer"}},
		{name: "a field of a value that is not a variable", when: `(consumer.tier == "gold" ? request : request).method == "GET"`, term: true, others: []string{"request", "request.method"}},
		{name: "a map and a list", when: `{"a": [consumer.tier]}["a"][0] == {"b": [ai.model]}["b"][0]`, term: true, others: []string{"ai.model"}},
	}
	c := newCompiler(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.Residency(tc.when)
			if err != nil {
				t.Fatalf("Residency(%q): %v", tc.when, err)
			}
			if got.Term != tc.term || !slices.Equal(got.Others, tc.others) {
				t.Errorf("Residency(%q) = %+v, want a residency term %v and others %q", tc.when, got, tc.term, tc.others)
			}
		})
	}
}

// TestResidencyNeedsAnExpression: a source that does not check at the place
// is an error, not a condition without residency.
func TestResidencyNeedsAnExpression(t *testing.T) {
	c := newCompiler(t)
	for name, src := range map[string]string{
		"a syntax error":              `"eu" in`,
		"a variable of another place": `response.status == 200 && "eu" in consumer.tags`,
		"an unknown field":            `consumer.region == "eu"`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := c.Residency(src); err == nil {
				t.Errorf("Residency(%q) = %+v, want an error", src, got)
			}
		})
	}
}
