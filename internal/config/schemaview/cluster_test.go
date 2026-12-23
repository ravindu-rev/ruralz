// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package schemaview

import (
	"slices"
	"testing"
)

// cluster wraps the gates of a Cluster's Rollouts.
func cluster(gates string) string {
	return envelope("Cluster", `{"environment": "prod", "rollout": {"strategy": "canary", "gates": `+gates+`}}`)
}

// TestClusterGates checks the external gates of Cluster.spec.rollout: every
// field of a gate is required, a threshold is exactly one number, and names
// are unique, since gates are a map keyed by name.
func TestClusterGates(t *testing.T) {
	const query = `"prometheus": {"query": "sum(rate(checkout_errors_total[5m]))"}`
	for _, tc := range []struct {
		name string
		src  string
		want []finding
	}{
		{"max", cluster(`[{"name": "errors", ` + query + `, "threshold": {"max": 0.5}, "interval": "30s"}]`), nil},
		{"negative min", cluster(`[{"name": "errors", ` + query + `, "threshold": {"min": -2}, "interval": "1m"}]`), nil},
		{"none", cluster(`[]`), nil},
		{
			"max and min", cluster(`[{"name": "errors", ` + query + `, "threshold": {"max": 1, "min": 0}, "interval": "30s"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors].threshold", "exactly one of max, min is allowed, found max and min", ""}},
		},
		{
			"empty threshold", cluster(`[{"name": "errors", ` + query + `, "threshold": {}, "interval": "30s"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors].threshold", "exactly one of max, min is required", ""}},
		},
		{
			"threshold in quotes", cluster(`[{"name": "errors", ` + query + `, "threshold": {"max": "0.5"}, "interval": "30s"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors].threshold.max", "", ""}},
		},
		{
			"no fields but the name", cluster(`[{"name": "errors"}]`),
			[]finding{
				{CodeSchema, "spec.rollout.gates[name=errors]", "missing required field interval", ""},
				{CodeSchema, "spec.rollout.gates[name=errors]", "missing required field prometheus", ""},
				{CodeSchema, "spec.rollout.gates[name=errors]", "missing required field threshold", ""},
			},
		},
		{
			"empty query", cluster(`[{"name": "errors", "prometheus": {"query": ""}, "threshold": {"max": 1}, "interval": "30s"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors].prometheus.query", "", ""}},
		},
		{
			"bad interval", cluster(`[{"name": "errors", ` + query + `, "threshold": {"max": 1}, "interval": "soon"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors].interval", "", ""}},
		},
		{
			"one name twice", cluster(`[{"name": "errors", ` + query + `, "threshold": {"max": 1}, "interval": "30s"}, {"name": "errors", ` + query + `, "threshold": {"max": 2}, "interval": "30s"}]`),
			[]finding{{CodeSchema, "spec.rollout.gates[name=errors]", `duplicate entry: name "errors" is already used by an earlier entry`, ""}},
		},
		{
			"credentials in Git", cluster(`[{"name": "errors", "prometheus": {"query": "up", "token": "t"}, "threshold": {"max": 1}, "interval": "30s"}]`),
			[]finding{{CodeUnknownField, "spec.rollout.gates[name=errors].prometheus.token", `unknown field "token"`, ""}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := findings(validateJSON(t, tc.src))
			// An empty message in want leaves the wording to TestErrorMapping.
			same := slices.EqualFunc(got, tc.want, func(g, w finding) bool {
				return g.code == w.code && g.path == w.path && g.hint == w.hint && (w.msg == "" || g.msg == w.msg)
			})
			if !same {
				t.Errorf("Validate() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
