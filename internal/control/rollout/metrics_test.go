// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// exporter is the replica the engine exports its series through.
type exporter struct {
	w  *world
	rt *telemetry.Runtime
}

// measured returns a world whose leader exports metrics.
func measured(t *testing.T) *exporter {
	t.Helper()
	w := newWorld(t)
	rt, err := telemetry.New(telemetry.Options{
		Service: telemetry.ServiceControl, NodeID: "cp-1", Version: "0.2.0", Stdout: io.Discard, Level: slog.LevelError, Clock: w.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) })
	w.options = func(o *Options) { o.Meter = rt.Meter() }
	x := &exporter{w: w, rt: rt}
	x.lead()
	return x
}

// lead starts the leader's series and its engine for a new term, as the
// replica does.
func (x *exporter) lead() {
	x.w.t.Helper()
	_ = x.rt.Meter().Unlead(catalog.ControlLeaderFamilies()...)
	if err := x.rt.Meter().Lead(catalog.ControlLeaderFamilies()...); err != nil {
		x.w.t.Fatal(err)
	}
	x.w.elect()
}

// series returns the exported series of the engine by their name after
// ruralz_control_ and labels, less the buckets of the histogram.
func (x *exporter) series() map[string]string {
	x.w.t.Helper()
	x.w.pass(sweepEvery + time.Second)
	rec := httptest.NewRecorder()
	x.rt.MetricsHandler().ServeHTTP(rec, httptest.NewRequestWithContext(x.w.t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		x.w.t.Fatalf("/metrics = %d", rec.Code)
	}
	out := map[string]string{}
	for line := range strings.Lines(rec.Body.String()) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "} ")
		name, ours := strings.CutPrefix(key, "ruralz_control_")
		family, _, _ := strings.Cut(name, "{")
		switch family {
		case "rollouts_total", "rollout_state_info", "rollout_duration_seconds_count", "drift_nodes", "quarantined_nodes", "cluster_nodes",
			"git_divergence_seconds", "schema_skew_nodes":
			if ours {
				out[name+"}"], _, _ = strings.Cut(value, " ")
			}
		}
	}
	return out
}

// idle returns the series of a Cluster nothing happened in: each count the
// alert rules read exists at 0 before its first event.
func idle(cluster string) map[string]string {
	out := map[string]string{
		`quarantined_nodes{cluster="` + cluster + `"}`:      "0",
		`git_divergence_seconds{cluster="` + cluster + `"}`: "0",
		`schema_skew_nodes{cluster="` + cluster + `"}`:      "0",
	}
	for _, state := range []string{"complete", "failed", "rolled-back"} {
		out[`rollouts_total{cluster="`+cluster+`",state="`+state+`"}`] = "0"
	}
	out[`rollout_duration_seconds_count{cluster="`+cluster+`",size_class="le100",strategy="all-at-once"}`] = "0"
	for _, kind := range []string{"laggard", "lkg", "tampering"} {
		out[`drift_nodes{cluster="`+cluster+`",kind="`+kind+`"}`] = "0"
	}
	return out
}

// want checks the exported series.
func (x *exporter) want(what string, sets ...map[string]string) {
	x.w.t.Helper()
	want := map[string]string{}
	for _, s := range sets {
		maps.Copy(want, s)
	}
	got := x.series()
	for key, v := range want {
		if got[key] != v {
			x.w.t.Errorf("%s: %s = %q, want %q", what, key, got[key], v)
		}
	}
	for key, v := range got {
		if _, ok := want[key]; !ok {
			x.w.t.Errorf("%s: %s = %q is exported", what, key, v)
		}
	}
}

// TestMetrics follows the leader's series through the life of a Cluster: at
// 0 before the first event, the outcome, state and duration of each
// Rollout, the published Node count, and after a failover the counters
// anew and the gauges as they were; a deleted Cluster has none.
func TestMetrics(t *testing.T) {
	x := measured(t)
	w := x.w
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.cluster("us", "prod", nil)
	w.join("eu", 3)
	x.want("before any Rollout", idle("eu"), idle("us"))

	a := w.build("prod", commit("a"), "content a")
	w.until("both complete", 2*time.Minute, func() bool {
		return w.is("eu", a, fleet.RolloutComplete)() && w.is("us", a, fleet.RolloutComplete)()
	})
	done := func(cluster string) map[string]string {
		return map[string]string{
			`rollouts_total{cluster="` + cluster + `",state="complete"}`:                                          "1",
			`rollout_state_info{cluster="` + cluster + `",state="complete"}`:                                      "1",
			`rollout_duration_seconds_count{cluster="` + cluster + `",size_class="le100",strategy="all-at-once"}`: "1",
		}
	}
	x.want("after the first Rollout", idle("eu"), idle("us"), done("eu"), done("us"))

	b := w.build("prod", commit("b"), "content b")
	w.compiler.codes[b] = []string{"RZ-CFG-045"}
	w.all("eu", b, fault{nack: "RZ-CFG-045", claims: true})
	w.until("rolled back", 2*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
	back := map[string]string{
		`rollouts_total{cluster="eu",state="rolled-back"}`:     "1",
		`rollout_state_info{cluster="eu",state="rolled-back"}`: "1",
	}
	eu := done("eu")
	delete(eu, `rollout_state_info{cluster="eu",state="complete"}`)
	x.want("after the second one failed", idle("eu"), idle("us"), eu, back, done("us"))

	w.pass(15 * time.Minute)
	count := map[string]string{`cluster_nodes{cluster="eu"}`: "3"}
	x.want("once the Node count is published", idle("eu"), idle("us"), eu, back, done("us"), count)

	x.lead()
	x.want("after a failover", idle("eu"), idle("us"), count, map[string]string{
		`rollout_state_info{cluster="eu",state="rolled-back"}`: "1",
		`rollout_state_info{cluster="us",state="complete"}`:    "1",
	})

	w.propose(nil, controlstore.Delete{Bucket: fleet.BucketClusters, Key: "us"})
	x.want("after a Cluster was deleted", idle("eu"), count, map[string]string{
		`rollout_state_info{cluster="eu",state="rolled-back"}`: "1",
	})
}

// TestMetricsOfNodes counts the Nodes that show each kind of Drift, are
// quarantined or serve too low a schema level, and the age of a Git
// divergence. A replica that does not lead exports none of it.
func TestMetricsOfNodes(t *testing.T) {
	x := measured(t)
	w := x.w
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	nodes := w.join("eu", 40)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", 2*time.Minute, w.is("eu", a, fleet.RolloutComplete))
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)

	// One Node keeps the Last-Known-Good it has through a revert.
	nodes[0].behind = true
	if _, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.until("reverted", 2*time.Minute, w.is("eu", a, fleet.RolloutComplete))
	since := w.last("eu").UpdatedAt
	w.pass(time.Minute)
	// One fails its re-hash and one runs what it was never assigned; neither
	// answers the Snapshot that mends it.
	nodes[1].on[a], nodes[2].on[a] = fault{silent: true}, fault{silent: true}
	nodes[1].tamper()
	nodes[2].status.ActiveDigest = digest("something else")
	if err := w.e.QuarantineNode(t.Context(), nodes[3].status.NodeID, "maintenance", operator("omar")); err != nil {
		t.Fatal(err)
	}
	nodes[4].status.SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 0}
	w.pass(controlstream.AckTimeout + controlstream.HeartbeatInterval)
	got := x.series()
	for name, want := range map[string]string{
		`drift_nodes{cluster="eu",kind="laggard"}`:   "1",
		`drift_nodes{cluster="eu",kind="lkg"}`:       "1",
		`drift_nodes{cluster="eu",kind="tampering"}`: "1",
		`quarantined_nodes{cluster="eu"}`:            "1",
		`schema_skew_nodes{cluster="eu"}`:            "1",
		`git_divergence_seconds{cluster="eu"}`:       fmt.Sprint(int(w.now().Sub(since) / time.Second)),
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %s", name, got[name], want)
		}
	}

	_ = x.rt.Meter().Unlead(catalog.ControlLeaderFamilies()...)
	if got := x.series(); len(got) != 0 {
		t.Errorf("a replica that does not lead exports %v", got)
	}
}

// TestSizeClasses sorts Rollouts by how many Nodes they reached.
func TestSizeClasses(t *testing.T) {
	for n, want := range map[int]string{0: "le100", 100: "le100", 101: "le1000", 1000: "le1000", 1001: "gt1000"} {
		if got := sizeClass(n); got != want {
			t.Errorf("sizeClass(%d) = %s, want %s", n, got, want)
		}
	}
}
