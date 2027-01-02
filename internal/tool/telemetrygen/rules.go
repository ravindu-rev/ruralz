// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Alert severities (docs/architecture/10-observability.md "Alert rules").
const (
	severityPage   = "page"
	severityTicket = "ticket"
)

// Dashboard titles of the Grafana dashboard pack.
const (
	dashOverview  = "Ruralz Gateway overview"
	dashRoute     = "Route detail"
	dashPolicies  = "Policies and Filter Chain"
	dashUpstreams = "Upstreams and resilience"
	dashState     = "State Store, Rate Limits and Quotas"
	dashNode      = "Node runtime and configuration"
	dashTelemetry = "Telemetry health"
	dashSLO       = "SLO burn rates"
	dashPlugins   = "Plugins"
	dashControl   = "Ruralz Control and Rollouts"
	dashAI        = "AI gateway"
)

// objectiveScale is the denominator of slo.objective: objectives are
// integers in thousandths of a percent, so budgets and burn thresholds are
// exact decimals (99.95% is 99950).
const objectiveScale = 100000

// Burn-rate windows and factors (target): page when the 1 h and 5 min
// windows both burn at 14 times the budget rate, ticket at 6 times over
// 6 h and 30 min.
const (
	pageFactor   = 14
	ticketFactor = 6
	burnMinimum  = 90000 // burn-rate rules cover objectives of 90% or more
)

// slo is one service level objective (OBS "SLO definitions"). Exactly
// one of good and bad is set: good builds the ratio of events that meet the
// objective over a PromQL range, bad the ratio that miss it. An objective
// below burnMinimum names the threshold rule that alerts on it instead of
// the burn-rate rules.
type slo struct {
	id            string
	title         string
	objective     int
	good          func(rng string) string
	bad           func(rng string) string
	thresholdRule string
}

// errorRatio is the PromQL ratio of events that miss the objective.
func (s slo) errorRatio(rng string) string {
	if s.bad != nil {
		return s.bad(rng)
	}
	return "1 - " + s.good(rng)
}

// budget is the error budget as a decimal string ("0.0005").
func (s slo) budget() string { return scaled(objectiveScale - s.objective) }

// scaled formats n / objectiveScale as the shortest exact decimal.
func scaled(n int) string {
	return strconv.FormatFloat(float64(n)/objectiveScale, 'f', -1, 64)
}

// withinBound builds the good-event ratio of a latency SLO: the share of a
// histogram's observations at or below bound, with extra matchers.
func withinBound(family, matchers string, bound float64) func(string) string {
	le := fmt.Sprintf(`le="%s"`, openMetricsFloat(bound))
	bucket, count := le, ""
	if matchers != "" {
		bucket, count = matchers+","+le, "{"+matchers+"}"
	}
	return func(rng string) string {
		return fmt.Sprintf("sum(rate(%[1]s_bucket{%[2]s}[%[4]s])) / sum(rate(%[1]s_count%[3]s[%[4]s]))",
			family, bucket, count, rng)
	}
}

// sloGW3 is SLO-GW-3, whose 50% objective is below the burn-rate minimum;
// the RuralzGatewayP50 threshold rule alerts on it instead.
func sloGW3() slo {
	return slo{
		id: "SLO-GW-3", title: "Gateway-added time within 150 µs", objective: 50000,
		good:          withinBound(catalog.HTTPGatewayDurationSeconds, "", 0.00015),
		thresholdRule: "RuralzGatewayP50",
	}
}

// slos returns every SLO: those of Ruralz Gateway, then those of Ruralz
// Control, each in ID order.
func slos() []slo { return slices.Concat(gatewaySLOs(), controlSLOs()) }

// controlSLOs returns the SLOs of Ruralz Control in ID order.
func controlSLOs() []slo {
	return []slo{
		{
			id: "SLO-CP-1", title: "All-at-once Rollouts to at most 100 Nodes within 30 s", objective: 95000,
			good: withinBound(catalog.ControlRolloutDurationSeconds, `strategy="all-at-once",size_class="le100"`, 30),
		},
		{
			id: "SLO-CP-2", title: "5xx responses of the REST API", objective: 99900,
			bad: func(rng string) string {
				return fmt.Sprintf(`sum(rate(%[1]s{status_class="5xx"}[%[2]s])) / sum(rate(%[1]s[%[2]s]))`,
					catalog.ControlAPIRequestsTotal, rng)
			},
		},
	}
}

// gatewaySLOs returns the SLOs of Ruralz Gateway in ID order, then that of its
// AI gateway.
func gatewaySLOs() []slo {
	return []slo{
		{
			id: "SLO-GW-1", title: "Node-generated 5xx responses", objective: 99950,
			bad: func(rng string) string {
				return fmt.Sprintf(`sum(rate(%[1]s{status_class="5xx",origin="node"}[%[2]s])) / sum(rate(%[1]s[%[2]s]))`,
					catalog.HTTPListenerRequestsTotal, rng)
			},
		},
		{
			id: "SLO-GW-2", title: "Gateway-added time within 1 ms", objective: 99000,
			good: withinBound(catalog.HTTPGatewayDurationSeconds, "", 0.001),
		},
		sloGW3(),
		{
			id: "SLO-GW-4", title: "Plugin call overhead within 50 µs", objective: 99000,
			good: withinBound(catalog.PluginCallOverheadSeconds, "", 0.00005),
		},
		{
			// script_multi round trips are excluded by selecting op="gcra",
			// and cross and unknown calls by selecting zone="same".
			id: "SLO-GW-5", title: "GCRA State Store round trips within 1 ms", objective: 99000,
			good: withinBound(catalog.StateCallDurationSeconds, `op="gcra",zone="same"`, 0.001),
		},
		{
			id: "SLO-GW-6", title: "Compile of up to 10,000 Routes within 2 s", objective: 99000,
			good: withinBound(catalog.ConfigActivationDurationSeconds, `stage="compile",size_class!="gt10000"`, 2),
		},
		{
			id: "SLO-GW-7", title: "Spans and log records exported", objective: 99900,
			bad: func(rng string) string {
				return fmt.Sprintf("(sum(rate(%[1]s[%[5]s])) + sum(rate(%[2]s[%[5]s]))) / (sum(rate(%[3]s[%[5]s])) + sum(rate(%[4]s[%[5]s])))",
					catalog.TelemetrySpansDroppedTotal, catalog.TelemetryLogsDroppedTotal,
					catalog.TelemetrySpansTotal, catalog.TelemetryLogsTotal, rng)
			},
		},
		{
			id: "SLO-AI-1", title: "Model calls with reported usage", objective: 99000,
			bad: func(rng string) string { return lostUsage("sum", "", rng) },
		},
	}
}

// lostUsage is the PromQL share of the model calls that lost their final usage
// among those that reported or lost it, over the range rng. agg aggregates
// both counters, such as "sum by (provider) ", and matchers, if any, select
// their series. disconnect and abandoned are no lost usage and leave both
// terms (OBS "SLO definitions").
func lostUsage(agg, matchers, rng string) string {
	reasons, settled := `reason=~"none_reported|interrupted|oversized"`, ""
	if matchers != "" {
		reasons, settled = matchers+","+reasons, "{"+matchers+"}"
	}
	lost := fmt.Sprintf("%s(rate(%s{%s}[%s]))", agg, catalog.AIUsageMissingTotal, reasons, rng)
	return fmt.Sprintf("%[1]s / (%[2]s(rate(%[3]s%[4]s[%[5]s])) + %[1]s)", lost, agg, catalog.AISettlementsTotal, settled, rng)
}

// ruleLabel is one label of a generated rule.
type ruleLabel struct {
	name, value string
}

// alertRule is one generated Prometheus alerting rule: name, expression,
// for, severity, dashboard.
type alertRule struct {
	name      string
	expr      string
	forDur    string // empty for none
	severity  string
	extra     []ruleLabel // labels after severity
	dashboard string      // title of the dashboard that charts the alert
	summary   string      // annotation; may use $labels templates
	about     string      // description annotation; empty for none
}

// labels returns the rule labels in output order.
func (r alertRule) labels() []ruleLabel {
	return append([]ruleLabel{{"severity", r.severity}}, r.extra...)
}

// ruleGroup is one Prometheus rule group.
type ruleGroup struct {
	name  string
	rules []alertRule
}

// Paths of the generated rule files under the output directory.
const (
	gatewayRulesFile = "rules/ruralz.rules.yaml"
	controlRulesFile = "rules/ruralz-control.rules.yaml"
)

// ruleFile is one generated Prometheus rule file.
type ruleFile struct {
	path   string
	about  []string // comment lines saying what the file holds
	groups []ruleGroup
}

// reasonAlternation joins degraded reasons into a PromQL regex alternation.
func reasonAlternation(rs ...catalog.Reason) string {
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.String()
	}
	return strings.Join(names, "|")
}

// gatewayRules returns the Ruralz Gateway rules of OBS "Alert rules" with
// their exact expressions, for durations and severities.
func gatewayRules() []alertRule {
	page := []catalog.Reason{catalog.ReasonStateStoreBreakerOpen, catalog.ReasonUpstreamPanic, catalog.ReasonSnapshotEndingOverdue}
	notTicket := slices.Concat(page, []catalog.Reason{catalog.ReasonCleartextHop})
	hops := strings.Join([]string{catalog.HopStateStore.String(), catalog.HopTelemetry.String(), catalog.HopAdmin.String()}, "|")
	refused := catalog.AIFailedAttemptsTotal + `{error_class="credential"}`
	gw3 := sloGW3()
	return []alertRule{
		{
			name: "RuralzNodeDegradedPage", severity: severityPage, forDur: "5m", dashboard: dashOverview,
			expr:    fmt.Sprintf(`%s{reason=~"%s"} == 1`, catalog.NodeDegradedInfo, reasonAlternation(page...)),
			summary: "Node {{ $labels.instance }} is degraded: {{ $labels.reason }}",
		},
		{
			name: "RuralzNodeDegraded", severity: severityTicket, forDur: "5m", dashboard: dashOverview,
			expr:    fmt.Sprintf(`%s{reason!~"%s"} == 1`, catalog.NodeDegradedInfo, reasonAlternation(notTicket...)),
			summary: "Node {{ $labels.instance }} is degraded: {{ $labels.reason }}",
		},
		{
			// client and upstream hops chart on the Node dashboard only
			// (OQ-observability-21 (a)).
			name: "RuralzCleartextHop", severity: severityTicket, forDur: "15m", dashboard: dashNode,
			expr:    fmt.Sprintf(`%s{hop=~"%s"} > 0`, catalog.SecurityCleartextHops, hops),
			summary: "Node {{ $labels.instance }} has a cleartext {{ $labels.hop }} hop",
		},
		{
			name: gw3.thresholdRule, severity: severityTicket, forDur: "30m", dashboard: dashSLO,
			expr:    fmt.Sprintf("%s < %s", gw3.good("1h"), scaled(gw3.objective)),
			summary: "Fewer than half of the requests spend at most 150 µs in the gateway (SLO-GW-3)",
		},
		{
			// The held credentials serve until they expire, so this one warns
			// before sign-ins fail.
			name: "RuralzBrokerCredentialRefresh", severity: severityTicket, dashboard: dashUpstreams,
			expr:    fmt.Sprintf("increase(%[1]s[15m]) > 0 or (%[1]s > 0 unless %[1]s offset 15m)", catalog.UpstreamRefreshFailuresTotal),
			summary: "Node {{ $labels.instance }} could not fetch the token or credentials with which Upstream {{ $labels.upstream }} signs in to its message brokers: {{ $labels.reason }}",
		},
		{
			// A message that succeeds at one of the first further tries, a minute
			// apart, ends the pause by itself. A source that takes no messages for
			// another reason is a degraded state.
			name: "RuralzEventSourcePaused", severity: severityTicket, forDur: "5m", dashboard: dashUpstreams,
			expr:    fmt.Sprintf("%s > 0", catalog.IngressPausedPartitions),
			summary: "Event source {{ $labels.listener }} of Node {{ $labels.instance }} is paused at a message that cannot succeed",
			about:   "The messages behind it wait. The Node tries the message again every minute and with each new Revision; GET /debug/event-sources on its admin port has the message, its position and what its last attempt ended with, and so has its log",
		},
		{
			name: "RuralzStateWritesDropped", severity: severityTicket, forDur: "10m", dashboard: dashState,
			expr:    fmt.Sprintf("rate(%s[5m]) > 0", catalog.StateWritesDroppedTotal),
			summary: "Node {{ $labels.instance }} drops {{ $labels.kind }} State Store writes",
		},
		{
			// New folding only, as OBS writes it: large Bundles fold by design
			// at their first admission, so this rule deliberately omits the
			// rare-event clause "or (x > 0 unless x offset 15m)", which would
			// ticket every new Node (every Pod of a rollout) whose first
			// admission folds. It is not a rare-event rule, so neither that
			// clause nor the event-before-the-first-scrape case of the
			// promtool tests applies to it.
			name: "RuralzSeriesFolded", severity: severityTicket, dashboard: dashTelemetry,
			expr:    fmt.Sprintf("delta(%s[15m]) > 0", catalog.TelemetryFoldedLabelSets),
			summary: "Node {{ $labels.instance }} folded new {{ $labels.instrument }} label sets into _overflow",
		},
		{
			// A series per Node, AIProvider and model, so nothing is added up or
			// taken over a leader as firstEvent does.
			name: "RuralzAIProviderCredential", severity: severityTicket, dashboard: dashAI,
			expr:    fmt.Sprintf("increase(%[1]s[15m]) > 0 or (%[1]s > 0 unless %[1]s offset 15m)", refused),
			summary: "Node {{ $labels.instance }} has no working credential for AIProvider {{ $labels.provider }}: attempts at its model {{ $labels.model }} fail",
		},
		{
			// The held credentials serve until they expire, so this one warns
			// before attempts fail.
			name: "RuralzAIProviderRefresh", severity: severityTicket, dashboard: dashAI,
			expr:    fmt.Sprintf("increase(%[1]s[15m]) > 0 or (%[1]s > 0 unless %[1]s offset 15m)", catalog.AIProviderRefreshFailuresTotal),
			summary: "Node {{ $labels.instance }} could not fetch the token or credentials of AIProvider {{ $labels.provider }}: {{ $labels.reason }}",
		},
		{
			// Skips that go on: a burst over the store rate, or one read above
			// the watermark, passes by itself.
			name: "RuralzAISemanticCacheMemory", severity: severityTicket, forDur: "10m", dashboard: dashAI,
			expr:    fmt.Sprintf(`rate(%s{reason="memory"}[5m]) > 0`, catalog.AISemanticCacheStoreSkippedTotal),
			summary: "Node {{ $labels.instance }} keeps answers of Route {{ $labels.route }} out of the Semantic Cache for want of State Store memory",
		},
	}
}

// Thresholds of the Ruralz Control rules (target), which their dashboard
// draws as lines.
const (
	staleReplicaSeconds  = 10    // ten default election timeouts, below the 30 s Reconnect threshold
	gitDivergenceSeconds = 3600  // 1 hour
	auditLagEntries      = 10000 // committed audit entries not exported yet
	revocationEntries    = 80000 // 80% of the entries a Cluster's revocation feed holds
)

// byCluster takes the largest value of a leader series per Cluster: a former
// leader's last samples are then neither counted twice nor paged on.
func byCluster(expr string) string { return "max by (cluster) (" + expr + ")" }

// firstEvent is the condition of a rare-event rule over a leader counter: it
// rose within window, or its first sample already counts an event, as a new
// leader's series can.
func firstEvent(series, window string) string {
	return fmt.Sprintf("%s > 0 or %s",
		byCluster(fmt.Sprintf("increase(%s[%s])", series, window)),
		byCluster(fmt.Sprintf("%[1]s > 0 unless %[1]s offset %[2]s", series, window)))
}

// controlRules returns the Ruralz Control rules of OBS "Alert rules" with
// their exact expressions, for durations and severities.
func controlRules() []alertRule {
	nodes := byCluster(catalog.ControlClusterNodes)
	return []alertRule{
		{
			// One job per Ruralz Control deployment. absent covers a
			// deployment that Prometheus scrapes no replica of.
			name: "RuralzControlNoLeader", severity: severityPage, forDur: "1m", dashboard: dashControl,
			expr:    fmt.Sprintf("max by (job) (%[1]s) < 1 or absent(%[1]s)", catalog.ControlLeaderInfo),
			summary: "No Ruralz Control replica{{ with $labels.job }} of {{ . }}{{ end }} leads",
		},
		{
			name: "RuralzControlReplicaStale", severity: severityTicket, dashboard: dashControl,
			expr:    fmt.Sprintf("%s > %d", catalog.ControlLeaderContactAgeSeconds, staleReplicaSeconds),
			summary: "Ruralz Control replica {{ $labels.instance }} has not heard from a leader for over 10 s",
			about:   "Stale replica: serves only Nodes without an active digest; at 30 s stale it sends Reconnect and its Nodes move",
		},
		{
			name: "RuralzClusterNodesRising", severity: severityTicket, dashboard: dashControl,
			expr:    fmt.Sprintf("%s > 1.25 * %s", nodes, byCluster(catalog.ControlClusterNodes+" offset 1h")),
			summary: "The Node count of Cluster {{ $labels.cluster }} rose by more than 25% within an hour",
		},
		{
			name: "RuralzTampering", severity: severityPage, dashboard: dashControl,
			expr: fmt.Sprintf(`%s > 0 or %s`, byCluster(catalog.ControlDriftNodes+`{kind="tampering"}`),
				firstEvent(catalog.ControlNacksTotal+`{code="RZ-CFG-027"}`, "1h")),
			summary: "A Node of Cluster {{ $labels.cluster }} holds or was sent a Revision that does not match its signature or digest",
		},
		{
			name: "RuralzRolloutFailed", severity: severityPage, dashboard: dashControl,
			expr:    firstEvent(catalog.ControlRolloutsTotal+`{state="failed"}`, "15m"),
			summary: "A Rollout to Cluster {{ $labels.cluster }} failed",
		},
		{
			name: "RuralzNodeQuarantined", severity: severityTicket, forDur: "15m", dashboard: dashControl,
			expr:    byCluster(catalog.ControlQuarantinedNodes) + " > 0",
			summary: "Cluster {{ $labels.cluster }} has quarantined Nodes",
		},
		{
			name: "RuralzDriftPersistent", severity: severityTicket, forDur: "30m", dashboard: dashControl,
			expr: fmt.Sprintf("%s > 0 or %s > %d", byCluster(catalog.ControlDriftNodes+`{kind=~"laggard|lkg"}`),
				byCluster(catalog.ControlGitDivergenceSeconds), gitDivergenceSeconds),
			summary: "Cluster {{ $labels.cluster }} does not run what Git declares: Nodes lag or run Last-Known-Good, or its Revision left the branch head over an hour ago",
		},
		{
			name: "RuralzAuditExportLagging", severity: severityTicket, forDur: "15m", dashboard: dashControl,
			expr:    fmt.Sprintf("max(%s) > %d", catalog.ControlAuditExportLagEntries, auditLagEntries),
			summary: "More than 10,000 audit entries wait for the audit sink",
		},
		{
			name: "RuralzRevocationFeedFilling", severity: severityTicket, dashboard: dashControl,
			expr:    fmt.Sprintf("max(%s) > %d", catalog.ControlRevocationEntries, revocationEntries),
			summary: "The revocation feed of a Cluster holds over 80% of the entries it may",
		},
		{
			name: "RuralzRevokedKeyServed", severity: severityTicket, dashboard: dashControl,
			expr:    fmt.Sprintf("max(%s) > 0", catalog.ControlRevokedKeysServed),
			summary: "An issuer still serves a revoked IdP key",
			about:   "A connected Node still sees the key in the issuer's JWKS; the leader's log names the Cluster and the key",
		},
		{
			// Refusals that go on: a burst of clients at one moment passes.
			name: "RuralzControlConnectionsRefused", severity: severityTicket, forDur: "10m", dashboard: dashControl,
			expr:    fmt.Sprintf("rate(%s[5m]) > 0", catalog.ControlConnectionsRefusedTotal),
			summary: "Ruralz Control replica {{ $labels.instance }} closes connections to port {{ $labels.port }}, which has as many as it takes",
			about:   "The replica's log names the ceiling, and the Node that has reached its own",
		},
		{
			// A relay that starts anew, or changes the replica that feeds it, reports
			// again within seconds.
			name: "RuralzControlRelaySilent", severity: severityTicket, forDur: "5m", dashboard: dashControl,
			expr:    fmt.Sprintf("max(%s) > 0", catalog.ControlFeedSilentRelays),
			summary: "A regional Ruralz Control relay does not report to its home Region",
			about:   "Ruralz Console and GET /api/v1/replicas name the relay: it does not run, or reaches no replica. Remove one that is gone for good",
		},
	}
}

// burnRateRules returns a page and a ticket rule for every objective of 90%
// or more among ss.
func burnRateRules(ss []slo) []alertRule {
	var out []alertRule
	for _, s := range ss {
		if s.objective < burnMinimum {
			continue
		}
		budget := objectiveScale - s.objective
		for _, b := range []struct {
			name, severity, long, short string
			factor                      int
		}{
			{"RuralzErrorBudgetBurnPage", severityPage, "1h", "5m", pageFactor},
			{"RuralzErrorBudgetBurnTicket", severityTicket, "6h", "30m", ticketFactor},
		} {
			threshold := scaled(budget * b.factor)
			out = append(out, alertRule{
				name:     b.name,
				severity: b.severity,
				extra:    []ruleLabel{{"slo", s.id}},
				expr: fmt.Sprintf("(%s) > %s and (%s) > %s",
					s.errorRatio(b.long), threshold, s.errorRatio(b.short), threshold),
				dashboard: dashSLO,
				summary: fmt.Sprintf("%s (%s) burns its 30-day error budget %d times too fast over %s and %s",
					s.id, s.title, b.factor, b.long, b.short),
			})
		}
	}
	return out
}

// ruleFiles returns the generated rule files. The Ruralz Control rules are a
// file of their own: RuralzControlNoLeader also pages while no scraped target
// exports the leader series, so only a deployment of Ruralz Control loads it.
func ruleFiles() []ruleFile {
	return []ruleFile{
		{
			path: gatewayRulesFile,
			about: []string{
				`Prometheus alert rules of Ruralz Gateway: its rules of`,
				`docs/architecture/10-observability.md "Alert rules" and a page and a ticket`,
				`burn-rate rule for every SLO objective of 90% or more ("SLO definitions").`,
			},
			groups: []ruleGroup{
				{name: "ruralz", rules: gatewayRules()},
				{name: "ruralz-slo-burn-rate", rules: burnRateRules(gatewaySLOs())},
			},
		},
		{
			path: controlRulesFile,
			about: []string{
				`Prometheus alert rules of Ruralz Control: its rules of`,
				`docs/architecture/10-observability.md "Alert rules" and a page and a ticket`,
				`burn-rate rule for every SLO objective of 90% or more ("SLO definitions").`,
				`Load it only where Ruralz Control runs: RuralzControlNoLeader also pages when`,
				`Prometheus scrapes no ruralz_control_leader_info.`,
			},
			groups: []ruleGroup{
				{name: "ruralz-control", rules: controlRules()},
				{name: "ruralz-control-slo-burn-rate", rules: burnRateRules(controlSLOs())},
			},
		},
	}
}

// ruleGroups returns the groups of every generated rule file.
func ruleGroups() []ruleGroup {
	var out []ruleGroup
	for _, f := range ruleFiles() {
		out = append(out, f.groups...)
	}
	return out
}

// checkRules returns the problems of the rule groups: every expression
// passes checkExpr, names, severities and durations are well formed, each
// rule names a dashboard of the pack, and no two rules share a name and label
// set.
func checkRules(groups []ruleGroup, dashboards []string) []string {
	alertNamePattern := regexp.MustCompile(`^Ruralz[A-Z][A-Za-z0-9]*$`)
	var out []string
	seen := map[string]bool{}
	for _, g := range groups {
		for _, r := range g.rules {
			where := g.name + "/" + r.name
			for _, p := range checkExpr(r.expr) {
				out = append(out, where+": "+p)
			}
			if !alertNamePattern.MatchString(r.name) {
				out = append(out, where+": alert names match "+alertNamePattern.String())
			}
			if r.severity != severityPage && r.severity != severityTicket {
				out = append(out, fmt.Sprintf("%s: severity %q is neither page nor ticket", where, r.severity))
			}
			if r.forDur != "" && !isDuration(r.forDur) {
				out = append(out, fmt.Sprintf("%s: for %q is not a Prometheus duration", where, r.forDur))
			}
			if !slices.Contains(dashboards, r.dashboard) {
				out = append(out, fmt.Sprintf("%s: dashboard %q is not in the dashboard pack", where, r.dashboard))
			}
			if r.summary == "" {
				out = append(out, where+": no summary")
			}
			key := r.name
			for _, l := range r.labels() {
				key += "," + l.name + "=" + l.value
			}
			if seen[key] {
				out = append(out, where+": duplicate rule "+key)
			}
			seen[key] = true
		}
	}
	return out
}

// isDuration reports whether s is a single-unit Prometheus duration such
// as "5m" or "30m".
func isDuration(s string) bool {
	digits := strings.TrimLeft(s, "0123456789")
	if len(digits) == len(s) || s[0] == '0' {
		return false
	}
	switch digits {
	case "ms", "s", "m", "h", "d", "w", "y":
		return true
	}
	return false
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// rulesHeader starts every generated rule file.
const rulesHeader = `# Copyright 2026 Revington
# SPDX-License-Identifier: Apache-2.0
#
# Code generated by telemetrygen from internal/telemetry/catalog. DO NOT EDIT.
# Regenerate with "go generate ./internal/tool/telemetrygen".
#
`

// renderRules writes f as a Prometheus rule file.
func renderRules(f ruleFile) []byte {
	var b bytes.Buffer
	b.WriteString(rulesHeader)
	for _, line := range f.about {
		b.WriteString("# " + line + "\n")
	}
	b.WriteString("# Histogram bounds are matched in the form Prometheus 3 stores them (le=\"2.0\").\n")
	b.WriteString("groups:\n")
	for _, g := range f.groups {
		fmt.Fprintf(&b, "  - name: %s\n    rules:\n", yamlString(g.name))
		for _, r := range g.rules {
			fmt.Fprintf(&b, "      - alert: %s\n", yamlString(r.name))
			fmt.Fprintf(&b, "        expr: %s\n", yamlString(r.expr))
			if r.forDur != "" {
				fmt.Fprintf(&b, "        for: %s\n", yamlString(r.forDur))
			}
			b.WriteString("        labels:\n")
			for _, l := range r.labels() {
				fmt.Fprintf(&b, "          %s: %s\n", l.name, yamlString(l.value))
			}
			b.WriteString("        annotations:\n")
			fmt.Fprintf(&b, "          dashboard: %s\n", yamlString(r.dashboard))
			if r.about != "" {
				fmt.Fprintf(&b, "          description: %s\n", yamlString(r.about))
			}
			fmt.Fprintf(&b, "          summary: %s\n", yamlString(r.summary))
		}
	}
	return b.Bytes()
}

// yamlString renders s as a YAML scalar that parses back to the same
// string: plain when that is unambiguous, single-quoted otherwise, and
// double-quoted (JSON escapes are valid YAML) when s has control characters.
func yamlString(s string) string {
	if yamlPlainSafe(s) {
		return s
	}
	if strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0 {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return strconv.Quote(s)
}

// yamlPlainSafe reports whether s can be a plain block scalar: it starts
// with a letter (so it is never a number, an indicator or a tag), is not a
// YAML 1.1 boolean or null, and has no ": " or " #" sequence, no trailing
// space or colon and no control or non-ASCII characters.
func yamlPlainSafe(s string) bool {
	if isDuration(s) {
		return true // "5m" is a string in every YAML schema
	}
	if s == "" || !isLetter(s[0]) {
		return false
	}
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "true", "false", "on", "off", "null":
		return false
	}
	if strings.Contains(s, ": ") || strings.Contains(s, " #") || strings.HasSuffix(s, " ") || strings.HasSuffix(s, ":") {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r > 0x7e }) < 0
}
