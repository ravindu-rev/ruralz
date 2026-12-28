// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package promrules runs the queries of the shipped dashboards and alerts on the
// metrics of a Node under test (docs/architecture/10-observability.md "Grafana
// dashboard pack" and "Alert rules"). A query can be valid PromQL on metrics that
// exist and still never have data, as one that joins labels no Node gives together;
// only a query that has run on what a Node exposes is known to show something.
package promrules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// Check is what one test shows of the metrics of the catalog. Prometheus sees it as
// two scrapes before the requests of the test, one after each round of them and three
// more, a minute apart.
type Check struct {
	// Node is the name of the Node, the instance label of its series.
	Node string
	// Before and After are its metrics before the first request and after the last one.
	Before, After promtext.Set
	// Covers says whether the test moves the metric of a name, that of a family or of one
	// of its samples. A query and an alert belong to the test when they name such a metric.
	Covers func(name string) bool
	// Alerts are label matchers, one for each alert that belongs to the test, which has to
	// fire.
	Alerts []string
	// Rounds is how many minutes in a row the requests of the test are repeated, for alerts
	// that wait before they fire; 0 is 1.
	Rounds int
}

// Run checks that the test has moved every metric it covers, and that every query and
// alert on one of them has data then. `make integration` puts the pinned promtool of bin/
// on PATH; without it no query runs.
func (c Check) Run(t *testing.T) {
	t.Helper()
	series, err := c.series()
	if err != nil {
		t.Error(err)
	}
	t.Run("promtool", func(t *testing.T) {
		promtool, err := exec.LookPath("promtool")
		if err != nil {
			t.Skip("promtool is not installed (make tools installs the pinned release into bin/)")
		}
		root, err := binaries.RepoRoot(".")
		if err != nil {
			t.Fatal(err)
		}
		deploy := filepath.Join(root, "deploy", "grafana")
		rules := filepath.Join(deploy, "rules", "ruralz.rules.yaml")
		queries, err := c.queries(filepath.Join(deploy, "dashboards"), rules)
		if err != nil {
			t.Fatal(err)
		}
		if err := evaluate(t.Context(), promtool, filepath.Join(t.TempDir(), "queries.test.yaml"), rules, series, queries, c.minutes()-1); err != nil {
			t.Error(err)
		}
	})
}

// input is one series of a file of promtool.
type input struct {
	Series string `json:"series"`
	Values string `json:"values"`
}

// rounds returns how many rounds of the requests there are.
func (c Check) rounds() int { return max(c.Rounds, 1) }

// minutes returns how many scrapes there are.
func (c Check) minutes() int { return 2 + c.rounds() + 3 }

// series returns the series of the metrics that the test covers. The error names each
// metric that has not moved, as its queries would prove nothing, and each series that did
// not exist before the first request, as Prometheus never sees such a one move.
func (c Check) series() ([]input, error) {
	var out []input
	var wrong []error
	for _, f := range catalog.Families() {
		if !c.Covers(f.Name) {
			continue
		}
		moved := false
		var samples []promtext.Sample
		if fam := c.After.Families[f.Name]; fam != nil {
			samples = fam.Samples
		}
		for _, s := range samples {
			was, err := c.Before.Value(s.Name, s.Labels)
			if err != nil {
				wrong = append(wrong, fmt.Errorf("%s%s did not exist before the first request, and Prometheus never sees that it moved", s.Name, s.Labels))
			}
			moved = moved || s.Value != was
			labels := maps.Clone(s.Labels)
			labels["instance"], labels["job"] = c.Node, "ruralz"
			out = append(out, input{s.Name + labels.String(), c.values(f.Kind, was, s.Value)})
		}
		if !moved {
			wrong = append(wrong, fmt.Errorf("%s has not moved, so its queries prove nothing", f.Name))
		}
	}
	return out, errors.Join(wrong...)
}

// values returns the values of a series that a round of the requests moves from was to is:
// whatever counts goes on by as much in each round.
func (c Check) values(kind catalog.Kind, was, is float64) string {
	out := []float64{was, was}
	for range c.rounds() {
		next := is
		if len(out) > 2 && kind != catalog.Gauge {
			next = out[len(out)-1] + is - was
		}
		out = append(out, next)
	}
	texts := make([]string, 0, c.minutes())
	for _, v := range append(out, slices.Repeat(out[len(out)-1:], c.minutes()-len(out))...) {
		texts = append(texts, strconv.FormatFloat(v, 'g', -1, 64))
	}
	return strings.Join(texts, " ")
}

// sample is one sample that an expression has to return.
type sample struct {
	Labels string  `json:"labels"`
	Value  float64 `json:"value"`
}

// expression is one query of a file of promtool.
type expression struct {
	Expr string   `json:"expr"`
	At   string   `json:"eval_time"`
	Want []sample `json:"exp_samples"`
}

// belongs reports whether expr names a metric that the test covers.
func (c Check) belongs(expr string) bool {
	return slices.ContainsFunc(regexp.MustCompile(`\bruralz_[a-z0-9_]+`).FindAllString(expr, -1), c.Covers)
}

// queries returns the queries of the panels under dashboards that belong to the test, and
// one for each of its alerts, which asks whether that fires. Each of them is 1 when there
// is something to see.
func (c Check) queries(dashboards, rules string) ([]string, error) {
	panels, err := panelQueries(dashboards)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, expr := range panels {
		if c.belongs(expr) {
			// A sample equals itself unless it is NaN, which a panel shows as no data.
			out = append(out, fmt.Sprintf("count((%s) == (%[1]s)) > bool 0", expr))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no dashboard in %s has a query of this test", dashboards)
	}
	text, err := os.ReadFile(rules) //nolint:gosec // G304: a file of the repository under test.
	if err != nil {
		return nil, err
	}
	watched := 0
	for line := range strings.Lines(string(text)) {
		if _, expr, ok := strings.Cut(line, "expr:"); ok && c.belongs(expr) {
			watched++
		}
	}
	if watched != len(c.Alerts) {
		return nil, fmt.Errorf("%s has %d alerts on the metrics of this test, which fires %d", rules, watched, len(c.Alerts))
	}
	for _, alert := range c.Alerts {
		out = append(out, fmt.Sprintf(`count(ALERTS{alertstate="firing",%s}) > bool 0`, alert))
	}
	return out, nil
}

// panelQueries returns the expressions of the panels of every dashboard in dir, with every
// variable at All and the interval of rates at 5 minutes.
func panelQueries(dir string) ([]string, error) {
	type panel struct {
		Panels  []json.RawMessage
		Targets []struct{ Expr string }
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range files {
		text, err := os.ReadFile(name) //nolint:gosec // G304: a file of the repository under test.
		if err != nil {
			return nil, err
		}
		var d struct {
			panel
			Templating struct {
				List []struct{ Name, AllValue string }
			}
		}
		if err := json.Unmarshal(text, &d); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		values := []string{"$__rate_interval", "5m"}
		for _, v := range d.Templating.List {
			values = append(values, "$"+v.Name, v.AllValue)
		}
		variables := strings.NewReplacer(values...)
		for left := d.Panels; len(left) > 0; left = left[1:] {
			var p panel
			if err := json.Unmarshal(left[0], &p); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			left = append(left, p.Panels...)
			for _, target := range p.Targets {
				out = append(out, variables.Replace(target.Expr))
			}
		}
	}
	return out, nil
}

// evaluate has promtool run the queries on the series and the alerts of rules, at the
// minute given, and returns an error unless each of them is 1. It writes its file to path.
func evaluate(ctx context.Context, promtool, path, rules string, series []input, queries []string, minute int) error {
	tests := make([]expression, 0, len(queries))
	for _, expr := range queries {
		tests = append(tests, expression{expr, strconv.Itoa(minute) + "m", []sample{{"{}", 1}}})
	}
	file, err := json.Marshal(map[string]any{
		"rule_files": []string{rules}, "evaluation_interval": "1m",
		"tests": []any{map[string]any{"interval": "1m", "input_series": series, "promql_expr_test": tests}},
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, file, 0o600); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil { //nolint:gosec // G204: promtool from PATH with a file of the test.
		return fmt.Errorf("queries without data: %w\n%s", err, out)
	}
	return nil
}
