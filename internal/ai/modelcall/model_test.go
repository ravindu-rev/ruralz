// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSemantic: the Semantic Cache keeps the answers of an AIModel that sets
// cache.semantic, and of no other one.
func TestSemantic(t *testing.T) {
	for _, tt := range []struct {
		name       string
		cache      *v1alpha1.AIModelCache
		similarity float64
		ttl        time.Duration
		ok         bool
	}{
		{name: "no cache"},
		{name: "a Prompt Cache alone", cache: &v1alpha1.AIModelCache{}},
		{
			name:       "cache.semantic",
			cache:      &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{SimilarityThreshold: 0.9, TTL: v1alpha1.Duration(time.Hour)}},
			similarity: 0.9, ttl: time.Hour, ok: true,
		},
		{
			name:  "every question is similar enough",
			cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{TTL: v1alpha1.Duration(time.Second)}},
			ttl:   time.Second, ok: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			similarity, ttl, ok := modelcall.Semantic(&v1alpha1.AIModelSpec{Cache: tt.cache})
			if similarity != tt.similarity || ttl != tt.ttl || ok != tt.ok {
				t.Errorf("Semantic = %v, %v, %t, want %v, %v, %t", similarity, ttl, ok, tt.similarity, tt.ttl, tt.ok)
			}
		})
	}
}
