// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBuildRefuses: a Factory refuses what the Policy cannot count, a config.key
// that does not compile and a placement where it never decides, each with the
// code of that rule, and a faulty caller with an error of its own.
func TestBuildRefuses(t *testing.T) {
	hour := tokens(100, time.Hour)
	month := v1alpha1.QuotaCalendarMonth
	keyed := func(key string) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) {
			e.Config = &v1alpha1.AITokenBudgetConfig{Key: key, Limits: limits(hour).Limits}
		}
	}
	config := func(c *v1alpha1.AITokenBudgetConfig) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) { e.Config = c }
	}
	limited := func(edit func(*v1alpha1.TokenBudgetLimit)) func(*filter.BuildEnv) {
		l := hour
		edit(&l)
		return config(limits(hour, l))
	}
	tests := []struct {
		name string
		edit func(*filter.BuildEnv)
		code string
		err  error
	}{
		{"the config of another type", func(e *filter.BuildEnv) { e.Config = &v1alpha1.QuotaConfig{ConsumerQuota: "daily"} }, CodeConfig, nil},
		{"no config", config(nil), CodeConfig, nil},
		{"neither consumerQuota nor limits", config(&v1alpha1.AITokenBudgetConfig{}), CodeConfig, nil},
		{"both consumerQuota and limits", config(&v1alpha1.AITokenBudgetConfig{ConsumerQuota: "daily", Limits: limits(hour).Limits}), CodeConfig, nil},
		{"key with consumerQuota", config(&v1alpha1.AITokenBudgetConfig{ConsumerQuota: "daily", Key: "consumer.name"}), CodeConfig, nil},
		{"a limit without tokens and amount", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Tokens = nil }), CodeConfig, nil},
		{"a limit with tokens and amount", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Amount, l.Currency = ptr(v1alpha1.Decimal("1")), "USD" }), CodeConfig, nil},
		{"an amount without currency", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Tokens, l.Amount = nil, ptr(v1alpha1.Decimal("1")) }), CodeConfig, nil},
		{"tokens with a currency", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Currency = "USD" }), CodeConfig, nil},
		{"tokens below zero", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Tokens = ptr[int64](-1) }), CodeConfig, nil},
		{"a limit without window and calendar", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Window = nil }), CodeConfig, nil},
		{"a limit with window and calendar", limited(func(l *v1alpha1.TokenBudgetLimit) { l.Calendar = month }), CodeConfig, nil},
		{"a window of 1.5s, which the offline check refuses", config(limits(tokens(1, 1500*time.Millisecond))), CodeConfig, nil},
		{"two limits of one counter, which the offline check refuses", config(limits(hour, hour)), CodeConfig, nil},
		{"a key that is no CEL", keyed(`consumer.`), CodeCEL, nil},
		{"a key that is no string", keyed(`size(consumer.name)`), CodeCEL, nil},
		{"a key that reads a response", keyed(`response.headers["x"]`), CodeCEL, nil},
		{"a key over the cost ceiling", keyed(`request.headers.all(a, request.headers.all(b, request.headers.all(c, a + b + c != ""))) ? "a" : "b"`), CodeCost, nil},
		{"Upstream scope", func(e *filter.BuildEnv) { e.Scope = phase.ScopeUpstream }, CodeScope, nil},
		{"no onRequestBody", func(e *filter.BuildEnv) { e.Phases = phase.Of(phase.OnChunk, phase.OnLog) }, CodeScope, nil},
		{"a key without a CEL builder", func(e *filter.BuildEnv) { keyed("consumer.name")(e); e.CEL = nil }, "", ErrNoCEL},
		{"limits without a Policy", func(e *filter.BuildEnv) { e.Policy = nil }, "", ErrNoName},
	}
	fx := newFixture(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := fx.env("budget", closed, limits(hour))
			tt.edit(&env)
			_, err := Factory{}.Build(t.Context(), env)
			if err == nil {
				t.Fatal("Build = nil, want it refused")
			}
			if code, _ := errcode.CodeOf(err); code != tt.code || (tt.err != nil && !errors.Is(err, tt.err)) {
				t.Errorf("Build = %v (code %q), want code %q or %v", err, code, tt.code, tt.err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Factory{}).Build(ctx, fx.env("budget", closed, limits(hour))); !errors.Is(err, context.Canceled) {
		t.Errorf("Build with an ended context = %v, want context.Canceled", err)
	}
}

// TestBuildSite: config.key compiles at the site of the attachment, so it reads
// ai only on a Route where the request is decoded.
func TestBuildSite(t *testing.T) {
	fx := newFixture(t)
	env := fx.env("budget", closed, &v1alpha1.AITokenBudgetConfig{Key: "ai.model", Limits: limits(tokens(1, time.Hour)).Limits})
	if _, err := (Factory{}).Build(t.Context(), env); err != nil {
		t.Errorf("a key that reads ai on an AI Route: Build = %v", err)
	}
	env.Site = nil
	if _, err := (Factory{}).Build(t.Context(), env); err == nil {
		t.Error("a key that reads ai where nothing is decoded: Build = nil, want RZ-CFG-014")
	} else if code, _ := errcode.CodeOf(err); code != CodeCEL {
		t.Errorf("a key that reads ai where nothing is decoded: Build = %v, want %s", err, CodeCEL)
	}
	var places []expr.PlaceID
	env.Site = func(p expr.PlaceID) expr.Site {
		places = append(places, p)
		return expr.Site{Place: p, AI: true}
	}
	if _, err := (Factory{}).Build(t.Context(), env); err != nil || !slices.Equal(places, []expr.PlaceID{expr.PlaceTokenBudgetKey}) {
		t.Errorf("Build = %v with the sites of %v, want that of %q", err, places, expr.PlaceTokenBudgetKey)
	}
}

// TestBuildFailureMode: a Policy without a failureMode is closed.
func TestBuildFailureMode(t *testing.T) {
	fx := newFixture(t)
	for _, tt := range []struct {
		name string
		mode *v1alpha1.FailureMode
		want bool
	}{{"unset", nil, false}, {"closed", ptr(closed), false}, {"open", ptr(open), true}} {
		env := fx.env("budget", closed, limits(tokens(1, time.Hour)))
		env.Policy.Spec.FailureMode = tt.mode
		f, err := Factory{}.Build(t.Context(), env)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.(*Filter).open; got != tt.want {
			t.Errorf("failureMode %s: open = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestBuildLimits: every limit has a counter of its own, named after the Policy,
// its unit and its window, and an amount counts in millionths.
func TestBuildLimits(t *testing.T) {
	f := newFixture(t).build(t, "team", closed, limits(
		tokens(5_000_000, 24*time.Hour), amount("500.00", time.Hour), monthly(tokens(7, 0)), monthly(amount("0.000001", 0))))
	counter := func(unit string, window time.Duration) statestore.BudgetCounter {
		return statestore.BudgetCounter{Policy: "team", Unit: unit, Window: window, Month: window == 0}
	}
	want := []budget{
		{counter: counter("tokens", 24*time.Hour), limit: 5_000_000},
		{counter: counter("USD", time.Hour), limit: 500_000_000, currency: "USD"},
		{counter: counter("tokens", 0), limit: 7},
		{counter: counter("USD", 0), limit: 1, currency: "USD"},
	}
	if !slices.Equal(f.limits, want) {
		t.Errorf("limits = %+v, want %+v", f.limits, want)
	}
}
