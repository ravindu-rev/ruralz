// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestCheck: an embedding call with no time to run is refused at its
// timeout, by the offline check and with the same words by Problem; a
// positive timeout and an absent one, whose default is the schema's, pass.
func TestCheck(t *testing.T) {
	timeout := func(d time.Duration) *v1alpha1.Duration { v := v1alpha1.Duration(d); return &v }
	tests := []struct {
		name    string
		timeout *v1alpha1.Duration
		bad     bool
	}{
		{"absent", nil, false},
		{"positive", timeout(time.Millisecond), false},
		{"zero", timeout(0), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &v1alpha1.AISemanticCacheConfig{Embedding: v1alpha1.SemanticEmbedding{Provider: "openai", Model: "m", Dimensions: 8, Timeout: tt.timeout}}
			r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "semantic"}, Config: cfg}
			var got diag.List
			Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) { got = append(got, d) })
			err := Problem(cfg)
			if !tt.bad {
				if len(got) != 0 || err != nil {
					t.Errorf("Check = %v and Problem = %v, want nothing", got, err)
				}
				return
			}
			const path, message = "spec.config.embedding.timeout", "embedding.timeout is not above zero, so every embedding call would fail"
			if len(got) != 1 || got[0].Code != CodeConfig || got[0].Severity != diag.SeverityError || got[0].Path.String() != path ||
				got[0].File != path || got[0].Message != message || got[0].Resource.Name != "semantic" {
				t.Errorf("Check = %+v, want one %s error %q at %s", got, CodeConfig, message, path)
			}
			if code, _ := errcode.CodeOf(err); code != CodeConfig || !strings.Contains(err.Error(), "config."+message) {
				t.Errorf("Problem = %v, want an %s error saying the same", err, CodeConfig)
			}
		})
	}
}

// TestCheckIgnoresOthers: a resource without a decoded ai.semantic-cache
// config yields nothing, and neither does a call with nothing to report to.
func TestCheckIgnoresOthers(t *testing.T) {
	report := func(d diag.Diagnostic) { t.Errorf("Check reported %v, want nothing", d) }
	Check(nil, nil, report)
	for _, cfg := range []any{nil, (*v1alpha1.AISemanticCacheConfig)(nil), &v1alpha1.CacheConfig{}} {
		Check(&hub.Resource{Config: cfg}, nil, report)
	}
	zero := v1alpha1.Duration(0)
	bad := &hub.Resource{Config: &v1alpha1.AISemanticCacheConfig{Embedding: v1alpha1.SemanticEmbedding{Timeout: &zero}}}
	Check(bad, nil, nil)
	n := 0
	Check(bad, nil, func(diag.Diagnostic) { n++ })
	if n != 1 {
		t.Errorf("Check without locations reported %d findings, want 1", n)
	}
}
