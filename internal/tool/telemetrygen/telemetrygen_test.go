// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// committedDir is deploy/grafana relative to this package.
func committedDir() string { return filepath.Join("..", "..", "..", "deploy", "grafana") }

// testFile names the promtool test file under testdata of the rule file at
// rules: "ruralz.rules.test.yaml" for "rules/ruralz.rules.yaml".
func testFile(rules string) string {
	return strings.TrimSuffix(path.Base(rules), ".yaml") + ".test.yaml"
}

// TestGeneratedUpToDate is the drift check of the generated alert rules and
// dashboards: a fresh in-memory run
// equals the committed files byte for byte, and no committed file carries
// the generated-file marker without being generated (a renamed or dropped
// dashboard left behind).
func TestGeneratedUpToDate(t *testing.T) {
	files, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(committedDir(), filepath.FromSlash(f.path)))
		if err != nil {
			t.Errorf("%s: %v (run go generate ./internal/tool/telemetrygen)", f.path, err)
			continue
		}
		if !bytes.Equal(got, f.data) {
			t.Errorf("deploy/grafana/%s is stale: run go generate ./internal/tool/telemetrygen", f.path)
		}
		if !bytes.Contains(bytes.ToLower(f.data), []byte(generatedMarker)) {
			t.Errorf("%s lacks the generated-file marker %q", f.path, generatedMarker)
		}
	}
	stale, err := staleGenerated(committedDir(), files)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range stale {
		t.Errorf("deploy/grafana/%s carries the telemetrygen marker but is no longer generated: run go generate ./internal/tool/telemetrygen", rel)
	}
}

// TestCommittedDashboards applies the dashboard check to every committed
// dashboard, including hand-written ones.
func TestCommittedDashboards(t *testing.T) {
	problems, err := checkDashboardDir(filepath.Join(committedDir(), "dashboards"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// TestDashboardFixtureFails: a panel on a metric outside the catalog fails
// the check, and so do a non-Ruralz metric in a panel or an annotation, a
// bare histogram family name, an unknown label, an enumeration value or le
// bound the family does not export, and variables over an unknown metric
// or a histogram family name. Loki and test data queries, custom,
// interval, textbox, constant and ad hoc variables and PromQL comments
// raise nothing.
func TestDashboardFixtureFails(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "bad-dashboard.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := checkDashboardJSON("bad-dashboard.json", data)
	want := []string{
		"$route: ruralz_route_requests_total is not a metric of the telemetry catalog",
		"$upstream: ruralz_upstream_attempt_duration_seconds is a histogram with no series of that name",
		"annotation Restarts: process_start_time_seconds is not a metric of the telemetry catalog",
		"Unknown family > A: ruralz_unknown_total is not a metric of the telemetry catalog",
		"Not a Ruralz metric > A: up is not a metric of the telemetry catalog",
		"Histogram family name > A: ruralz_http_request_duration_seconds is a histogram with no series of that name: select ruralz_http_request_duration_seconds_bucket",
		`Row > Wrong label > A: ruralz_http_requests_total has no label "listener"`,
		`Row > Wrong reason > A: ruralz_node_degraded_info{reason="bogus_reason"}: "bogus_reason" is not a value of reason`,
		`Row > Bound that is not exported > A: ruralz_http_gateway_duration_seconds_bucket{le=~"0.001|9"}: "9" is not a value of le`,
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, w) }) {
			t.Errorf("missing problem %q in:\n%s", w, strings.Join(got, "\n"))
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d problems, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
}

func TestCheckDashboardJSONMalformed(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"not json", `{`, "not JSON"},
		{"not an object", `[]`, "not a dashboard object"},
		{"no title", `{"panels": []}`, "no title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkDashboardJSON("d.json", []byte(tc.data))
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Errorf("got %q, want one problem containing %q", got, tc.want)
			}
		})
	}
}

// TestCheckExpr covers the expression check and the alert rule check.
func TestCheckExpr(t *testing.T) {
	for _, tc := range []struct {
		name, expr string
		want       []string // substrings, one per expected problem
	}{
		{"counter", `sum by (route) (rate(ruralz_http_requests_total{route=~"$route",status_class="5xx"}[5m]))`, nil},
		{"histogram bucket", `histogram_quantile(0.99, sum by (le) (rate(ruralz_http_gateway_duration_seconds_bucket{le="0.001"}[$__rate_interval])))`, nil},
		{"histogram sum and count", `ruralz_filter_duration_seconds_sum / ruralz_filter_duration_seconds_count`, nil},
		{"integer bound in OpenMetrics form", `ruralz_config_activation_duration_seconds_bucket{le="2.0"}`, nil},
		{"small bound in g form", `ruralz_http_gateway_duration_seconds_bucket{le="1e-05"}`, nil},
		{"plus inf bound", `ruralz_http_gateway_duration_seconds_bucket{le="+Inf"}`, nil},
		{"target labels", `ruralz_runtime_goroutines{instance="n1",job="ruralz"}`, nil},
		{"identifier containing ruralz", `x_is_not_checked_here_but_ruralz_is > 0`, []string{"x_is_not_checked_here_but_ruralz_is is not a metric"}},
		{"unless offset clause", `delta(ruralz_telemetry_folded_label_sets[15m]) > 0 or (ruralz_telemetry_folded_label_sets > 0 unless ruralz_telemetry_folded_label_sets offset 15m)`, nil},
		{"aggregation keywords", `topk(5, sum without (instance) (ruralz_state_ops_total)) and on (kind) group_left count(ruralz_state_ops_total) by (kind)`, nil},
		{"plain alternation", `ruralz_security_cleartext_hops{hop=~"state_store|telemetry|admin"}`, nil},
		{"regex matching a value", `ruralz_security_cleartext_hops{hop=~"state_.*"}`, nil},
		{"regex with an alternation in a group", `ruralz_security_cleartext_hops{hop=~"(state_store|admin)|tele.+"}`, nil},
		{"regex with a class", `ruralz_security_cleartext_hops{hop=~"[a-z|]+_store"}`, nil},
		{"empty alternative and value select a missing label", `ruralz_node_degraded_info{reason=~"|lkg_boot"} + ruralz_node_degraded_info{reason!=""}`, nil},
		{"le alternation with dots", `ruralz_http_gateway_duration_seconds_bucket{le=~"0.001|0.00015"}`, nil},
		{"le alternation with escapes", `ruralz_http_gateway_duration_seconds_bucket{le=~"0\\.001|\\+Inf"}`, nil},
		{"comments", "# gateway time\nsum(ruralz_http_active_requests) # by (nothing_total)\n# ruralz_unknown_total", nil},
		{"comment inside a label list", "sum by (route # one ( per Route\n) (ruralz_http_requests_total)", nil},
		{"code label is not enumerated", `ruralz_http_node_responses_total{code="RZ-RT-005"}`, nil},
		{"name matcher", `{__name__="ruralz_tap_events_dropped_total"}`, nil},
		{"single-quoted and backquoted", "ruralz_state_calls_total{op='gcra',result=`ok`}", nil},
		{"braced variable", `rate(ruralz_state_calls_total{op="${op}"}[${__range}])`, nil},
		{"numbers", `ruralz_telemetry_series > 1e-05 * 0x10 + .5`, nil},
		{"grafana label_values", `label_values(ruralz_http_requests_total, route)`, nil},
		{"grafana label_values without metric", `label_values(route)`, nil},
		{"unknown metric", `rate(ruralz_unknown_total[5m])`, []string{"ruralz_unknown_total is not a metric"}},
		{"foreign metric", `up == 0`, []string{"up is not a metric"}},
		{"suffix on a counter", `ruralz_http_requests_total_count`, []string{"ruralz_http_requests_total_count is not a metric"}},
		{"unknown label", `ruralz_http_requests_total{listener="a"}`, []string{`has no label "listener"`}},
		{"le on a counter", `ruralz_http_requests_total{le="1"}`, []string{`has no label "le"`}},
		{"le on the count series", `ruralz_http_gateway_duration_seconds_count{le="0.001"}`, []string{`has no label "le"`}},
		{"bound in text form", `ruralz_config_activation_duration_seconds_bucket{le="2"}`, []string{`"2" is not a value of le`}},
		{"bound of another set", `ruralz_http_gateway_duration_seconds_bucket{le="60.0"}`, []string{`"60.0" is not a value of le`}},
		{"bad enumeration value", `ruralz_node_degraded_info{reason="no_such_reason"}`, []string{`"no_such_reason" is not a value of reason`}},
		{"bad alternation value", `ruralz_node_degraded_info{reason!~"lkg_boot|bogus|crl_stale"}`, []string{`"bogus" is not a value of reason`}},
		{"bound alternation", `ruralz_http_gateway_duration_seconds_bucket{le=~"0.001|9"}`, []string{`"9" is not a value of le`}},
		{"unescaped plus in a bound", `ruralz_http_request_body_bytes_bucket{le=~"1.048576e+06"}`, []string{`"1.048576e+06" matches no value of le`}},
		{"regex matching nothing", `ruralz_security_cleartext_hops{hop=~"state_.*|bogus.*"}`, []string{`"bogus.*" matches no value of hop`}},
		{"invalid regex", `ruralz_security_cleartext_hops{hop=~"(admin"}`, []string{"invalid regular expression"}},
		{"regex valid only inside the anchor group", `ruralz_security_cleartext_hops{hop=~"admin)|(state_store"}`, []string{"invalid regular expression"}},
		{"histogram family name", `rate(ruralz_http_request_duration_seconds[5m])`, []string{"is a histogram with no series of that name"}},
		{"histogram family name matcher", `{__name__="ruralz_filter_duration_seconds"}`, []string{"is a histogram with no series of that name"}},
		{"label_values unknown label", `label_values(ruralz_http_requests_total, upstream)`, []string{`has no label "upstream"`}},
		{"selector without a name", `{route="a"}`, []string{"a selector has no metric name"}},
		{"unterminated string", `ruralz_http_requests_total{route="a}`, []string{"unterminated string"}},
		{"matcher without operator", `ruralz_http_requests_total{route}`, []string{"no matcher operator"}},
		{"matcher without quotes", `ruralz_http_requests_total{route=a}`, []string{"no quoted value"}},
		{"malformed matcher", `ruralz_http_requests_total{,}`, []string{"malformed label matcher"}},
		{"unbalanced range", `rate(ruralz_http_requests_total[5m`, []string{"unbalanced"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkExpr(tc.expr)
			if len(got) != len(tc.want) {
				t.Fatalf("checkExpr(%q) = %q, want %d problem(s)", tc.expr, got, len(tc.want))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

// TestOpenMetricsFloat pins the le rendering the rules and panels match.
func TestOpenMetricsFloat(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{2, "2.0"},
		{1, "1.0"},
		{60, "60.0"},
		{3600, "3600.0"},
		{0.001, "0.001"},
		{0.00015, "0.00015"},
		{0.00001, "1e-05"},
		{0.000025, "2.5e-05"},
		{1048576, "1.048576e+06"},
		{2.5, "2.5"},
	} {
		if got := openMetricsFloat(tc.in); got != tc.want {
			t.Errorf("openMetricsFloat(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for in, want := range map[string]string{"+Inf": "+Inf", "-Inf": "-Inf", "NaN": "NaN"} {
		f := map[string]float64{"+Inf": posInf(), "-Inf": -posInf(), "NaN": posInf() - posInf()}[in]
		if got := openMetricsFloat(f); got != want {
			t.Errorf("openMetricsFloat(%s) = %q", in, got)
		}
	}
}

func posInf() float64 {
	zero := 0.0
	return 1 / zero
}

// documentedRule is one rule of the YAML block of OBS "Alert rules".
type documentedRule struct {
	group, name, expr, forDur, severity string
}

// documentedRules reads the rules of the YAML block of OBS "Alert rules",
// comments cut.
func documentedRules(t *testing.T) []documentedRule {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "10-observability.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), "\n### Alert rules\n")
	if !ok {
		t.Fatal(`no "### Alert rules" section`)
	}
	_, section, ok = strings.Cut(section, "\n```yaml\n")
	if !ok {
		t.Fatal("no YAML block under Alert rules")
	}
	block, _, _ := strings.Cut(section, "\n```\n")
	var out []documentedRule
	group := ""
	for line := range strings.SplitSeq(block, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		line, _, _ = strings.Cut(line, " #")
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		value = strings.TrimSpace(value)
		if key == "- name" {
			group = value
			continue
		}
		if key == "- alert" {
			out = append(out, documentedRule{group: group, name: value})
			continue
		}
		if len(out) == 0 {
			continue
		}
		r := &out[len(out)-1]
		switch key {
		case "expr":
			r.expr = value
		case "for":
			r.forDur = value
		case "labels":
			r.severity = strings.TrimSuffix(strings.TrimPrefix(value, "{severity: "), "}")
		}
	}
	return out
}

// TestRulesMatchDocument: every rule of OBS "Alert rules" is generated in its
// group with the document's expression, for duration and severity, in the
// document's order, and no other threshold rule is.
func TestRulesMatchDocument(t *testing.T) {
	want := documentedRules(t)
	var got []documentedRule
	for _, g := range ruleGroups() {
		if strings.HasSuffix(g.name, "-slo-burn-rate") {
			continue
		}
		for _, r := range g.rules {
			got = append(got, documentedRule{group: g.name, name: r.name, expr: r.expr, forDur: r.forDur, severity: r.severity})
		}
	}
	if len(want) != 23 {
		t.Errorf("the document lists %d rules, want 23", len(want))
	}
	for i := range max(len(got), len(want)) {
		var g, w documentedRule
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("rule %d = %+v,\n\twant the document's %+v", i, g, w)
		}
	}
}

// TestRuleFiles: the rules of Ruralz Control are a file of their own, since
// RuralzControlNoLeader pages where nothing exports its series: the Gateway's
// file reads no ruralz_control_ metric, the other file reads nothing else and
// says when to load it.
func TestRuleFiles(t *testing.T) {
	files := ruleFiles()
	if len(files) != 2 || files[0].path != gatewayRulesFile || files[1].path != controlRulesFile {
		t.Fatalf("rule files = %+v", files)
	}
	for _, f := range files {
		control := f.path == controlRulesFile
		for _, g := range f.groups {
			for _, r := range g.rules {
				s := &exprScanner{src: r.expr}
				s.scan()
				for _, sel := range s.selectors {
					if strings.HasPrefix(sel.name, "ruralz_control_") != control {
						t.Errorf("%s: %s reads %s", f.path, r.name, sel.name)
					}
				}
			}
		}
		got := string(renderRules(f))
		if says := strings.Contains(got, "# Load it only where Ruralz Control runs"); says != control {
			t.Errorf("%s says when to load it: %v, want %v", f.path, says, control)
		}
	}
	if got := string(renderRules(files[1])); !strings.Contains(got, "          dashboard: Ruralz Control and Rollouts\n"+
		"          description: 'Stale replica: serves only Nodes without an active digest; at 30 s stale it sends Reconnect and its Nodes move'\n"+
		"          summary: ") {
		t.Errorf("RuralzControlReplicaStale has no description:\n%s", got)
	}
}

// TestBurnRateRules: a page and a ticket rule for every SLO objective of
// 90% or more, none for SLO-GW-3 (50%), at 14 and 6 times the budget.
func TestBurnRateRules(t *testing.T) {
	thresholds := map[string][2]string{
		"SLO-GW-1": {"0.007", "0.003"},
		"SLO-GW-2": {"0.14", "0.06"},
		"SLO-GW-4": {"0.14", "0.06"},
		"SLO-GW-5": {"0.14", "0.06"},
		"SLO-GW-6": {"0.14", "0.06"},
		"SLO-GW-7": {"0.014", "0.006"},
		"SLO-AI-1": {"0.14", "0.06"},
		"SLO-CP-1": {"0.7", "0.3"},
		"SLO-CP-2": {"0.014", "0.006"},
	}
	rules := burnRateRules(slos())
	if len(rules) != 2*len(thresholds) {
		t.Fatalf("got %d burn-rate rules, want %d", len(rules), 2*len(thresholds))
	}
	for _, r := range rules {
		id := r.extra[0].value
		th, ok := thresholds[id]
		if !ok {
			t.Errorf("%s: unexpected burn-rate rule for %s", r.name, id)
			continue
		}
		long, short, v := "[1h]", "[5m]", th[0]
		if r.severity == severityTicket {
			long, short, v = "[6h]", "[30m]", th[1]
		}
		if strings.Count(r.expr, "> "+v) != 2 || !strings.Contains(r.expr, long) || !strings.Contains(r.expr, short) {
			t.Errorf("%s %s: %q lacks windows %s, %s or threshold %s", r.name, id, r.expr, long, short, v)
		}
	}
	for _, s := range slos() {
		if s.id == "SLO-GW-3" && s.budget() != "0.5" {
			t.Errorf("SLO-GW-3 budget = %s", s.budget())
		}
		if s.id == "SLO-GW-1" && s.budget() != "0.0005" {
			t.Errorf("SLO-GW-1 budget = %s", s.budget())
		}
	}
}

func TestCheckRulesProblems(t *testing.T) {
	bad := []ruleGroup{{name: "g", rules: []alertRule{
		{name: "lowercase", expr: "ruralz_unknown_total > 0", forDur: "5 minutes", severity: "info", dashboard: "Nope"},
		{name: "RuralzDup", expr: "ruralz_tap_events_dropped_total > 0", severity: severityTicket, dashboard: dashTelemetry, summary: "s"},
		{name: "RuralzDup", expr: "ruralz_tap_events_dropped_total > 0", severity: severityTicket, dashboard: dashTelemetry, summary: "s"},
	}}}
	got := checkRules(bad, dashboardTitles())
	for _, w := range []string{
		"is not a metric", "alert names match", `severity "info"`, `for "5 minutes"`,
		`dashboard "Nope"`, "no summary", "duplicate rule RuralzDup",
	} {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, w) }) {
			t.Errorf("missing problem %q in %q", w, got)
		}
	}
	if got := checkRules(ruleGroups(), dashboardTitles()); len(got) != 0 {
		t.Errorf("generated rules: %q", got)
	}
}

// TestDashboardPack: the dashboards of OBS "Grafana dashboard pack" in
// order, each a valid Grafana model with unique panel IDs inside the
// 24-column grid.
func TestDashboardPack(t *testing.T) {
	want := []string{
		"Ruralz Gateway overview", "Route detail", "Policies and Filter Chain", "Upstreams and resilience",
		"State Store, Rate Limits and Quotas", "Node runtime and configuration", "Telemetry health", "SLO burn rates",
		"Plugins", "Ruralz Control and Rollouts", "AI gateway",
	}
	if got := dashboardTitles(); !slices.Equal(got, want) {
		t.Fatalf("dashboard titles = %q, want %q", got, want)
	}
	for _, d := range dashboards() {
		data, err := renderDashboard(d)
		if err != nil {
			t.Fatal(err)
		}
		var m gDashboard
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("%s: %v", d.uid, err)
		}
		if m.UID != d.uid || m.Title != d.title || !slices.Contains(m.Tags, packTag) {
			t.Errorf("%s: uid %q, title %q, tags %q", d.uid, m.UID, m.Title, m.Tags)
		}
		ids := map[int]bool{}
		for _, p := range m.Panels {
			if ids[p.ID] || p.GridPos.X+p.GridPos.W > gridColumns || len(p.Targets) == 0 {
				t.Errorf("%s: panel %d %q: duplicate ID, outside the grid or no target", d.uid, p.ID, p.Title)
			}
			ids[p.ID] = true
		}
		if problems := checkDashboardJSON(d.uid, data); len(problems) != 0 {
			t.Errorf("%s: %q", d.uid, problems)
		}
	}
	// The SLO dashboard has a budget and a burn-rate panel per SLO. Burn
	// rates draw the ticket and page lines only where burn-rate rules exist;
	// SLO-GW-3, whose burn rate cannot exceed 2, draws its threshold rule's
	// line at 1.
	slo := sloDashboard()
	if len(slo.panels) != 2*len(slos()) {
		t.Fatalf("SLO dashboard has %d panels, want %d", len(slo.panels), 2*len(slos()))
	}
	for i, s := range slos() {
		p := slo.panels[2*i+1]
		want := []float64{ticketFactor, pageFactor}
		if s.id == "SLO-GW-3" {
			want = []float64{1}
			if !strings.Contains(p.description, "RuralzGatewayP50") || !strings.Contains(p.description, "at 2.") {
				t.Errorf("%s: description %q", p.title, p.description)
			}
		}
		if !slices.Equal(p.thresholds, want) {
			t.Errorf("%s: thresholds %v, want %v", p.title, p.thresholds, want)
		}
	}
	// Route detail charts duration per Route.
	for _, p := range routeDashboard().panels {
		if p.title != "Duration" {
			continue
		}
		for _, tg := range p.targets {
			if !strings.Contains(tg.expr, "sum by (le, route)") || !strings.HasSuffix(tg.legend, " {{route}}") {
				t.Errorf("Route detail duration target %q (%q) is not per Route", tg.expr, tg.legend)
			}
		}
	}
}

// TestSessionOperationPanels: Route detail charts the operations of GraphQL
// sessions per selected Route, by what became of them and by the time that
// those of each type took.
func TestSessionOperationPanels(t *testing.T) {
	quantile := func(of string) string {
		return "histogram_quantile(" + of + ", sum by (le, route, type) (rate(" + catalog.GraphQLSessionOperationSeconds +
			`_bucket{route=~"$route"}` + rateWindow + ")))"
	}
	for title, want := range map[string]struct{ unit, description, exprs string }{
		"Operations of GraphQL sessions": {
			unitOps, strings.Join(catalog.SessionOperationResults(), " "),
			"sum by (route, result) (rate(" + catalog.GraphQLSessionOperationsTotal + `{route=~"$route"}` + rateWindow + "))",
		},
		"Duration of the operations of GraphQL sessions": {unitSeconds, "subscription", quantile("0.5") + "\n" + quantile("0.99")},
	} {
		i := slices.IndexFunc(routeDashboard().panels, func(p panelDef) bool { return p.title == title })
		if i < 0 {
			t.Errorf("Route detail has no panel %q", title)
			continue
		}
		p := routeDashboard().panels[i]
		var exprs []string
		for _, target := range p.targets {
			exprs = append(exprs, target.expr)
		}
		if got := strings.Join(exprs, "\n"); got != want.exprs || p.unit != want.unit {
			t.Errorf("Route detail panel %q charts\n%s\nin %s, want\n%s\nin %s", title, got, p.unit, want.exprs, want.unit)
		}
		for _, word := range strings.Fields(want.description) {
			if !strings.Contains(p.description, word) {
				t.Errorf("the description of Route detail panel %q does not name %s", title, word)
			}
		}
	}
}

// TestCachePanels: Route detail charts the Response Cache's background
// revalidations per selected Route and result, and the State Store
// dashboard the Node's dropped revalidations by reason beside the
// cache_revalidation_saturated reason.
func TestCachePanels(t *testing.T) {
	find := func(d dashboardDef, title string) (panelDef, bool) {
		for _, p := range d.panels {
			if p.title == title {
				return p, true
			}
		}
		return panelDef{}, false
	}
	p, ok := find(routeDashboard(), "Response Cache revalidations")
	if !ok || len(p.targets) != 1 ||
		p.targets[0].expr != `sum by (route, result) (rate(ruralz_cache_revalidations_total{route=~"$route"}`+rateWindow+`))` ||
		p.targets[0].legend != "{{route}} {{result}}" {
		t.Errorf("Route detail revalidations panel = %+v, %v", p, ok)
	}
	// The hit ratio counts hits and stale hits; the origin offload adds the
	// coalesced misses, which reused another miss's fetch. Both leave
	// bypasses out.
	ratio := func(results string) string {
		return `sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result=~"` + results + `"}` + rateWindow +
			`)) / sum by (route) (rate(ruralz_cache_requests_total{route=~"$route",result!="bypass"}` + rateWindow + `))`
	}
	for title, results := range map[string]string{
		"Response Cache hit ratio":      "hit|stale",
		"Response Cache origin offload": "hit|stale|coalesced",
	} {
		p, ok := find(routeDashboard(), title)
		if !ok || len(p.targets) != 1 || p.targets[0].expr != ratio(results) || p.unit != unitPercent {
			t.Errorf("Route detail panel %q = %+v, %v", title, p, ok)
		}
	}
	p, ok = find(stateDashboard(), "Response Cache revalidation drops")
	saturated := catalog.ReasonCacheRevalidationSaturated.String()
	if !ok || len(p.targets) != 2 ||
		p.targets[0].expr != `sum by (reason) (increase(ruralz_cache_revalidation_drops_total`+rateWindow+`))` ||
		p.targets[1].expr != `max by (instance) (ruralz_node_degraded_info{reason="`+saturated+`"})` {
		t.Errorf("State Store revalidation drops panel = %+v, %v", p, ok)
	}
	for _, reason := range catalog.CacheRevalidationDropReasons() {
		if !strings.Contains(p.description, reason) {
			t.Errorf("the drops panel description does not name %s", reason)
		}
	}
}

// panelsReading returns the titles of d's panels whose queries read a series
// of the family name.
func panelsReading(d dashboardDef, name string) []string {
	var out []string
	for _, p := range d.panels {
		for _, tg := range p.targets {
			s := &exprScanner{src: tg.expr}
			s.scan()
			if slices.ContainsFunc(s.selectors, func(sel selector) bool {
				f, _, ok := resolveFamily(sel.name)
				return ok && f.Name == name
			}) {
				out = append(out, p.title)
				break
			}
		}
	}
	return out
}

// TestIngressPanels: the Upstreams dashboard charts every family of the messages
// of event sources, with each end that a message can have, and the overview the
// messages of devices. One family counts both, and nothing but the other
// families of a source or a listener says which of the two a name is: each of the
// two panels takes the names that have them.
func TestIngressPanels(t *testing.T) {
	upstreams, overview := upstreamsDashboard(), overviewDashboard()
	for _, name := range []string{
		catalog.IngressMessagesTotal, catalog.IngressLagMessages, catalog.IngressHoldsTotal, catalog.IngressHeldMessages, catalog.IngressPausedPartitions, catalog.IngressHoldExpiriesTotal,
	} {
		if len(panelsReading(upstreams, name)) == 0 {
			t.Errorf("no panel of the Upstreams dashboard charts %s", name)
		}
	}
	// Each Node has other partitions of Kafka, and every one has the whole stream of NATS.
	lag := upstreams.panels[slices.IndexFunc(upstreams.panels, func(p panelDef) bool { return p.title == "Lag of event sources" })]
	if want := []targetDef{
		q("sum by (listener) ("+catalog.IngressLagMessages+`{protocol="kafka"})`, "{{listener}}"),
		q("max by (listener) ("+catalog.IngressLagMessages+`{protocol="nats"})`, "{{listener}}"),
	}; !slices.Equal(lag.targets, want) || lag.unit != unitShort {
		t.Errorf("the lag is charted as %+v in %s, want %+v", lag.targets, lag.unit, want)
	}
	messages := func(of string) string {
		return "sum by (listener, result) (rate(" + catalog.IngressMessagesTotal + rateWindow + ") and on (instance, listener) " + of + ")"
	}
	for _, tt := range []struct {
		d           dashboardDef
		title, expr string
		results     []string
	}{
		{upstreams, "Messages of event sources by end", messages(catalog.IngressHeldMessages), catalog.EventSourceResults()},
		{overview, "Messages of devices by result", messages(catalog.MQTTConnections), []string{"refused", "dropped"}},
	} {
		if got := panelsReading(tt.d, catalog.IngressMessagesTotal); !slices.Equal(got, []string{tt.title}) {
			t.Errorf("%s charts messages in the panels %q, want %q alone", tt.d.title, got, tt.title)
			continue
		}
		p := tt.d.panels[slices.IndexFunc(tt.d.panels, func(p panelDef) bool { return p.title == tt.title })]
		if len(p.targets) != 1 || p.targets[0].expr != tt.expr || p.unit != unitOps {
			t.Errorf("panel %q charts %+v in %s, want %s", tt.title, p.targets, p.unit, tt.expr)
		}
		for _, result := range tt.results {
			if !strings.Contains(p.description, result+": ") {
				t.Errorf("the description of panel %q does not say what %s is", tt.title, result)
			}
		}
	}
}

// TestPluginPanels: the Plugins dashboard charts every Plugin family, the
// Plugin degraded reasons, and the share of calls within the bound of
// SLO-GW-4 per selected Policy.
func TestPluginPanels(t *testing.T) {
	d := pluginsDashboard()
	n := 0
	for _, f := range catalog.Families() {
		if !strings.HasPrefix(f.Name, "ruralz_plugin_") {
			continue
		}
		n++
		if len(panelsReading(d, f.Name)) == 0 {
			t.Errorf("no panel charts %s", f.Name)
		}
	}
	if n != 8 {
		t.Errorf("the catalog has %d Plugin families, want 8", n)
	}
	want := map[string]string{
		"Calls within the overhead objective": `sum by (policy) (rate(ruralz_plugin_call_overhead_seconds_bucket{policy=~"$policy",le="5e-05"}` + rateWindow +
			`)) / sum by (policy) (rate(ruralz_plugin_call_overhead_seconds_count{policy=~"$policy"}` + rateWindow + `))`,
		"Reserved memory per Node": `sum by (instance) (ruralz_plugin_memory_reserved_bytes)`,
		"Plugin degraded reasons":  `max by (instance, reason) (ruralz_node_degraded_info{reason=~"plugin_.*"}) > 0`,
	}
	for _, p := range d.panels {
		if expr, ok := want[p.title]; ok {
			if len(p.targets) != 1 || p.targets[0].expr != expr {
				t.Errorf("panel %q = %+v, want %q", p.title, p.targets, expr)
			}
			delete(want, p.title)
		}
	}
	for title := range want {
		t.Errorf("no panel %q", title)
	}
}

// TestControlPanels: the Ruralz Control dashboard charts every family of
// Ruralz Control, reads the per-Cluster gauges and counters of the leader
// through max, so a former leader's last samples are not added, and draws the
// thresholds of the alerts it charts.
func TestControlPanels(t *testing.T) {
	d := controlDashboard()
	for _, f := range catalog.ControlFamilies() {
		if len(panelsReading(d, f.Name)) == 0 {
			t.Errorf("no panel charts %s", f.Name)
		}
	}
	for _, name := range []string{
		catalog.ControlRolloutsTotal, catalog.ControlRolloutStateInfo, catalog.ControlNacksTotal, catalog.ControlDriftNodes,
		catalog.ControlQuarantinedNodes, catalog.ControlClusterNodes, catalog.ControlSchemaSkewNodes, catalog.ControlGitDivergenceSeconds,
		catalog.ControlBuildFailuresTotal, catalog.ControlEnrollmentsTotal, catalog.ControlAuditEventsTotal, catalog.ControlAuditExportLagEntries,
		catalog.ControlRevocationEntries, catalog.ControlRevokedKeysServed, catalog.ControlFeedSilentRelays, catalog.ControlFeedDroppedTotal,
	} {
		for _, p := range d.panels {
			for _, tg := range p.targets {
				if strings.Contains(tg.expr, name) && !strings.HasPrefix(tg.expr, "max") {
					t.Errorf("panel %q reads the leader's %s without max: %s", p.title, name, tg.expr)
				}
			}
		}
	}
	want := map[string]float64{
		"Time since the leader was heard":  10,
		"Git divergence":                   3600,
		"Audit entries waiting for export": 10000,
		"Revocation entries":               80000,
	}
	for _, p := range d.panels {
		if line, ok := want[p.title]; ok != (len(p.thresholds) > 0) || ok && !slices.Equal(p.thresholds, []float64{line}) {
			t.Errorf("panel %q: thresholds %v, want %v", p.title, p.thresholds, line)
		}
		delete(want, p.title)
	}
	for title := range want {
		t.Errorf("no panel %q", title)
	}
}

// TestAIPanels: the AI gateway dashboard charts every AI family, keeps costs
// apart by currency, never adds the reasoning tokens to the output tokens they
// are a part of, and narrows each query by every variable whose label its
// family has.
func TestAIPanels(t *testing.T) {
	d := aiDashboard()
	n := 0
	for _, f := range catalog.Families() {
		if !strings.HasPrefix(f.Name, "ruralz_ai_") {
			continue
		}
		n++
		if len(panelsReading(d, f.Name)) == 0 {
			t.Errorf("no panel charts %s", f.Name)
		}
	}
	if n != 25 {
		t.Errorf("the catalog has %d AI families, want 25", n)
	}
	vars := map[string]string{"route": "route", "aimodel": "aimodel", "provider": "provider", "from": "provider"}
	for _, p := range d.panels {
		for _, tg := range p.targets {
			if strings.Contains(tg.expr, catalog.AICostTotal) && !strings.Contains(tg.expr, ", currency) (") {
				t.Errorf("panel %q adds costs up over currencies: %s", p.title, tg.expr)
			}
			if strings.Contains(tg.expr, catalog.AITokensTotal) && !strings.Contains(tg.expr, "by (type)") &&
				!strings.Contains(tg.expr, "type!=\"reasoning\"") && !strings.Contains(tg.expr, `type=~"input|`) {
				t.Errorf("panel %q counts reasoning tokens twice: %s", p.title, tg.expr)
			}
			s := &exprScanner{src: tg.expr}
			s.scan()
			for _, sel := range s.selectors {
				f, _, ok := resolveFamily(sel.name)
				if !ok || !strings.HasPrefix(f.Name, "ruralz_ai_") {
					continue
				}
				// The failures of an AIProvider have no AIModel, so the attempts
				// they are divided by are those of every AIModel.
				all := p.title == "Share of attempts that failed"
				for _, l := range f.Labels {
					v, ok := vars[l.Name]
					if !ok || all && v == "aimodel" {
						continue
					}
					if !slices.ContainsFunc(sel.matchers, func(m matcher) bool {
						return m.label == l.Name && (m.value == "$"+v || l.Name == "aimodel" && m.value == "")
					}) {
						t.Errorf("panel %q does not narrow %s by $%s: %s", p.title, f.Name, v, tg.expr)
					}
				}
			}
		}
	}
	const w = "[$__rate_interval]"
	lost := `sum by (provider) (rate(ruralz_ai_usage_missing_total{provider=~"$provider",reason=~"none_reported|interrupted|oversized"}` + w + `))`
	want := map[string]string{
		"Model calls with reported usage": "1 - " + lost + ` / (sum by (provider) (rate(ruralz_ai_settlements_total{provider=~"$provider"}` + w + `)) + ` + lost + `)`,
		"Semantic Cache hit ratio": `sum by (route) (rate(ruralz_ai_semantic_cache_requests_total{route=~"$route",result="hit"}` + w +
			`)) / sum by (route) (rate(ruralz_ai_semantic_cache_requests_total{route=~"$route",result!="bypass"}` + w + `))`,
		"Share of requests a Token Budget refused": `sum by (policy) (rate(ruralz_ai_budget_decisions_total{result=~"denied|no_quota|fail_closed"}` + w +
			`)) / sum by (policy) (rate(ruralz_ai_budget_decisions_total` + w + `))`,
		"Semantic Cache degraded reasons": `max by (instance, reason) (ruralz_node_degraded_info{reason=~"semantic_cache_unsupported|state_store_eviction_policy"}) > 0`,
		"Share of the calls of MCP tools that failed": `sum by (policy, tool) (rate(ruralz_ai_mcp_tool_errors_total` + w +
			`)) / sum by (policy, tool) (rate(ruralz_ai_mcp_tool_duration_seconds_count` + w + `))`,
	}
	for _, p := range d.panels {
		if expr, ok := want[p.title]; ok {
			if len(p.targets) != 1 || p.targets[0].expr != expr {
				t.Errorf("panel %q = %+v, want %q", p.title, p.targets, expr)
			}
			delete(want, p.title)
		}
	}
	for title := range want {
		t.Errorf("no panel %q", title)
	}
}

// TestPromtoolSaturatedTicketCase: the promtool fixture has a group that
// raises cache_revalidation_saturated alone and expects the
// RuralzNodeDegraded ticket after its 5 minutes, nothing before, and no
// page. promtool runs it under the integration tag.
func TestPromtoolSaturatedTicketCase(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "ruralz.rules.test.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	_, group, ok := strings.Cut(src, "\n  - name: saturated cache revalidation\n")
	if !ok {
		t.Fatal("no saturated cache revalidation group")
	}
	if end := strings.Index(group, "\n  - name: "); end >= 0 {
		group = group[:end]
	}
	reason := catalog.ReasonCacheRevalidationSaturated.String()
	for _, want := range []string{
		"    interval: 1m\n    input_series:\n      - series: 'ruralz_node_degraded_info{instance=\"n1\",reason=\"" + reason + "\"}'\n        values: '0 0 1x30'\n",
		"      - eval_time: 5m\n        alertname: RuralzNodeDegraded\n        exp_alerts: []\n",
		"      - eval_time: 10m\n        alertname: RuralzNodeDegraded\n        exp_alerts:\n          - exp_labels:\n              severity: ticket\n" +
			"              instance: n1\n              reason: " + reason + "\n            exp_annotations:\n" +
			"              dashboard: " + dashOverview + "\n              summary: 'Node n1 is degraded: " + reason + "'\n",
		"      - eval_time: 10m\n        alertname: RuralzNodeDegradedPage\n        exp_alerts: []\n",
	} {
		if !strings.Contains(group, want) {
			t.Errorf("the saturated cache revalidation group lacks:\n%s", want)
		}
	}
	if strings.Count(group, "- series:") != 1 || strings.Contains(group, "\t") {
		t.Error("the group must raise the reason alone, indented with spaces")
	}
}

// TestDegradedTickets: the saturation of the Response Cache's revalidations and an
// event source that takes no messages raise the RuralzNodeDegraded ticket, never the
// page.
func TestDegradedTickets(t *testing.T) {
	rules := map[string]alertRule{}
	for _, r := range gatewayRules() {
		rules[r.name] = r
	}
	page, ticket := rules["RuralzNodeDegradedPage"], rules["RuralzNodeDegraded"]
	for _, r := range []catalog.Reason{catalog.ReasonCacheRevalidationSaturated, catalog.ReasonEventSourceDown} {
		if strings.Contains(page.expr, r.String()) {
			t.Errorf("RuralzNodeDegradedPage %q pages on %s", page.expr, r)
		}
		if strings.Contains(ticket.expr, r.String()) || !strings.Contains(ticket.expr, `reason!~"`) || ticket.severity != severityTicket {
			t.Errorf("RuralzNodeDegraded (%q, %s) does not ticket on %s", ticket.expr, ticket.severity, r)
		}
	}
}

func TestCheckDashboardDefsProblems(t *testing.T) {
	defs := []dashboardDef{
		{uid: "a", title: "A", vars: []queryVar{{name: "route", metric: "ruralz_nope_total"}}, panels: []panelDef{
			{title: "empty"},
			ts("bad", unitShort, q("ruralz_nope_total", "")),
		}},
		{uid: "a", title: "B"},
	}
	got := checkDashboardDefs(defs)
	for _, w := range []string{"variable route: ruralz_nope_total", "needs a title, a unit and a query", `panel "bad": ruralz_nope_total`, "duplicate uid"} {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, w) }) {
			t.Errorf("missing problem %q in %q", w, got)
		}
	}
}

// readFixture returns the promtool test file of the rule file at path.
func readFixture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", testFile(path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPromtoolFixtureCoverage: the promtool test files pre-create every
// series the rules alert on at 0 (every degraded reason, hop, dropped-write
// kind and foldable family of a Node, every enumeration label set of what its
// AI Routes call and store, and every one of a leader), and every generated
// alert has a firing case in its file's tests.
func TestPromtoolFixtureCoverage(t *testing.T) {
	src := readFixture(t, gatewayRulesFile)
	var want []string
	for _, r := range catalog.ReasonNames() {
		want = append(want, `ruralz_node_degraded_info{instance="n1",reason="`+r+`"}'`+"\n        values: '0x40'")
	}
	for _, h := range catalog.HopNames() {
		want = append(want, `ruralz_security_cleartext_hops{instance="n1",hop="`+h+`"}'`+"\n        values: '0x40'")
	}
	for _, k := range catalog.WriteKinds() {
		want = append(want, `ruralz_state_writes_dropped_total{instance="n1",kind="`+k+`"}'`+"\n        values: '0x40'")
	}
	for _, f := range catalog.Families() {
		if f.Class != catalog.ClassListener {
			want = append(want, `ruralz_telemetry_folded_label_sets{instance="n1",instrument="`+f.Name+`"}'`+"\n        values: '0x40'")
		}
	}
	for _, c := range catalog.AIAttemptErrorClasses() {
		want = append(want, `ruralz_ai_failed_attempts_total{instance="n1",provider="anthropic-prod",model="claude-sonnet-4-5",error_class="`+c+`"}'`+"\n        values: '0x40'")
	}
	for _, r := range catalog.RefreshFailureReasons() {
		want = append(want, `ruralz_ai_provider_refresh_failures_total{instance="n1",provider="openai-prod",reason="`+r+`"}'`+"\n        values: '0x40'")
	}
	for _, r := range catalog.AISemanticCacheSkipReasons() {
		want = append(want, `ruralz_ai_semantic_cache_store_skipped_total{instance="n1",route="support-chat",reason="`+r+`"}'`+"\n        values: '0x40'")
	}
	for _, r := range catalog.AIUsageMissingReasons() {
		want = append(want, `ruralz_ai_usage_missing_total{instance="n1",provider="anthropic-prod",model="claude-sonnet-4-5",reason="`+r+`"}'`+"\n        values: '0x40'")
	}
	want = append(want, `ruralz_ai_settlements_total{instance="n1",provider="anthropic-prod",model="claude-sonnet-4-5"}'`+"\n        values: '0x40'")
	for _, p := range catalog.MessageProtocols() {
		want = append(want, `ruralz_ingress_paused_partitions{instance="n1",listener="`+p+`-orders",protocol="`+p+`"}'`+"\n        values: '0x40'")
	}
	for _, w := range want {
		if !strings.Contains(src, w) {
			t.Errorf("testdata/ruralz.rules.test.yaml does not pre-create %s", strings.SplitN(w, "'", 2)[0])
		}
	}
	control := readFixture(t, controlRulesFile)
	want = nil
	for _, s := range []string{"complete", "rolled-back", "failed"} {
		want = append(want, `ruralz_control_rollouts_total{instance="c1",job="control",cluster="prod",state="`+s+`"}'`)
	}
	for _, k := range catalog.NackKinds() {
		want = append(want, `ruralz_control_nacks_total{instance="c1",job="control",cluster="prod",kind="`+k+`",code="RZ-CFG-027"}'`)
	}
	for _, k := range catalog.DriftKinds() {
		want = append(want, `ruralz_control_drift_nodes{instance="c1",job="control",cluster="prod",kind="`+k+`"}'`)
	}
	for _, name := range []string{catalog.ControlQuarantinedNodes, catalog.ControlGitDivergenceSeconds} {
		want = append(want, name+`{instance="c1",job="control",cluster="prod"}'`)
	}
	for _, name := range []string{catalog.ControlAuditExportLagEntries, catalog.ControlFeedSilentRelays} {
		want = append(want, name+`{instance="c1",job="control"}'`)
	}
	for _, w := range want {
		if w += "\n        values: '0x90'"; !strings.Contains(control, w) {
			t.Errorf("testdata/ruralz-control.rules.test.yaml does not pre-create %s", strings.SplitN(w, "'", 2)[0])
		}
	}
	for _, f := range ruleFiles() {
		src := readFixture(t, f.path)
		for _, g := range f.groups {
			for _, r := range g.rules {
				fires := "alertname: " + r.name + "\n        exp_alerts:\n          - exp_labels:\n              severity: " + r.severity
				if !strings.Contains(src, fires) {
					t.Errorf("no promtool case where %s (%s) fires", r.name, r.severity)
				}
				if len(r.extra) > 0 && !strings.Contains(src, "slo: "+r.extra[0].value) {
					t.Errorf("no promtool case where the %s burn-rate rules fire", r.extra[0].value)
				}
			}
		}
	}
}

func TestYAMLString(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"page", "page"},
		{"5m", "5m"},
		{"15m", "15m"},
		{"05m", "'05m'"},
		{"", "''"},
		{"yes", "'yes'"},
		{"Null", "'Null'"},
		{"1", "'1'"},
		{"a: b", "'a: b'"},
		{"a #b", "'a #b'"},
		{"trailing ", "'trailing '"},
		{"colon:", "'colon:'"},
		{"{{ $labels.x }}", "'{{ $labels.x }}'"},
		{"it's", "it's"},
		{"'quoted'", "'''quoted'''"},
		{"150 µs", "'150 µs'"},
		{"tab\there", `"tab\there"`},
		{`x{a="b"} == 1`, `x{a="b"} == 1`},
		{`(x) > 1`, `'(x) > 1'`},
	} {
		if got := yamlString(tc.in); got != tc.want {
			t.Errorf("yamlString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestRun(t *testing.T) {
	if err := run("", &bytes.Buffer{}); err == nil {
		t.Error("run without -out: want an error")
	}
	dir := t.TempDir()
	var w bytes.Buffer
	if err := run(dir, &w); err != nil {
		t.Fatalf("run: %v\n%s", err, w.String())
	}
	files, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.path))) //nolint:gosec // G304: generated paths under t.TempDir.
		if err != nil || !bytes.Equal(got, f.data) {
			t.Errorf("%s not written: %v", f.path, err)
		}
	}
	// Generated files the tables no longer produce are removed; hand-written
	// files and directories are kept.
	stale := map[string]string{
		"dashboards/ruralz-renamed.json": `{"title": "Old", "description": "Generated by telemetrygen from the Ruralz telemetry catalog."}`,
		"rules/old.rules.yaml":           "# Code generated by telemetrygen from internal/telemetry/catalog. DO NOT EDIT.\ngroups: []\n",
	}
	kept := map[string]string{
		"dashboards/mine.json": `{"title": "Mine", "panels": [{"title": "Goroutines", "targets": [{"refId": "A", "expr": "ruralz_runtime_goroutines"}]}]}`,
		"rules/mine.yaml":      "groups: []\n",
	}
	for _, m := range []map[string]string{stale, kept} {
		for rel, data := range m {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "dashboards", "drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	w.Reset()
	if err := run(dir, &w); err != nil {
		t.Fatalf("run with stale files: %v\n%s", err, w.String())
	}
	for rel := range stale {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stale %s not removed: %v", rel, err)
		}
		if !strings.Contains(w.String(), "removed stale generated file "+rel) {
			t.Errorf("removal of %s not reported in %q", rel, w.String())
		}
	}
	for rel := range kept {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("hand-written %s: %v", rel, err)
		}
	}

	// A hand-written dashboard in the output directory is checked too.
	bad, err := os.ReadFile(filepath.Join("testdata", "bad-dashboard.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dashboards", "hand-written.json"), bad, 0o600); err != nil { //nolint:gosec // G703: a fixed name under t.TempDir.
		t.Fatal(err)
	}
	w.Reset()
	if err := run(dir, &w); err == nil || !strings.Contains(w.String(), "ruralz_unknown_total") {
		t.Errorf("run with a bad dashboard: err %v, output %q", err, w.String())
	}
}

func TestStaleGeneratedWithoutOutput(t *testing.T) {
	got, err := staleGenerated(t.TempDir(), nil)
	if err != nil || len(got) != 0 {
		t.Errorf("staleGenerated(empty dir) = %q, %v", got, err)
	}
}

// TestClassifyDatasource: only Prometheus queries are checked; a missing
// reference falls back to the panel and then to Grafana's default data
// source, which is checked.
func TestClassifyDatasource(t *testing.T) {
	prom := []string{"datasource", "DS_PROM"}
	for _, tc := range []struct {
		name string
		ref  any
		want dsClass
	}{
		{"absent", nil, dsDefault},
		{"empty object", map[string]any{}, dsDefault},
		{"mixed", map[string]any{"type": "datasource", "uid": "-- Mixed --"}, dsDefault},
		{"mixed name", "-- Mixed --", dsDefault},
		{"prometheus type", map[string]any{"type": "prometheus", "uid": "abc"}, dsPrometheus},
		{"variable uid", map[string]any{"uid": "${datasource}"}, dsPrometheus},
		{"variable with format", "${datasource:text}", dsPrometheus},
		{"bracket variable", "[[datasource]]", dsPrometheus},
		{"dollar variable", "$datasource", dsPrometheus},
		{"input", "${DS_PROM}", dsPrometheus},
		{"legacy name", "Prometheus EU", dsPrometheus},
		{"loki type", map[string]any{"type": "loki", "uid": "${datasource}"}, dsOther},
		{"grafana", map[string]any{"type": "datasource", "uid": "-- Grafana --"}, dsOther},
		{"other variable", "${loki}", dsOther},
		{"other name", "Loki", dsOther},
		{"uid without type", map[string]any{"uid": "P1809F7CD0C75ACF3"}, dsOther},
		{"number", 7.0, dsOther},
	} {
		if got := classifyDatasource(tc.ref, prom); got != tc.want {
			t.Errorf("%s: classifyDatasource(%v) = %d, want %d", tc.name, tc.ref, got, tc.want)
		}
	}
	if name, ok := variableName("plain"); ok || name != "" {
		t.Errorf("variableName(plain) = %q, %v", name, ok)
	}
}

// FuzzCheckExpr: the expression scanner never panics or loops on any input
// and is deterministic.
func FuzzCheckExpr(f *testing.F) {
	for _, g := range ruleGroups() {
		for _, r := range g.rules {
			f.Add(r.expr)
		}
	}
	for _, seed := range []string{
		`label_values(ruralz_http_requests_total, route)`, `{__name__="x"}`, `"unterminated`, `x{a=`, `$`, `${`,
		`[`, `x{a!~'b\'c'}`, "x{a=`b`}", `1e+`, `.5e-3`, `label_values(`, `sum by (`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, expr string) {
		a, b := checkExpr(expr), checkExpr(expr)
		if !slices.Equal(a, b) {
			t.Fatalf("checkExpr(%q) is not deterministic", expr)
		}
	})
}
