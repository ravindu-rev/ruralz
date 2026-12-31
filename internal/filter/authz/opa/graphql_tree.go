// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// gqlTree writes a syntax tree as the tokens of a text. A syntax tree is the object that
// graphql.parse and its like make of a query or a schema, and the built-ins that check these
// take one in the place of a text. An object of any other form is refused.
type gqlTree struct {
	b      *budget
	kinds  map[string][]gqlMember
	tokens []string
	// constant is set within the default value of a variable.
	constant bool
}

// gqlMember is a member of an object in a syntax tree, with the tokens before and after it.
// Its kind is one of these, or the name of another kind of object, with a "*" for a list of
// them, and with a "+" for one that has its tokens also where it is empty:
//
//   - name: a name, which is written also where there is none;
//   - word: a name or a value;
//   - place: a name in a list of names;
//   - operation of and definition of: the kind of one;
//   - number: the kind of a value;
//   - text and flag: a text and a boolean that a rule does not look at.
type gqlMember struct{ before, name, kind, after string }

// gqlKinds returns the members of the objects in a syntax tree.
func gqlKinds() map[string][]gqlMember {
	comment := gqlMember{name: "Comment", kind: "comment"}
	name := gqlMember{name: "Name", kind: "name"}
	description := gqlMember{name: "Description", kind: "text"}
	directives := gqlMember{name: "Directives", kind: "*directive"}
	arguments := gqlMember{"(", "Arguments", "*argument", ")"}
	parameters := gqlMember{"(", "Arguments", "*parameter", ")"}
	before := gqlMember{name: "BeforeDescriptionComment", kind: "comment"}
	after := gqlMember{name: "AfterDescriptionComment", kind: "comment"}
	end := gqlMember{name: "EndOfDefinitionComment", kind: "comment"}
	return map[string][]gqlMember{
		"query": {{name: "Operations", kind: "*operation"}, {name: "Fragments", kind: "*fragment"}, comment},
		"operation": {
			{name: "Operation", kind: "operation of"},
			{name: "Name", kind: "word"},
			{"(", "VariableDefinitions", "*variable", ")"},
			directives,
			{"{", "SelectionSet", "+field", "}"},
			description, comment,
		},
		"fragment": {
			{"fragment", "Name", "name", "on"},
			{name: "TypeCondition", kind: "name"},
			{"(", "VariableDefinition", "*variable", ")"},
			directives,
			{"{", "SelectionSet", "+field", "}"},
			description, comment,
		},
		"variable": {
			{"$", "Variable", "name", ":"},
			{name: "Type", kind: "type"},
			{"=", "DefaultValue", "constant", ""},
			directives,
			{name: "Used", kind: "flag"},
			description, comment,
		},
		// OPA takes a fragment in a selection set for a field.
		"field": {
			{"", "Alias", "word", ":"},
			name, arguments, directives,
			{"{", "SelectionSet", "*field", "}"},
			{name: "TypeCondition", kind: "text"},
			comment,
		},
		"directive": {{"@", "Name", "name", ""}, arguments, {name: "Location", kind: "text"}},
		"argument":  {{"", "Name", "name", ":"}, {name: "Value", kind: "value"}, comment},
		"value": {
			{name: "Kind", kind: "number"},
			{name: "Raw", kind: "word"},
			{"[", "Children", "*child", "]"},
			{name: "ExpectedTypeHasDefault", kind: "flag"},
			comment,
		},
		"child":   {{"", "Name", "word", ":"}, {name: "Value", kind: "value"}, comment},
		"type":    {{"[", "Elem", "type", "]"}, {name: "NamedType", kind: "word"}, {name: "NonNull", kind: "flag"}},
		"comment": {{name: "List", kind: "*line"}},
		"line":    {{name: "Value", kind: "text"}},

		"schema": {
			{name: "Schema", kind: "*root"},
			{name: "SchemaExtension", kind: "*root"},
			{name: "Directives", kind: "*rule"},
			{name: "DirectiveExtensions", kind: "*rule"},
			{name: "Definitions", kind: "*definition"},
			{name: "Extensions", kind: "*definition"},
			comment,
		},
		"root":          {{before: "schema"}, directives, {"{", "OperationTypes", "*operationType", "}"}, description, before, after, end},
		"operationType": {{"", "Operation", "name", ":"}, {name: "Type", kind: "name"}, comment},
		"rule": {
			{before: "directive"},
			{"@", "Name", "name", ""},
			parameters, directives,
			{"on", "Locations", "*place", ""},
			{name: "IsRepeatable", kind: "flag"},
			description, before, after,
		},
		"definition": {
			{name: "Kind", kind: "definition of"},
			name,
			{"implements", "Interfaces", "*place", ""},
			directives,
			{"=", "Types", "*place", ""},
			{"{", "Fields", "*parameter", "}"},
			{"{", "EnumValues", "*enumValue", "}"},
			{name: "BuiltIn", kind: "flag"},
			description, before, after, end,
		},
		"parameter": {name, parameters, {":", "Type", "type", ""}, {"=", "DefaultValue", "value", ""}, directives, description, before, after},
		"enumValue": {name, directives, description, before, after},
	}
}

// gqlKeywords returns the words that begin an operation or a definition of each kind.
func gqlKeywords() map[string]map[string]string {
	return map[string]map[string]string{
		"operation of":  {"query": "query", "mutation": "mutation", "subscription": "subscription"},
		"definition of": {"SCALAR": "scalar", "OBJECT": "type", "INTERFACE": "interface", "UNION": "union", "ENUM": "enum", "INPUT_OBJECT": "input"},
	}
}

// gqlMemberSteps is what a member of a syntax tree takes, and gqlLevelSteps what it takes more
// for each selection set that it stands in.
const gqlMemberSteps, gqlLevelSteps = 25, 8

// object writes an object of a kind, which stands in so many selection sets.
func (t *gqlTree) object(v ast.Value, kind string, level int) {
	o, ok := v.(ast.Object)
	if !ok {
		t.b.spend(endless)
		return
	}
	known := 0
	for _, m := range t.kinds[kind] {
		if m.name == "" {
			t.write(m.before)
			continue
		}
		var value ast.Value
		if e := o.Get(ast.InternedTerm(m.name)); e != nil {
			known++
			if _, null := e.Value.(ast.Null); !null {
				value = e.Value
			}
		}
		if !t.b.spend(gqlMemberSteps + times(level, gqlLevelSteps)) {
			return
		}
		t.member(m, value, level)
	}
	if known < o.Len() {
		t.b.spend(endless)
	}
}

// member writes a member whose value is v, or nil where there is none.
func (t *gqlTree) member(m gqlMember, v ast.Value, level int) {
	kind, always := strings.CutPrefix(m.kind, "+")
	kind, list := strings.CutPrefix(kind, "*")
	if !always && !list {
		t.value(m, v, level)
		return
	}
	all, ok := v.(*ast.Array)
	switch {
	case v == nil:
		all = ast.NewArray()
	case !ok:
		t.b.spend(endless)
		return
	}
	if all.Len() == 0 && !always {
		return
	}
	if kind == "field" {
		level++
	}
	t.write(m.before)
	each := gqlMember{kind: kind}
	if kind == "place" {
		each.before = "|"
	}
	all.Until(func(e *ast.Term) bool {
		t.value(each, e.Value, level)
		return t.b.left < 0
	})
	t.write(m.after)
}

// value writes the value v of a member that is no list, or nil where there is none.
func (t *gqlTree) value(m gqlMember, v ast.Value, level int) {
	switch m.kind {
	case "name", "place", "word", "text":
		s, ok := v.(ast.String)
		if v != nil && !ok {
			t.b.spend(endless)
			return
		}
		t.b.spend(times(len(s), level))
		if m.kind == "text" || m.kind == "word" && s == "" {
			return
		}
		t.write(m.before)
		t.write(gqlWord(string(s)))
		t.write(m.after)
	case "operation of", "definition of":
		s, _ := v.(ast.String)
		word := gqlKeywords()[m.kind][string(s)]
		if word == "" {
			t.b.spend(endless)
		}
		t.write(word)
	case "flag":
		if _, ok := v.(ast.Boolean); v != nil && !ok {
			t.b.spend(endless)
		}
	case "number":
		// A value without a kind is a variable.
		n, _ := v.(ast.Number)
		kind, ok := n.Int()
		if v != nil && !ok || kind == 0 && t.constant {
			t.b.spend(endless)
		}
		if kind == 0 {
			t.write("$")
		}
	case "constant":
		t.constant = true
		t.value(gqlMember{m.before, m.name, "value", m.after}, v, level)
		t.constant = false
	default:
		if v == nil {
			return
		}
		t.write(m.before)
		t.object(v, m.kind, level)
		t.write(m.after)
	}
}

// write appends a token, if it is one.
func (t *gqlTree) write(token string) {
	if token != "" {
		t.tokens = append(t.tokens, token)
	}
}

// gqlWord returns a name as a token. One that a text cannot have gets a character before it
// that no other token begins with.
func gqlWord(name string) string {
	if name == "" || !gqlLetter(name[0]) || gqlEnd(name, func(c byte) bool { return gqlLetter(c) || gqlDigit(c) }) < len(name) {
		return "'" + name
	}
	return name
}
