// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeAITokenBudget

// Codes, each registered in internal/errcode.
const (
	// CodeExhausted is a request whose R a budget does not cover (429).
	CodeExhausted = "RZ-AI-006"
	// CodeNoQuota is a request without a Consumer, or of one without a quota
	// of the name in tokens or a currency (403).
	CodeNoQuota = "RZ-AI-007"
	// CodeUndecided is a request for which the Policy cannot tell the
	// counters or R, under failureMode closed (503).
	CodeUndecided = "RZ-AI-014"
	// CodeConfig is a config that the Policy cannot use.
	CodeConfig = check.CodeConfig
	// CodeCEL is a config.key with a syntax, type or unavailable-variable
	// error.
	CodeCEL = "RZ-CFG-014"
	// CodeCost is a config.key over the static cost ceiling.
	CodeCost = "RZ-CFG-015"
	// CodeScope is a placement where the Policy never decides.
	CodeScope = "RZ-CFG-020"
)

// Build errors without a code: programming errors of the caller.
var (
	// ErrNoCEL reports a Build with config.key but no CEL builder.
	ErrNoCEL = errors.New("ai.token-budget: no CEL builder")
	// ErrNoName reports a Build with config.limits but no Policy to name
	// their counters after.
	ErrNoName = errors.New("ai.token-budget: no Policy name for the counters of config.limits")
)

// Factory builds ai.token-budget Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// Build compiles one ai.token-budget Policy. A config that is not exactly one
// of a Consumer quota and limits the Policy can count is RZ-CFG-005, a
// config.key that does not compile RZ-CFG-014 or RZ-CFG-015, and a placement
// outside onRequestBody at Gateway or Route scope RZ-CFG-020. An ended ctx is
// its error, without a code.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AITokenBudgetConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "ai.token-budget: config is %T, want *v1alpha1.AITokenBudgetConfig", env.Config)
	}
	switch {
	case env.Scope == phase.ScopeUpstream:
		return nil, errcode.Errorf(CodeScope, "ai.token-budget: not allowed at Upstream scope (allowed: Gateway, Route)")
	case !env.Phases.Has(phase.OnRequestBody):
		return nil, errcode.Errorf(CodeScope, "ai.token-budget: not subscribed to onRequestBody")
	case (cfg.ConsumerQuota == "") == (len(cfg.Limits) == 0):
		return nil, errcode.Errorf(CodeConfig, "ai.token-budget: config needs exactly one of consumerQuota and limits")
	case cfg.Key != "" && cfg.ConsumerQuota != "":
		return nil, errcode.Errorf(CodeConfig, "ai.token-budget: config.key needs limits, not consumerQuota")
	}
	if err := check.Problem(cfg); err != nil {
		return nil, fmt.Errorf("ai.token-budget: %w", err)
	}
	flt := &Filter{
		quota: cfg.ConsumerQuota, digest: statestore.DigestOf(""),
		store: env.StateStore, enqueue: env.Enqueuer, timeout: env.StateStoreTimeout,
	}
	name := ""
	if p := env.Policy; p != nil {
		name = p.Metadata.Name
		flt.open = p.Spec.FailureMode != nil && *p.Spec.FailureMode == v1alpha1.FailureModeOpen
	}
	if env.Metrics != nil {
		flt.decisions = env.Metrics.AI.Budget
	}
	var err error
	if flt.limits, err = budgetsOf(name, cfg.Limits); err != nil {
		return nil, err
	}
	if cfg.Key != "" {
		if flt.key, err = compileKey(env, cfg.Key); err != nil {
			return nil, err
		}
	}
	return flt, nil
}

// compileKey compiles config.key for this attachment. The code of its first
// Issue refuses it: RZ-CFG-015 for the cost ceiling, else RZ-CFG-014.
func compileKey(env filter.BuildEnv, src string) (expr.Program, error) {
	if env.CEL == nil {
		return nil, ErrNoCEL
	}
	site := expr.Site{Place: expr.PlaceTokenBudgetKey, Scope: env.Scope, PolicyType: Type}
	if env.Site != nil {
		site = env.Site(expr.PlaceTokenBudgetKey)
	}
	prg, issues := env.CEL.Compile(site, src)
	switch {
	case prg != nil:
		return prg, nil
	case len(issues) == 0:
		return nil, errcode.Errorf(CodeCEL, "ai.token-budget: config.key did not compile")
	case issues[0].Code == CodeCost:
		return nil, errcode.Errorf(CodeCost, "ai.token-budget: config.key: %s", issues[0].Message)
	default:
		return nil, errcode.Errorf(CodeCEL, "ai.token-budget: config.key: %s", issues[0].Message)
	}
}

// budgetsOf returns the budgets of config.limits, whose counters are named after
// the Policy.
func budgetsOf(policy string, limits []v1alpha1.TokenBudgetLimit) ([]budget, error) {
	if len(limits) > 0 && policy == "" {
		return nil, ErrNoName
	}
	out := make([]budget, len(limits))
	for i, l := range limits {
		b, err := budgetOf(l)
		if err != nil {
			return nil, errcode.Errorf(CodeConfig, "ai.token-budget: config.limits[%d]: %w", i, err)
		}
		b.counter.Policy, b.counter.Unit = policy, cmp.Or(b.currency, unitTokens)
		out[i] = b
	}
	return out, nil
}

// unitTokens is the unit of the counter of a limit in tokens; that of an
// amount is its currency (docs/architecture/06-ai-llm-gateway.md "Shared and
// currency budgets", Counters).
const unitTokens = "tokens"

// budget is one budget that a request reserves in.
type budget struct {
	// counter counts what its window has used.
	counter statestore.BudgetCounter
	// limit is what a window allows: tokens, or millionths of the unit of
	// currency, which is "" for a budget in tokens.
	limit    int64
	currency string
}

// budgetOf returns the budget of l, whose counter has no name yet. It is an error
// for what validation refuses: a limit that allows neither tokens nor an amount
// of a currency, or both, and one that lasts neither for a window nor for a
// calendar month, or for both.
func budgetOf(l v1alpha1.TokenBudgetLimit) (budget, error) {
	b := budget{currency: l.Currency}
	switch {
	case l.Tokens != nil && *l.Tokens >= 0 && l.Amount == nil && l.Currency == "":
		b.limit = *l.Tokens
	case l.Tokens == nil && l.Amount != nil && l.Currency != "":
		n, err := price.Amount(*l.Amount)
		if err != nil {
			return budget{}, errNoLimit
		}
		b.limit = int64(n)
	default:
		return budget{}, errNoLimit
	}
	switch {
	case l.Window != nil && time.Duration(*l.Window) >= time.Millisecond && l.Calendar == "":
		b.counter.Window = time.Duration(*l.Window)
	case l.Window == nil && l.Calendar == v1alpha1.QuotaCalendarMonth:
		b.counter.Month = true
	default:
		return budget{}, errNoWindow
	}
	return b, nil
}
