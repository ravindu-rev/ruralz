// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBuildRefuses: a Policy that could never work is refused with the code of what is
// wrong with it, and one that the Node gives too little for with an error of its own.
func TestBuildRefuses(t *testing.T) {
	embedding := func(edit func(*v1alpha1.SemanticEmbedding)) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) {
			c := config()
			edit(&c.Embedding)
			e.Config = c
		}
	}
	keyed := func(key string) func(*filter.BuildEnv) {
		return func(e *filter.BuildEnv) {
			c := config()
			c.Key = key
			e.Config = c
		}
	}
	for _, c := range []struct {
		name string
		edit func(*filter.BuildEnv)
		code string
		err  error
	}{
		{"the config of another type", func(e *filter.BuildEnv) { e.Config = &v1alpha1.CacheConfig{} }, CodeConfig, nil},
		{"no config", func(e *filter.BuildEnv) { e.Config = (*v1alpha1.AISemanticCacheConfig)(nil) }, CodeConfig, nil},
		{"no provider", embedding(func(e *v1alpha1.SemanticEmbedding) { e.Provider = "" }), CodeConfig, nil},
		{"no model", embedding(func(e *v1alpha1.SemanticEmbedding) { e.Model = "" }), CodeConfig, nil},
		{"vectors without a value", embedding(func(e *v1alpha1.SemanticEmbedding) { e.Dimensions = 0 }), CodeConfig, nil},
		{"vectors of 4097 values", embedding(func(e *v1alpha1.SemanticEmbedding) { e.Dimensions = 4097 }), CodeConfig, nil},
		{"no time for the embedding", embedding(func(e *v1alpha1.SemanticEmbedding) { e.Timeout = ptr(v1alpha1.Duration(0)) }), CodeConfig, nil},
		{"a key that is no CEL", keyed(`consumer.`), CodeCEL, nil},
		{"a key that is no string", keyed(`size(consumer.name)`), CodeCEL, nil},
		{"a key that reads a response", keyed(`response.headers["x"]`), CodeCEL, nil},
		{"a key over the cost ceiling", keyed(`request.headers.all(a, request.headers.all(b, request.headers.all(c, a + b + c != ""))) ? "a" : "b"`), CodeCost, nil},
		{"the scope of a Gateway", func(e *filter.BuildEnv) { e.Scope = phase.ScopeGateway }, CodeScope, nil},
		{"the scope of an Upstream", func(e *filter.BuildEnv) { e.Scope = phase.ScopeUpstream }, CodeScope, nil},
		{"no onRequestBody", func(e *filter.BuildEnv) { e.Phases = phase.Of(phase.OnResponse) }, CodeScope, nil},
		{"no onResponse", func(e *filter.BuildEnv) { e.Phases = phase.Of(phase.OnRequestBody) }, CodeScope, nil},
		{"no State Store", func(e *filter.BuildEnv) { e.StateStore = nil }, "", ErrNoStore},
		{"no queue", func(e *filter.BuildEnv) { e.Enqueuer = nil }, "", ErrNoQueue},
		{"a key without a CEL builder", func(e *filter.BuildEnv) { keyed("consumer.name")(e); e.CEL = nil }, "", ErrNoCEL},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			env := fx.env(config())
			c.edit(&env)
			f, err := fx.factory.Build(t.Context(), env)
			if err == nil || f != nil {
				t.Fatalf("Build = %v, %v, want it refused", f, err)
			}
			if code, _ := errcode.CodeOf(err); code != c.code || c.err != nil && !errors.Is(err, c.err) {
				t.Errorf("Build = %v (code %q), want code %q or %v", err, code, c.code, c.err)
			}
		})
	}
	fx := newFixture(t, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fx.factory.Build(ctx, fx.env(config())); !errors.Is(err, context.Canceled) {
		t.Errorf("Build with an ended ctx = %v, want %v", err, context.Canceled)
	}
}

// TestBuildLongestVectors: vectors of 4,096 values are the longest that a Policy may
// compare.
func TestBuildLongestVectors(t *testing.T) {
	fx := newFixture(t, Options{})
	cfg := config()
	cfg.Embedding.Dimensions = 4096
	x := fx.begin(t, fx.build(t, cfg), facade().request(france, false))
	if got := x.verdict(); got != "miss" {
		t.Errorf("a question: %s, want a miss", got)
	}
}

// TestBuildSite: config.key compiles as the place of its own at the site of the
// attachment, which knows whether the Route reads calls of models. Without one there is
// no ai to read.
func TestBuildSite(t *testing.T) {
	fx := newFixture(t, Options{})
	cfg := config()
	cfg.Key = "ai.model"
	env := fx.env(cfg)
	if _, err := fx.factory.Build(t.Context(), env); err != nil {
		t.Errorf("a key that reads ai on an AI Route: Build = %v", err)
	}
	var places []expr.PlaceID
	site := env.Site
	env.Site = func(p expr.PlaceID) expr.Site {
		places = append(places, p)
		return site(p)
	}
	if _, err := fx.factory.Build(t.Context(), env); err != nil || !slices.Equal(places, []expr.PlaceID{expr.PlaceSemanticCacheKey}) {
		t.Errorf("Build = %v with the sites of %v, want that of %v", err, places, expr.PlaceSemanticCacheKey)
	}
	env.Site = nil
	if _, err := fx.factory.Build(t.Context(), env); err == nil {
		t.Error("a key that reads ai where nothing is decoded: Build = nil, want RZ-CFG-014")
	} else if code, _ := errcode.CodeOf(err); code != CodeCEL {
		t.Errorf("a key that reads ai where nothing is decoded: Build = %v, want %s", err, CodeCEL)
	}
}

// TestBuildStores: the cache is in the deployment of stateStore.cache, with a queue of
// its own, and in the main State Store only on a Gateway that has no other.
func TestBuildStores(t *testing.T) {
	fx := newFixture(t, Options{})
	apart := &store{Fake: &statestoretest.Fake{Semantic: statestoretest.NewSemanticModel(statestore.Limits{}), Clock: fx.clk}}
	aside := &queue{}
	env := fx.env(config())
	env.CacheStore, env.CacheEnqueuer = apart, aside
	f, err := fx.factory.Build(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	fx.begin(t, f.(*Filter), facade().request(france, false)).answer(t, ending{doc: facade().doc("Paris.")})
	if a, b := apart.lookups.Load(), fx.store.lookups.Load(); a != 1 || b != 0 {
		t.Errorf("%d lookups go to stateStore.cache and %d to the main State Store, want 1 and 0", a, b)
	}
	if a, b := len(aside.writes), len(fx.queue.writes); a != 1 || b != 0 {
		t.Errorf("%d stores go to the queue of stateStore.cache and %d to the main one, want 1 and 0", a, b)
	}
	// Without it both go to the main one.
	fx.learn(t, fx.build(t, config()), facade(), france, "Paris.")
	if fx.store.lookups.Load() != 1 {
		t.Error("no lookup goes to the main State Store of a Gateway without stateStore.cache")
	}
}

// TestBuildEnvironment: the clock and the log of an attachment replace those of the
// Factory, and one without metrics or a name counts and says as much as there is.
func TestBuildEnvironment(t *testing.T) {
	fx := newFixture(t, Options{})
	other := newFixture(t, Options{})
	other.clk.Advance(time.Hour)
	env := fx.env(config())
	env.Clock, env.Logger = other.clk, slog.New(slog.NewJSONHandler(other.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	env.Policy, env.Metrics = nil, nil
	f, err := fx.factory.Build(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	fx.begin(t, f.(*Filter), facade().request(france, false)).answer(t, ending{doc: facade().doc("Paris."), gone: true})
	if lines := other.log.lines(t); len(lines) != 2 || lines[0]["policy"] != "" {
		t.Errorf("the log of the attachment has %v, want what the cache decided and what it did not keep", lines)
	}
	if lines := fx.log.lines(t); len(lines) != 0 {
		t.Errorf("the log of the Factory has %v, want nothing", lines)
	}
	if n := fx.route.settled.n.Load(); n != 0 {
		t.Errorf("%d embedding calls are counted for a Policy without a name in the metrics", n)
	}
}

// TestNewFactory: a Factory needs nothing, and makes 128 embedding calls at once.
func TestNewFactory(t *testing.T) {
	f := NewFactory(Options{})
	if f.clock == nil || f.log == nil || f.log.Enabled(t.Context(), slog.LevelError) {
		t.Errorf("a Factory without options has the clock %v and the log %v", f.clock, f.log)
	}
	n := 0
	for f.enter() {
		n++
	}
	if n != 128 {
		t.Errorf("%d embedding calls at once, want 128", n)
	}
	f.leave()
	if !f.enter() {
		t.Error("the place of a call that is over is not free")
	}
}

// TestMessages: what refuses a Policy says which field is wrong and never repeats a key.
func TestMessages(t *testing.T) {
	fx := newFixture(t, Options{})
	cfg := config()
	cfg.Embedding.Dimensions = 4097
	if _, err := fx.factory.Build(t.Context(), fx.env(cfg)); err == nil || !strings.Contains(err.Error(), "config.embedding.dimensions is 4097, want 1 to 4096") {
		t.Errorf("Build = %v, want the field with its limits", err)
	}
	cfg = config()
	cfg.Key = `"unfinished`
	if _, err := fx.factory.Build(t.Context(), fx.env(cfg)); err == nil || !strings.Contains(err.Error(), "ai.semantic-cache: config.key: ") {
		t.Errorf("Build = %v, want the field", err)
	}
}
