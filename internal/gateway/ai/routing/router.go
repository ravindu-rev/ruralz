// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"cmp"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The strategy latency sends explored of every explored + known requests first to a
// candidate that is not known as the fastest, which is 5% of them
// (docs/architecture/06-ai-llm-gateway.md "Model routing").
const (
	explored = 1
	known    = 19
)

// router is the Router of one AIModel for the requests of one ai Upstream.
type router struct {
	state        *State
	model        *modelcall.Model
	openDuration time.Duration
	// entries are what the Node knows of the candidates, by Candidate.Index.
	entries []*entry
}

// Route implements modelcall.Router.
func (r *router) Route(q modelcall.Query) modelcall.Routing {
	out := &routing{router: r, call: q.Call, open: q.Open, report: q.Report}
	for _, c := range q.Call.Candidates() {
		eligible, err := true, error(nil)
		if c.When != nil {
			eligible, err = c.When.EvalBool(q.Vars)
		}
		switch {
		case err != nil:
			if q.Report != nil {
				q.Report.Skipped(q.Call, c, err)
			}
		case eligible:
			out.left = append(out.left, c)
		}
	}
	q.Call.Routed(len(out.left), q.Report)
	r.sort(q.Call, out.left)
	return out
}

// sort brings the candidates, which are in the order of the Bundle, into that of
// the strategy.
func (r *router) sort(call *modelcall.Call, candidates []*modelcall.Candidate) {
	switch r.model.Spec.Strategy {
	case v1alpha1.AIModelStrategyLatency:
		stream := call.Streamed()
		ascending(candidates, cmp.Compare, func(c *modelcall.Candidate) (time.Duration, bool) {
			return r.entries[c.Index].firstToken(stream)
		})
	case v1alpha1.AIModelStrategyCost:
		input, _ := call.Input()
		output, _ := call.Output()
		ascending(candidates, price.Cost.Cmp, func(c *modelcall.Candidate) (price.Cost, bool) {
			if c.Price == nil || !c.Price.Complete() {
				return price.Cost{}, false
			}
			return c.Price.Estimate(input, output), true
		})
	case v1alpha1.AIModelStrategyFallback, v1alpha1.AIModelStrategyWeighted:
		// The order of the Bundle: weighted draws only the first candidate.
	}
}

// ascending sorts the candidates by their value. Those that have none come last,
// and those that are equal keep their order.
func ascending[T any](candidates []*modelcall.Candidate, compare func(a, b T) int, value func(*modelcall.Candidate) (T, bool)) {
	type ranked struct {
		candidate *modelcall.Candidate
		value     T
		known     bool
	}
	order := make([]ranked, len(candidates))
	for i, c := range candidates {
		v, ok := value(c)
		order[i] = ranked{c, v, ok}
	}
	slices.SortStableFunc(order, func(a, b ranked) int {
		switch {
		case a.known && b.known:
			return compare(a.value, b.value)
		case a.known:
			return -1
		case b.known:
			return 1
		default:
			return 0
		}
	})
	for i := range order {
		candidates[i] = order[i].candidate
	}
}

// routing is the order of the candidates for one request.
type routing struct {
	router *router
	call   *modelcall.Call
	open   func(*modelcall.Candidate) bool
	report modelcall.Report
	// left are the eligible candidates that Next has not returned, in the order of
	// the strategy.
	left []*modelcall.Candidate
	// drawn says that the strategy latency has decided whether this request
	// explores, and over that no other attempt may follow.
	drawn, over bool
}

// Next implements modelcall.Routing.
func (r *routing) Next() *modelcall.Candidate {
	if r.over || !r.call.Another() {
		return nil
	}
	now := r.router.state.clk.Now()
	free := make([]*modelcall.Candidate, 0, len(r.left))
	for _, c := range r.left {
		if (r.open == nil || !r.open(c)) && !r.router.entries[c.Index].cooling(now) {
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		return nil
	}
	c := free[r.pick(free)]
	r.left = slices.DeleteFunc(r.left, func(o *modelcall.Candidate) bool { return o == c })
	return c
}

// pick returns the index of the candidate that is next among those that are free,
// which are in the order of the strategy: the first, unless the strategy draws the
// one that gets the first attempt.
func (r *routing) pick(free []*modelcall.Candidate) int {
	if len(free) == 1 || len(r.call.Attempts()) > 0 {
		return 0
	}
	src := r.router.state.rand
	switch r.router.model.Spec.Strategy {
	case v1alpha1.AIModelStrategyWeighted:
		weights := make([]uint32, len(free))
		for i, c := range free {
			weights[i] = uint32(max(c.Weight, 0))
		}
		i, _ := balance.NewSplit(weights).Pick(src)
		return i
	case v1alpha1.AIModelStrategyLatency:
		if r.drawn {
			return 0
		}
		r.drawn = true
		if i, _ := balance.NewSplit([]uint32{known, explored}).Pick(src); i == 0 {
			return 0
		}
		// Entries that all weigh nothing have the same chance.
		i, _ := balance.NewSplit(make([]uint32, len(free)-1)).Pick(src)
		return 1 + i
	default:
		return 0
	}
}

// Failed implements modelcall.Routing.
func (r *routing) Failed(a *modelcall.Attempt) modelcall.Verdict {
	if r.report != nil {
		r.report.Failed(a)
	}
	f := a.Failure
	if cools(f.Class) {
		wait := r.router.openDuration
		if f.Stated {
			wait = f.Cooldown
		}
		r.router.entries[a.Candidate.Index].cool(a.Ended.Add(wait))
	}
	v := verdict(f.Class, r.call.Model().ContentPolicyFallback())
	if r.over = r.over || v == modelcall.Fail; r.over {
		return modelcall.Fail
	}
	return v
}

// Served implements modelcall.Routing.
func (r *routing) Served(a *modelcall.Attempt) {
	r.over = true
	if !a.FirstContent.IsZero() {
		r.router.entries[a.Candidate.Index].answered(r.call.Streamed(), a.FirstContent.Sub(a.Started), a.FirstContent)
	}
}

// cools reports whether a failure of the class keeps requests off the candidate for
// a while.
func cools(class dialect.FailureClass) bool {
	return class == dialect.FailureRateLimit || class == dialect.FailureSpendCap
}

// verdict returns what the fallback trigger matrix of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback" has for a failure of
// the class before commit. onPolicy is contentPolicyFallback of the AIModel.
func verdict(class dialect.FailureClass, onPolicy bool) modelcall.Verdict {
	switch class {
	case dialect.FailureInvalid:
		return modelcall.Fail
	case dialect.FailureContentPolicy:
		if !onPolicy {
			return modelcall.Fail
		}
		return modelcall.Fallback
	case dialect.FailureConnect, dialect.FailureServer:
		return modelcall.Retry
	case dialect.FailureRateLimit, dialect.FailureSpendCap, dialect.FailurePreContent,
		dialect.FailureCredential, dialect.FailureContextWindow, dialect.FailureUnknownModel:
		return modelcall.Fallback
	default:
		// The provider has not failed: a Policy asks for another attempt in the place
		// of this one.
		return modelcall.Retry
	}
}
