// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package definition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Set is Environments and Clusters by name: all that a source defines, or
// all that are in force.
type Set struct {
	Environments map[string]v1alpha1.EnvironmentSpec
	Clusters     map[string]v1alpha1.ClusterSpec
}

// SetOf returns the Set of definitions the loader checked.
func SetOf(defs []loader.Definition) (Set, error) {
	s := newSet()
	for _, d := range defs {
		var err error
		if d.Kind == v1alpha1.KindEnvironment {
			s.Environments[d.Name], err = specOf[v1alpha1.EnvironmentSpec](d)
		} else {
			s.Clusters[d.Name], err = specOf[v1alpha1.ClusterSpec](d)
		}
		if err != nil {
			return Set{}, err
		}
	}
	return s, nil
}

// specOf decodes a definition's spec, which its schema already checked.
func specOf[T any](d loader.Definition) (T, error) {
	var out T
	dec := json.NewDecoder(bytes.NewReader(d.Spec))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("definition: %s %s: %w", d.Kind, d.Name, err)
	}
	return out, nil
}

func newSet() Set {
	return Set{Environments: map[string]v1alpha1.EnvironmentSpec{}, Clusters: map[string]v1alpha1.ClusterSpec{}}
}

// clone returns a copy of s that shares only the specs.
func (s Set) clone() Set {
	out := newSet()
	maps.Copy(out.Environments, s.Environments)
	maps.Copy(out.Clusters, s.Clusters)
	return out
}

// apply makes a change to s.
func (s Set) apply(c fleet.DefinitionChange) {
	switch {
	case c.Environment != nil:
		s.Environments[c.Name] = *c.Environment
	case c.Cluster != nil:
		s.Clusters[c.Name] = *c.Cluster
	case c.Kind == v1alpha1.KindEnvironment:
		delete(s.Environments, c.Name)
	default:
		delete(s.Clusters, c.Name)
	}
}

// from returns the Environment a commit completes first, empty for none.
func from(e v1alpha1.EnvironmentSpec) string { return fleet.Environment{Spec: e}.From() }

// approval reports whether promotions into e wait for an approver.
func approval(e v1alpha1.EnvironmentSpec) bool { return fleet.Environment{Spec: e}.RequiresApproval() }

// inputs returns what a build reads of an Environment.
func inputs(name string, e v1alpha1.EnvironmentSpec) v1alpha1.EnvironmentSpec {
	return fleet.Environment{Name: name, Spec: e}.Inputs()
}

// broken is a reference of a Set that does not hold: the resource names an
// Environment the Set lacks, or is an Environment on a promotion cycle.
type broken struct {
	kind  v1alpha1.Kind
	name  string
	to    string
	cycle bool
}

// broken returns every reference that does not hold, Environments first and
// by name.
func (s Set) broken() []broken {
	var out []broken
	names := slices.Sorted(maps.Keys(s.Environments))
	for _, name := range names {
		if to := from(s.Environments[name]); to != "" {
			if _, ok := s.Environments[to]; !ok {
				out = append(out, broken{kind: v1alpha1.KindEnvironment, name: name, to: to})
			}
		}
	}
	// Every Environment has at most one promotion.from, so a walk along them
	// ends, or comes back to where it started when that lies on a cycle.
	for _, name := range names {
		at := from(s.Environments[name])
		for range names {
			if at == "" || at == name {
				break
			}
			at = from(s.Environments[at])
		}
		if at == name {
			out = append(out, broken{kind: v1alpha1.KindEnvironment, name: name, to: from(s.Environments[name]), cycle: true})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Clusters)) {
		to := s.Clusters[name].Environment
		if _, ok := s.Environments[to]; !ok {
			out = append(out, broken{kind: v1alpha1.KindCluster, name: name, to: to})
		}
	}
	return out
}

// changes returns what turns the definitions was into is: new and changed
// Environments, then Clusters, then deleted Clusters and Environments, each
// by name, with the gates each relaxes in the Set in force.
func changes(was, is, inForce Set) ([]fleet.DefinitionChange, error) {
	var out []fleet.DefinitionChange
	for _, name := range slices.Sorted(maps.Keys(is.Environments)) {
		spec := is.Environments[name]
		old, ok := was.Environments[name]
		if same, err := equal(ok, old, spec); err != nil {
			return nil, err
		} else if !same {
			reads, err := equal(ok, inputs(name, old), inputs(name, spec))
			if err != nil {
				return nil, err
			}
			out = append(out, fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: name, Environment: &spec, Rebuilds: !reads})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(is.Clusters)) {
		spec := is.Clusters[name]
		old, ok := was.Clusters[name]
		if same, err := equal(ok, old, spec); err != nil {
			return nil, err
		} else if !same {
			out = append(out, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: name, Cluster: &spec})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(was.Clusters)) {
		if _, ok := is.Clusters[name]; !ok {
			out = append(out, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: name})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(was.Environments)) {
		if _, ok := is.Environments[name]; !ok {
			out = append(out, fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: name})
		}
	}
	for i := range out {
		out[i].Relaxes = relaxes(inForce, out[i])
	}
	return out, nil
}

// equal compares two specs as their records store them, so an empty map
// equals an absent one.
func equal(exists bool, a, b any) (bool, error) {
	if !exists {
		return false, nil
	}
	x, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("definition: %w", err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("definition: %w", err)
	}
	return bytes.Equal(x, y), nil
}

// The fields that hold a gate.
const (
	gateApproval = "spec.promotion.requireApproval"
	gateFrom     = "spec.promotion.from"
	gateCluster  = "spec.environment"
)

// relaxes names the gates c relaxes, by the field that holds each: an
// Environment that drops requireApproval, or drops or changes
// promotion.from, and a Cluster that moves. A deletion counts as dropping
// what it deletes, for a Cluster when a gate depends on its Environment, so
// deleting and declaring anew never does what one change may not.
func relaxes(inForce Set, c fleet.DefinitionChange) []string {
	var out []string
	if c.Kind == v1alpha1.KindCluster {
		was, ok := inForce.Clusters[c.Name]
		if !ok {
			return nil
		}
		if c.Cluster != nil && c.Cluster.Environment != was.Environment || c.Cluster == nil && inForce.gated(was.Environment) {
			out = append(out, gateCluster)
		}
		return out
	}
	was, ok := inForce.Environments[c.Name]
	if !ok {
		return nil
	}
	is := v1alpha1.EnvironmentSpec{}
	if c.Environment != nil {
		is = *c.Environment
	}
	if approval(was) && !approval(is) {
		out = append(out, gateApproval)
	}
	if from(was) != "" && from(is) != from(was) {
		out = append(out, gateFrom)
	}
	return out
}

// gated reports whether a gate depends on an Environment: its own, or that
// of an Environment a commit reaches only after it.
func (s Set) gated(name string) bool {
	e := s.Environments[name]
	if approval(e) || from(e) != "" {
		return true
	}
	for _, other := range s.Environments {
		if from(other) == name {
			return true
		}
	}
	return false
}

// split parts changes to the Set in force into those that apply now and
// those that wait for approval: the ones that relax a gate, and those that
// would leave a reference broken without them, such as the deletion of the
// Environment a Cluster still waits to leave.
func split(inForce Set, all []fleet.DefinitionChange) (now, held []fleet.DefinitionChange) {
	waits := make([]bool, len(all))
	for i, c := range all {
		waits[i] = len(c.Relaxes) > 0
	}
	// hold makes the change to a resource wait; false when there is none or
	// it waits already.
	hold := func(kind v1alpha1.Kind, name string, deletion bool) bool {
		i := slices.IndexFunc(all, func(c fleet.DefinitionChange) bool { return c.Kind == kind && c.Name == name })
		if i < 0 || waits[i] || deletion && all[i].Environment != nil {
			return false
		}
		waits[i] = true
		return true
	}
	// Every round makes at least one more change wait, and with all of them
	// waiting the definitions in force stand as they are.
	for more := true; more; {
		more = false
		next := inForce.clone()
		for i, c := range all {
			if !waits[i] {
				next.apply(c)
			}
		}
		for _, b := range next.broken() {
			if !b.cycle && hold(v1alpha1.KindEnvironment, b.to, true) || hold(b.kind, b.name, false) {
				more = true
			}
		}
	}
	for i, c := range all {
		if waits[i] {
			held = append(held, c)
		} else {
			now = append(now, c)
		}
	}
	return now, held
}
