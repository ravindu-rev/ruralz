// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// alertRules is the generated file of Ruralz Control's alert rules.
const alertRules = "../../deploy/grafana/rules/ruralz-control.rules.yaml"

// alerted is a series of a rule: one label set of a family.
type alerted struct {
	alert string
	// name is the sample's, with a histogram's suffix.
	name   string
	labels promtext.Labels
	// leader is whether only the leader exports it (L).
	leader bool
}

// alertedSeries returns every label set of a Ruralz Control family that a
// rule of the alert file reads, for each of the Clusters: the values its
// matchers name, and every enumeration value of a label they leave out.
func alertedSeries(t *testing.T, clusters []string) []alerted {
	t.Helper()
	b, err := os.ReadFile(alertRules)
	if err != nil {
		t.Fatal(err)
	}
	selector := regexp.MustCompile(`(ruralz_control_[a-z_]+)(?:\{([^}]*)\})?`)
	matcher := regexp.MustCompile(`([a-z_]+)(=~|=|!=|!~)"([^"]*)"`)
	var out []alerted
	alert := ""
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "- alert: "); ok {
			alert = name
		}
		expr, ok := strings.CutPrefix(line, "expr: ")
		if !ok {
			continue
		}
		for _, m := range selector.FindAllStringSubmatch(expr, -1) {
			name, family := m[1], m[1]
			f, ok := catalog.Lookup(family)
			for _, suffix := range []string{"_bucket", "_count", "_sum"} {
				if base, cut := strings.CutSuffix(name, suffix); cut && !ok {
					f, ok = catalog.Lookup(base)
				}
			}
			if !ok {
				t.Fatalf("%s reads %s, which is no family of the catalog", alert, name)
			}
			want := map[string][]string{}
			for _, mm := range matcher.FindAllStringSubmatch(m[2], -1) {
				switch mm[2] {
				case "=":
					want[mm[1]] = []string{mm[3]}
				case "=~":
					want[mm[1]] = strings.Split(mm[3], "|")
				default:
					t.Fatalf("%s excludes values of %s: %s", alert, mm[1], m[0])
				}
			}
			sets := []promtext.Labels{{}}
			if le, ok := want["le"]; ok {
				// The rules name a bound as Prometheus 3 stores it, "30.0",
				// and the exposition writes it as "30".
				bound, err := strconv.ParseFloat(le[0], 64)
				if err != nil {
					t.Fatalf("%s: the bound of %s: %v", alert, m[0], err)
				}
				sets = []promtext.Labels{{"le": strconv.FormatFloat(bound, 'g', -1, 64)}}
			}
			for _, l := range f.Labels {
				values := want[l.Name]
				switch {
				case values != nil:
				case l.Name == "cluster":
					values = clusters
				case l.Values != nil:
					values = l.Values
				default:
					t.Fatalf("%s reads every value of the label %s of %s, which has no enumeration", alert, l.Name, name)
				}
				var next []promtext.Labels
				for _, set := range sets {
					for _, v := range values {
						labels := promtext.Labels{l.Name: v}
						for k, was := range set {
							labels[k] = was
						}
						next = append(next, labels)
					}
				}
				sets = next
			}
			for _, set := range sets {
				out = append(out, alerted{alert: alert, name: name, labels: set, leader: slices.Contains(catalog.ControlLeaderFamilies(), f.Name)})
			}
		}
	}
	return out
}

// missing returns the series of all that the replica does not export once,
// at 0 where only the leader exports them.
func (n *node) missing(t *testing.T, all []alerted) []string {
	t.Helper()
	set := n.metrics(t)
	var out []string
	for _, a := range all {
		v, err := set.Value(a.name, a.labels)
		switch {
		case a.name == catalog.ControlClusterNodes:
			// A Cluster's Node count has no series while it is withheld,
			// which it is until the Cluster's Nodes qualified.
			if err == nil {
				t.Errorf("%s reads %s%s, which is %v before the Cluster has a Node", a.alert, a.name, a.labels, v)
			}
		case err != nil:
			out = append(out, a.alert+" reads "+a.name+a.labels.String()+": "+err.Error())
		case a.leader && v != 0:
			out = append(out, fmt.Sprintf("%s reads %s%s, which is %v, not 0", a.alert, a.name, a.labels, v))
		}
	}
	return out
}

// TestAlertedSeriesStartAtZero: every label set an alert rule of Ruralz
// Control reads exists before its first event, those of the leader at 0
// for each Cluster from the start of its term, on the first leader and
// again on the one that takes over, and only on the leader: rate() and
// increase() see the first event of a series only when it existed before
// (docs/architecture/10-observability.md "Alert rules"). The audit entries
// that wait for the sink are 0 once it took those of the start.
func TestAlertedSeriesStartAtZero(t *testing.T) {
	clusters := []string{"shop-eu", "shop-us"}
	all := alertedSeries(t, clusters)
	leaders := 0
	for _, a := range all {
		if a.leader {
			leaders++
		}
	}
	if leaders == 0 || leaders == len(all) {
		t.Fatalf("%d of the %d alerted series are the leader's; the rules read both kinds", leaders, len(all))
	}

	h := newHarness(t)
	_, h.settings = auditSink(t)
	first := h.firstServe("")
	for _, c := range clusters {
		first.commit(t, controlstore.Proposal{Ops: []controlstore.Op{
			record(t, fleet.BucketClusters, c, fleet.Cluster{Name: c, Spec: v1alpha1.ClusterSpec{Environment: production}, At: h.clk.Now()}),
		}})
	}
	check := func(leader *node, when string) {
		t.Helper()
		var missing []string
		deadline := time.Now().Add(waitBound)
		for {
			h.clk.Advance(time.Second)
			if missing = leader.missing(t, all); len(missing) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s, the leader does not export:\n%s", when, strings.Join(missing, "\n"))
			}
			pause()
		}
	}
	check(first, "once the first replica leads")

	others := []*node{h.follower(t, first), h.follower(t, first)}
	for _, n := range others {
		set := n.metrics(t)
		for _, a := range all {
			if has := set.Has(a.name, a.labels); has == a.leader {
				t.Errorf("a follower exports %s%s: %v; it exports its own series and none of the leader's", a.name, a.labels, has)
			}
		}
	}
	first.stop()
	var next *node
	waitFor(t, "another replica to lead", func() bool {
		for _, n := range others {
			if n.leads() {
				next = n
			}
		}
		return next != nil
	})
	check(next, "after the failover")
}
