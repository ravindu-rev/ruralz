// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package opa is the authz.opa Policy type: it authorizes a request with a
// compiled Rego query over the Policy's modules and data
// (docs/architecture/08-security-and-identity.md "Authorization" and "OPA
// and Cedar schemas", docs/adr/0019-expressions-authorization-comprehension-
// stop.md). It is an authz-class Filter, failureMode closed only, and
// never calls the State Store. Only ruralzd links it: it links OPA's
// evaluator, while the offline side every binary runs is
// internal/filter/authz/opa/check.
//
// # Engine
//
// The Policy's modules arrive compiled (filter.BuildEnv.Engine): from its
// inline module at stage J, or from its policy artifact, fetched and
// verified at the activation, both under the built-in allowlist. Build
// compiles config.query on that compiler once per engine and query
// (check.Program.Query), shared by the snapshot's Policies and carried
// over from the previous snapshot, and each request evaluates it with
// OPA's topdown. The data document is the engine's, immutable, behind a
// lock-free read-only storage.Store, never storage/inmem.
//
// # Decision
//
// The query runs once per request, on the request goroutine, in
// onRequestBody when it may read input.request.body, which makes
// the body a gate, else in onRequestHeaders. Its input is the base
// variables as JSON (expr.BaseJSON), with request.body only in
// onRequestBody. A Filter makes and converts only the members that the
// Rego refers to (check.Program.Reads), which it cannot tell from all of
// them. Only true allows; false, undefined or a value that is no
// boolean denies with 403 RZ-AUTH-011. An evaluation error, a built-in's
// error included (strict built-in errors), or the deadline, the smaller of
// the time left in the request and Deadline, cannot decide: 403
// RZ-AUTH-015 under closed. Each decision counts in
// ruralz_auth_decisions_total.
//
// # Body
//
// A Filter that decides in onRequestBody reads the body
// (filter.JSONReader), so its Route refuses a client's body that claims to be
// JSON and is not strict JSON before any Policy runs (400 RZ-RT-028). Before
// the evaluation, a decoded body over its cap is filter.ErrTooLarge (413
// RZ-RT-003) and a refused buffer reservation filter.ErrBudget (503
// RZ-RT-004), no decision; a body an earlier Policy wrote that claims to be
// JSON and is not strict JSON cannot decide, 403 RZ-AUTH-015, since a rule
// such as `deny if input.request.body.role == "admin"` is undefined over a
// null body while the Upstream may read the role. Only an empty body and one
// of another media type are null in input.
//
// # Time
//
// OPA looks for the deadline between the steps of an evaluation, and not while it converts
// the input. So a request whose values take longer than their size tells cannot decide, 403
// RZ-AUTH-015: one with a number of more than 4,300 digits (target), those that its
// exponent stands for included, with exponents that stand for more than 524,288 digits
// (target) in all, or with more than 64 names and texts (target) that OPA's hash puts next
// to another one, which only happens on purpose. What the Rego does not read of the request
// does not count.
//
// # Built-ins
//
// A built-in goes through the values of its call, however long these are. So an evaluation
// has 524,288 steps (target) for all that its built-ins do, each of some 10 ns and at most
// some 32 bytes. Each call counts what it does, either before OPA's own function runs or in
// a function of this package that gives the same results (budget). It ends the evaluation
// once the steps are used up or the deadline is over, and where a number that it makes, or
// reads out of a text, has more digits than one of the request may have. Such an evaluation
// cannot decide either, 403 RZ-AUTH-015.
//
// Build compiles the regular expressions and globs that stand in the Rego as constants. An
// evaluation counts what it takes to compile another one, and the prepared query keeps those
// that were used last, some 4 MiB of them (target).
//
// # Memory
//
// Rego reads values of OPA's own, so what it reads of the decoded body is there a second
// time while the query runs, as ast.InterfaceToValue makes it: some 40 bytes for an element
// of an array and some 350 for an object of one member. A Filter reserves what that takes
// at most, by the shape of the body, before it converts
// (docs/architecture/02-configuration-model.md "Body buffering and limits"), and gives
// it back after the decision; a refused reservation is filter.ErrBudget as above. Of
// the query's result nothing is made but whether it is true, so a rule whose value is a
// part of the body does not copy that part.
//
// What the evaluation makes beside the input is not reserved. The steps of the built-ins
// bound what these make, such as the parts of a text, to some 16 MiB (target), and the
// deadline bounds the rest.
package opa

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"time"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/metrics"
	"github.com/open-policy-agent/opa/v1/topdown"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeAuthzOPA

// Codes, each registered in internal/errcode.
const (
	// CodeDenied is a request the query does not allow (403).
	CodeDenied = "RZ-AUTH-011"
	// CodeConfig is a config of another type or a query that is no Rego
	// reference into data.
	CodeConfig = "RZ-CFG-005"
	// CodeScope is a placement in which the query never runs.
	CodeScope = "RZ-CFG-020"
)

// Deadline is the most one evaluation runs: 5 ms (target), or less when
// the request has less time left.
const Deadline = 5 * time.Millisecond

// Error types a Filter names for the span's error.type
// (filter.Result.Err).
const (
	errTypeEval     = "rego_error"
	errTypeDeadline = "deadline"
	errTypeInput    = "input"
)

// ErrNoEngine reports a Build of a Policy naming a bundle without its
// compiled engine, which the activation always provides after fetching the
// artifact: a fault of the release. Inline policies compile in Build when
// stage J's engine is absent.
var ErrNoEngine = errors.New("authz.opa: no compiled engine")

// Factory builds authz.opa Filters (filter.Factory). The zero Factory
// evaluates under Deadline.
type Factory struct {
	// Deadline overrides Deadline when positive.
	Deadline time.Duration
	// Clock times the deadline; nil means clock.Real().
	Clock clock.Clock
}

var _ filter.Factory = Factory{}

// preparedKey shares one prepared query among the Policies of a snapshot
// that run one query on one engine.
type preparedKey struct {
	engine, query string
}

// Build prepares config.query on the Policy's compiled engine and fixes
// the Phase it decides in (package documentation). A config of another
// type, or a query that is no Rego reference into data, is RZ-CFG-005; a
// query that does not prepare is RZ-CFG-053; a placement where the query
// would never decide is RZ-CFG-020, or RZ-CFG-053 for an engine that reads
// the body placed where the body is not available. An ended ctx is its
// error, without a code; a Build without BuildEnv.Engine is ErrNoEngine.
func (f Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AuthzOPAConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "authz.opa: config is %T, want *v1alpha1.AuthzOPAConfig", env.Config)
	}
	if f, why := check.ConfigProblem(cfg); why != "" {
		return nil, errcode.Errorf(CodeConfig, "authz.opa: config.%s: %s", f, why)
	}
	if why := check.QueryProblem(cfg.Query); why != "" {
		return nil, errcode.Errorf(CodeConfig, "authz.opa: config.query %q %s", cfg.Query, why)
	}
	decide, err := decisionPhase(env)
	if err != nil {
		return nil, err
	}
	eng := env.Engine
	if eng == nil && cfg.Module != "" {
		// Stage J compiles an inline module before every activation;
		// compile it here too for a Build without it, refusing what stage
		// J refuses.
		ce, fs, err := check.New().Inline(ctx, cfg)
		switch {
		case err != nil:
			return nil, err
		case len(fs) > 0:
			return nil, errcode.Errorf(fs[0].Code, "authz.opa: config.%s: %s", fs[0].Path, fs[0].Message)
		}
		eng = ce
	}
	if eng == nil {
		return nil, ErrNoEngine
	}
	prog, ok := eng.Value.(*check.Program)
	if !ok || prog == nil {
		return nil, fmt.Errorf("%w: the engine is %T", ErrNoEngine, eng.Value)
	}
	deadline := f.Deadline
	if deadline <= 0 {
		deadline = Deadline
	}
	clk := f.Clock
	if clk == nil {
		clk = clock.Real()
	}
	key := preparedKey{engine: prog.Key, query: cfg.Query}
	var pq *prepared
	if prev, ok := env.Previous.(*Filter); ok && prev != nil && prev.key == key {
		pq = prev.query
	}
	if pq == nil {
		prepare := func() (any, error) { return prepareQuery(ctx, prog, cfg.Query) }
		var v any
		if env.Shared != nil {
			v, err = env.Shared.Get(key, prepare)
		} else {
			v, err = prepare()
		}
		if err != nil {
			return nil, err
		}
		pq = v.(*prepared)
	}
	if decide != phase.OnRequestBody && pq.reads.Has("request", "body") {
		return nil, errcode.Errorf(hub.CodeEngineCompile, "authz.opa: the Rego reads input.request.body, which %s does not provide", decide)
	}
	return &Filter{
		Decider: auth.NewAuthz(env.Metrics), query: pq, key: key, decide: decide,
		body: decide == phase.OnRequestBody, deadline: deadline, clk: clk, secret: maphash.Bytes(maphash.MakeSeed(), nil) | 1,
	}, nil
}

// prepared is a query as a Filter evaluates it.
type prepared struct {
	query    *check.Query
	compiler *ast.Compiler
	store    *store
	// functions are those of the Counted built-ins, and patterns what they have compiled.
	functions map[string]*topdown.Builtin
	patterns  *patterns
	// reads is the part of the input that the query can read.
	reads *expr.Excerpt
}

// prepareQuery prepares query on prog's compiler over its data: RZ-CFG-053
// when it does not prepare.
func prepareQuery(ctx context.Context, prog *check.Program, query string) (*prepared, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, err := prog.Query(query)
	if err != nil {
		return nil, errcode.Errorf(hub.CodeEngineCompile, "authz.opa: config.query %q does not prepare: %v", query, err)
	}
	rego := []any{q.Body}
	for _, name := range slices.Sorted(maps.Keys(prog.Compiler.Modules)) {
		rego = append(rego, prog.Compiler.Modules[name])
	}
	return &prepared{
		query: q, compiler: prog.Compiler, store: newStore(prog.Data), functions: functions(), patterns: newPatterns(rego...),
		reads: prog.Reads(query),
	}, nil
}

// decisionPhase returns the Phase the query decides in: onRequestBody when
// env subscribes the Policy to it, else onRequestHeaders. Upstream scope,
// or a Phase set with neither, is RZ-CFG-020: the Filter would never be
// called in a Phase where it decides, which would admit every request.
func decisionPhase(env filter.BuildEnv) (phase.Phase, error) {
	switch {
	case env.Scope == phase.ScopeUpstream:
		return 0, errcode.Errorf(CodeScope, "authz.opa: not allowed at Upstream scope (allowed: Gateway, Route)")
	case env.Phases.Has(phase.OnRequestBody):
		return phase.OnRequestBody, nil
	case env.Phases.Has(phase.OnRequestHeaders):
		return phase.OnRequestHeaders, nil
	default:
		return 0, errcode.Errorf(CodeScope, "authz.opa: subscribed to neither onRequestHeaders nor onRequestBody")
	}
}

// Filter is a prepared authz.opa Policy. The embedded Decider counts its
// decisions and builds its answers. It is immutable and safe for
// concurrent use: a prepared query evaluates concurrently.
type Filter struct {
	*auth.Decider
	query    *prepared
	key      preparedKey
	decide   phase.Phase
	body     bool
	deadline time.Duration
	clk      clock.Clock
	secret   uint64 // An odd number (work).
}

var _ filter.JSONReader = (*Filter)(nil)

// ReadsRequestJSON reports whether the query decides over the request body:
// the inline module may read it, or readsBody says that the bundle's does.
func (f *Filter) ReadsRequestJSON() bool { return f.body }

// Handle decides in its Phase and continues in every other one (package
// documentation, "Decision", "Body", "Time" and "Memory").
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != f.decide {
		return filter.Next()
	}
	if f.body {
		if r, ok := f.ReadBody(ctx, x); !ok {
			return r
		}
	}
	in, err := f.query.reads.BaseJSON(x.Vars(), f.body)
	if err != nil {
		return f.Undecided(x, "", &evalError{kind: errTypeInput, err: err})
	}
	held, err := inputSize(in, f.secret)
	if err != nil {
		return f.Undecided(x, "", &evalError{kind: errTypeInput, err: err})
	}
	if held > 0 {
		if err := x.Reserve(held); err != nil {
			return filter.Undecided("", err)
		}
		defer x.Release(held)
	}
	allow, err := f.evaluate(ctx, in)
	switch {
	case err != nil:
		return f.Undecided(x, "", err)
	case allow:
		return f.Allow(x)
	default:
		return f.Deny(x, CodeDenied)
	}
}

// evaluate reports whether the query allows the request, of which in is what it can read.
// It keeps nothing of what it makes of that. An error is an *evalError.
func (f *Filter) evaluate(ctx context.Context, in map[string]any) (bool, error) {
	v, err := ast.InterfaceToValue(in)
	if err != nil {
		return false, &evalError{kind: errTypeInput, err: err}
	}
	if err := ctx.Err(); err != nil {
		return false, &evalError{kind: errTypeDeadline, err: err}
	}
	q, b := f.query, newBudget(f.query.patterns)
	defer context.AfterFunc(ctx, b.Cancel)()
	defer f.clk.AfterFunc(f.deadline, b.Cancel).Stop()
	results, last := 0, false
	err = topdown.NewQuery(q.query.Body).
		WithQueryCompiler(q.query.Compiler).
		WithCompiler(q.compiler).
		WithStore(q.store).
		WithTransaction(readTxn{}).
		WithBuiltins(q.functions).
		WithStrictBuiltinErrors(true).
		WithMetrics(metrics.NoOp()).
		WithInput(ast.NewTerm(v)).
		WithCancel(b).
		Iter(ctx, func(r topdown.QueryResult) error {
			results++
			last = r[q.query.Value].Value == ast.Boolean(true)
			return nil
		})
	if err != nil {
		kind := errTypeEval
		switch {
		case b.stopped.Load():
			kind = errTypeDeadline
		case b.err() != nil:
			kind = errTypeInput
		}
		return false, &evalError{kind: kind, err: redact(err)}
	}
	return results == 1 && last, nil
}

// redact keeps of an evaluation error what holds no request data: an OPA
// error's code and location, whose message may quote input values; any
// other error, such as the deadline, as it is.
func redact(err error) error {
	var te *topdown.Error
	if errors.As(err, &te) {
		if te.Location != nil {
			return fmt.Errorf("rego %s at %s", te.Code, te.Location)
		}
		return fmt.Errorf("rego %s", te.Code)
	}
	return err
}

// evalError is an evaluation that cannot decide. It names the span's
// error.type; its text holds no request data (redact).
type evalError struct {
	kind string
	err  error
}

// Error returns the cause's text.
func (e *evalError) Error() string { return e.err.Error() }

// Unwrap returns the cause.
func (e *evalError) Unwrap() error { return e.err }

// ErrorType returns the span's error.type.
func (e *evalError) ErrorType() string { return e.kind }
