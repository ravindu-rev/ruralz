// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// written returns a result of nothing, which the engine writes: the client
// calls the field k_1 of the plan theFirst.
func written(introspected map[string][]byte, event string) *held {
	of := &supergraph.Supergraph{Subgraphs: []supergraph.Subgraph{{Name: "a"}}}
	data := &resolve.Object{Fields: []*resolve.Field{{Name: []byte("theFirst"), Value: &resolve.Scalar{Path: []string{"k_1"}}}}}
	c := &Call{
		Plan:         &Plan{response: &resolve.GraphQLResponse{Data: data}, opening: &opening{from: &source{gives: []string{"k_1"}}}},
		planner:      &Planner{engine: &engine{of: of}},
		introspected: introspected,
	}
	h := &held{call: c, of: &running{Call: c}, memory: room()}
	if event != "" {
		h.event = []byte(event)
	}
	return h
}

// TestResult writes the pieces of the engine with what the client gets in
// their place, and takes as many bytes as the text of the result has.
func TestResult(t *testing.T) {
	const null = `{"message":"Cannot return null for non-nullable field 'Query.k_1'.","path":["k_1"]}`
	const its = `{"message":"` + messageNull + `","path":["theFirst"],"extensions":{"code":"RZ-RT-015"}}`
	long := strings.Repeat("l", 100_000)
	head := []string{"{", `"`, "data", `"`, ":"}
	with := []string{"{", `"`, "errors", `"`, ":", "[" + null + "]", ",", `"`, "data", `"`, ":"}
	for _, tc := range []struct {
		name   string
		event  string
		pieces []string
		want   string
	}{
		{"data", "", slices.Concat(head, []string{"{", `"`, "a", `"`, ":", `"k_1"`, "}", "}"}), `{"data":{"a":"k_1"}}`},
		{"no data", "", slices.Concat(head, []string{"null", "}"}), `{"data":null}`},
		{"errors", "", slices.Concat(with, []string{"null", "}"}), `{"errors":[` + its + `],"data":null}`},
		{
			"the errors of an event", `[{"message":"m"},{"message":"n"}]`, slices.Concat(head, []string{"null", "}"}),
			`{"errors":[{"message":"m","path":["theFirst"]},{"message":"n","path":["theFirst"]}],"data":null}`,
		},
		{
			"both", `[{"message":"m"}]`,
			slices.Concat(with[:5], []string{`[` + strings.Replace(null, "Cannot", "It can not", 1) + `]`}, with[6:], []string{"null", "}"}),
			`{"errors":[{"message":"m","path":["theFirst"]},{"message":"` + messageValue + `","path":["theFirst"],"extensions":{"code":"RZ-RT-015"}}],"data":null}`,
		},
		{
			"fields called as the members of a result", "",
			slices.Concat(head, []string{"{", `"`, "errors", `"`, ":", "[" + null + "]", ",", `"`, "data", `"`, ":", `"k_1"`, "}", "}"}),
			`{"data":{"errors":[` + null + `],"data":"k_1"}}`,
		},
		{
			"what is read of the schema", "",
			slices.Concat(head, []string{"{", `"`, "a", `"`, ":", `"`, schemaMark + "__schema", `"`, ",", `"`, "b", `"`, ":", `"`, schemaMark + "long", `"`, ",", `"`, "c", `"`, ":", `"`, "Query", `"`, "}", "}"}),
			`{"data":{"a":{"x":1},"b":"` + long + `","c":"Query"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := written(map[string][]byte{"__schema": []byte(`{"x":1}`), "long": []byte(`"` + long + `"`)}, tc.event)
			for _, p := range tc.pieces {
				if n, err := h.Write([]byte(p)); n != len(p) || err != nil {
					t.Fatalf("Write(%s) = %d, %v", p, n, err)
				}
			}
			got, err := h.end()
			if err != nil || string(got.Text) != tc.want {
				t.Fatalf("the pieces %q give %v, %v\nwant %s", tc.pieces, got, err, tc.want)
			}
			if used := h.memory.Used(); used != int64(len(tc.want)) {
				t.Errorf("a result of %d bytes takes %d", len(tc.want), used)
			}
		})
	}
}

// TestOddPieces fails for a result that the engine writes in another way, so
// that no client gets one with the names of the plan or without its errors.
func TestOddPieces(t *testing.T) {
	data := []string{",", `"`, "data", `"`, ":", "null", "}"}
	for _, tc := range []struct {
		name   string
		pieces []string
	}{
		{"nothing", nil},
		{"one piece", []string{`{"data":null}`}},
		{"another first member", []string{"{", `"`, "extensions", `"`, ":", "{", "}"}},
		{"another begin", []string{"{ ", `"`, "data", `"`, ":", "null", "}"}},
		{"a quote with its name", []string{"{", `"data"`, ":", "null", "}"}},
		{"errors in pieces", slices.Concat([]string{"{", `"`, "errors", `"`, ":", "[", "]"}, data)},
		{"errors that are none", slices.Concat([]string{"{", `"`, "errors", `"`, ":", "null"}, data)},
		{"errors that are no JSON", slices.Concat([]string{"{", `"`, "errors", `"`, ":", "[{]"}, data)},
		{"a value of the schema that is not there", []string{"{", `"`, "data", `"`, ":", "{", `"`, "a", `"`, ":", `"`, schemaMark + "a", `"`, "}", "}"}},
		{"a value of the schema without its quote", []string{"{", `"`, "data", `"`, ":", "{", `"`, "a", `"`, ":", schemaMark + "b", "}", "}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := written(map[string][]byte{"b": []byte("{}")}, "")
			for _, p := range tc.pieces {
				if _, err := h.Write([]byte(p)); err != nil {
					break
				}
			}
			got, err := h.end()
			var e *graphql.Error
			if !errors.As(err, &e) || e.Code != graphql.CodeResult || e.Message != messageMerge || got != nil {
				t.Errorf("the pieces %q give %v, %v, want %s", tc.pieces, got, explained(err), messageMerge)
			}
		})
	}
}

// budgets are those that a result can be made with, by their codes.
func budgets() map[string]func(int64, graphql.Memory) *graphql.Budget {
	return map[string]func(int64, graphql.Memory) *graphql.Budget{
		graphql.CodeResult: graphql.NewResultBudget, graphql.CodeChunk: graphql.NewEventBudget,
	}
}

// TestBounds makes results with as many bytes as one may have, and with one
// more: as a response and as an event, with data, with errors and with what is
// read of the schema. The larger ones end the operation with the code of what
// they are, and the client gets no part of them.
func TestBounds(t *testing.T) {
	// The subgraphs know a long name as k_1, so most of a result is no part of
	// the answers.
	long := strings.Repeat("long", 1000)
	for _, tc := range []struct{ name, document, a, b, want string }{
		{"data", `{ me { ` + long + `: name mail } }`, `{"data":{"me":{"__typename":"User","id":"1","k_1":"n"}}}`, mailAnswer, `{"data":{"me":{"` + long + `":"n","mail":"m"}}}`},
		{
			"errors", `{ ` + long + `: me { name mail } }`, `{"data":{"k_1":{"__typename":"User","id":"1","name":"n"}}}`, `{"errors":[{"message":"no mail","extensions":{"code":7}}]}`,
			`{"errors":[{"message":"no mail","path":["` + long + `"],"extensions":{"code":7}}],"data":{"` + long + `":{"name":"n","mail":null}}}`,
		},
		{"the schema", `{ me { name } ` + long + `: __type(name: "User") { name } }`, userAnswer, "", `{"data":{"me":{"name":"n"},"` + long + `":{"name":"User"}}}`},
		{"an event", `subscription { me { ` + long + `: name mail } }`, `{"data":{"me":{"__typename":"User","id":"1","k_1":"n"}}}`, mailAnswer, `{"data":{"me":{"` + long + `":"n","mail":"m"}}}`},
		{
			"an event with errors", `subscription { me { ` + long + `: name } }`, `{"errors":[{"message":"m"}],"data":{"me":{"k_1":null}}}`, "",
			`{"errors":[{"message":"m","path":["me"]}],"data":{"me":{"` + long + `":null}}}`,
		},
		{"an event without data", `subscription { ` + long + `: me { name } }`, `{"errors":[{"message":"m"}],"data":null}`, "", `{"errors":[{"message":"m","path":["` + long + `"]}],"data":null}`},
	} {
		c := mustCall(t, fixed(t, tc.a, tc.b, delivers(t, nil, tc.a)), tc.document, "")
		for code, budget := range budgets() {
			t.Run(tc.name+" with "+code, func(t *testing.T) {
				var got client
				m := &bank{most: 1 << 20}
				if err := serve(t.Context(), newResolver(t), c, budget(int64(len(tc.want)), m), got.takes); err != nil || !slices.Equal(got.texts, []string{tc.want}) {
					t.Errorf("with room for it the result is %q, %v, want %s", got.texts, explained(err), tc.want)
				}
				err := serve(t.Context(), newResolver(t), c, budget(int64(len(tc.want)-1), m), got.takes)
				var e *graphql.Error
				if !errors.As(err, &e) || e.Code != code || strings.Contains(e.Message, "subgraphs") || len(got.texts) != 1 {
					t.Errorf("with one byte less there are %d results, %v, want the error %s of a result", len(got.texts), explained(err), code)
				}
				if m.held != 0 {
					t.Errorf("%d bytes are held after it", m.held)
				}
			})
		}
	}
}
