// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeAIGuardrail

// Codes, each registered in internal/errcode. Input that no detector reads is
// RZ-AI-002, and an answer that is too large to hold RZ-AI-013: package modelcall
// gives both.
const (
	// CodeBlocked is a request or an answer that a detector has found something
	// in, under action block (400, or the event that ends a stream).
	CodeBlocked = "RZ-AI-010"
	// CodeUndecided is one for which the Policy cannot decide, under failureMode
	// closed (503 for a request, 502 for an answer, or the event that ends a
	// stream).
	CodeUndecided = "RZ-AI-014"
	// CodeConfig is a config that the Policy cannot use.
	CodeConfig = check.CodeConfig
	// CodeScope is a placement where the Policy does not see all that it has to.
	CodeScope = "RZ-CFG-020"
)

// moderationTimeout is the timeout of a moderation detector that sets none.
const moderationTimeout = 2 * time.Second

// Factory builds ai.guardrail Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// Build compiles one ai.guardrail Policy. A config without detectors, or with one
// that the schema or the offline check refuses, is RZ-CFG-005, and a placement at
// Upstream scope, or without one of its Phases, RZ-CFG-020. An ended ctx is its
// error, without a code.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AIGuardrailConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "ai.guardrail: config is %T, want *v1alpha1.AIGuardrailConfig", env.Config)
	}
	if env.Scope == phase.ScopeUpstream {
		return nil, errcode.Errorf(CodeScope, "ai.guardrail: not allowed at Upstream scope (allowed: Gateway, Route)")
	}
	for _, p := range phases() {
		if !env.Phases.Has(p) {
			return nil, errcode.Errorf(CodeScope, "ai.guardrail: not subscribed to %s", p)
		}
	}
	if why := blind(cfg); why != "" {
		return nil, errcode.Errorf(CodeConfig, "ai.guardrail: %s", why)
	}
	set, err := detect.Compile(cfg)
	if err != nil {
		return nil, fmt.Errorf("ai.guardrail: %w", err)
	}
	flt := &Filter{
		action: v1alpha1.GuardrailActionBlock, allow: cfg.Allow, set: set,
		names: make([]string, len(cfg.Detectors)), places: make(map[string]int, len(cfg.Detectors)),
		clock: env.Clock, log: env.Logger,
	}
	if cfg.Action != nil {
		flt.action = *cfg.Action
	}
	flt.buffer = cfg.Streaming != nil && *cfg.Streaming == v1alpha1.GuardrailStreamingBuffer
	for i, d := range cfg.Detectors {
		flt.names[i], flt.places[d.Name] = d.Name, i
	}
	var calls []emit.AICallID
	if env.Metrics != nil {
		flt.metrics, calls = &env.Metrics.AI, env.Metrics.AI.Calls
	} else {
		none := emit.NoopPolicyAI()
		flt.metrics = &none
	}
	for i, d := range set.Moderations() {
		m := moderator{name: d.Name, provider: d.Moderation.Provider, model: d.Moderation.Model, timeout: moderationTimeout, call: noCall}
		if t := d.Moderation.Timeout; t != nil {
			m.timeout = time.Duration(*t)
		}
		if i < len(calls) {
			m.call = calls[i]
		}
		flt.moderators = append(flt.moderators, m)
	}
	flt.local = len(cfg.Detectors) - len(flt.moderators)
	if p := env.Policy; p != nil {
		flt.name = p.Metadata.Name
		flt.open = p.Spec.FailureMode != nil && *p.Spec.FailureMode == v1alpha1.FailureModeOpen
	}
	flt.skip = usage.Guardrail{Policy: flt.name, Phase: phase.OnChunk, Action: usage.GuardrailSkip}
	for _, m := range flt.moderators {
		flt.skip.Detectors = append(flt.skip.Detectors, m.name)
	}
	slices.Sort(flt.skip.Detectors)
	if flt.clock == nil {
		flt.clock = clock.Real()
	}
	if flt.log == nil {
		flt.log = slog.New(slog.DiscardHandler)
	}
	return flt, nil
}

// blind says why a Policy of cfg would let through what it is there to find, "" for
// a config that the schema accepts: it has no detectors, or one that looks for
// nothing or for two kinds of thing.
func blind(cfg *v1alpha1.AIGuardrailConfig) string {
	if len(cfg.Detectors) == 0 {
		return "config has no detectors"
	}
	for _, d := range cfg.Detectors {
		kinds := 0
		for _, set := range [...]bool{d.Pattern != "", len(d.DenyList) > 0, d.Moderation != nil} {
			if set {
				kinds++
			}
		}
		if kinds != 1 {
			return "detector " + d.Name + " needs exactly one of pattern, denyList and moderation"
		}
	}
	return ""
}

// phases returns the Phases of the Policy, in the order in which a request meets
// them.
func phases() [3]phase.Phase {
	return [...]phase.Phase{phase.OnRequestBody, phase.OnChunk, phase.OnResponse}
}
