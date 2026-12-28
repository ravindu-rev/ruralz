// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSemantic: the Semantic Cache keeps the answers of an AIModel that sets both how
// similar a question has to be and for how long an answer serves, and of no other one.
func TestSemantic(t *testing.T) {
	alike := func(f float64) *float64 { return &f }
	lasts := func(d time.Duration) *v1alpha1.Duration {
		v := v1alpha1.Duration(d)
		return &v
	}
	for _, tt := range []struct {
		name       string
		cache      *v1alpha1.AIModelCache
		similarity float64
		ttl        time.Duration
		ok         bool
	}{
		{name: "no cache"},
		{name: "a Prompt Cache alone", cache: &v1alpha1.AIModelCache{}},
		{name: "neither", cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{}}},
		{name: "no ttl", cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{SimilarityThreshold: alike(0.9)}}},
		{name: "no similarityThreshold", cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{TTL: lasts(time.Hour)}}},
		{name: "a ttl of zero", cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{SimilarityThreshold: alike(0.9), TTL: lasts(0)}}},
		{
			name:       "both",
			cache:      &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{SimilarityThreshold: alike(0.9), TTL: lasts(time.Hour)}},
			similarity: 0.9, ttl: time.Hour, ok: true,
		},
		{
			name:  "every question is similar enough",
			cache: &v1alpha1.AIModelCache{Semantic: &v1alpha1.SemanticCache{SimilarityThreshold: alike(0), TTL: lasts(time.Second)}},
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
