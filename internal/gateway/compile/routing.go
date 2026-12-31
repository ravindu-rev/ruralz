// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// routeModels gives each AIModel of the ai Upstream up, whose spec is sp, what chooses
// its candidates (docs/architecture/06-ai-llm-gateway.md "Model routing"). The Routers
// come from the Set of the snapshot, so what the Node knows of a candidate is one for
// all Upstreams that serve its AIModel, and outlives the snapshot where the next one
// names the candidate too. How long a candidate cools when its provider names no time
// is that of the Upstream.
func (b *build) routeModels(up *ai.Upstream, sp *v1alpha1.UpstreamSpec) {
	openDuration := resilience.DefaultOpenDuration
	if cb := sp.CircuitBreaker; cb != nil && cb.OpenDuration != nil {
		openDuration = time.Duration(*cb.OpenDuration)
	}
	up.Routers = make(map[*modelcall.Model]modelcall.Router, len(up.Models))
	for _, m := range up.Models {
		up.Routers[m] = b.ai.routing.Router(m, openDuration)
	}
}

// modelEnv returns the ai.Env of rt, which reaches an ai Upstream. Each Route has one of
// its own, for what is told apart by Route: the telemetry of all calls that it makes,
// through its one ai Upstream, or through those of the steps of its composition, which
// may name several that share a model.
func (b *build) modelEnv(rt *v1alpha1.Route) *ai.Env {
	env, report := b.ai.env, &modelReport{conditions: map[string]emit.Counter{}, models: map[*modelcall.Candidate]*emit.AIModelMetrics{}}
	env.Telemetry, env.Report = map[*modelcall.Model]*ai.Telemetry{}, report
	for _, name := range aiUpstreams(b.b, rt) {
		up := b.ai.upstreams[name]
		if up == nil {
			continue
		}
		report.conditions[name] = b.plan.Upstream(name).CELErrors[emit.CELWhen]
		for _, m := range up.Models {
			if env.Telemetry[m] != nil {
				continue
			}
			metrics := b.plan.AIModel(rt.Metadata.Name, m.Name)
			env.Telemetry[m] = &ai.Telemetry{Spans: b.ai.spans[m], Metrics: metrics}
			for _, c := range m.Candidates {
				report.models[c] = metrics
			}
		}
	}
	return &env
}

// modelReport counts what becomes of the candidates that the calls of one Route ask
// (docs/architecture/10-observability.md "AI metrics").
type modelReport struct {
	// conditions counts, by the ai Upstream of a call, the candidates that it passed
	// over because their when failed.
	conditions map[string]emit.Counter
	// models are the metrics of the AIModel of each candidate.
	models map[*modelcall.Candidate]*emit.AIModelMetrics
}

var _ modelcall.Report = (*modelReport)(nil)

// Skipped implements modelcall.Report. A Report has no request whose stripe it could
// add to, and its counters move only for a candidate that a request leaves behind.
func (r *modelReport) Skipped(call *modelcall.Call, _ *modelcall.Candidate, _ error) {
	r.conditions[call.Upstream().Name].Add(0, 1)
}

// Unfit implements modelcall.Report.
func (r *modelReport) Unfit(_ *modelcall.Call, c *modelcall.Candidate, _ error) {
	r.models[c].Candidates[c.Index].Unfit.Add(0, 1)
}

// Failed implements modelcall.Report. A failed attempt is counted from its usage
// record, as every other one (ai.Telemetry).
func (*modelReport) Failed(*modelcall.Attempt) {}

// Fallback implements modelcall.Report.
func (r *modelReport) Fallback(from, to *modelcall.Attempt) {
	r.models[from.Candidate].Fallback(0, from.Candidate.Index, to.Candidate.Index, from.Failure.Class.Label())
}
