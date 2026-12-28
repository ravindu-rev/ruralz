// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// kinds has a field for each way that the engine reads a value in, with and without null.
const kinds = `
type Query @join__type(graph: A) { all: All must: All! list: [All] strict: [All!]! }
type Subscription @join__type(graph: A) { all: All }
enum Kind @join__type(graph: A) { PLAIN @join__enumValue(graph: A) OTHER @join__enumValue(graph: A) HIDDEN @join__enumValue(graph: A) @inaccessible }
scalar Date @join__type(graph: A)
interface Node @join__type(graph: A) { id: ID }
union Any @join__type(graph: A) @join__unionMember(graph: A, member: "All") @join__unionMember(graph: A, member: "One") = All | One
type One implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID x: String! }
type All implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") {
  id: ID mustId: ID! text: String mustText: String! int: Int mustInt: Int! float: Float mustFloat: Float!
  yes: Boolean mustYes: Boolean! kind: Kind mustKind: Kind! date: Date mustDate: Date!
  texts: [String] mustTexts: [String!] strictTexts: [String!]! kinds: [Kind] mustKinds: [Kind!]
  all: All mustAll: All! list: [All] mustList: [All!] strictList: [All!]! lists: [[String]] mustLists: [[String!]!]
  node: Node mustNode: Node! nodes: [Node] any: Any anys: [Any!]
}`

// everything selects each of the fields of kinds, those with objects down to a few more.
const everything = `
fragment Leaves on All { id mustId text mustText int mustInt float mustFloat yes mustYes kind mustKind date mustDate texts mustTexts strictTexts kinds mustKinds lists mustLists }
fragment Some on Node { id ... on One { x } ... on All { mustText kind } }
fragment Every on All { ...Leaves all { ...Leaves } mustAll { mustInt } list { ...Leaves } mustList { mustYes } strictList { mustKind }
  node { ...Some } mustNode { ...Some } nodes { ...Some } any { ...Some } anys { ...Some __typename } }`

// whole is an answer that has a value for each of these fields, and leaves for those that
// are no objects.
func whole() string {
	const leaves = `"id":"1","mustId":2,"text":"t","mustText":"","int":1,"mustInt":2,"float":1.5,"mustFloat":2,"yes":true,"mustYes":false,` +
		`"kind":"PLAIN","mustKind":"OTHER","date":{"any":["value"]},"mustDate":"now","texts":["a",null],"mustTexts":["b"],"strictTexts":["c","d"],` +
		`"kinds":["PLAIN",null],"mustKinds":["OTHER"],"lists":[["e",null],null,[]],"mustLists":[["f"]]`
	one := `{"__typename":"One","id":"3","x":"x"}`
	all := `{"__typename":"All","id":"4","mustText":"m","kind":"PLAIN","mustInt":1,"mustYes":true,"mustKind":"PLAIN"}`
	leaf := `{"__typename":"All",` + leaves + `}`
	return `{"__typename":"All",` + leaves + `,"all":` + leaf + `,"mustAll":` + all + `,"list":[` + leaf + `,null],"mustList":[` + all + `],"strictList":[` + all + `],` +
		`"node":` + one + `,"mustNode":` + all + `,"nodes":[` + one + `,` + all + `,null],"any":` + one + `,"anys":[` + all + `,` + one + `]}`
}

// through returns the walk through the data in text of a result of c, and the data as it
// is after that.
func through(t testing.TB, c *Call, text []byte) (w *walk, data *astjson.Value) {
	t.Helper()
	data, err := astjson.ParseBytes(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	w = &walk{}
	w.object(c.response.Data, data)
	if len(w.path) != 0 || len(w.types) != 0 || w.inner {
		t.Errorf("the walk ends at %v, with %d objects around", w.path, len(w.types))
	}
	return w, data
}

// walked is the engine after it has gone through the data of a result.
type walked struct {
	engine *resolve.Resolvable
	// missing is how many errors it has written for no value, and wrong for one that is
	// wrong.
	missing, wrong int
	// data is that of the result.
	data []byte
}

// walks has the engine go through the data in text of a result of c.
func walks(t testing.TB, c *Call, text []byte) *walked {
	t.Helper()
	r := resolve.NewResolvable(nil, resolve.ResolvableOptions{})
	if err := r.Init(resolve.NewContext(t.Context()), text, c.response.Info.OperationType); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	var out bytes.Buffer
	if err := r.Resolve(t.Context(), c.response.Data, nil, &out); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	var made struct {
		Errors []struct{ Message string }
		Data   json.RawMessage
	}
	if err := json.Unmarshal(out.Bytes(), &made); err != nil {
		t.Fatalf("%s: %v", out.Bytes(), err)
	}
	w := &walked{engine: r, data: made.Data}
	for _, e := range made.Errors {
		if strings.HasPrefix(e.Message, engineNull) {
			w.missing++
		} else {
			w.wrong++
		}
	}
	return w
}

// sees checks that a walk through the data in text finds the errors that the engine writes.
func sees(t testing.TB, c *Call, text []byte) (errors int) {
	t.Helper()
	w, data := through(t, c, text)
	by := walks(t, c, data.MarshalTo(nil))
	if w.found.missing != by.missing || w.found.wrong != by.wrong {
		t.Errorf("the walk finds %d errors for no value and %d for a wrong one, and the engine has %d and %d for %s", w.found.missing, w.found.wrong, by.missing, by.wrong, text)
	}
	own, err := w.noted()
	if err != nil {
		t.Fatal(err)
	}
	if own == nil {
		return by.missing + by.wrong
	}
	var lists []struct {
		Message string
		Path    []any
	}
	if err := json.Unmarshal(own, &lists); err != nil || len(lists) == 0 || len(lists[0].Path) < 3 {
		t.Fatalf("the errors for lists are %s, %v", own, err)
	}
	return by.missing + by.wrong + len(lists)
}

// put returns the value v with another in the place of the value with the number *n among
// those in it, or without the member of an object with nothing for it. *n is negative
// after that.
func put(v any, n *int, other any) any {
	if *n--; *n < 0 {
		return other
	}
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for _, name := range slices.Sorted(maps.Keys(v)) {
			if *n < 0 {
				out[name] = v[name]
				continue
			}
			if to := put(v[name], n, other); to != (nothing{}) {
				out[name] = to
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if *n < 0 {
				out = append(out, item)
				continue
			}
			if to := put(item, n, other); to != (nothing{}) {
				out = append(out, to)
			}
		}
		return out
	default:
		return v
	}
}

// nothing is no value.
type nothing struct{}

// wrongs are values that some fields do not take, one of each type that JSON has.
func wrongs() []any {
	return []any{
		nothing{},
		nil, true, json.Number("7"), "x", "HIDDEN",
		[]any{},
		[]any{nil},
		[]any{"y"},
		[]any{map[string]any{}},
		map[string]any{},
		map[string]any{"__typename": "All"},
		map[string]any{"__typename": "None"},
		map[string]any{"__typename": json.Number("1")},
	}
}

// decoded returns the value of a JSON text, with the numbers as they are.
func decoded(t testing.TB, text []byte) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return v
}

// encoded is the other way of decoded.
func encoded(t testing.TB, v any) []byte {
	t.Helper()
	text, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// TestWalkFindsAll has each value of a result once in the place of every other, and none
// there. The walk finds as many errors as the engine writes.
func TestWalkFindsAll(t *testing.T) {
	p := mustPlanner(t, mustRead(t, compose(kinds, "a")), nil, nil)
	for _, tt := range []struct{ name, document, data string }{
		{"in an object", "query { all { ...Every } }" + everything, `{"all":` + whole() + `}`},
		{"in one that has to be", "query { must { ...Every } }" + everything, `{"must":` + whole() + `}`},
		{"in a list", "query { list { ...Every } }" + everything, `{"list":[` + whole() + `,` + whole() + `]}`},
		{"in a list without null", "query { strict { ...Every } all { id } }" + everything, `{"strict":[` + whole() + `],"all":{"id":"1"}}`},
		{"in an event", "subscription { all { ...Every } }" + everything, `{"all":` + whole() + `}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := mustCall(t, p, tt.document, "")
			if n := sees(t, c, []byte(tt.data)); n != 0 {
				t.Fatalf("there are %d errors in what is right", n)
			}
			// The first place is that of the data itself, which is always an object.
			data, places, all := decoded(t, []byte(tt.data)), 1, 0
			for ; ; places++ {
				left := places
				if put(data, &left, nil); left >= 0 {
					break
				}
				for _, other := range wrongs() {
					left := places
					all += sees(t, c, encoded(t, put(data, &left, other)))
				}
				if t.Failed() {
					return
				}
			}
			if places < 100 || all < 500 {
				t.Errorf("there are %d errors in %d places", all, places)
			}
		})
	}
}

// seen keeps the data that the engine gives a lookout.
type seen struct {
	resolve.VariableRenderer
	text []byte
}

func (s *seen) RenderVariable(ctx context.Context, data *astjson.Value, out io.Writer) error {
	s.text = data.MarshalTo(nil)
	return s.VariableRenderer.RenderVariable(ctx, data, out)
}

// dataOf returns the data that the engine has for the result of c.
func dataOf(t testing.TB, r *Resolver, c *Call) []byte {
	t.Helper()
	n := c.response.Fetches
	if n.Kind == resolve.FetchTreeNodeKindSequence {
		n = n.ChildNodes[len(n.ChildNodes)-1]
	}
	by := &n.Item.Fetch.(*resolve.EntityFetch).Input.Item.Segments[0]
	s := &seen{VariableRenderer: by.Renderer}
	by.Renderer = s
	defer func() { by.Renderer = s.VariableRenderer }()
	if _, err := resolved(t, r, c); err != nil {
		t.Fatal(explained(err))
	}
	return s.text
}

// TestWalkGeneratedResults has some wrong values at a time in the results of generated
// operations on generated supergraphs.
func TestWalkGeneratedResults(t *testing.T) {
	r, random := newResolver(t), rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The seed is fixed, so that each run has the same values.
	_, values := variables()
	others, all, with := wrongs(), 0, 0
	generated(t, 60, false, func(_ *world, p *Planner, document string) {
		c, err := p.Plan(t.Context(), mustOperation(t, document), []byte(values), wide(), memory())
		if err != nil {
			return
		}
		text := dataOf(t, r, c)
		if n := sees(t, c, text); n != 0 {
			t.Errorf("there are %d errors in the result of %s", n, document)
		}
		for range 20 {
			data := decoded(t, text)
			for range 1 + random.IntN(4) {
				left := 1 << 20
				if put(data, &left, nil); left == 1<<20-1 {
					// There is nothing in it any more.
					break
				}
				at := 1 + random.IntN(1<<20-left-1)
				data = put(data, &at, others[random.IntN(len(others))])
			}
			if all++; sees(t, c, encoded(t, data)) > 0 {
				with++
			}
		}
	})
	if with < all/3 {
		t.Errorf("only %d of %d results have an error", with, all)
	}
}

// table has lists in lists, by where null can stand.
const table = `
type Query @join__type(graph: A) { table: Table }
type Subscription @join__type(graph: A) { table: Table }
type Table @join__type(graph: A) {
  rows: [[Int!]] strict: [[Int!]!] deep: [[[Int!]]] deeper: [[[Int!]!]] cells: [[Cell!]] loose: [[Cell]] some: [[Int]] must: [[Int!]]!
}
type Cell @join__type(graph: A) { text: String! }`

// TestListsInLists has null in the place of a list with an item that cannot be, also
// where that list is itself the item of one, with the error for the item.
func TestListsInLists(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(table, "a")))
	null := func(path string) string {
		return `{"message":"` + messageNull + `","path":["table",` + path + `],"extensions":{"code":"RZ-RT-015"}}`
	}
	value := func(path string) string { return strings.Replace(null(path), messageNull, messageValue, 1) }
	for _, tc := range []struct{ name, fields, data, errors, want string }{
		{"no null", `rows`, `"rows":[[1,2],null,[]]`, ``, `"rows":[[1,2],null,[]]`},
		{"null for an item", `rows`, `"rows":[[1],[2,null,null],[3]]`, null(`"rows",1,1`), `"rows":[[1],null,[3]]`},
		{"another value", `rows`, `"rows":[["x"],[2]]`, value(`"rows",0,0`), `"rows":[null,[2]]`},
		{"more than one list", `rows`, `"rows":[[null],[2],["x"]]`, null(`"rows",0,0`) + `,` + value(`"rows",2,0`), `"rows":[null,[2],null]`},
		{"by the names of the client", `r: rows`, `"r":[[null]]`, null(`"r",0,0`), `"r":[null]`},
		{"where there has to be a list", `strict`, `"strict":[[1],[null]]`, null(`"strict",1,0`), `"strict":null`},
		{"three lists", `deep`, `"deep":[[[1],[null]],[[2]]]`, null(`"deep",0,1,0`), `"deep":[[[1],null],[[2]]]`},
		{"three lists, one of which there has to be", `deeper`, `"deeper":[[[1],[null]],[[2]]]`, null(`"deeper",0,1,0`), `"deeper":[null,[[2]]]`},
		{"no list", `deeper`, `"deeper":[[1],[[2]]]`, value(`"deeper",0,0`), `"deeper":[null,[[2]]]`},
		{"objects", `cells { text }`, `"cells":[[{"text":"t"}],[{"text":"u"},{"text":null}]]`, null(`"cells",1,1,"text"`), `"cells":[[{"text":"t"}],null]`},
		{"objects that can be null", `loose { text }`, `"loose":[[{"text":null},{"text":"t"}]]`, null(`"loose",0,0,"text"`), `"loose":[[null,{"text":"t"}]]`},
		{"a value for no number", `some`, `"some":[[null,1],["x"]]`, value(`"some",1,0`), `"some":[[null,1],null]`},
		{"with an error of the engine", `rows strict`, `"rows":[[null]],"strict":[[null]]`, null(`"strict",0,0`) + `,` + null(`"rows",0,0`), `"rows":[null],"strict":null`},
		{"in a list that there has to be", `must`, `"must":[[null],[1]]`, null(`"must",0,0`), `"must":[null,[1]]`},
	} {
		for _, kind := range []string{"", "subscription "} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				got, causes := (&shop{a: `{"data":{"table":{` + tc.data + `}}}`}).run(t, graph, kind+`{ table { `+tc.fields+` } }`)
				want := `{"data":{"table":{` + tc.want + `}}}`
				if tc.errors != "" {
					want = `{"errors":[` + tc.errors + `],` + want[1:]
				}
				if got != want {
					t.Errorf("the client has %s\nwant %s", got, want)
				}
				if (len(causes) > 0) != (tc.errors != "") {
					t.Errorf("the log gets %v", causes)
				}
			})
		}
	}
	t.Run("in an event with errors", func(t *testing.T) {
		got, _ := (&shop{a: `{"errors":[{"message":"m","path":["table","some"]}],"data":{"table":{"rows":[[null]],"some":null}}}`}).run(t, graph, `subscription { table { rows some } }`)
		// The error of the event may be why there is no item.
		if want := `{"errors":[{"message":"m","path":["table","some"]}],"data":{"table":{"rows":[null],"some":null}}}`; got != want {
			t.Errorf("the client has %s\nwant %s", got, want)
		}
	})
}

// TestWalkTakes: a walk counts at least the memory that the engine has in use for the
// errors, and not many times as much.
func TestWalkTakes(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector gives each small allocation a block of its own")
	}
	p, some := mustPlanner(t, mustRead(t, compose(people, "a", "b")), nil, nil), 0
	for _, tt := range weighty(2000, strings.Repeat("x", 1<<20)) {
		var answer struct{ Data json.RawMessage }
		if err := json.Unmarshal([]byte(tt.a), &answer); tt.b != "" || err != nil {
			// The data is that of both answers.
			continue
		}
		c := mustCall(t, p, tt.document, "")
		w, data := through(t, c, answer.Data)
		if w.found.missing+w.found.wrong == 0 {
			continue
		}
		some++
		t.Run(tt.name, func(t *testing.T) {
			// The engine has the data too, less of it once errors have made parts of it null.
			text, takes := data.MarshalTo(nil), w.found.takes()
			result := walks(t, c, text).data
			parsed := func(text []byte) int64 {
				return allocs.Held(func() any {
					v, err := astjson.ParseBytes(text)
					if err != nil {
						t.Fatal(err)
					}
					return v
				})
			}
			all, left := parsed(text), parsed(result)
			held := allocs.Held(func() any { return walks(t, c, text).engine })
			runtime.KeepAlive(c)
			t.Logf("%d errors take %d bytes at most, and the walk counts %d", w.found.missing+w.found.wrong, held-left, takes)
			if takes < held-all || takes > 4*(held-left) {
				t.Errorf("the walk counts %d bytes for errors that take %d to %d", takes, held-all, held-left)
			}
		})
	}
	if some < 10 {
		t.Errorf("only %d of the documents have errors", some)
	}
}
