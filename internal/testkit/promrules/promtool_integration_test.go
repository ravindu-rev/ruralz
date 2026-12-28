// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package promrules

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestEvaluate: a query without a sample, one whose samples are all NaN and an alert that
// has not waited long enough are errors, each of which names its expression.
func TestEvaluate(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		t.Skip("promtool is not installed (make tools installs the pinned release into bin/)")
	}
	dir, rules := writeFiles(t, map[string]string{"Falls": "rate(ruralz_ai_fallbacks_total[5m]) > 0"})
	const fallback = catalog.AIFallbacksTotal + `{route="r"} `
	c := covering(metrics(t, fallback+"0\n", ""), metrics(t, fallback+"2\n", ""), catalog.AIFallbacksTotal)
	c.Alerts = []string{`alertname="Falls"`}
	for _, tt := range []struct {
		name, query string
		rounds      int
		want        string
	}{
		{name: "a query with data and an alert that waits as long as the requests go on", rounds: 5},
		{name: "an alert that waits for longer", rounds: 1, want: "ALERTS"},
		{name: "a query without a sample", query: `count((ruralz_none) == (ruralz_none)) > bool 0`, rounds: 5, want: "ruralz_none"},
		{name: "a query whose only sample is NaN", query: `count((vector(0) / 0) == (vector(0) / 0)) > bool 0`, rounds: 5, want: "vector(0)"},
	} {
		c.Rounds = tt.rounds
		series, err := c.series()
		if err != nil {
			t.Fatal(err)
		}
		queries, err := c.queries(dir, rules)
		if err != nil {
			t.Fatal(err)
		}
		if tt.query != "" {
			queries = append(queries, tt.query)
		}
		err = evaluate(t.Context(), promtool, filepath.Join(t.TempDir(), "queries.test.yaml"), rules, series, queries, c.minutes()-1)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: %v, want an error about %q", tt.name, err, tt.want)
		}
	}
}
