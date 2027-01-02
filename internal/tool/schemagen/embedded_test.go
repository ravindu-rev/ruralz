// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// KindEmbeds is the fixture kind whose spec type embeds another struct.
const KindEmbeds Kind = "Embeds"

// EmbedShared has the members that two types have in common, and is the config of a
// Policy type.
// +ruralz:policyType=shared
// +ruralz:requiredIf=url,driver=redis
type EmbedShared struct {
	// Name names it.
	// +ruralz:required
	Name string `json:"name"`
	// Driver selects a backend.
	// +ruralz:since=1
	// +ruralz:default=memory
	Driver *CondDriver `json:"driver,omitempty"`
	// URL is the backend address.
	// +ruralz:planned=M2
	URL string `json:"url,omitempty"`
}

// Embeds has a spec type that embeds another one.
type Embeds struct {
	Metadata Meta       `json:"metadata"`
	Spec     EmbedsSpec `json:"spec"`
}

// EmbedsSpec has the members of EmbedShared and two of its own.
// +ruralz:minProperties=1
// +ruralz:atMostOneOf=url,extra
// +ruralz:requiredIf=extra,driver=memory
type EmbedsSpec struct {
	// The backend, as EmbedShared says.
	EmbedShared
	// Extra is a map.
	// +ruralz:since=4
	Extra map[string]string `json:"extra,omitempty"`
	// Shared is the other use of the type.
	Shared *EmbedShared `json:"shared,omitempty"`
}

// EmbedOuter embeds a type that embeds another one.
type EmbedOuter struct {
	EmbedsSpec
}

// EmbedPointer embeds a pointer.
type EmbedPointer struct {
	*EmbedShared
}

// EmbedTagged gives the embedded struct a name of its own.
type EmbedTagged struct {
	EmbedShared `json:"shared"`
}

// EmbedEnum embeds a type that is no struct.
type EmbedEnum struct {
	CondDriver
}

// EmbedForeign embeds a struct of another package.
type EmbedForeign struct {
	reflect.Method
}

type embedHidden struct {
	// Name names it.
	Name string `json:"name,omitempty"`
}

// EmbedUnexported embeds a struct that is not exported.
type EmbedUnexported struct {
	embedHidden
}

// EmbedMarked has a marker on the embedded field.
type EmbedMarked struct {
	// The shared members.
	// +ruralz:required
	EmbedShared
}

// EmbedTwice states a member again.
type EmbedTwice struct {
	EmbedShared
	// Link is the address once more.
	Link string `json:"url,omitempty"`
}

// EmbedOpen embeds an open type.
type EmbedOpen struct {
	EmbedOpenInner
}

// EmbedOpenInner takes any member.
// +ruralz:open
type EmbedOpenInner struct {
	// Name names it.
	Name string `json:"name,omitempty"`
}

// EmbedBadRule names a value that a member of the embedded struct does not have.
// +ruralz:requiredIf=extra,driver=rediss
type EmbedBadRule struct {
	EmbedShared
	// Extra is a field.
	Extra string `json:"extra,omitempty"`
}

// embeddedSources parses the fixtures of this file and those that they use.
func embeddedSources(t *testing.T) sourceInfo {
	t.Helper()
	info, err := parseSources([]string{"fixture_test.go", "required_if_test.go", "embedded_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestEmbeddedStruct covers a struct that embeds another one: its object has the members
// of both, with the comments, markers and required names of each, and holds to the
// rules between members of both; the definition of the embedded type stays as it is,
// without the members beside it.
func TestEmbeddedStruct(t *testing.T) {
	out, err := generate(fixtureInput(embeddedSources(t), reflect.TypeFor[Embeds]()), rendered)
	if err != nil {
		t.Fatal(err)
	}
	defs := dig(t, decode(t, out), "$defs")
	const (
		shared = `"driver":{"$ref":"#/$defs/CondDriver","default":"memory","description":"Driver selects a backend.","x-ruralz-since":1},` +
			`%s"name":{"description":"Name names it.","type":"string"},%s` +
			`"url":{"description":"URL is the backend address.","type":"string"}`
		needsURL   = `{"if":{"properties":{"driver":{"const":"redis"}},"required":["driver"]},"then":{"required":["url"]}}`
		needsExtra = `{"if":{"properties":{"driver":{"const":"memory"}},"required":["driver"]},"then":{"required":["extra"]}}`
	)
	with := func(extra, more string) string {
		return strings.Replace(strings.Replace(shared, "%s", extra, 1), "%s", more, 1)
	}
	for name, want := range map[string]string{
		"EmbedShared": `{"additionalProperties":false,"allOf":[` + needsURL + `],` +
			`"description":"EmbedShared has the members that two types have in common, and is the config of a Policy type.",` +
			`"properties":{` + with("", "") + `},"required":["name"],"type":"object"}`,
		"EmbedsSpec": `{"additionalProperties":false,"allOf":[` + needsURL + `,{"not":{"required":["url","extra"]}},` + needsExtra + `],` +
			`"description":"EmbedsSpec has the members of EmbedShared and two of its own.","minProperties":1,` +
			`"properties":{` + with(
			`"extra":{"additionalProperties":{"type":"string"},"description":"Extra is a map.","type":"object","x-ruralz-since":4},`,
			`"shared":{"$ref":"#/$defs/EmbedShared","description":"Shared is the other use of the type."},`) +
			`},"required":["name"],"type":"object"}`,
	} {
		got, err := json.Marshal(dig(t, defs, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s =\n%s\nwant\n%s", name, got, want)
		}
	}
}

// TestEmbeddedStructOfAnEmbeddedOne covers two levels: the outer type has the members and
// the rules of both.
func TestEmbeddedStructOfAnEmbeddedOne(t *testing.T) {
	info := embeddedSources(t)
	// minProperties counts the members of its own type, so no other one takes it over.
	info["EmbedsSpec"].doc.markers = slices.DeleteFunc(info["EmbedsSpec"].doc.markers, func(m marker) bool { return m.name == "minProperties" })
	def, err := structOf(info, reflect.TypeFor[EmbedOuter]())
	if err != nil {
		t.Fatal(err)
	}
	props, _ := def["properties"].(schema)
	for _, name := range []string{"name", "driver", "url", "extra", "shared"} {
		if props[name] == nil {
			t.Errorf("EmbedOuter has no member %q", name)
		}
	}
	if rules := asList(def["allOf"]); len(props) != 5 || len(rules) != 3 {
		t.Errorf("EmbedOuter has %d members and %d rules, want 5 and 3: %v", len(props), len(rules), def)
	}
}

// structOf returns the definition of the struct typ.
func structOf(info sourceInfo, typ reflect.Type) (schema, error) {
	g := &generator{in: fixtureInput(info), pkg: typ.PkgPath(), defs: map[string]schema{}, building: map[string]bool{}}
	if _, err := g.structDef(typ); err != nil {
		return nil, err
	}
	return g.defs[typ.Name()], nil
}

// TestEmbeddedStructRefusals covers what a struct cannot embed: anything but an exported
// struct of the schema package by value and without a tag, a struct with a member that
// the outer one has too, and one with a marker that has no meaning for the outer one.
func TestEmbeddedStructRefusals(t *testing.T) {
	info := embeddedSources(t)
	const shape = ": an embedded field is an exported struct of the schema package, by value and without a tag"
	for _, c := range []struct {
		typ  reflect.Type
		want string
	}{
		{reflect.TypeFor[EmbedPointer](), "EmbedPointer.EmbedShared" + shape},
		{reflect.TypeFor[EmbedTagged](), "EmbedTagged.EmbedShared" + shape},
		{reflect.TypeFor[EmbedEnum](), "EmbedEnum.CondDriver" + shape},
		{reflect.TypeFor[EmbedForeign](), "EmbedForeign.Method" + shape},
		{reflect.TypeFor[EmbedUnexported](), "EmbedUnexported.embedHidden" + shape},
		{reflect.TypeFor[EmbedMarked](), "EmbedMarked.EmbedShared: marker required is not allowed on an embedded field"},
		{reflect.TypeFor[EmbedTwice](), `EmbedTwice.Link: two fields of one object have the name "url"`},
		{reflect.TypeFor[EmbedOpen](), "type EmbedOpenInner: marker open is not allowed on a type that EmbedOpen embeds"},
		{reflect.TypeFor[EmbedOuter](), "type EmbedsSpec: marker minProperties is not allowed on a type that EmbedOuter embeds"},
		{reflect.TypeFor[EmbedBadRule](), `type EmbedBadRule: requiredIf "extra,driver=rediss": "rediss" is not a CondDriver value`},
	} {
		if _, err := structOf(info, c.typ); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.typ.Name(), err, c.want)
		}
	}
}

// TestPlannedFieldOfAnEmbeddedStruct checks that a planned field has a row at the path
// where the embedding object holds it, beside the one of each other use of its type.
func TestPlannedFieldOfAnEmbeddedStruct(t *testing.T) {
	got, err := plannedTable(fixtureInput(embeddedSources(t), reflect.TypeFor[Embeds]()), milestone.Serving{Release: 1})
	if err != nil {
		t.Fatal(err)
	}
	m2 := milestone.Item{Milestone: 2}
	if want := []feature{
		{kind: "Embeds", path: "spec.shared.url", planned: m2},
		{kind: "Embeds", path: "spec.url", planned: m2},
	}; !slices.Equal(got, want) {
		t.Errorf("plannedTable =\n%+v\nwant\n%+v", got, want)
	}
}
