// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/semanticcache/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeAISemanticCache

// Codes, each registered in internal/errcode.
const (
	// CodeEmbedding is a request whose question no provider has embedded, under
	// failureMode closed (503). One that the State Store fails has the RZ-STS code of
	// that failure.
	CodeEmbedding = "RZ-AI-014"
	// CodeOnlyIfCached is a request with only-if-cached that the cache does not
	// answer (504).
	CodeOnlyIfCached = "RZ-RT-018"
	// CodeConfig is a config that the Policy cannot use.
	CodeConfig = check.CodeConfig
	// CodeCEL is a config.key with a syntax, type or unavailable-variable
	// error.
	CodeCEL = "RZ-CFG-014"
	// CodeCost is a config.key over the static cost ceiling.
	CodeCost = "RZ-CFG-015"
	// CodeScope is a placement in which the Policy cannot work: not at Route
	// scope, or without onRequestBody and onResponse.
	CodeScope = "RZ-CFG-020"
)

// Build errors without a code: programming errors of the caller.
var (
	// ErrNoStore reports a Build without a State Store (BuildEnv.CacheStore or
	// StateStore).
	ErrNoStore = errors.New("ai.semantic-cache: no State Store")
	// ErrNoQueue reports a Build without a post-commit queue
	// (BuildEnv.CacheEnqueuer or Enqueuer).
	ErrNoQueue = errors.New("ai.semantic-cache: no post-commit queue")
	// ErrNoCEL reports a config.key without a CEL builder (BuildEnv.CEL).
	ErrNoCEL = errors.New("ai.semantic-cache: no CEL builder")
)

// The bounds of docs/architecture/06-ai-llm-gateway.md "Semantic Cache".
const (
	// MaxText is the longest question that the cache compares, in bytes (target).
	MaxText = 32 << 10
	// MaxEmbeddings is how many embedding calls a Node makes at once for all of its
	// Semantic Caches (target).
	MaxEmbeddings = 128
	// maxReplay is the most memory that the replay of a completion takes, several
	// times what one of statestore.MaxSemanticCompletion bytes needs.
	maxReplay = 1 << 20
	// defaultTimeout is config.embedding.timeout for a config that sets none (target).
	defaultTimeout = 2 * time.Second
)

// Options configure a Factory. Zero fields take the targets.
type Options struct {
	// Clock is the Node clock; nil uses clock.Real().
	Clock clock.Clock
	// Logger receives debug logs of what the cache has answered and of what it did
	// not keep; nil discards them.
	Logger *slog.Logger
	// MaxEmbeddings replaces the constant of the name when positive.
	MaxEmbeddings int
}

// Factory builds ai.semantic-cache Filters (filter.Factory) and holds what they share
// on a Node, which outlives snapshots: the count of the embedding calls that are under
// way. internal/filter/builtin makes one for the process. It is safe for concurrent use.
type Factory struct {
	clock clock.Clock
	log   *slog.Logger
	// embedding is how many embedding calls are under way, and most how many may be.
	embedding atomic.Int64
	most      int64
	states    sync.Pool
}

var _ filter.Factory = (*Factory)(nil)

// NewFactory returns the Factory of a Node.
func NewFactory(o Options) *Factory {
	f := &Factory{clock: o.Clock, log: o.Logger, most: MaxEmbeddings}
	if f.clock == nil {
		f.clock = clock.Real()
	}
	if f.log == nil {
		f.log = slog.New(slog.DiscardHandler)
	}
	if o.MaxEmbeddings > 0 {
		f.most = int64(o.MaxEmbeddings)
	}
	f.states.New = func() any { return new(state) }
	return f
}

// enter takes the place of one embedding call, until leave. It is false where the Node
// makes as many as it may.
func (f *Factory) enter() bool {
	if f.embedding.Add(1) > f.most {
		f.leave()
		return false
	}
	return true
}

// leave gives the place of an embedding call back.
func (f *Factory) leave() { f.embedding.Add(-1) }

// Build compiles one ai.semantic-cache Policy. An embedding that no call can make is
// RZ-CFG-005, a config.key that does not compile RZ-CFG-014 or RZ-CFG-015, and another
// scope than that of a Route or a Phase set without onRequestBody and onResponse
// RZ-CFG-020. An ended ctx is its error, without a code. The Filter uses
// BuildEnv.CacheStore and CacheEnqueuer, else the main StateStore and Enqueuer.
func (f *Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AISemanticCacheConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "ai.semantic-cache: config is %T, want *v1alpha1.AISemanticCacheConfig", env.Config)
	}
	e := &cfg.Embedding
	switch {
	case env.Scope != phase.ScopeRoute:
		return nil, errcode.Errorf(CodeScope, "ai.semantic-cache: not allowed at %s scope (allowed: Route)", env.Scope)
	case !env.Phases.Has(phase.OnRequestBody) || !env.Phases.Has(phase.OnResponse):
		return nil, errcode.Errorf(CodeScope, "ai.semantic-cache: subscribed to %v, needs onRequestBody and onResponse", env.Phases)
	case e.Provider == "" || e.Model == "":
		return nil, errcode.Errorf(CodeConfig, "ai.semantic-cache: config.embedding needs a provider and a model")
	case e.Dimensions < 1 || e.Dimensions > statestore.MaxSemanticDimensions:
		return nil, errcode.Errorf(CodeConfig, "ai.semantic-cache: config.embedding.dimensions is %d, want 1 to %d", e.Dimensions, statestore.MaxSemanticDimensions)
	}
	if err := check.Problem(cfg); err != nil {
		return nil, fmt.Errorf("ai.semantic-cache: %w", err)
	}
	flt := &Filter{
		f: f, clock: f.clock, log: f.log,
		embedding: modelcall.Embedding{Provider: e.Provider, Model: e.Model, Dimensions: int64(e.Dimensions), Timeout: defaultTimeout},
		call:      noCall,
		charge:    cfg.ChargeHits != nil && *cfg.ChargeHits,
		entries:   env.CacheStore, queue: env.CacheEnqueuer, timeout: env.StateStoreTimeout,
	}
	if e.Timeout != nil {
		flt.embedding.Timeout = time.Duration(*e.Timeout)
	}
	if flt.entries == nil {
		flt.entries = env.StateStore
	}
	if flt.queue == nil {
		flt.queue = env.Enqueuer
	}
	switch {
	case flt.entries == nil:
		return nil, ErrNoStore
	case flt.queue == nil:
		return nil, ErrNoQueue
	}
	if env.Clock != nil {
		flt.clock = env.Clock
	}
	if env.Logger != nil {
		flt.log = env.Logger
	}
	if env.Policy != nil {
		flt.name = env.Policy.Metadata.Name
	}
	if env.Metrics != nil && len(env.Metrics.AI.Calls) > 0 {
		flt.call = env.Metrics.AI.Calls[0]
	}
	if cfg.Key != "" {
		var err error
		if flt.key, err = compileKey(env, cfg.Key); err != nil {
			return nil, err
		}
	}
	return flt, nil
}

// noCall is the ID of the embedding call of a Policy without metrics, whose handles
// record nothing.
const noCall emit.AICallID = -1

// compileKey compiles config.key for this attachment. The code of its first Issue
// refuses it: RZ-CFG-015 for the cost ceiling, else RZ-CFG-014.
func compileKey(env filter.BuildEnv, src string) (expr.Program, error) {
	if env.CEL == nil {
		return nil, ErrNoCEL
	}
	site := expr.Site{Place: expr.PlaceSemanticCacheKey, Scope: env.Scope, PolicyType: Type}
	if env.Site != nil {
		site = env.Site(expr.PlaceSemanticCacheKey)
	}
	prg, issues := env.CEL.Compile(site, src)
	switch {
	case prg != nil:
		return prg, nil
	case len(issues) == 0:
		return nil, errcode.Errorf(CodeCEL, "ai.semantic-cache: config.key did not compile")
	case issues[0].Code == CodeCost:
		return nil, errcode.Errorf(CodeCost, "ai.semantic-cache: config.key: %s", issues[0].Message)
	default:
		return nil, errcode.Errorf(CodeCEL, "ai.semantic-cache: config.key: %s", issues[0].Message)
	}
}
