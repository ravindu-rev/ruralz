// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBuildRefuses: a Factory refuses detectors that the schema or the offline
// check refuses, a config without any, which would let everything through, and a
// placement where the Policy does not see all of a model call, each with the code
// of that rule, and an ended context with its error.
func TestBuildRefuses(t *testing.T) {
	config := func(c *v1alpha1.AIGuardrailConfig) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) { e.Config = c }
	}
	detector := func(d v1alpha1.GuardrailDetector) func(*filter.BuildEnv) {
		return config(&v1alpha1.AIGuardrailConfig{Detectors: []v1alpha1.GuardrailDetector{d}})
	}
	without := func(ps ...phase.Phase) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) { e.Phases = phase.Of(ps...) }
	}
	tests := []struct {
		name string
		edit func(*filter.BuildEnv)
		code string
	}{
		{"the config of another type", func(e *filter.BuildEnv) { e.Config = &v1alpha1.QuotaConfig{ConsumerQuota: "daily"} }, CodeConfig},
		{"no config", config(nil), CodeConfig},
		{"no detectors", config(&v1alpha1.AIGuardrailConfig{}), CodeConfig},
		{"a detector that looks for nothing", detector(v1alpha1.GuardrailDetector{Name: "a"}), CodeConfig},
		{"a detector of two kinds", detector(v1alpha1.GuardrailDetector{Name: "a", Pattern: "x", DenyList: []string{"y"}}), CodeConfig},
		{"a pattern that is no RE2", detector(v1alpha1.GuardrailDetector{Name: "a", Pattern: `(`}), CodeConfig},
		{"an empty phrase", detector(v1alpha1.GuardrailDetector{Name: "a", DenyList: []string{""}}), CodeConfig},
		{"a moderation without time to run", detector(v1alpha1.GuardrailDetector{
			Name: "a", Moderation: &v1alpha1.GuardrailModeration{Provider: "p", Timeout: ptr(v1alpha1.Duration(0))},
		}), CodeConfig},
		{"redact beside a moderation", config(moderated(redact, "p")), CodeConfig},
		{"Upstream scope", func(e *filter.BuildEnv) { e.Scope = phase.ScopeUpstream }, CodeScope},
		{"no onRequestBody", without(phase.OnChunk, phase.OnResponse), CodeScope},
		{"no onChunk", without(phase.OnRequestBody, phase.OnResponse), CodeScope},
		{"no onResponse", without(phase.OnRequestBody, phase.OnChunk), CodeScope},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := env("guard", closed, detectors(block))
			tt.edit(&e)
			_, err := Factory{}.Build(t.Context(), e)
			if code, _ := errcode.CodeOf(err); err == nil || code != tt.code {
				t.Errorf("Build = %v (code %q), want the code %s", err, code, tt.code)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Factory{}).Build(ctx, env("guard", closed, detectors(block))); !errors.Is(err, context.Canceled) {
		t.Errorf("Build with an ended context = %v, want context.Canceled", err)
	}
}

// TestBuildDefaults: a config that sets nothing but detectors blocks, reads a
// stream event by event, lets no class of input through and gives a provider 2 s,
// and a Policy without a failureMode is closed.
func TestBuildDefaults(t *testing.T) {
	build := func(e filter.BuildEnv) *Filter {
		t.Helper()
		f, err := Factory{}.Build(t.Context(), e)
		if err != nil {
			t.Fatal(err)
		}
		return f.(*Filter)
	}
	least := &v1alpha1.AIGuardrailConfig{Detectors: []v1alpha1.GuardrailDetector{
		{Name: "asked", Moderation: &v1alpha1.GuardrailModeration{Provider: "p"}},
		{Name: "words", DenyList: []string{secret}},
	}}
	e := env("guard", closed, least)
	e.Policy.Spec.FailureMode = nil
	flt := build(e)
	if flt.action != block || flt.buffer || len(flt.allow) != 0 || flt.open || flt.name != "guard" {
		t.Errorf("action %s, buffer %v, allow %v, open %v and the name %q, want block, incremental, nothing, closed and guard",
			flt.action, flt.buffer, flt.allow, flt.open, flt.name)
	}
	if want := []moderator{{"asked", "p", "", 2 * time.Second, noCall}}; !slices.Equal(flt.moderators, want) || flt.local != 1 {
		t.Errorf("the moderators are %+v beside %d other detectors, want %+v beside one", flt.moderators, flt.local, want)
	}
	if want := []string{"asked", "words"}; !slices.Equal(flt.names, want) || flt.places["asked"] != 0 || flt.places["words"] != 1 {
		t.Errorf("the detectors are %q at %v, want %q in the order of the config", flt.names, flt.places, want)
	}
	if flt.log == nil || flt.metrics == nil || flt.clock == nil {
		t.Errorf("the log %v, the metrics %v and the clock %v, want one of each for a Policy without any", flt.log, flt.metrics, flt.clock)
	}

	all := &v1alpha1.AIGuardrailConfig{
		Action: ptr(flag), Streaming: ptr(v1alpha1.GuardrailStreamingBuffer), Allow: []v1alpha1.GuardrailInput{v1alpha1.GuardrailInputInlineMedia},
		Detectors: []v1alpha1.GuardrailDetector{{Name: "asked", Moderation: &v1alpha1.GuardrailModeration{
			Provider: "p", Model: "omni", Timeout: ptr(v1alpha1.Duration(300 * time.Millisecond)),
		}}},
	}
	flt = build(env("guard", open, all))
	if flt.action != flag || !flt.buffer || !slices.Equal(flt.allow, all.Allow) || !flt.open {
		t.Errorf("action %s, buffer %v, allow %v and open %v, want what the config sets", flt.action, flt.buffer, flt.allow, flt.open)
	}
	if want := []moderator{{"asked", "p", "omni", 300 * time.Millisecond, noCall}}; !slices.Equal(flt.moderators, want) || flt.local != 0 {
		t.Errorf("the moderators are %+v beside %d other detectors, want %+v alone", flt.moderators, flt.local, want)
	}

	// Incremental is what a stream has without the field.
	least.Streaming = ptr(v1alpha1.GuardrailStreamingIncremental)
	if build(env("guard", closed, least)).buffer {
		t.Error("streaming: incremental holds a stream")
	}
	// A Policy at Gateway scope sees what one of a Route does.
	e = env("guard", closed, least)
	e.Scope = phase.ScopeGateway
	build(e)
}
