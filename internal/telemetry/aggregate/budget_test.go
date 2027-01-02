// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// budgetShape is the Revision whose series the table of
// docs/architecture/10-observability.md "Cardinality budget" counts: 1,000
// Routes, 400 with a Response Cache and 600 that each serve one of 50
// AIModels, 100 of those with a Semantic Cache; 300 Upstreams, 50 of them of
// message brokers whose token the Node fetches; AIModels of two candidates with a
// price, no model twice, at two AIProviders whose tokens the Node fetches, and four
// Tiers; and 320 Policy and Phase pairs, of 50 plugin
// Policies in one Phase, 25 Policies of each type of policyTypes in all Phases of
// the type, and 10 MCP Servers of 20 tools in both of theirs.
func budgetShape() emit.Shape {
	s := emit.Shape{Listeners: []string{"http", "admin"}, AI: emit.AIShape{Tiers: []string{"", "a", "b", "c", "d"}, Credentials: []string{"a", "b"}}}
	for i := range 1000 {
		s.Routes = append(s.Routes, fmt.Sprintf("r%03d", i))
	}
	s.CachedRoutes = s.Routes[:400]
	for i := range 300 {
		s.Upstreams = append(s.Upstreams, fmt.Sprintf("u%03d", i))
	}
	for _, name := range s.Upstreams[:50] {
		s.Brokers = append(s.Brokers, emit.BrokerShape{Upstream: name, Fetches: true})
	}
	for i := range 50 {
		name := fmt.Sprintf("m%02d", i)
		s.AI.Models = append(s.AI.Models, emit.AIModelShape{Name: name, Candidates: []emit.AICallShape{call("a", name, "USD"), call("b", name, "USD")}})
	}
	for i, route := range s.Routes[400:] {
		s.AI.Routes = append(s.AI.Routes, emit.AIRouteShape{
			Route: route, Models: []string{s.AI.Models[i%len(s.AI.Models)].Name}, SemanticCache: i < 100,
		})
	}
	for i := range 50 {
		s.Policies = append(s.Policies, pluginPolicy(fmt.Sprintf("plugin%02d", i), fmt.Sprintf("p%02d", i), phase.OnRequestHeaders))
	}
	policyTypes := map[string]emit.PolicyShape{
		typeAuthJWT:     {Phases: phases(phase.OnRequestHeaders), Codes: []string{"RZ-AUTH-001", "RZ-AUTH-002", "RZ-AUTH-003", "RZ-AUTH-004", "RZ-AUTH-005"}},
		typeRateLimit:   {Phases: phases(phase.OnRequestHeaders)},
		typeQuota:       {Phases: phases(phase.OnRequestHeaders, phase.OnLog)},
		typeTokenBudget: {Phases: phases(phase.OnRequestBody, phase.OnChunk, phase.OnLog)},
		typeGuardrail:   {Phases: phases(phase.OnRequestBody, phase.OnChunk, phase.OnResponse)},
	}
	for typ, p := range policyTypes {
		for i := range 25 {
			p.Type, p.Name = typ, fmt.Sprintf("%s-%02d", strings.ReplaceAll(typ, ".", "-"), i)
			s.Policies = append(s.Policies, p)
		}
	}
	var tools []string
	for i := range 20 {
		tools = append(tools, fmt.Sprintf("tool%02d", i))
	}
	for i := range 10 {
		s.Policies = append(s.Policies, emit.PolicyShape{
			Name: fmt.Sprintf("mcp-%02d", i), Type: typeMCP, Phases: phases(phase.OnRequestHeaders, phase.OnRequestBody), Tools: tools,
		})
	}
	return s
}

// budgetRows are the series of the table, in its order: the families of a
// number, or every other series the Node can export.
func budgetRows() [][]func(*family) bool {
	of := func(names ...string) func(*family) bool {
		return func(f *family) bool { return slices.Contains(names, f.cat.Name) }
	}
	aiCounter := func(f *family) bool {
		return !f.hist && strings.HasPrefix(f.cat.Name, "ruralz_ai_") && !strings.HasPrefix(f.cat.Name, "ruralz_ai_semantic_cache_")
	}
	return [][]func(*family) bool{
		{of(catalog.HTTPRequestDurationSeconds), of(catalog.HTTPRequestsTotal)},
		{
			of(catalog.FilterDurationSeconds), of(catalog.UpstreamAttemptDurationSeconds), of(catalog.AIMCPToolDurationSeconds),
			func(f *family) bool { return f.hist && f.role == rolePolicy },
			func(f *family) bool { return f.hist && (f.role == roleAIModel || f.role == roleAIProvider) },
		},
		{of(catalog.AITokensTotal, catalog.AICostTotal), aiCounter},
		{
			of(catalog.CacheRequestsTotal, catalog.CacheRevalidationsTotal, catalog.AISemanticCacheRequestsTotal, catalog.AISemanticCacheStoreSkippedTotal),
			of(catalog.PluginGuestEventsTotal), of(catalog.PluginGuestLogsTotal),
		},
		{
			func(f *family) bool { return f.role == roleUpstream },
			func(f *family) bool { return f.role == rolePolicy },
			func(*family) bool { return true },
		},
	}
}

// TestCardinalityBudgetTable: the numbers of the table "Cardinality budget"
// of docs/architecture/10-observability.md, and the sums in the text around
// it, are those of the families as built, each to about what it is rounded
// to. A new family that changes one changes the document too.
func TestCardinalityBudgetTable(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	s := budgetShape()
	_, bind := admitBind(t, r, s)
	defer bind.Release()
	own, fixed := make([]int, len(r.fams)), make([]int, len(r.fams))
	for _, u := range decideShape(t, r, s) {
		if u.admitted {
			own[u.fam.idx] += u.series
		}
	}
	for _, f := range r.fams {
		for _, g := range f.fixed {
			fixed[f.idx] += g.ceil
		}
	}
	// The label sets computed at collection, besides the runtime's five: one
	// for each family that can fold, two states and two Revisions.
	for _, f := range r.fams {
		if f.foldable() {
			fixed[r.byName[catalog.TelemetryFoldedLabelSets].idx]++
		}
	}
	fixed[r.byName[catalog.TelemetrySeries].idx], fixed[r.byName[catalog.ConfigRevisionInfo].idx] = 2, 2
	runtime := 5

	text, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "10-observability.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(text), "\n### Cardinality budget\n")
	if !ok {
		t.Fatal("the document has no section Cardinality budget")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	number := regexp.MustCompile(`[0-9][0-9,]*`)
	parse := func(s string) int {
		n, err := strconv.Atoi(strings.ReplaceAll(s, ",", ""))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	var table [][]int
	for line := range strings.Lines(section) {
		cells := strings.Split(line, "|")
		if len(cells) != 4 || !strings.Contains(cells[2], "(hypothesis)") {
			continue
		}
		var row []int
		for _, n := range number.FindAllString(cells[2], -1) {
			row = append(row, parse(n))
		}
		table = append(table, row)
	}
	rows := budgetRows()
	if len(table) != len(rows) {
		t.Fatalf("the table has %d rows, want %d: %v", len(table), len(rows), table)
	}
	near := func(what string, got, want, percent int) {
		t.Helper()
		if diff := got - want; diff*100 > want*percent || -diff*100 > want*percent {
			t.Errorf("%s: the document says %d, the families have %d", what, got, want)
		}
	}
	counted := make([]bool, len(r.fams))
	total, documented := 0, 0
	for i, groups := range rows {
		if len(table[i]) != len(groups) {
			t.Fatalf("row %d of the table has the numbers %v, want %d", i+1, table[i], len(groups))
		}
		for k, in := range groups {
			n, last := 0, i == len(rows)-1 && k == len(groups)-1
			for _, f := range r.fams {
				if !counted[f.idx] && in(f) {
					counted[f.idx] = true
					n += own[f.idx]
				}
			}
			percent := 1
			if last {
				// Every enumeration and _overflow label set too, whose numbers
				// grow with the catalog.
				percent = 5
				n += runtime
				for _, x := range fixed {
					n += x
				}
			}
			near(fmt.Sprintf("row %d, number %d", i+1, k+1), table[i][k], n, percent)
			total += n
			documented += table[i][k]
		}
	}
	for _, tt := range []struct {
		what, pattern string
		want          int
	}{
		{"the sum", `about ([0-9,]+) series per Node`, total},
		{"the sum with the Route histogram at its limit", `Route histogram at its limit it is about ([0-9,]+)`, total + (r.limits.HistogramFamily-len(s.Routes))*histSeries},
	} {
		m := regexp.MustCompile(tt.pattern).FindStringSubmatch(section)
		if m == nil {
			t.Fatalf("the document does not give %s", tt.what)
		}
		near(tt.what, parse(m[1]), tt.want, 1)
	}
	if want := total; documented < want*99/100 || documented > want*101/100 {
		t.Errorf("the numbers of the table add up to %d, the families have %d", documented, want)
	}
}
