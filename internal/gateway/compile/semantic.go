// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// semanticUses returns the indexes that the Semantic Cache of Route rt, whose
// effective chain is ch, looks entries up in
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"): for each
// ai.semantic-cache Policy, one for every AIModel that the Route's ai
// Upstream serves, by the provider, the model and the dimensions of the
// Policy's embedding, with the AIModel's ttl. An AIModel that sets not both
// parameters of cache.semantic is never cached and has none. The State
// Store's driver learns of them as its handle is acquired, so before the
// snapshot serves.
func (b *build) semanticUses(rt *v1alpha1.Route, ch *hub.Chain) []statestore.SemanticUse {
	var out []statestore.SemanticUse
	for _, e := range distinct(&ch.Client) {
		if e.Type != v1alpha1.PolicyTypeAISemanticCache {
			continue
		}
		r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: e.Policy})
		if r == nil {
			continue
		}
		cfg, ok := r.Config.(*v1alpha1.AISemanticCacheConfig)
		if !ok || cfg == nil {
			continue
		}
		for _, ref := range rt.Spec.Upstreams {
			up, ok := b.b.Upstream(ref.Name)
			if !ok || up.Spec.AI == nil {
				continue
			}
			for _, m := range up.Spec.AI.Models {
				r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: m.Name})
				model, ok := hub.Object[v1alpha1.AIModel](r)
				if !ok || model == nil || model.Spec.Cache == nil {
					continue
				}
				sem := model.Spec.Cache.Semantic
				if sem == nil || sem.SimilarityThreshold == nil || sem.TTL == nil {
					continue
				}
				out = append(out, statestore.SemanticUse{
					Index: statestore.SemanticIndex{
						AIModel: m.Name, Provider: cfg.Embedding.Provider, Model: cfg.Embedding.Model, Dimensions: int(cfg.Embedding.Dimensions),
					},
					TTL: time.Duration(*sem.TTL),
				})
			}
		}
	}
	return out
}
