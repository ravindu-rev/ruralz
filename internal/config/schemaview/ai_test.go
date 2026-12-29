// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package schemaview

import (
	"cmp"
	"strconv"
	"strings"
	"testing"
)

// aiProvider is an AIProvider with the further members given.
func aiProvider(members string) string {
	return envelope("AIProvider", `{"dialect": "ollama", "baseUrl": "https://a.example", `+members+`}`)
}

// aiModel is an AIModel with the members of its one candidate, and further ones of
// its own.
func aiModel(candidate, members string) string {
	return envelope("AIModel", `{"strategy": "fallback", "candidates": [{`+candidate+`}]`+members+`}`)
}

// TestAILengths: the texts of the AI gateway's resources that usage records, metrics
// and State Store keys repeat have a longest form, and none of them is empty
// (docs/architecture/02-configuration-model.md "AIProvider", "AIModel").
func TestAILengths(t *testing.T) {
	const decimal = `must be a decimal number of at most 32 characters, written as a string, such as "1.50"`
	for _, tc := range []struct {
		name string
		// doc is a resource with text in the field, whose path ends with path.
		doc  func(text string) string
		path string
		most int
		// empty and long are the messages of an empty text and of one that is too long; long
		// is that of every text without one here.
		empty, long string
	}{
		{"the version of the prices", func(s string) string {
			return aiProvider(`"pricing": {"currency": "USD", "version": "` + s + `"}`)
		}, "spec.pricing.version", 128, "must not be empty", ""},
		{"the model of a price", func(s string) string {
			return aiProvider(`"pricing": {"currency": "USD", "version": "1", "models": [{"model": "` + s + `", "inputPerMillionTokens": "1", "outputPerMillionTokens": "2"}]}`)
		}, "].model", 256, "must not be empty", ""},
		{"a price", func(s string) string {
			return aiProvider(`"pricing": {"currency": "USD", "version": "1", "models": [{"model": "m", "inputPerMillionTokens": "` + s + `", "outputPerMillionTokens": "2"}]}`)
		}, "spec.pricing.models[model=m].inputPerMillionTokens", 32, decimal, decimal},
		{"the model of a ratio", func(s string) string {
			return aiProvider(`"tokenEstimate": {"models": [{"model": "` + s + `", "ratio": "1.1"}]}`)
		}, "].model", 256, "must not be empty", ""},
		{"the name of a candidate", func(s string) string {
			return aiModel(`"name": "`+s+`", "provider": "p", "model": "m"`, "")
		}, "].name", 63, "must not be empty", ""},
		{"the model of a candidate", func(s string) string {
			return aiModel(`"name": "a", "provider": "p", "model": "`+s+`"`, "")
		}, "spec.candidates[name=a].model", 256, "must not be empty", ""},
		{"the model of a moderation", func(s string) string {
			return policy("ai.guardrail", `{"detectors": [{"name": "d", "moderation": {"provider": "p", "model": "`+s+`"}}]}`)
		}, "spec.config.detectors[name=d].moderation.model", 256, "must not be empty", ""},
		{"the model of an embedding", func(s string) string {
			return policy("ai.semantic-cache", `{"embedding": {"provider": "p", "model": "`+s+`", "dimensions": 8}}`)
		}, "spec.config.embedding.model", 256, "must not be empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			longest := strings.Repeat("1", tc.most)
			if got := findings(validateJSON(t, tc.doc(longest))); len(got) > 0 {
				t.Errorf("a text of %d characters: %+v, want no finding", tc.most, got)
			}
			long := cmp.Or(tc.long, "must be at most "+strconv.Itoa(tc.most)+" characters long")
			for text, want := range map[string]string{"": tc.empty, longest + "1": long} {
				got := findings(validateJSON(t, tc.doc(text)))
				if len(got) != 1 || got[0].code != CodeSchema || got[0].msg != want || !strings.HasSuffix(got[0].path, tc.path) {
					t.Errorf("a text of %d characters: %+v, want %q at %s", len(text), got, want, tc.path)
				}
			}
		})
	}
}

// TestAIRequired: a model that has a price has both, "0" where it writes nothing, and
// a Semantic Cache has its threshold and its lifetime, which Ruralz has no value for
// that fits every model (docs/architecture/02-configuration-model.md "AIProvider",
// "AIModel").
func TestAIRequired(t *testing.T) {
	priced := func(members string) string {
		return aiProvider(`"pricing": {"currency": "USD", "version": "1", "models": [{"model": "m"` + members + `}]}`)
	}
	cached := func(members string) string {
		return aiModel(`"name": "a", "provider": "p", "model": "m"`, `, "cache": {"semantic": {`+members+`}}`)
	}
	for _, tc := range []struct{ name, src, path, missing string }{
		{"both prices", priced(`, "inputPerMillionTokens": "1", "outputPerMillionTokens": "0"`), "", ""},
		{"an input price alone", priced(`, "inputPerMillionTokens": "1"`), "spec.pricing.models[model=m]", "outputPerMillionTokens"},
		{"an output price alone", priced(`, "outputPerMillionTokens": "1"`), "spec.pricing.models[model=m]", "inputPerMillionTokens"},
		{"a threshold and a lifetime", cached(`"similarityThreshold": 0.9, "ttl": "10m"`), "", ""},
		{"a threshold alone", cached(`"similarityThreshold": 0.9`), "spec.cache.semantic", "ttl"},
		{"a lifetime alone", cached(`"ttl": "10m"`), "spec.cache.semantic", "similarityThreshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := findings(validateJSON(t, tc.src))
			if tc.missing == "" {
				if len(got) > 0 {
					t.Errorf("Validate() = %+v, want no finding", got)
				}
				return
			}
			if want := (finding{CodeSchema, tc.path, "missing required field " + tc.missing, ""}); len(got) != 1 || got[0] != want {
				t.Errorf("Validate() = %+v, want %+v", got, want)
			}
		})
	}
}
