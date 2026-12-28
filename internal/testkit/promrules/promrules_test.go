// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package promrules

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// metrics parses an exposition of the counter and the gauge that the tests cover.
func metrics(t *testing.T, counter, gauge string) promtext.Set {
	t.Helper()
	set, err := promtext.ParseBytes([]byte("# TYPE " + catalog.AIFallbacksTotal + " counter\n" + counter +
		"# TYPE " + catalog.NodeBufferedBytes + " gauge\n" + gauge))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// covering returns a Check of the metrics named.
func covering(before, after promtext.Set, names ...string) Check {
	return Check{Node: "one", Before: before, After: after, Covers: func(name string) bool { return slices.Contains(names, name) }}
}

// TestSeries: the series that Prometheus sees of a Node whose requests are repeated, in
// which a counter goes on and a gauge does not, and the metrics that a test has to move
// before their queries prove anything.
func TestSeries(t *testing.T) {
	const fallback = catalog.AIFallbacksTotal + `{from="a"} `
	idle := metrics(t, fallback+"1\n", catalog.NodeBufferedBytes+" 0\n")
	busy := metrics(t, fallback+"3\n", catalog.NodeBufferedBytes+" 64\n")
	c := covering(idle, busy, catalog.AIFallbacksTotal, catalog.NodeBufferedBytes)
	for rounds, want := range map[int]map[string]string{
		0: {catalog.AIFallbacksTotal: "1 1 3 3 3 3", catalog.NodeBufferedBytes: "0 0 64 64 64 64"},
		3: {catalog.AIFallbacksTotal: "1 1 3 5 7 7 7 7", catalog.NodeBufferedBytes: "0 0 64 64 64 64 64 64"},
	} {
		c.Rounds = rounds
		got, err := c.series()
		if err != nil || len(got) != 2 {
			t.Fatalf("%d rounds: series %v, %v, want one of each metric", rounds, got, err)
		}
		for _, s := range got {
			name, labels, _ := strings.Cut(s.Series, "{")
			if s.Values != want[name] {
				t.Errorf("%d rounds: %s has the values %s, want %s", rounds, name, s.Values, want[name])
			}
			if !strings.Contains(labels, `instance="one"`) || !strings.Contains(labels, `job="ruralz"`) {
				t.Errorf("%s lacks the labels of a scrape", s.Series)
			}
		}
	}

	for _, tt := range []struct {
		name          string
		before, after promtext.Set
		want          string
	}{
		{"a metric that has not moved", idle, metrics(t, fallback+"1\n", ""), catalog.AIFallbacksTotal + " has not moved"},
		{"a metric that the Node does not give", idle, metrics(t, "", ""), catalog.AIFallbacksTotal + " has not moved"},
		{"a series that begins above 0", metrics(t, "", ""), busy, catalog.AIFallbacksTotal + `{from="a"} did not exist`},
	} {
		if _, err := covering(tt.before, tt.after, catalog.AIFallbacksTotal).series(); err == nil || !strings.HasPrefix(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error that starts with %q", tt.name, err, tt.want)
		}
	}
}

// board is a dashboard with a query of each metric, one of them in a row of panels.
const board = `{
	"templating": {"list": [{"name": "route", "allValue": ".*"}]},
	"panels": [
		{"targets": [{"expr": "rate(ruralz_ai_fallbacks_total{route=~\"$route\"}[$__rate_interval])"}]},
		{"panels": [{"targets": [{"expr": "ruralz_node_buffered_bytes"}, {"expr": "ruralz_node_buffered_bytes_limit"}]}]}
	]
}`

// writeFiles writes a directory with the dashboard and returns it with a rule file of the
// alerts named, each on one of the metrics.
func writeFiles(t *testing.T, alerts map[string]string) (dir, rules string) {
	t.Helper()
	dir = t.TempDir()
	rules = filepath.Join(dir, "rules.yaml")
	text := "groups:\n  - name: g\n    rules:\n"
	for name, expr := range alerts {
		text += "      - alert: " + name + "\n        expr: " + expr + "\n        for: 4m\n"
	}
	for path, content := range map[string]string{filepath.Join(dir, "board.json"): board, rules: text} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, rules
}

// TestQueries: a test has the queries of the metrics that it covers, with Grafana's
// variables filled in, and an alert for each that a rule file has on them.
func TestQueries(t *testing.T) {
	dir, rules := writeFiles(t, map[string]string{"Falls": "increase(ruralz_ai_fallbacks_total[15m]) > 0", "Other": "ruralz_node_buffered_bytes > 9"})
	c := covering(promtext.Set{}, promtext.Set{}, catalog.AIFallbacksTotal)
	c.Alerts = []string{`alertname="Falls"`}
	got, err := c.queries(dir, rules)
	want := []string{
		`count((rate(ruralz_ai_fallbacks_total{route=~".*"}[5m])) == (rate(ruralz_ai_fallbacks_total{route=~".*"}[5m]))) > bool 0`,
		`count(ALERTS{alertstate="firing",alertname="Falls"}) > bool 0`,
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("queries\n%s\n%v, want\n%s", strings.Join(got, "\n"), err, strings.Join(want, "\n"))
	}

	c.Alerts = nil
	if _, err := c.queries(dir, rules); err == nil || !strings.Contains(err.Error(), "1 alerts on the metrics of this test, which fires 0") {
		t.Errorf("an alert that the test does not fire: %v", err)
	}
	if _, err := covering(promtext.Set{}, promtext.Set{}, "ruralz_other").queries(dir, rules); err == nil {
		t.Error("a test without a query is not an error")
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.queries(dir, rules); err == nil || !strings.Contains(err.Error(), "broken.json") {
		t.Errorf("a dashboard that is no JSON: %v", err)
	}
}
