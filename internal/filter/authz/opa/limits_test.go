// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/open-policy-agent/opa/v1/topdown"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// decide returns what a Policy with the module answers to a request with the body.
func decide(t *testing.T, module, body string) filter.Result {
	t.Helper()
	f := build(t, Factory{}, env(t, "package ruralz\n"+module, nil, bodyOnly, &decisions{}))
	return f.Handle(t.Context(), phase.OnRequestBody, exchange(withBody(t, body), nil))
}

// refused reports whether a result is one of an evaluation that a built-in ended with err.
func refused(res filter.Result, err error) bool {
	ee, ok := errors.AsType[*evalError](res.Err)
	return res.Outcome == filter.CannotDecide && res.Code == "RZ-AUTH-015" && ok && ee.ErrorType() == errTypeInput && errors.Is(ee, err)
}

// numbered returns the JSON array of what one returns for the numbers up to n.
func numbered(n int, one func(i int) string) string {
	all := make([]string, n)
	for i := range all {
		all[i] = one(i)
	}
	return "[" + strings.Join(all, ",") + "]"
}

// TestBuiltinsHaveALimit sends values of many lengths to rules whose built-ins go through
// all of them. A long one cannot decide, 403 RZ-AUTH-015, whatever the built-in does with it.
func TestBuiltinsHaveALimit(t *testing.T) {
	numbers := func(n int) string { return numbered(n, func(i int) string { return fmt.Sprint(i * 7919 % n) }) }
	texts := func(n int) string { return numbered(n, func(i int) string { return fmt.Sprintf(`"name %d"`, i) }) }
	object := func(n int) string {
		return `{` + strings.Trim(numbered(n, func(i int) string { return fmt.Sprintf(`"name %d":%d`, i, i) }), "[]") + `}`
	}
	words := func(n int) string { return `"` + strings.Repeat("word ", n) + `"` }
	same := func(part string) func(n int) string {
		return func(n int) string { return list(n, part) }
	}
	const key = `{"kty":"EC","crv":"P-256","x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4","y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM"}`
	for name, tt := range map[string]struct {
		rule       string
		body       func(n int) string
		fits, over int
	}{
		"sort":                      {"sort(body)[0] == 0", numbers, 5000, 50_000},
		"max":                       {"max(body) > 0", numbers, 50_000, 500_000},
		"min":                       {"min(body) == 0", numbers, 50_000, 500_000},
		"sum":                       {"sum(body) > 0", numbers, 50_000, 500_000},
		"product":                   {"product(body) == 1", same("1"), 5000, 50_000},
		"in":                        {"not 0.5 in body", numbers, 50_000, 500_000},
		"different":                 {"not body.a != body.b", func(n int) string { return `{"a":` + texts(n) + `,"b":` + texts(n) + `}` }, 20_000, 300_000},
		"object.union":              {`object.union(body, {"a": 1}).a == 1`, object, 5000, 50_000},
		"object.remove":             {`object.remove(body, ["a"]) == body`, object, 2000, 50_000},
		"object.filter":             {`object.filter(body, ["name 1"]) != {}`, object, 5000, 100_000},
		"object.keys":               {"count(object.keys(body)) > 0", object, 5000, 50_000},
		"json.filter":               {`json.filter({"a": body}, [sprintf("a/%d", [i]) | some i, _ in body]) != {}`, numbers, 200, 50_000},
		"json.remove":               {`json.remove({"a": body}, ["a/0"]) != {}`, numbers, 5000, 500_000},
		"json.patch":                {`json.patch({}, [{"op": "add", "path": sprintf("/%d", [x]), "value": 1} | some x in body]) != {}`, numbers, 200, 5000},
		"array.concat":              {"count(array.concat(body, body)) > 0", numbers, 20_000, 500_000},
		"union":                     {"count(union({{x | some x in body}, {0}})) > 0", numbers, 2000, 50_000},
		"json.marshal":              {`json.marshal(body) != ""`, texts, 5000, 100_000},
		"json.unmarshal":            {"json.unmarshal(json.marshal(body)) == body", numbers, 2000, 50_000},
		"yaml.unmarshal":            {"yaml.unmarshal(json.marshal(body)) == body", numbers, 1000, 50_000},
		"split":                     {`count(split(body, " ")) > 1`, words, 20_000, 500_000},
		"concat":                    {`concat(",", body) != ""`, texts, 20_000, 500_000},
		"replace":                   {`replace(body, "word", "a") != ""`, words, 20_000, 500_000},
		"sprintf":                   {`sprintf("%v", [body]) != ""`, texts, 5000, 100_000},
		"upper":                     {`upper(body) != ""`, words, 50_000, 1_000_000},
		"regex.match":               {"regex.match(`(a|[b-z]+ )*\\d`, body) == false", words, 2000, 100_000},
		"regex.find_n":              {`count(regex.find_n("[a-z]+", body, -1)) > 1`, words, 2000, 100_000},
		"regex.replace":             {`regex.replace(body, "[a-z]+", "a") != ""`, words, 2000, 100_000},
		"regex.split":               {`count(regex.split(" +", body)) > 1`, words, 2000, 100_000},
		"regex of the request":      {`regex.match(concat("", body), "a") == false`, same(`"[a-z]{100}"`), 20, 5000},
		"regex of many letters":     {`regex.match(sprintf("^%s$", [body]), "a") == false`, func(n int) string { return `"` + letters(n, "", "*") + `"` }, 450, 20_000},
		"regex of many groups":      {`regex.match(concat("", body), "a") == false`, same(`"(b)"`), 50, 1000},
		"glob.match":                {`glob.match("*a*", [], body) == false`, words, 5000, 200_000},
		"graph.reachable":           {`count(graph.reachable({x: [x + 1] | some x in body}, {0})) > 1`, numbers, 1000, 50_000},
		"walk":                      {"count([x | walk(body, [_, x])]) > 1", numbers, 5000, 500_000},
		"numbers.range":             {"count(numbers.range(1, count(body))) > 1", numbers, 5000, 100_000},
		"net.cidr_merge":            {`count(net.cidr_merge([sprintf("10.%d.%d.0/24", [x / 256, x % 256]) | some x in body])) > 0`, func(n int) string { return numbered(n, func(i int) string { return fmt.Sprint(256 * (i % 256)) }) }, 200, 20_000},
		"io.jwt.decode":             {`count(io.jwt.decode(sprintf("eyJhbGciOiJub25lIn0.%s.", [base64url.encode_no_pad(json.marshal({"a": body}))]))) == 3`, numbers, 1000, 50_000},
		"io.jwt.verify_es256":       {`not io.jwt.verify_es256("eyJhbGciOiJFUzI1NiJ9.e30.c2ln", json.marshal({"keys": body}))`, same(key), 20, 500},
		"graphql.is_valid":          {`graphql.is_valid(sprintf("{%s}", [body]), "type Query {word: Int}")`, words, 50, 20_000},
		"rego.parse_module":         {`rego.parse_module("a", sprintf("package a\np := %v", [body])) != {}`, numbers, 50, 5000},
		"strings.render_template":   {`strings.render_template("{{range .a}}{{.}},{{end}}", {"a": body}) != ""`, numbers, 1000, 100_000},
		"crypto.sha256":             {`crypto.sha256(body) != ""`, words, 50_000, 1_000_000},
		"many calls":                {`every x in body { count(split(x, "")) == 1000 }`, same(`"` + strings.Repeat("a", 1000) + `"`), 10, 1000},
		"a call within a condition": {`count([x | some x in body; indexof(x, "b") == -1]) > 1`, same(`"` + strings.Repeat("a", 1000) + `"`), 100, 10_000},
	} {
		t.Run(name, func(t *testing.T) {
			module := "allow if {\n\tbody := input.request.body\n\t" + tt.rule + "\n}"
			if res := decide(t, module, tt.body(tt.fits)); res.Outcome != filter.Continue {
				t.Errorf("%d: %+v, want an allow", tt.fits, res)
			}
			if res := decide(t, module, tt.body(tt.over)); !refused(res, errSteps) {
				t.Errorf("%d: %+v, want errSteps", tt.over, res)
			}
		})
	}
}

// TestDocumentedSizesDecide checks the sizes that docs/architecture/08-security-and-identity.md
// "Work of the Rego built-ins" names: a rule decides over a value as long as that.
func TestDocumentedSizesDecide(t *testing.T) {
	number := func(i int) string { return fmt.Sprint(i * 7919 % 100_003) }
	text := func(i int) string { return fmt.Sprintf(`"name %d"`, i*7919%100_003) }
	line := func(i int) string {
		return fmt.Sprintf(`{"sku":"a-%d","quantity":%d,"price":%d.95}`, i*7919%100_003, i%9, i%100)
	}
	object := func(n int) string {
		return "{" + strings.Trim(numbered(n, func(i int) string { return fmt.Sprintf(`"name %d":%d`, i, i) }), "[]") + "}"
	}
	quoted := func(text string) string {
		raw, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	words := func(n int) string { return quoted(strings.Repeat("lorem ", n/6)) }
	lines := func(n int) string {
		all := line(0)
		for i := 1; len(all) < n; i++ {
			all += "," + line(i)
		}
		return "[" + all + "]"
	}
	for name, tt := range map[string]struct{ rule, body string }{
		"count":                         {"count(body) > 1", words(2 << 20)},
		"contains":                      {`not contains(body, "ipsum")`, words(2 << 20)},
		"upper":                         {`upper(body) != ""`, words(2 << 20)},
		"sprintf":                       {`sprintf("%s", [body]) != ""`, words(2 << 20)},
		"crypto.sha256":                 {`crypto.sha256(body) != ""`, words(2 << 20)},
		"base64.decode":                 {`base64.decode(body) != ""`, `"` + strings.Repeat("QUFB", 1<<19) + `"`},
		"split":                         {`count(split(body, " ")) > 1`, words(680 << 10)},
		"replace":                       {`replace(body, "lorem", "ipsum") != ""`, words(680 << 10)},
		"regex.match":                   {`regex.match("^[a-z]+$", body)`, `"` + strings.Repeat("a", 250<<10) + `"`},
		"regex.match of a card":         {"not regex.match(`\\b\\d{4}[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b`, body)", words(40 << 10)},
		"glob.match":                    {`glob.match("/v1/**", ["/"], body)`, `"/v1/` + strings.Repeat("a", 250<<10) + `"`},
		"regex.find_n":                  {`count(regex.find_n("[a-z]+", body, -1)) > 1`, words(50 << 10)},
		"regex.replace":                 {`regex.replace(body, "[a-z]+", "a") != ""`, words(50 << 10)},
		"regex.split":                   {`count(regex.split(" +", body)) > 1`, words(50 << 10)},
		"json.marshal":                  {`json.marshal(body) != ""`, lines(100 << 10)},
		"json.unmarshal":                {`count(json.unmarshal(body)) > 1`, quoted(lines(100 << 10))},
		"yaml.unmarshal":                {`count(yaml.unmarshal(body)) > 1`, quoted(strings.Repeat("- sku: a\n  qty: 1\n", 12<<10/18))},
		"io.jwt.decode":                 {`count(io.jwt.decode(body)[1].lines) > 1`, quoted("eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(`{"lines":`+lines(17<<10)+`}`)) + ".")},
		"sum":                           {"sum(body) > 1", numbered(120_000, number)},
		"max":                           {"max(body) > 1", numbered(120_000, number)},
		"min":                           {"min(body) == 0", numbered(120_000, number)},
		"in":                            {"not 0.5 in body", numbered(120_000, number)},
		"array.concat":                  {"count(array.concat(body, [1])) > 1", numbered(120_000, number)},
		"sum of numbers with fractions": {"sum(body) > 1", numbered(18_000, func(i int) string { return fmt.Sprintf("%d.95", i) })},
		"sort of numbers":               {"sort(body)[0] == 0", numbered(11_000, number)},
		"sort of texts":                 {`sort(body)[0] == "name 0"`, numbered(11_000, text)},
		"sort of objects":               {"count(sort(body)) == 1500", numbered(1500, line)},
		"object.keys":                   {"count(object.keys(body)) == 12000", object(12_000)},
		"object.remove":                 {`count(object.remove(body, ["name 1"])) == 11999`, object(12_000)},
		"object.union":                  {`count(object.union(body, {"a": 1})) == 12001`, object(12_000)},
		"union":                         {"count(union({{x | some x in body}, {0.5}})) == 12001", numbered(12_000, number)},
		"json.patch":                    {`count(json.patch({}, body)) == 900`, numbered(900, func(i int) string { return fmt.Sprintf(`{"op":"add","path":"/a%d","value":1}`, i) })},
		"graphql.is_valid":              {`graphql.is_valid(body, "type Query { user(id: Int): String }")`, `"{` + strings.Trim(strings.ReplaceAll(numbered(500, func(i int) string { return fmt.Sprintf("u%d: user(id: %d)", i, i) }), ",", " "), "[]") + `}"`},
	} {
		t.Run(name, func(t *testing.T) {
			if res := decide(t, "allow if {\n\tbody := input.request.body\n\t"+tt.rule+"\n}", tt.body); res.Outcome != filter.Continue {
				t.Errorf("%+v, want an allow", res)
			}
		})
	}
}

// TestDataCounts checks that a built-in counts what it does with the values of data as well,
// and that a reference finds a member of a large object there without any step.
func TestDataCounts(t *testing.T) {
	const n = 200_000
	names, admins := make([]any, n), make(map[string]any, n+1)
	for i := range names {
		name := fmt.Sprintf("name %d", i)
		names[i], admins[name] = name, true
	}
	admins["u1"] = true
	data := map[string]any{"names": names, "admins": admins}
	handle := func(rule string) filter.Result {
		f := build(t, Factory{}, env(t, "package ruralz\nallow if "+rule, data, headersOnly, nil))
		return f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil))
	}
	if res := handle("data.admins[input.auth.claims.sub]"); res.Outcome != filter.Continue {
		t.Errorf("a reference: %+v, want an allow", res)
	}
	if res := handle("input.auth.claims.sub in data.names"); !refused(res, errSteps) {
		t.Errorf("a search: %+v, want errSteps", res)
	}
}

// TestNumbersOfBuiltinsHaveALimit checks that a number that a built-in makes, or reads out
// of a text, may have as many digits as one of the request.
func TestNumbersOfBuiltinsHaveALimit(t *testing.T) {
	for name, tt := range map[string]struct{ rule, fits, over string }{
		"product":        {"product(body) > 1", list(2000, "9"), list(4600, "9")},
		"mul":            {"body[0] * body[1] > 1", `[1e2000,1e2000]`, `[1e2200,1e2200]`},
		"bits.lsh":       {"bits.lsh(1, body) > 1", "14000", "14500"},
		"to_number":      {"to_number(body) > 0", `"0.` + strings.Repeat("7", 4200) + `"`, `"0.` + strings.Repeat("7", 4400) + `"`},
		"json.unmarshal": {"json.unmarshal(body)[0] > 1", `"[1e4200]"`, `"[1e4400]"`},
		"units.parse":    {"units.parse(body) > 1", `"1` + strings.Repeat("0", 4200) + `"`, `"1` + strings.Repeat("0", 4298) + `K"`},
	} {
		t.Run(name, func(t *testing.T) {
			module := "allow if {\n\tbody := input.request.body\n\t" + tt.rule + "\n}"
			if res := decide(t, module, tt.fits); res.Outcome != filter.Continue {
				t.Errorf("fits: %+v, want an allow", res)
			}
			if res := decide(t, module, tt.over); !refused(res, errDigits) {
				t.Errorf("over: %+v, want errDigits", res)
			}
		})
	}
}

// TestResultsAreBounded checks that a built-in whose result is much longer than what it is
// made of ends the evaluation before it makes that.
func TestResultsAreBounded(t *testing.T) {
	measureHeap(t)
	long := strings.Repeat("a", 100_000)
	for name, tt := range map[string]struct{ rule, body string }{
		"replace":                   {`replace(body.a, "a", body.b) != ""`, `{"a":"` + long[:2000] + `","b":"` + long + `"}`},
		"strings.replace_n":         {`strings.replace_n({"a": body.b}, body.a) != ""`, `{"a":"` + long[:2000] + `","b":"` + long + `"}`},
		"concat":                    {`concat(body.b, split(body.a, "")) != ""`, `{"a":"` + long[:2000] + `","b":"` + long + `"}`},
		"sprintf":                   {`sprintf(body.a, [body.b]) != ""`, `{"a":"` + strings.Repeat("%[1]s", 2000) + `","b":"` + long + `"}`},
		"regex.replace":             {`regex.replace(body.a, "a+", body.b) != ""`, `{"a":"` + long + `","b":"` + strings.Repeat("$0", 2000) + `"}`},
		"json.marshal_with_options": {`json.marshal_with_options(body.a, {"prefix": body.b}) != ""`, `{"a":` + list(2000, "1") + `,"b":"` + long + `"}`},
		"numbers.range":             {"count(numbers.range(1, body.a)) > 1", `{"a":10000000}`},
		"net.cidr_expand":           {"count(net.cidr_expand(body.a)) > 1", `{"a":"10.0.0.0/8"}`},
		"yaml.unmarshal":            {"yaml.unmarshal(body.a) != {}", `{"a":"a: &a [` + strings.Repeat("1, ", 1000) + `1]\nb: [` + strings.Repeat("*a, ", 1000) + `*a]"}`},
		"strings.render_template":   {`strings.render_template(body.a, {"b": body.b}) != ""`, `{"a":"` + strings.Repeat("{{.b}}", 2000) + `","b":"` + long + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			v := withBody(t, tt.body)
			f := build(t, Factory{}, env(t, "package ruralz\nallow if {\n\tbody := input.request.body\n\t"+tt.rule+"\n}", nil, bodyOnly, nil))
			var res filter.Result
			took := allocs.Bytes(func() { res = f.Handle(t.Context(), phase.OnRequestBody, exchange(v, nil)) })
			if !refused(res, errSteps) || took > 32<<20 {
				t.Errorf("%+v after %d bytes, want errSteps before it makes the result", res, took)
			}
		})
	}
}

// TestOrdinaryRulesDecide runs rules as people write them over a request of an ordinary
// size, which is far from the limits.
func TestOrdinaryRulesDecide(t *testing.T) {
	body := `{"query":"{ user(id: 1) { name orders { total } } }","note":"` + strings.Repeat("a line of words, ", 1000) + `","lines":` +
		numbered(500, func(i int) string {
			return fmt.Sprintf(`{"sku":"ab-%d","quantity":%d,"price":%d.95,"tags":["a","b"]}`, i, i%9+1, i)
		}) + `}`
	for name, rule := range map[string]string{ //nolint:gosec // G101: rules of the test, no credentials.
		"a total":              "sum([x | some l in input.request.body.lines; x := l.quantity * l.price]) < 1000000",
		"each sku":             "every l in input.request.body.lines { regex.match(`^[a-z]{2}-\\d+$`, l.sku) }",
		"different skus":       "count({l.sku | some l in input.request.body.lines}) == count(input.request.body.lines)",
		"the largest quantity": "max([l.quantity | some l in input.request.body.lines]) <= 9",
		"sorted prices":        "sort([l.price | some l in input.request.body.lines])[0] == 0.95",
		"without the lines":    `count(object.keys(object.remove(input.request.body, ["lines"]))) == 2`,
		"words of a note":      `count(split(input.request.body.note, " ")) == 4001`,
		"a word in a note":     `not contains(lower(input.request.body.note), "secret")`,
		"a card in a note":     "not regex.match(`\\b\\d{4}[ -]?\\d{4}[ -]?\\d{4}[ -]?\\d{4}\\b`, input.request.body.note)",
		"text and back":        "json.unmarshal(json.marshal(input.request.body)) == input.request.body",
		"a path":               `glob.match("/v1/*/42", ["/"], input.request.path)`,
		"parts of a path":      `concat("/", split(input.request.path, "/")) == input.request.path`,
		"a network":            `net.cidr_contains("192.0.2.0/24", input.source.ip)`,
		"a token":              `io.jwt.decode("eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1MSJ9.")[1].sub == input.auth.claims.sub`,
		"a GraphQL query":      `graphql.is_valid(input.request.body.query, "type Query { user(id: Int): User } type User { name: String orders: [Order] } type Order { total: Float }")`,
		"a message":            `sprintf("%s reads %v", [input.auth.claims.sub, input.request.path]) == "u1 reads /v1/orders/42"`,
	} {
		t.Run(name, func(t *testing.T) {
			if res := decide(t, "allow if "+rule, body); res.Outcome != filter.Continue {
				t.Errorf("%+v, want an allow", res)
			}
		})
	}
}

// TestCallsAnywhere puts calls wherever Rego may have them, and replaces them there. The
// Policy decides as OPA does, and a call for which too much is to do ends it.
func TestCallsAnywhere(t *testing.T) {
	const long = "numbers.range(1, 200000)"
	for name, tt := range map[string]struct {
		rule string
		long string // The rule with more to do, or nothing.
	}{
		"in a condition":            {"allow if count([1]) == 1", "allow if " + long},
		"in an argument":            {"allow if sum([count([1, 2]), 1]) == 3", "allow if count(" + long + ") > 1"},
		"negated":                   {"allow if not count([1]) == 2", "allow if not " + long + " == []"},
		"in the value of a rule":    {"allow := count([1]) == 1", "allow := " + long + " != []"},
		"in the name of a rule":     {"m[count([1])] := 2\nallow if m[1] == 2", "m[count(" + long + ")] := 2\nallow if m[1] == 2"},
		"in a set of a rule":        {"s contains count([1])\nallow if 1 in s", "s contains " + long + "\nallow if count(s) == 1"},
		"in a default":              {"default allow := true", ""},
		"in an else":                {"allow if false else if count([1]) == 1", "allow if false else if " + long},
		"in a function":             {"f(x) := count(x)\nallow if f([1]) == 1", "f(x) := " + long + "\nallow if f(1) != []"},
		"in an array":               {"allow if [count([1]), 2] == [1, 2]", "allow if [" + long + "] != []"},
		"in an array rule":          {"allow if [x | x := count([1])] == [1]", "allow if [x | x := " + long + "] != []"},
		"in a set rule":             {"allow if {x | x := count([1])} == {1}", "allow if {x | x := " + long + "} != set()"},
		"in an object rule":         {"allow if {x: y | x := count([1]); y := max([1, 2])} == {1: 2}", "allow if {x: 1 | x := " + long + "} != {}"},
		"in every":                  {"allow if every x in [1, 2] { count([x]) == 1 }", "allow if every x in [1] { " + long + " != x }"},
		"in the domain of every":    {"allow if every x in numbers.range(1, 3) { x < 4 }", "allow if every x in " + long + " { x > 0 }"},
		"in some":                   {"allow if { some x in numbers.range(1, 3); x == 2 }", "allow if { some x in " + long + "; x == 2 }"},
		"in a reference":            {"allow if [1, 2][count([1])] == 2", "allow if [1, 2][count(" + long + ")] == 2"},
		"in a text":                 {"allow if $\"{count([1])} of {1 + 1}\" == \"1 of 2\"", "allow if $\"{" + long + "}\" != \"\""},
		"as a sign":                 {"allow if { 7 - 2 * 3 == 1; 7 % 4 == 3; {1, 2} & {2} == {2}; {1} | {2} == {1, 2}; 1 != 2; 1 <= 2 }", "allow if " + long + " > 1"},
		"in an input":               {`allow if input.a == "GET" with input.a as upper("get")`, "allow if input.a != 1 with input.a as " + long},
		"with a function for it":    {"f(x) := 7\nallow if { count([1]) == 7 with count as f; count([1]) == 1 }", "f(x) := " + long + "\nallow if count([1]) != 1 with count as f"},
		"with a value for it":       {"allow if { count([1]) == 7 with count as 7; count([1]) == 1 }", "allow if count(" + long + ") == 7 with sum as 7"},
		"in place of a function":    {"f(x) := 7\nallow if { f([1, 2]) == 2 with f as count; f([1, 2]) == 7 }", "f(x) := 7\nallow if f(200000) != 7 with f as g\ng(x) := numbers.range(1, x)"},
		"in place of another one":   {"allow if sum([1, 2]) == 2 with sum as count", "allow if sum(" + long + ") == 2 with sum as max"},
		"with a sign for a sign":    {"allow if { 3 - 2 == 5 with minus as plus }", ""},
		"walk as a condition":       {"allow if { walk([[1]], [path, 1]); path == [0, 0] }", "allow if { walk(" + long + ", [_, 0.5]) }"},
		"walk as a value":           {"allow if { [path, x] := walk([[1]]); x == 1; path == [0, 0] }", "allow if { [_, x] := walk(" + long + "); x == 0.5 }"},
		"a name of the same":        {"count := 3\nallow if count == 3", ""},
		"a function of the same":    {"count(x) := 3\nallow if count([1]) == 3", ""},
		"a variable of the same":    {"f(count) := count\nallow if f(1) == 1", ""},
		"a function of a package":   {"allow if data.ruralz.f([1]) == 1\nf(x) := count(x)", "allow if data.ruralz.f(200000) != []\nf(x) := numbers.range(1, x)"},
		"its error":                 {"allow if to_number(\"a\") == 1", ""},
		"an error that is replaced": {"allow if to_number(\"a\") == 1 with to_number as 1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			module := "package ruralz\n" + tt.rule
			f := build(t, Factory{}, env(t, module, nil, headersOnly, nil))
			res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil))
			allowed, err := opas(t, module)
			if (res.Outcome == filter.Continue) != allowed || (res.Outcome == filter.CannotDecide) != (err != nil) {
				t.Errorf("%+v, want OPA's answer %t, %v", res, allowed, err)
			}
			if tt.long == "" {
				return
			}
			f = build(t, Factory{}, env(t, "package ruralz\n"+tt.long, nil, headersOnly, nil))
			if res := f.Handle(t.Context(), phase.OnRequestHeaders, exchange(vars(t), nil)); !refused(res, errSteps) {
				t.Errorf("with a long call: %+v, want errSteps", res)
			}
		})
	}
}

// opas returns what OPA itself answers with a module to a request without anything.
func opas(t *testing.T, module string) (allowed bool, err error) {
	t.Helper()
	rs, err := rego.New(rego.Query("data.ruralz.allow"), rego.Module("module", module), rego.Input(map[string]any{}), rego.StrictBuiltinErrors(true),
		rego.Capabilities(check.Capabilities())).Eval(t.Context())
	return rs.Allowed(), err
}

// TestCallsInTheQuery checks that the built-ins in config.query count as those of the Rego
// do, and that a message about one names it as people write it.
func TestCallsInTheQuery(t *testing.T) {
	handle := func(query, body string) (filter.Result, error) {
		cfg := &v1alpha1.AuthzOPAConfig{Module: "package ruralz\nallow := [false, true]", Query: query}
		ce, fs, err := check.New().Inline(context.Background(), cfg)
		if err != nil || len(fs) > 0 {
			t.Fatalf("Inline: %+v, %v", fs, err)
		}
		e := env(t, "package ruralz\nallow := true", nil, bodyOnly, nil)
		e.Config, e.Engine = cfg, ce
		f, err := (Factory{Clock: standing()}).Build(t.Context(), e)
		if err != nil {
			return filter.Result{}, err
		}
		return f.Handle(t.Context(), phase.OnRequestBody, exchange(withBody(t, body), nil)), nil
	}
	const query = "data.ruralz.allow[count(sort(input.request.body))]"
	if res, err := handle(query, "[1]"); err != nil || res.Outcome != filter.Continue {
		t.Errorf("one element: %+v, %v, want an allow", res, err)
	}
	if res, err := handle(query, list(100_000, "1.5")); err != nil || !refused(res, errSteps) {
		t.Errorf("many elements: %+v, %v, want errSteps", res, err)
	}
	if _, err := handle("data.ruralz.allow[json.marshal(1, 2, 3)]", "[1]"); err == nil || !strings.Contains(err.Error(), "json.marshal") || strings.Contains(err.Error(), "ruralz:") {
		t.Errorf("a wrong call: %v, want an error that names json.marshal", err)
	}
}

// TestBuiltinsStop checks that each built-in ends an evaluation whose deadline has passed,
// and that one that goes through a long value looks for it on the way.
func TestBuiltinsStop(t *testing.T) {
	functions, specials := functions(), specials()
	for name, decl := range check.Counted() {
		b := newBudget(newPatterns())
		b.Cancel()
		ops := newSampler(name).operands(decl.Decl, specials[name])
		if got := call(functions[decl.Name].Func, b, ops); !errors.Is(halted(got.err), errStopped) || len(got.results) > 0 {
			t.Errorf("%s gave %v and %v, want errStopped", name, got.results, got.err)
		}
	}

	numbers, text := ast.MustParseTerm(list(1000, "1")), strings.Repeat("ab", 1000)
	for name, through := range map[string]func(b *budget, next func() bool){
		"each": func(b *budget, next func() bool) {
			b.each(numbers.Value, func(*ast.Term) bool { return next() })
		},
		"matches": func(b *budget, next func() bool) {
			b.matches(b.compile("a"), text, func(int, int) bool { return next() })
		},
		"walk": func(b *budget, next func() bool) {
			_ = walk(topdown.BuiltinContext{Cancel: b}, []*ast.Term{numbers}, func(*ast.Term) error {
				next()
				return nil
			})
		},
	} {
		b, n := newBudget(newPatterns()), 0
		through(b, func() bool {
			if n++; n == 10 {
				b.Cancel()
			}
			return true
		})
		if n != 10 || !errors.Is(b.err(), errStopped) {
			t.Errorf("%s went on to %d with %v, want it to stop at 10", name, n, b.err())
		}
	}
}

// TestBudgetIsOfOneEvaluation checks that each request has all steps for itself.
func TestBudgetIsOfOneEvaluation(t *testing.T) {
	f := build(t, Factory{}, env(t, "package ruralz\nallow if sort(input.request.body)[0] == 1", nil, bodyOnly, nil))
	v := withBody(t, list(5000, "1"))
	for i := range 20 {
		if res := f.Handle(t.Context(), phase.OnRequestBody, exchange(v, nil)); res.Outcome != filter.Continue {
			t.Fatalf("request %d: %+v, want an allow", i, res)
		}
	}
}
