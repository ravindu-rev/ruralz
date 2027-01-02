// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// plannedFile is the served-feature table schemagen writes into
// internal/config/registry from the +ruralz:planned markers
// (docs/engineering/02-repository-layout-and-conventions.md "Schema
// generation from Go types").
const plannedFile = "planned_gen.go"

// feature is one row of the served-feature table: a kind (path empty), a
// field (value empty) or an enum value at a schema path of the kind's
// resources, with the item that delivers it. policyType is set for a field
// of a Policy config, which only Policies of that type hold.
type feature struct {
	kind, policyType, path, value string
	planned                       milestone.Item
}

// compareFeatures orders rows by kind, Policy type, path and value.
func compareFeatures(a, b feature) int {
	return cmp.Or(
		cmp.Compare(a.kind, b.kind),
		cmp.Compare(a.policyType, b.policyType),
		cmp.Compare(a.path, b.path),
		cmp.Compare(a.value, b.value),
	)
}

// tableBuilder collects the rows of the served-feature table.
type tableBuilder struct {
	in   input
	pkg  string
	rows map[feature]bool
}

// plannedTable returns the served-feature table of in, sorted: a row for
// each kind whose spec type carries +ruralz:planned, and for each field
// and enum constant that carries it, at every schema path
// (schemaidx.Index.SchemaPath) where a kind's resources can hold it, the
// fields of each Policy config under spec.config with their Policy type.
// It fails for any marker checkMarker refuses for release, for a marker on
// a struct type that is no kind's spec type, and for a marker on a Kind or
// PolicyType constant: a kind takes the milestone of its spec type, and a
// Policy type its row of the Policy type registry.
func plannedTable(in input, release milestone.Serving) ([]feature, error) {
	if len(in.resources) == 0 {
		return nil, errors.New("no resource types")
	}
	b := &tableBuilder{in: in, pkg: in.resources[0].PkgPath(), rows: map[feature]bool{}}
	specs := map[string]reflect.Type{}
	for _, t := range in.resources {
		spec, ok := t.FieldByName("Spec")
		if !ok {
			return nil, fmt.Errorf("resource type %s has no Spec field", t.Name())
		}
		specs[deref(spec.Type).Name()] = t
	}
	if err := b.check(specs, release); err != nil {
		return nil, err
	}
	for _, t := range in.resources {
		spec, _ := t.FieldByName("Spec")
		st := deref(spec.Type)
		if m, ok := in.source[st.Name()].docOrZero().get("planned"); ok {
			b.add(feature{kind: t.Name()}, m.value)
		}
		b.walk(t.Name(), "", spec.Type, "spec", nil)
		if st.Name() != "PolicySpec" {
			continue
		}
		for _, c := range in.configs {
			m, ok := in.source[c.Name()].docOrZero().get("policyType")
			if !ok {
				return nil, fmt.Errorf("policy config %s lacks +ruralz:policyType", c.Name())
			}
			b.walk(t.Name(), m.value, c, "spec.config", nil)
		}
	}
	return slices.SortedFunc(maps.Keys(b.rows), compareFeatures), nil
}

// add adds the row r, delivered by the item of the marker value v, which
// check has verified.
func (b *tableBuilder) add(r feature, v string) {
	if i, err := milestone.Parse(v); err == nil {
		r.planned = i
		b.rows[r] = true
	}
}

// checkMarker verifies the value v of a +ruralz:planned marker against
// release: a milestone after the release's own, up to the last, alone or
// with one of its tracks that has not exited
// (docs/engineering/02-repository-layout-and-conventions.md "Release
// milestone and tracks").
func checkMarker(v string, release milestone.Serving) error {
	i, err := milestone.Parse(v)
	switch {
	case err != nil:
		return fmt.Errorf("+ruralz:planned=%s: %w", v, err)
	case i.Milestone <= release.Release:
		return fmt.Errorf("+ruralz:planned=%s: want a milestone after the release's own (M%d), up to M%d", v, release.Release, milestone.Last)
	case release.Serves(i):
		return fmt.Errorf("+ruralz:planned=%s: the track %s has exited, so its items carry no marker", v, i.Track)
	}
	return nil
}

// check verifies every +ruralz:planned marker of the source, whether a
// kind's resources reach it or not.
func (b *tableBuilder) check(specs map[string]reflect.Type, release milestone.Serving) error {
	marker := func(where, v string) error {
		if err := checkMarker(v, release); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(b.in.source)) {
		info := b.in.source[name]
		if m, ok := info.doc.get("planned"); ok {
			if _, spec := specs[name]; !spec {
				return fmt.Errorf("type %s: +ruralz:planned is only for a kind's spec type, a field or an enum constant", name)
			}
			if err := marker("type "+name, m.value); err != nil {
				return err
			}
		}
		for _, field := range slices.Sorted(maps.Keys(info.fields)) {
			if m, ok := info.fields[field].get("planned"); ok {
				if err := marker(name+"."+field, m.value); err != nil {
					return err
				}
			}
		}
		for _, value := range info.enum {
			m, ok := info.consts[value].get("planned")
			if !ok {
				continue
			}
			switch name {
			case "Kind":
				return fmt.Errorf("Kind constant %q: +ruralz:planned goes on the kind's spec type", value)
			case b.in.known.policyType.Name():
				return fmt.Errorf("PolicyType constant %q: a Policy type takes its milestone from the Policy type registry, not +ruralz:planned", value)
			}
			if err := marker(name+" constant "+strconv.Quote(value), m.value); err != nil {
				return err
			}
		}
	}
	return nil
}

// walk adds the rows of the fields and enum values a value of type t holds
// at schema path path of a kind's resources: members joined by ".", "[]"
// for list elements and "{}" for typed-map values. stack holds the structs
// being walked, so a recursive type ends.
func (b *tableBuilder) walk(kind, policyType string, t reflect.Type, path string, stack []reflect.Type) {
	if b.in.known.opaque(t) {
		return
	}
	switch t.Kind() {
	case reflect.Pointer:
		b.walk(kind, policyType, t.Elem(), path, stack)
	case reflect.Slice:
		b.walk(kind, policyType, t.Elem(), path+"[]", stack)
	case reflect.Map:
		b.walk(kind, policyType, t.Elem(), path+"{}", stack)
	case reflect.Struct:
		if t.PkgPath() != b.pkg || slices.Contains(stack, t) {
			return
		}
		info := b.in.source[t.Name()]
		stack = append(stack, t)
		for i := range t.NumField() {
			f := t.Field(i)
			if f.Anonymous {
				// Its fields are members of the same object.
				b.walk(kind, policyType, f.Type, path, stack)
				continue
			}
			if !f.IsExported() {
				continue
			}
			name, _, err := jsonTag(f)
			if err != nil {
				// generate reports the tag.
				continue
			}
			child := path + "." + name
			if info != nil {
				if m, ok := info.fields[f.Name].get("planned"); ok {
					b.add(feature{kind: kind, policyType: policyType, path: child}, m.value)
				}
			}
			b.walk(kind, policyType, f.Type, child, stack)
		}
	case reflect.String:
		info := b.in.source[t.Name()]
		if t.Name() == "" || info == nil {
			return
		}
		for _, v := range info.enum {
			if m, ok := info.consts[v].get("planned"); ok {
				b.add(feature{kind: kind, policyType: policyType, path: path, value: v}, m.value)
			}
		}
	default:
	}
}

// deref returns the element type of a pointer type, else t.
func deref(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}
	return t
}

// plannedSource returns planned_gen.go of the table rows: package
// registry's plannedFeatures, in gofmt layout.
func plannedSource(rows []feature) []byte {
	var b bytes.Buffer
	b.WriteString("// Code generated by schemagen. DO NOT EDIT.\n\npackage registry\n\n")
	if len(rows) > 0 {
		b.WriteString("import \"" + reflect.TypeFor[milestone.Item]().PkgPath() + "\"\n\n")
	}
	b.WriteString(`// plannedFeatures returns the served-feature table that schemagen
// generates from the +ruralz:planned markers of pkg/config/v1alpha1, whose
// field set is the hub form's: one row for each kind, field and enum value
// the release does not serve, at each schema path where a resource of the
// kind holds it in that form, whichever apiVersion it was written in, in
// kind, Policy type, path and value order.
func plannedFeatures() []Feature {
`)
	if len(rows) == 0 {
		b.WriteString("\treturn nil\n}\n")
		return b.Bytes()
	}
	b.WriteString("\treturn []Feature{\n")
	for _, r := range rows {
		parts := []string{"Kind: " + strconv.Quote(r.kind)}
		if r.policyType != "" {
			parts = append(parts, "PolicyType: "+strconv.Quote(r.policyType))
		}
		if r.path != "" {
			parts = append(parts, "Path: "+strconv.Quote(r.path))
		}
		if r.value != "" {
			parts = append(parts, "Value: "+strconv.Quote(r.value))
		}
		item := "Milestone: " + strconv.Itoa(r.planned.Milestone)
		if r.planned.Track != "" {
			item += ", Track: " + strconv.Quote(string(r.planned.Track))
		}
		parts = append(parts, "Planned: milestone.Item{"+item+"}")
		b.WriteString("\t\t{" + strings.Join(parts, ", ") + "},\n")
	}
	b.WriteString("\t}\n}\n")
	return b.Bytes()
}
