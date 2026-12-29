// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// always returns the read of what names lead to in p that happens in every run, and
// maybe the one that depends on the request.
func always(p expr.Part, as expr.ReadAs, names ...string) expr.Read {
	return expr.Read{Part: p, Names: names, As: as, Always: true}
}

func maybe(p expr.Part, as expr.ReadAs, names ...string) expr.Read {
	return expr.Read{Part: p, Names: names, As: as}
}

// TestReads checks what a program is known to read of a request: the names that lead
// there, what the program does with it, and whether it reads it whatever the request has.
func TestReads(t *testing.T) {
	cases := []struct {
		name, src string
		want      []expr.Read
	}{
		{"nothing of the request", `consumer == null ? source.ip : consumer.name`, nil},
		{"what no name of the client chooses", `request.method + request.host + request.path`, nil},
		{"a parameter of the path", `request.pathParams.id`, []expr.Read{always(expr.PartPath, expr.AsResult, "id")}},
		{"the same as the client wrote it", `request.rawPathParams["id"]`, []expr.Read{always(expr.PartPath, expr.AsResult, "id")}},
		{"a parameter of the query", `request.query.first`, []expr.Read{always(expr.PartQuery, expr.AsResult, "first")}},
		{"a name that is no identifier", `request.query["page[size]"]`, []expr.Read{always(expr.PartQuery, expr.AsResult, "page[size]")}},
		{"a header field", `request.headers["X-Tenant"]`, []expr.Read{always(expr.PartHeaders, expr.AsResult, "X-Tenant")}},
		{"conversions", `{"a": int(request.query.a), "b": uint(request.query.b), "c": double(request.query.c), "d": bool(request.query.d), "e": string(request.query.e)}`, []expr.Read{
			always(expr.PartQuery, expr.AsInt, "a"), always(expr.PartQuery, expr.AsUint, "b"), always(expr.PartQuery, expr.AsDouble, "c"),
			always(expr.PartQuery, expr.AsBool, "d"), always(expr.PartQuery, expr.AsValue, "e"),
		}},
		{"a default by has", `has(request.query.first) ? int(request.query.first) : 10`, []expr.Read{
			maybe(expr.PartQuery, expr.AsInt, "first"), maybe(expr.PartQuery, expr.AsPresence, "first"),
		}},
		{"a default by in", `"first" in request.query ? int(request.query["first"]) : 10`, []expr.Read{
			maybe(expr.PartQuery, expr.AsInt, "first"), maybe(expr.PartQuery, expr.AsPresence, "first"),
		}},
		{"a header field that may be missing", `"x-tenant" in request.headers ? request.headers["x-tenant"] : "none"`, []expr.Read{
			maybe(expr.PartHeaders, expr.AsResult, "x-tenant"), maybe(expr.PartHeaders, expr.AsPresence, "x-tenant"),
		}},
		{"a condition", `request.query.kind == "new" ? 1 : 2`, []expr.Read{always(expr.PartQuery, expr.AsValue, "kind")}},
		{"either of two parameters", `request.query.a == "1" || request.query.b == "2"`, []expr.Read{
			maybe(expr.PartQuery, expr.AsValue, "a"), maybe(expr.PartQuery, expr.AsValue, "b"),
		}},
		{"one parameter either way", `request.query.a == "1" || request.query.a == "2" || request.query.a == "3"`, []expr.Read{
			always(expr.PartQuery, expr.AsValue, "a"),
		}},
		{"one parameter in both branches", `request.method == "GET" ? request.query.id : request.query.id + "!" + request.query.x`, []expr.Read{
			always(expr.PartQuery, expr.AsValue, "id"), always(expr.PartQuery, expr.AsResult, "id"), maybe(expr.PartQuery, expr.AsValue, "x"),
		}},
		{"what a branch needs that may not run", `request.method == "GET" || (request.query.a == "1" && request.query.a != "2")`, []expr.Read{
			maybe(expr.PartQuery, expr.AsValue, "a"),
		}},
		{"a member of the body", `request.body.order["note"]`, []expr.Read{always(expr.PartBody, expr.AsResult, "order", "note")}},
		{"an object of members", `{"sku": request.body.sku, "count": [request.body.count]}`, []expr.Read{
			always(expr.PartBody, expr.AsValue, "count"), always(expr.PartBody, expr.AsValue, "sku"),
		}},
		{"a member that may be missing", `has(request.body.note) ? request.body.note : null`, []expr.Read{
			maybe(expr.PartBody, expr.AsResult, "note"), maybe(expr.PartBody, expr.AsPresence, "note"),
		}},
		{"a member that may be missing in an object", `has(request.body.order.note) ? request.body.order.note : null`, []expr.Read{
			always(expr.PartBody, expr.AsObject, "order"),
			maybe(expr.PartBody, expr.AsResult, "order", "note"), maybe(expr.PartBody, expr.AsPresence, "order", "note"),
		}},
		{"a member that in looks for", `"note" in request.body ? request.body.note : null`, []expr.Read{
			always(expr.PartBody, expr.AsContainer),
			maybe(expr.PartBody, expr.AsResult, "note"), maybe(expr.PartBody, expr.AsMember, "note"),
		}},
		{"a member or an element", `"new" in request.body.tags`, []expr.Read{
			always(expr.PartBody, expr.AsContainer, "tags"), maybe(expr.PartBody, expr.AsMember, "tags", "new"),
		}},
		{"a member compared with null", `request.body.note == null`, []expr.Read{always(expr.PartBody, expr.AsValue, "note")}},
		{"every element of a member", `request.body.items.map(i, i.sku)`, []expr.Read{always(expr.PartBody, expr.AsValue, "items")}},
		{"one element of a member", `request.body.items[0].sku`, []expr.Read{always(expr.PartBody, expr.AsValue, "items")}},
		{"the body", `request.body`, []expr.Read{always(expr.PartBody, expr.AsResult)}},
		{"the body where there is one", `has(request.body) ? request.body : {}`, []expr.Read{
			maybe(expr.PartBody, expr.AsResult), maybe(expr.PartBody, expr.AsPresence),
		}},
		{"the body unless it is null", `request.body != null ? request.body.note : ""`, []expr.Read{
			maybe(expr.PartBody, expr.AsPresence), maybe(expr.PartBody, expr.AsResult, "note"),
		}},
		{"a name that the program computes", `request.query["a" + request.method] + request.query[request.query.by]`, []expr.Read{
			always(expr.PartQuery, expr.AsValue), always(expr.PartQuery, expr.AsValue, "by"),
		}},
		{"every parameter", `request.query.map(k, request.query[k])`, []expr.Read{always(expr.PartQuery, expr.AsValue)}},
		{"a computed name that in looks for", `request.method in request.headers`, []expr.Read{always(expr.PartHeaders, expr.AsValue)}},
		{"a parameter that in compares", `request.query.sort in ["asc", "desc"]`, []expr.Read{always(expr.PartQuery, expr.AsValue, "sort")}},
		{"in a loop that may have no turn", `request.body.items.map(i, i + int(request.query.n))`, []expr.Read{
			maybe(expr.PartQuery, expr.AsInt, "n"), always(expr.PartBody, expr.AsValue, "items"),
		}},
		{"a local named request", `[{"query": {"a": 1}}].map(request, request.query.a)`, nil},
		{"the request under another name", `[request].map(r, r.query.a)`, []expr.Read{
			always(expr.PartPath, expr.AsValue), always(expr.PartQuery, expr.AsValue), maybe(expr.PartQuery, expr.AsValue, "a"),
			always(expr.PartHeaders, expr.AsValue), always(expr.PartBody, expr.AsValue),
		}},
		{"dyn changes nothing", `dyn(dyn(request).query)["a"] == "1" && has(dyn(request).query.b) ? int(dyn(request.query.n)) : 0`, []expr.Read{
			maybe(expr.PartQuery, expr.AsValue, "a"), maybe(expr.PartQuery, expr.AsPresence, "b"), maybe(expr.PartQuery, expr.AsInt, "n"),
		}},
	}
	c := newCompiler(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refs, err := c.References(at(expr.PlaceOperationVariables), tc.src)
			if err != nil {
				t.Fatalf("References(%q) = %v", tc.src, err)
			}
			if !reflect.DeepEqual(refs.Reads, tc.want) {
				t.Errorf("Reads(%q) =\n%+v, want\n%+v", tc.src, refs.Reads, tc.want)
			}
		})
	}
}

// TestReadsAlways runs programs over requests that have all that they read, and then
// without each thing that they read always: every such run fails.
func TestReadsAlways(t *testing.T) {
	query := map[string]string{"a": "1", "b": "2", "n": "3"}
	header := http.Header{"X-Tenant": {"acme"}}
	body := func() map[string]any {
		return map[string]any{
			"note": "x", "tags": []any{"new"}, "items": []any{map[string]any{"sku": "s"}},
			"order": map[string]any{"id": json.Number("7"), "note": "y"},
		}
	}
	c := newCompiler(t)
	run := func(prg *Program, without *expr.Read) error {
		vars, values, fields, members := testVars(), url.Values{}, header.Clone(), body()
		for name, v := range query {
			values.Set(name, v)
		}
		switch r := without; {
		case r == nil:
		case r.Part == expr.PartQuery:
			values.Del(r.Names[0])
		case r.Part == expr.PartHeaders:
			fields.Del(r.Names[0])
		case len(r.Names) == 0:
			members = nil
		default:
			in, last := members, len(r.Names)-1
			for _, name := range r.Names[:last] {
				in, _ = in[name].(map[string]any)
			}
			delete(in, r.Names[last])
		}
		vars.Request.SetRawQuery(values.Encode())
		vars.Request.Header = fields
		vars.Request.Body = celtypes.FromNative(members)
		_, err := prg.EvalValue(vars)
		return err
	}
	for _, tc := range []struct {
		src string
		// always is how many of its reads happen in every run.
		always int
	}{
		{`request.query.a`, 1},
		{`int(request.query.n) + size(request.headers["x-tenant"])`, 2},
		{`request.query.a == "2" || request.query.a == "1"`, 1},
		{`request.query.a == "2" || request.query.b == "2"`, 0},
		{`request.method == "GET" ? request.query.a : request.query.a + "!"`, 2},
		{`has(request.query.gone) ? request.query.gone : request.query.b`, 0},
		{`{"id": request.body.order.id, "note": has(request.body.order.note) ? request.body.order.note : null}`, 2},
		{`"note" in request.body ? request.body.note : ""`, 1},
		{`"new" in request.body.tags`, 1},
		{`request.body.items.map(i, i.sku)`, 1},
		{`request.body.items[0].sku`, 1},
		{`request.body.note == null`, 1},
	} {
		prg := mustProgram(t, c, at(expr.PlaceOperationVariables), tc.src)
		if err := run(prg, nil); err != nil {
			t.Errorf("%q fails with all that it reads: %v", tc.src, err)
			continue
		}
		must := slices.DeleteFunc(slices.Clone(prg.Refs().Reads), func(r expr.Read) bool { return !r.Always })
		if len(must) != tc.always {
			t.Errorf("%q always reads %+v, want %d", tc.src, must, tc.always)
		}
		for _, r := range must {
			if run(prg, &r) == nil {
				t.Errorf("%q does not fail without %+v", tc.src, r)
			}
		}
	}
}
