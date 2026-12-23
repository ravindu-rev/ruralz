// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package definition

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// env returns an Environment's spec: from, with an approval when approve.
func env(from string, approve bool) v1alpha1.EnvironmentSpec {
	e := v1alpha1.EnvironmentSpec{Variables: map[string]string{"A": "1"}}
	if from != "" || approve {
		e.Promotion = &v1alpha1.Promotion{From: from}
	}
	if approve {
		e.Promotion.RequireApproval = &approve
	}
	return e
}

func in(environment string) v1alpha1.ClusterSpec {
	return v1alpha1.ClusterSpec{Environment: environment}
}

type (
	envs     = map[string]v1alpha1.EnvironmentSpec
	clusters = map[string]v1alpha1.ClusterSpec
)

// guarded is a Cluster of an Environment whose canary has an external gate
// for each name, which holds up to most.
func guarded(environment string, most float64, names ...string) v1alpha1.ClusterSpec {
	s := v1alpha1.RolloutStrategyCanary
	c := v1alpha1.ClusterSpec{Environment: environment, Rollout: &v1alpha1.ClusterRollout{Strategy: &s}}
	for _, name := range names {
		c.Rollout.Gates = append(c.Rollout.Gates, v1alpha1.RolloutGate{
			Name: name, Prometheus: v1alpha1.PrometheusQuery{Query: name}, Threshold: v1alpha1.GateThreshold{Max: &most}, Interval: v1alpha1.Duration(time.Minute),
		})
	}
	return c
}

// fleetOf is the definitions most cases start from: dev alone, staging, and
// prod behind both gates. No Environment names its overlay.
func fleetOf() Set {
	return Set{
		Environments: envs{"dev": env("", false), "staging": env("", false), "prod": env("staging", true)},
		Clusters:     clusters{"dev-1": in("dev"), "staging-1": in("staging"), "prod-1": in("prod")},
	}
}

// with returns s with changes: a nil spec deletes.
func with(s Set, change func(Set)) Set {
	out := s.clone()
	change(out)
	return out
}

// text writes changes as "+Kind/name", "-Kind/name" for a deletion, and the
// gates each relaxes.
func text(cs []fleet.DefinitionChange) string {
	var out []string
	for _, c := range cs {
		sign := "+"
		if c.Environment == nil && c.Cluster == nil {
			sign = "-"
		}
		t := sign + c.Name
		if len(c.Relaxes) > 0 {
			t += fmt.Sprint(c.Relaxes)
		}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

// TestSplit names what applies at once and what waits for approval: what
// relaxes a gate, in one change or by deleting, and what would not hold
// without it. Beside fleetOf there is lab, whose Cluster has two external
// gates.
func TestSplit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(Set)
		now, held string
	}{
		{"nothing", func(Set) {}, "", ""},
		{"a new Environment and Cluster", func(s Set) { s.Environments["qa"], s.Clusters["qa-1"] = env("dev", false), in("qa") }, "+qa +qa-1", ""},
		{"variables", func(s Set) {
			e := env("staging", true)
			e.Variables["A"] = "2"
			s.Environments["prod"] = e
		}, "+prod", ""},
		{"a gate added", func(s Set) { s.Environments["staging"] = env("dev", true) }, "+staging", ""},
		{"approval dropped", func(s Set) { s.Environments["prod"] = env("staging", false) }, "", "+prod[spec.promotion.requireApproval]"},
		{"approval written false", func(s Set) {
			e, no := env("staging", true), false
			e.Promotion.RequireApproval = &no
			s.Environments["prod"] = e
		}, "", "+prod[spec.promotion.requireApproval]"},
		{"from changed", func(s Set) { s.Environments["prod"] = env("dev", true) }, "", "+prod[spec.promotion.from]"},
		{"promotion dropped", func(s Set) { s.Environments["prod"] = env("", false) }, "", "+prod[spec.promotion.requireApproval spec.promotion.from]"},
		{"a Cluster moved out of prod", func(s Set) { s.Clusters["prod-1"] = in("dev") }, "", "+prod-1[spec.environment]"},
		{"a Cluster moved into prod", func(s Set) { s.Clusters["dev-1"] = in("prod") }, "", "+dev-1[spec.environment]"},
		{"a Cluster's Rollout changed", func(s Set) { s.Clusters["prod-1"] = v1alpha1.ClusterSpec{Environment: "prod", Region: "eu"} }, "+prod-1", ""},
		{"a Cluster of a gated Environment deleted", func(s Set) { delete(s.Clusters, "prod-1") }, "", "-prod-1[spec.environment]"},
		{"a Cluster of a promotion.from deleted", func(s Set) { delete(s.Clusters, "staging-1") }, "", "-staging-1[spec.environment]"},
		{"a Cluster no gate depends on deleted", func(s Set) { delete(s.Clusters, "dev-1") }, "-dev-1", ""},
		{"an Environment without gates deleted", func(s Set) { delete(s.Clusters, "dev-1"); delete(s.Environments, "dev") }, "-dev-1 -dev", ""},
		{"an external gate added", func(s Set) { s.Clusters["lab-1"] = guarded("lab", 1, "errors", "latency", "load") }, "+lab-1", ""},
		{"external gates tightened", func(s Set) { s.Clusters["lab-1"] = guarded("lab", 0.5, "errors", "latency") }, "+lab-1", ""},
		{"an external gate dropped", func(s Set) { s.Clusters["lab-1"] = guarded("lab", 1, "latency") }, "", "+lab-1[spec.rollout.gates[errors]]"},
		{"external gates loosened", func(s Set) { s.Clusters["lab-1"] = guarded("lab", 2, "errors", "latency") }, "", "+lab-1[spec.rollout.gates[errors] spec.rollout.gates[latency]]"},
		{"external gates under a strategy without a window", func(s Set) {
			c, s1 := guarded("lab", 1, "errors", "latency"), v1alpha1.RolloutStrategyAllAtOnce
			c.Rollout.Strategy = &s1
			s.Clusters["lab-1"] = c
		}, "", "+lab-1[spec.rollout.gates[errors] spec.rollout.gates[latency]]"},
		{"a Cluster with external gates deleted", func(s Set) { delete(s.Clusters, "lab-1") }, "", "-lab-1[spec.rollout.gates[errors] spec.rollout.gates[latency]]"},
		{"a Cluster with external gates moved and one dropped", func(s Set) { s.Clusters["lab-1"] = guarded("dev", 1, "errors") }, "", "+lab-1[spec.environment spec.rollout.gates[latency]]"},
		{
			"prod deleted", func(s Set) { delete(s.Clusters, "prod-1"); delete(s.Environments, "prod") }, "",
			"-prod-1[spec.environment] -prod[spec.promotion.requireApproval spec.promotion.from]",
		},
		{"a deletion waits for the Cluster to leave", func(s Set) {
			s.Clusters["dev-1"] = in("staging")
			delete(s.Environments, "dev")
		}, "", "+dev-1[spec.environment] -dev"},
		{"a new Environment does not wait for the Cluster it takes", func(s Set) { s.Environments["qa"], s.Clusters["prod-1"] = env("", false), in("qa") }, "+qa", "+prod-1[spec.environment]"},
		{"a cycle until the approval", func(s Set) {
			s.Environments["prod"], s.Environments["staging"] = env("", true), env("prod", false)
			s.Clusters["qa-1"] = in("dev")
		}, "+qa-1", "+prod[spec.promotion.from] +staging"},
		{"what names an Environment that waits, waits", func(s Set) {
			s.Environments["prod"], s.Environments["qa"], s.Environments["staging"] = env("", true), env("prod", false), env("qa", false)
			s.Clusters["qa-1"] = in("qa")
		}, "", "+prod[spec.promotion.from] +qa +staging +qa-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fleetOf()
			s.Environments["lab"], s.Clusters["lab-1"] = env("", false), guarded("lab", 1, "errors", "latency")
			next := with(s, tc.change)
			if b := next.broken(); len(b) > 0 {
				t.Fatalf("the case itself is broken: %+v", b)
			}
			all, err := changes(s, next, s, nil)
			if err != nil {
				t.Fatal(err)
			}
			now, held := split(s, all)
			if text(now) != tc.now || text(held) != tc.held {
				t.Errorf("applies %q and holds %q, want %q and %q", text(now), text(held), tc.now, tc.held)
			}
			for _, c := range now {
				s.apply(c)
			}
			if b := s.broken(); len(b) > 0 {
				t.Errorf("until the approval, %+v is broken", b)
			}
			for _, c := range held {
				s.apply(c)
			}
			if left, err := changes(s, next, s, nil); err != nil || len(left) > 0 {
				t.Errorf("after the approval, %q is left, %v", text(left), err)
			}
		})
	}
}

func TestBroken(t *testing.T) {
	s := Set{
		Environments: envs{"a": env("b", false), "b": env("c", false), "c": env("b", false), "d": env("nowhere", false), "e": env("e", false)},
		Clusters:     clusters{"x": in("a"), "y": in("gone")},
	}
	want := []string{
		"Environment/d names nowhere",
		"Environment/b names c: RZ-CFG-022 promotion cycle: b -> c -> b", "Environment/c names b: RZ-CFG-022 promotion cycle: c -> b -> c",
		"Environment/e names e: RZ-CFG-022 promotion cycle: e -> e",
		"Cluster/y names gone",
	}
	var got []string
	for _, b := range s.broken() {
		text := string(b.kind) + "/" + b.name + " names " + b.to
		if b.cycle != nil {
			text += ": " + b.cycle.Code + " " + b.cycle.Message
		}
		got = append(got, text)
	}
	if !slices.Equal(got, want) {
		t.Errorf("broken = %q, want %q", got, want)
	}
}

func TestSetOf(t *testing.T) {
	s, err := SetOf([]loader.Definition{
		{Kind: v1alpha1.KindEnvironment, Name: "prod", Spec: json.RawMessage(`{"overlay":"p","promotion":{"from":"staging","requireApproval":true}}`), Overlay: &diag.Location{File: "control/a.yaml", Line: 6, Column: 12}},
		{Kind: v1alpha1.KindEnvironment, Name: "staging", Spec: json.RawMessage(`{}`)},
		{Kind: v1alpha1.KindCluster, Name: "eu", Spec: json.RawMessage(`{"environment":"prod","rollout":{"strategy":"canary"}}`)},
	})
	if err != nil || s.Environments["prod"].Overlay != "p" || !approval(s.Environments["prod"]) || from(s.Environments["prod"]) != "staging" || len(s.Environments) != 2 ||
		s.Clusters["eu"].Environment != "prod" || *s.Clusters["eu"].Rollout.Strategy != v1alpha1.RolloutStrategyCanary ||
		len(s.OverlaysAt) != 1 || s.OverlaysAt["prod"] != (fleet.Position{File: "control/a.yaml", Line: 6, Column: 12}) {
		t.Errorf("SetOf = %+v, %v", s, err)
	}
	if _, err := SetOf([]loader.Definition{{Kind: v1alpha1.KindCluster, Name: "eu", Spec: json.RawMessage(`{"environments":"prod"}`)}}); err == nil {
		t.Error("SetOf took a field the type does not have")
	}
}
