// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestPrepare holds what an operation of a client becomes for the planner:
// its text, its variables and the response keys it could not keep.
func TestPrepare(t *testing.T) {
	s := rules(t)
	long := strings.Repeat("n", longName)
	for _, tc := range []struct {
		name, document, variables, text, values, renames string
	}{
		{
			name:     "an operation without values",
			document: `query Named { products { title } }`,
			text:     `query { products { title } }`,
			values:   `{}`,
		},
		{
			name:     "a value of each kind",
			document: `{ echo(int: 1, float: 2, string: "a", boolean: true, id: 3, json: {b: [C, 1.0]}, list: 4) }`,
			text:     `query($v1: Boolean, $v2: Float, $v3: ID, $v4: Int, $v5: JSON, $v6: [[Int]], $v7: String) { echo(boolean: $v1, float: $v2, id: $v3, int: $v4, json: $v5, list: $v6, string: $v7) }`,
			values:   `{"v1":true,"v2":2,"v3":"3","v4":1,"v5":{"b":["C",1.0]},"v6":[[4]],"v7":"a"}`,
		},
		{
			name:     "a null value",
			document: `{ echo(int: null) }`,
			text:     `query($v1: Int) { echo(int: $v1) }`,
			values:   `{"v1":null}`,
		},
		{
			name:     "an enum and a block string",
			document: "{ product(id: \"\"\"\n  a\n    b\n\"\"\", region: US) { id } }",
			text:     `query($v1: ID!, $v2: Region) { product(id: $v1, region: $v2) { id } }`,
			values:   `{"v1":"a\n  b","v2":"US"}`,
		},
		{
			name:     "a variable of the client",
			document: `query ($region: Region, $id: ID!) { product(region: $region, id: $id) { id } }`, variables: `{"id": 1, "region": "US"}`,
			text:   `query($id: ID!, $region: Region) { product(id: $id, region: $region) { id } }`,
			values: `{"id":"1","region":"US"}`,
		},
		{
			name:     "a variable without a value",
			document: `query ($a: Int) { echo(int: $a) }`,
			text:     `query($a: Int) { echo(int: $a) }`,
			values:   `{}`,
		},
		{
			name:     "a variable whose default is taken",
			document: `query ($a: Int = 5) { echo(int: $a) }`,
			text:     `query($a: Int) { echo(int: $a) }`,
			values:   `{"a":5}`,
		},
		{
			name:     "a variable with a default in a place without null",
			document: `query ($a: ID = 5, $b: ID = 6) { product(id: $a) { id } echo(id: $b) a: echo(id: $a) }`,
			text:     `query($a: ID!, $b: ID) { product(id: $a) { id } echo(id: $b) a: echo(id: $a) }`,
			values:   `{"a":"5","b":"6"}`,
		},
		{
			name:     "a variable in a place that has a default",
			document: `query ($a: Int) { echo(need: $a) }`,
			text:     `query($a: Int) { echo(need: $a) }`,
			values:   `{}`,
		},
		{
			name:     "a variable within a value",
			document: `query ($a: Boolean!, $b: Float, $c: Region!) { products(filter: {must: $a, min: $b, regions: [EU, $c]}) { id } }`, variables: `{"a": true, "c": "US"}`,
			text:   `query($v1: Filter) { products(filter: $v1) { id } }`,
			values: `{"v1":{"must":true,"regions":["EU","US"]}}`,
		},
		{
			name:     "a variable without a value in a list",
			document: `query ($a: Int) { echo(list: [[$a, 1]]) }`,
			text:     `query($v1: [[Int]]) { echo(list: $v1) }`,
			values:   `{"v1":[[null,1]]}`,
		},
		{
			name:     "a variable within a scalar of the graph",
			document: `query ($a: Int, $b: Int) { echo(json: {a: $a, b: [$b, "c"], d: {}}) }`, variables: `{"b": 2}`,
			text:   `query($v1: JSON) { echo(json: $v1) }`,
			values: `{"v1":{"b":[2,"c"],"d":{}}}`,
		},
		{
			name:     "a value called as a variable of the client",
			document: `query ($v1: Int, $v3: Int) { echo(int: $v1) a: echo(int: 8) b: echo(int: 9) c: echo(int: $v3) }`, variables: `{"v1": 7, "v3": 6}`,
			text:   `query($v1: Int, $v2: Int, $v4: Int, $v3: Int) { echo(int: $v1) a: echo(int: $v2) b: echo(int: $v4) c: echo(int: $v3) }`,
			values: `{"v1":7,"v2":8,"v4":9,"v3":6}`,
		},
		{
			name:     "equal values of one type and of two",
			document: `{ echo(int: 1) a: echo(int: 1) b: echo(float: 1) c: echo(json: 1) d: echo(need: 1) }`,
			text:     `query($v1: Int, $v2: Float, $v3: JSON, $v4: Int!) { echo(int: $v1) a: echo(int: $v1) b: echo(float: $v2) c: echo(json: $v3) d: echo(need: $v4) }`,
			values:   `{"v1":1,"v2":1,"v3":1,"v4":1}`,
		},
		{
			name:     "equal objects in another order",
			document: `{ products(filter: {must: true, min: 1}) { id } a: products(filter: {min: 1, must: true}) { id } }`,
			text:     `query($v1: Filter) { products(filter: $v1) { id } a: products(filter: $v1) { id } }`,
			values:   `{"v1":{"must":true,"min":1}}`,
		},

		{
			name:     "fragments",
			document: `{ node(id: 1) { ...F ... on Node { id } ... { __typename } } } fragment F on Product { title ...G } fragment G on Node { id }`,
			text:     `query($v1: ID!) { node(id: $v1) { ... on Product { title id } id __typename } }`,
			values:   `{"v1":"1"}`,
		},
		{
			name:     "one thing twice",
			document: `query ($a: Int = 3) { product(id: 1) { id related { id } id related { name(upper: true) } ...F } products(first: $a) { id } ...G } fragment F on Product { related { id name(upper: true) } title } fragment G on Query { product(id: 1) { title } products(first: $a) { id } }`,
			text:     `query($v1: ID!, $v2: Boolean, $a: Int) { product(id: $v1) { id related { id name(upper: $v2) } title } products(first: $a) { id } }`,
			values:   `{"v1":"1","v2":true,"a":3}`,
		},
		{
			name:     "one thing twice with other directives of the graph",
			document: `{ echo @twice(n: 1) a: echo echo @twice(n: 1) echo @twice(n: 2) }`,
			text:     `query($v1: Int, $v2: Int) { echo @twice(n: $v1) a: echo echo @twice(n: $v2) }`,
			values:   `{"v1":1,"v2":2}`,
		},
		{
			name:     "more fields than are looked through one by one",
			document: `{ products { id name title price weight tags a: name b: name c: name d: name id name title price weight tags a: name b: name c: name d: name e: name } }`,
			text:     `{ products { id name title price weight tags a: name b: name c: name d: name e: name } }`,
			values:   `{}`,
		},
		{
			name:     "a fragment of nothing",
			document: `{ node(id: 1) { id ... on Product @skip(if: true) { name } ... on Order { name @include(if: false) } } }`,
			text:     `query($v1: ID!) { node(id: $v1) { id } }`,
			values:   `{"v1":"1"}`,
		},
		{
			name:     "skip and include",
			document: `query ($a: Boolean!, $b: Boolean = false) { echo @skip(if: $a) a: echo @include(if: $a) b: echo @skip(if: $b) @include(if: $a) c: echo @skip(if: true) @include(if: true) ... @include(if: $b) { d: echo } }`, variables: `{"a": true}`,
			text:   `query { a: echo b: echo }`,
			values: `{}`,
		},
		{
			name:     "a value in what is skipped",
			document: `query ($a: Boolean!, $b: Int!) { echo(int: 1) @skip(if: $a) a: echo(int: $b) @skip(if: $a) b: echo(int: 2) }`, variables: `{"a": true, "b": 3}`,
			text:   `query($v1: Int) { b: echo(int: $v1) }`,
			values: `{"v1":2}`,
		},
		{
			name:     "nothing left below a field",
			document: `query ($a: Boolean!) { product(id: 1) { id @skip(if: $a) } }`, variables: `{"a": true}`,
			text:   `query($v1: ID!) { product(id: $v1) { __internal_typename: __typename } }`,
			values: `{"v1":"1"}`,
		},
		{
			name:     "nothing left",
			document: `query ($a: Boolean!) { echo @skip(if: $a) }`, variables: `{"a": true}`,
			text:   `query { __internal_typename: __typename }`,
			values: `{}`,
		},
		{
			name:     "directives of the graph",
			document: `{ echo @twice(n: 1) @skip(if: false) @twice @upper(to: 3) }`,
			text:     `query($v1: Int, $v2: [Int]) { echo @twice(n: $v1) @twice @upper(to: $v2) }`,
			values:   `{"v1":1,"v2":[3]}`,
		},
		{
			name:     "a mutation",
			document: `mutation { rename(id: 1, name: "a") { name } }`,
			text:     `mutation($v1: ID!, $v2: String!) { rename(id: $v1, name: $v2) { name } }`,
			values:   `{"v1":"1","v2":"a"}`,
		},
		{
			name:     "a subscription",
			document: `subscription S { ... on Subscription { renamed { name } } }`,
			text:     `subscription { renamed { name } }`,
			values:   `{}`,
		},

		{
			name:     "another field under the name of a key",
			document: `{ product(id: 1) { id: title } products { id } }`,
			text:     `query($v1: ID!) { product(id: $v1) { id_1: title } products { id_1: id } }`,
			values:   `{"v1":"1"}`, renames: `id_1:id`,
		},
		{
			name:     "a name that is taken for another",
			document: `{ product(id: 1) { id: title id_1: name } }`,
			text:     `query($v1: ID!) { product(id: $v1) { id_2: title id_1: name } }`,
			values:   `{"v1":"1"}`, renames: `id_2:id`,
		},
		{
			name:     "a name of the planner's own",
			document: `{ __internal_typename: echo __typename product(id: 1) { __x: title } }`,
			text:     `query($v1: ID!) { internal_typename_1: echo __typename product(id: $v1) { x_1: title } }`,
			values:   `{"v1":"1"}`, renames: `internal_typename_1:__internal_typename x_1:__x`,
		},
		{
			name:     "a clash in what is skipped",
			document: `{ product(id: 1) { id: title @skip(if: true) name } }`,
			text:     `query($v1: ID!) { product(id: $v1) { name } }`,
			values:   `{"v1":"1"}`,
		},
		{
			name:     "a name longer than those that a plan has",
			document: `{ product(id: 1) { ` + long + `: title x` + long + `: name y` + long + `: weight } }`,
			text:     `query($v1: ID!) { product(id: $v1) { ` + long + `: title k_1: name k_2: weight } }`,
			values:   `{"v1":"1"}`, renames: `k_1:x` + long + ` k_2:y` + long,
		},
		{
			name:      "long names of variables",
			document:  `query ($` + long + `: Int, $x` + long + `: Int, $v1: Int, $y` + long + `: Int = 3) { echo(int: $x` + long + `) a: echo(int: $y` + long + `) b: echo(int: $v1) c: echo(int: $` + long + `) d: echo(int: $x` + long + `) }`,
			variables: `{"x` + long + `": 1234, "v1": 2, "` + long + `": 4}`,
			text:      `query($v2: Int, $v3: Int, $v1: Int, $` + long + `: Int) { echo(int: $v2) a: echo(int: $v3) b: echo(int: $v1) c: echo(int: $` + long + `) d: echo(int: $v2) }`,
			values:    `{"v2":1234,"v3":3,"v1":2,"` + long + `":4}`,
		},
		{
			name:     "a typename under another name",
			document: `{ pet { a: __typename __typename } }`,
			text:     `query { pet { a: __typename __typename } }`,
			values:   `{}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var given []byte
			if tc.variables != "" {
				given = []byte(tc.variables)
			}
			o := mustOperation(t, tc.document)
			p, err := s.Prepare(o, given, limits(), budget())
			if err != nil {
				t.Fatalf("Prepare(%s, %s) = %v, want none", tc.document, tc.variables, err)
			}
			if values := object(t, p); p.Text != canonical(t, tc.text) || values != tc.values {
				t.Errorf("Prepare(%s, %s) =\n%s\n%s\nwant\n%s\n%s", tc.document, tc.variables, p.Text, values, canonical(t, tc.text), tc.values)
			}
			var renames []string
			for _, r := range p.Renames {
				renames = append(renames, r.Key+":"+r.Client)
			}
			if got := strings.Join(renames, " "); got != tc.renames {
				t.Errorf("Prepare(%s).Renames = %q, want %q", tc.document, got, tc.renames)
			}
			if p.Type != o.Type() || p.Introspected != nil {
				t.Errorf("Prepare(%s) is a %s that reads %s of the schema, want a %s that reads nothing", tc.document, p.Type, answer(p), o.Type())
			}
			// What the planner gets is a valid operation by the same rules.
			if _, err := s.PrepareAny(mustOperation(t, strings.ReplaceAll(p.Text, placeholder, "left")), limits(), budget()); err != nil {
				t.Errorf("the prepared operation %s is refused: %v", p.Text, err)
			}
		})
	}
}

// canonical returns the text of an operation as Ruralz writes it, but for
// names that begin with underscores, which stay.
func canonical(t *testing.T, text string) string {
	t.Helper()
	d, err := syntax.ParseExecutable(text, 1000)
	if err != nil {
		t.Fatalf("ParseExecutable(%s): %v", text, err)
	}
	return string(syntax.AppendOperation(nil, &d.Operations[0], nil))
}

// TestPrepareAny checks that an operation without a request keeps every
// selection that a variable could take away, with none of the values.
func TestPrepareAny(t *testing.T) {
	s := rules(t)
	const document = `query ($a: Boolean!, $b: ID = 1) { echo(int: 1) @skip(if: $a) product(id: $b) { id @include(if: $a) name @skip(if: true) } __type(name: "Product") { name } }`
	p, err := s.PrepareAny(mustOperation(t, document), limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	if want := canonical(t, `query($v1: Int, $b: ID!) { echo(int: $v1) product(id: $b) { id } __type: __typename }`); p.Text != want {
		t.Errorf("PrepareAny(%s).Text = %s, want %s", document, p.Text, want)
	}
	if p.Variables != nil || len(p.Introspected) != 1 || p.Introspected[0].Key != "__type" || p.Introspected[0].Value != nil {
		t.Errorf("PrepareAny(%s) has the variables %q and the answer %s, want none for __type", document, p.Variables, answer(p))
	}
}

// TestValues holds which variables an operation has a value for: not one that
// the request leaves out, which is no null, and not one that only a directive
// has.
func TestValues(t *testing.T) {
	s := rules(t)
	const document = `query ($a: Int, $b: [Int!]!, $c: Boolean!, $d: Int, $e: Int) { echo(int: $a) b: strict(ints: $b) c: echo(json: [$a, "x"]) d: echo(int: $d) e: echo(int: 7) @skip(if: $c) f: echo(int: $e) }`
	p, err := s.Prepare(mustOperation(t, document), []byte(`{"a": 1000, "b": [1, 2, 3], "c": false, "e": null}`), limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := object(t, p), `{"a":1000,"b":[1,2,3],"v1":[1000,"x"],"v2":7,"e":null}`; got != want {
		t.Errorf("Prepare(%s) has the variables %s, want %s", document, got, want)
	}
	if text, ok := p.Variables["d"]; ok {
		t.Errorf("Prepare(%s) has the value %s for $d, want none", document, text)
	}
	if p, err = s.Prepare(mustOperation(t, `{ echo }`), nil, limits(), budget()); err != nil || p.Variables == nil || len(p.Variables) != 0 {
		t.Errorf("Prepare without variables = %q, %v, want none", p.Variables, err)
	}
}

// TestPlanKey checks which operations share a plan: those that differ in
// their name, their values and the way they are written, and no others.
func TestPlanKey(t *testing.T) {
	s := rules(t)
	key := func(document, variables string) [sha256.Size]byte {
		t.Helper()
		p, err := s.Prepare(mustOperation(t, document), []byte(variables), limits(), budget())
		if err != nil {
			t.Fatalf("Prepare(%s, %s): %v", document, variables, err)
		}
		return p.PlanKey()
	}
	const document = `query A($a: Int, $b: Boolean!) { product(id: "1", region: US) { title related @skip(if: $b) { id } } echo(int: $a) }`
	first := key(document, `{"a": 1, "b": false}`)
	for name, same := range map[string][sha256.Size]byte{
		"other values of the variables": key(document, `{"a": 2, "b": false}`),
		"no value of a variable":        key(document, `{"b": false}`),
		"other values in the text":      key(strings.NewReplacer(`"1"`, "2", "US", "EU").Replace(document), `{"b": false}`),
		"another name":                  key(strings.Replace(document, "query A", "query Other", 1), `{"b": false}`),
		"arguments in another order":    key(strings.Replace(document, `id: "1", region: US`, `region: US, id: "1"`, 1), `{"b": false}`),
		"a fragment": key(`query ($a: Int, $b: Boolean!) { product(id: 1, region: US) { ...F } echo(int: $a) } fragment F on Product { title related @skip(if: $b) { id } }`,
			`{"b": false}`),
		"a skip that is written": key(strings.Replace(document, "{ id }", "{ id name @skip(if: true) }", 1), `{"b": false}`),
	} {
		if same != first {
			t.Errorf("%s makes another plan", name)
		}
	}
	keys := map[string][sha256.Size]byte{"itself": first}
	for name, other := range map[string][sha256.Size]byte{
		"something skipped":            key(document, `{"b": true}`),
		"another field":                key(strings.Replace(document, "title", "name", 1), `{"b": false}`),
		"a name that a plan keeps":     key(`{ product(id: 1) { id: title } }`, `{}`),
		"the same under another name":  key(`{ product(id: 1) { id_1: title } }`, `{}`),
		"a root field for the schema":  key(`{ __typename: __schema { description } }`, `{}`),
		"the typename under that name": key(`{ __typename }`, `{}`),
		"a schema and a typename":      key(`{ a: __schema { description } b: __typename }`, `{}`),
		"a typename and a schema":      key(`{ a: __typename b: __schema { description } }`, `{}`),
	} {
		for of, k := range keys {
			if k == other {
				t.Errorf("%s has the plan of %s", name, of)
			}
		}
		keys[name] = other
	}
}

// TestPrepareLimits checks that Prepare and PrepareAny hold an operation to
// the limits, each at its edge, and refuse with the place of the operation.
func TestPrepareLimits(t *testing.T) {
	s := rules(t)
	const document = `{ products(first: 4) { id related { id } } __schema { description } }`
	o := mustOperation(t, document)
	open := limits()
	p, err := s.Prepare(o, nil, open, budget())
	if err != nil {
		t.Fatal(err)
	}
	// 1 for products, 4 for their ids, 4 for related, 40 for their ids, and
	// 1 for the schema.
	if p.Points != 50 {
		t.Errorf("Points = %d, want 50", p.Points)
	}
	exact := open
	exact.MaxDepth, exact.MaxAliases, exact.MaxComplexity = 3, 0, p.Points
	if _, err := s.Prepare(o, nil, exact, budget()); err != nil {
		t.Errorf("Prepare at each limit = %v, want none", err)
	}
	for name, change := range map[string]func(){
		"depth":         func() { exact.MaxDepth-- },
		"complexity":    func() { exact.MaxComplexity-- },
		"list size":     func() { exact.DefaultListSize++ },
		"introspection": func() { exact.Introspection = false },
	} {
		before := exact
		change()
		if _, err := s.Prepare(o, nil, exact, budget()); err == nil {
			t.Errorf("Prepare past the limit of the %s = nil, want an error", name)
		}
		if _, err := s.PrepareAny(o, exact, budget()); err == nil {
			t.Errorf("PrepareAny past the limit of the %s = nil, want an error", name)
		}
		exact = before
	}
	aliased := mustOperation(t, `{ a: echo }`)
	exact.MaxComplexity = 1
	if _, err := s.Prepare(aliased, nil, exact, budget()); err == nil {
		t.Error("Prepare past the limit of the aliases = nil, want an error")
	}
	exact.MaxAliases = 1
	if _, err := s.Prepare(aliased, nil, exact, budget()); err != nil {
		t.Errorf("Prepare at the limit of the aliases = %v, want none", err)
	}
}

// TestValid takes the steps of Prepare one by one: an operation is valid by itself,
// each Check prices it by the limits it is given, and the operation that the planner
// gets is that of Prepare, whatever became of the bytes of the variables.
func TestValid(t *testing.T) {
	s := rules(t)
	const document = `query ($n: Int, $id: ID!) { products(first: $n) { id related { id } } product(id: $id) { name } }`
	variables := []byte(`{"n": 4, "id": "p1", "other": [1]}`)
	want, err := s.Prepare(mustOperation(t, document), variables, limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	b := budget()
	v, err := s.Validate(mustOperation(t, document), variables, b)
	if err != nil {
		t.Fatal(err)
	}
	for i := range variables {
		variables[i] = 'x'
	}
	l := limits()
	for _, tc := range []struct{ size, points int }{{10, want.Points}, {1, want.Points - 4*9}, {20, want.Points + 4*10}, {10, want.Points}} {
		l.DefaultListSize, l.MaxComplexity = tc.size, tc.points
		if err := v.Check(l); err != nil {
			t.Errorf("Check of %d points with %d elements in a list = %v, want none", tc.points, tc.size, err)
		}
		l.MaxComplexity--
		var e *graphql.Error
		if err := v.Check(l); !errors.As(err, &e) || e.Limit != "maxComplexity" {
			t.Errorf("Check of %d points with %d elements in a list and one point less = %v, want a refusal", tc.points, tc.size, err)
		}
	}
	got, err := v.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != want.Text || got.Points != want.Points || object(t, got) != object(t, want) || got.PlanKey() != want.PlanKey() {
		t.Errorf("the steps give %s with %s for %d points, want %s with %s for %d", got.Text, object(t, got), got.Points, want.Text, object(t, want), want.Points)
	}
	whole := budget()
	if _, err := s.Prepare(mustOperation(t, document), []byte(`{"n": 4, "id": "p1"}`), limits(), whole); err != nil || b.Used() != whole.Used() {
		t.Errorf("the steps take %d bytes, and Prepare %d, %v", b.Used(), whole.Used(), err)
	}

	// What an operation multiplies is bounded although nobody has priced it.
	twice := doubling("{ products { ...F0 id } }", "Product", 20, "id @skip(if: true)")
	if v, err = s.Validate(mustOperation(t, twice), nil, graphql.NewBudget(1<<20, nil)); err != nil {
		t.Fatal(err)
	}
	_, err = v.Prepare()
	tooLarge(t, err)
	if _, err := s.Validate(mustOperation(t, `{ nothing }`), nil, budget()); err == nil {
		t.Error("Validate of a field that is not there = nil, want an error")
	}
	if _, err := s.Validate(mustOperation(t, document), []byte(`{"n": 4}`), budget()); err == nil {
		t.Error("Validate without a value that the operation requires = nil, want an error")
	}
}

// TestPrepareWork prepares operations that a careless reader would expand
// into more than the machine holds. Each is refused by its points or costs no
// more than its points allow.
func TestPrepareWork(t *testing.T) {
	s := rules(t)
	var doubling strings.Builder
	doubling.WriteString("{ products { ...F0 } }")
	const levels = 40
	for i := range levels {
		fmt.Fprintf(&doubling, " fragment F%d on Product { ...F%d ... on Product { ...F%d } }", i, i+1, i+1)
	}
	fmt.Fprintf(&doubling, " fragment F%d on Product { id }", levels)
	l := limits()
	l.MaxDepth = 100
	if _, err := s.PrepareAny(mustOperation(t, doubling.String()), l, budget()); err == nil {
		t.Error("PrepareAny of a trillion fields = nil, want an error")
	}
	var empty strings.Builder
	empty.WriteString("{ products { ...F0 id } }")
	for i := range levels {
		fmt.Fprintf(&empty, " fragment F%d on Product { ...F%d ... on Product { ...F%d } }", i, i+1, i+1)
	}
	fmt.Fprintf(&empty, " fragment F%d on Product { id @skip(if: true) }", levels)
	if _, err := s.PrepareAny(mustOperation(t, empty.String()), l, budget()); err == nil {
		t.Error("PrepareAny of a trillion skipped fields = nil, want an error")
	}
}
