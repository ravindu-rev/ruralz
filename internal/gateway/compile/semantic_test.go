// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// TestSemanticCacheIndexes covers what the compile tells the State Store
// manager of the Semantic Cache: one index for each ai.semantic-cache Policy
// that some Route runs and each AIModel of that Route which has both
// parameters of cache.semantic, by the Policy's embedding, with the AIModel's
// ttl; none for a Policy that no Route runs, for an AIModel that is never
// cached, a ttl of zero included, and for a Route without the Policy.
func TestSemanticCacheIndexes(t *testing.T) {
	const provider = "  dialect: openai\n  credentials: {apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_LLM}}}\n"
	model := func(name, semantic string) string {
		spec := "  strategy: fallback\n  candidates: [{name: only, provider: llm, model: m}]\n"
		if semantic != "" {
			spec += "  cache: {semantic: " + semantic + "}\n"
		}
		return doc("AIModel", name, spec)
	}
	semanticPolicy := func(name, embedding string) string {
		return policyDoc(name, "ai.semantic-cache", "{embedding: "+embedding+"}", "")
	}
	h := newHarness(t)
	pipe, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{}, CEL: h.tc.cel, Workers: 1,
		Registry: registry.NewFor(milestone.Preview()),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.tc = &toolchain{pipe: pipe, cel: h.tc.cel}
	h.env.set("RURALZ_SECRET_REDIS", "redis://u:p@main.internal:6379")
	h.env.set("RURALZ_SECRET_LLM", "key")
	res := h.validate(
		gateway("  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_REDIS}}\n"),
		doc("AIProvider", "llm", provider), doc("AIProvider", "embed", provider),
		model("cached", "{similarityThreshold: 0.92, ttl: 1h}"), model("longer", "{similarityThreshold: 0.8, ttl: 2h}"),
		model("bare", ""), model("no-ttl", "{similarityThreshold: 0.9}"), model("no-threshold", "{ttl: 1h}"),
		model("no-time", "{similarityThreshold: 0.9, ttl: 0s}"),
		doc("Upstream", "models", "  protocol: ai\n  ai: {surface: openai, models: [{name: cached}, {name: longer}, {name: bare}, {name: no-ttl}, {name: no-threshold}, {name: no-time}]}\n"),
		doc("Upstream", "one", "  protocol: ai\n  ai: {surface: openai, models: [{name: cached}]}\n"),
		semanticPolicy("small", "{provider: embed, model: text-small, dimensions: 256}"),
		semanticPolicy("large", "{provider: llm, model: text-large, dimensions: 3072}"),
		semanticPolicy("unused", "{provider: embed, model: text-small, dimensions: 512}"),
		routeDoc("a", "/a", "models", attach("small")),
		routeDoc("b", "/b", "one", attach("large")),
		routeDoc("c", "/c", "models", ""),
	)
	b, err := h.comp.newBuild(Input{Validated: res.Validated, Files: res.Files})
	if err != nil {
		t.Fatal(err)
	}
	b.collect()
	if ds, err := b.resolve(t.Context()); err != nil || len(ds) != 0 {
		t.Fatalf("resolve = %s, %v", text(ds), err)
	}
	if ds, err := b.stores(t.Context()); err != nil || len(ds) != 0 {
		t.Fatalf("stores = %s, %v", text(ds), err)
	}
	t.Cleanup(b.opened.handles.Release)
	use := func(aiModel, provider, model string, dims int, ttl time.Duration) statestore.SemanticUse {
		return statestore.SemanticUse{Index: statestore.SemanticIndex{AIModel: aiModel, Provider: provider, Model: model, Dimensions: dims}, TTL: ttl}
	}
	want := []statestore.SemanticUse{
		use("cached", "embed", "text-small", 256, time.Hour), use("longer", "embed", "text-small", 256, 2*time.Hour),
		use("cached", "llm", "text-large", 3072, time.Hour),
	}
	if spec, _ := h.stores.last(); !slices.Equal(spec.Semantic, want) {
		t.Errorf("Spec.Semantic = %+v, want %+v", spec.Semantic, want)
	}
}
