// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// annotated is a server whose one tool asks for parameters in header fields.
const annotated = `{"serverName":"orders","tools":[{"name":"créer","route":"orders","method":"POST","description":"d","inputSchema":{
	"type":"object","properties":{
		"region":{"type":"string","x-mcp-header":"Region"},
		"qty":{"type":"integer","x-mcp-header":"qty"},
		"gift":{"type":"boolean","x-mcp-header":"Gift"},
		"ship":{"type":"object","properties":{"to":{"type":"string","x-mcp-header":"Ship-To"}}},
		"note":{"type":"string"}}}}]}`

// TestMirroredHeaders: a request of 2026-07-28 says in its header fields what its
// body says, and one that does not is error -32020 before a tool runs, whichever
// of the two a proxy would believe. A client leaves out the field of a parameter
// that is absent or null. Integers compare by value and strings by their
// characters, encoded or not.
func TestMirroredHeaders(t *testing.T) {
	const name = "=?base64?Y3LDqWVy?=" // créer
	f := server(t, annotated)
	call := func(args string, fields ...string) *filtertest.Exchange {
		if args != "" {
			args = `,"arguments":` + args
		}
		return reply(stateless("tools/call", `,"name":"créer"`+args, fields...), http.StatusOK, "ok")
	}
	drop := func(x *filtertest.Exchange, field string) *filtertest.Exchange {
		x.Hdr.Del(field)
		return x
	}
	add := func(x *filtertest.Exchange, field, value string) *filtertest.Exchange {
		x.Hdr.Add(field, value)
		return x
	}
	for _, tc := range []struct {
		name string
		x    *filtertest.Exchange
		// want is what the error says is wrong; "" lets the request pass.
		want string
	}{
		{"nothing but the name", call("", headerName, name), ""},
		{"every parameter", call(`{"region":"eu","qty":42,"gift":true,"ship":{"to":"Zürich"},"note":"n"}`, headerName, name,
			"Mcp-Param-Region", "eu", "mcp-param-QTY", "42", "Mcp-Param-Gift", "true", "Mcp-Param-Ship-To", "=?base64?WsO8cmljaA==?="), ""},
		{"no method", drop(stateless("tools/list", ""), headerMethod), "Mcp-Method is missing"},
		{"another method", add(drop(stateless("tools/list", ""), headerMethod), headerMethod, "tools/call"), "Mcp-Method does not match the body"},
		{"the method in another case", add(drop(stateless("tools/list", ""), headerMethod), headerMethod, "Tools/List"), "Mcp-Method does not match the body"},
		{"the method encoded, which MCP does not let a client do", add(drop(stateless("tools/list", ""), headerMethod), headerMethod, "=?base64?dG9vbHMvbGlzdA==?="), "Mcp-Method does not match the body"},
		{"two methods", add(stateless("tools/list", ""), headerMethod, "tools/list"), "Mcp-Method is sent more than once"},
		{"another method for a call", add(drop(call("", headerName, name), headerMethod), headerMethod, "tools/list"), "Mcp-Method does not match the body"},
		{"another version in the body", request(`{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{"_meta":{"`+metaVersion+`":"2025-11-25","`+metaCapabilities+`":{}}}}`,
			headerVersion, versionStateless, headerMethod, "tools/list"), "MCP-Protocol-Version does not match the body"},
		{"no name", call(""), "Mcp-Name is missing"},
		{"another name", call("", headerName, "cr"), "Mcp-Name does not match the body"},
		{"the name in bytes that no header has", call("", headerName, "créer"), "Mcp-Name does not match the body"},
		{"the name in another encoding", call("", headerName, "=?Base64?Y3LDqWVy?="), "Mcp-Name does not match the body"},
		{"the name without padding", call("", headerName, "=?base64?Y3LDqWV?="), "Mcp-Name does not match the body"},
		{"two names", call("", headerName, name, headerName, name), "Mcp-Name is sent more than once"},
		{"a name for another tool that the server has not either", stateless("tools/call", `,"name":"b"`, headerName, "a"), "Mcp-Name does not match the body"},
		{"no field of a parameter", call(`{"region":"eu"}`, headerName, name), "Mcp-Param-Region is missing"},
		{"another value", call(`{"region":"eu"}`, headerName, name, "Mcp-Param-Region", "us"), "Mcp-Param-Region does not match the body"},
		{"a value in another case", call(`{"region":"eu"}`, headerName, name, "Mcp-Param-Region", "EU"), "Mcp-Param-Region does not match the body"},
		{"a value encoded that needs no encoding", call(`{"region":"eu"}`, headerName, name, "Mcp-Param-Region", "=?base64?ZXU=?="), ""},
		{"an empty value", call(`{"region":""}`, headerName, name, "Mcp-Param-Region", ""), ""},
		{"an empty value without its field", call(`{"region":""}`, headerName, name), "Mcp-Param-Region is missing"},
		{"two values", call(`{"region":"eu"}`, headerName, name, "Mcp-Param-Region", "eu", "Mcp-Param-Region", "eu"), "Mcp-Param-Region is sent more than once"},
		{"a value that is null and no field", call(`{"region":null}`, headerName, name), ""},
		{"a value that is null and a field", call(`{"region":null}`, headerName, name, "Mcp-Param-Region", "null"), "Mcp-Param-Region does not match the body"},
		{"a field without a value", call(`{}`, headerName, name, "Mcp-Param-Region", "eu"), "Mcp-Param-Region does not match the body"},
		{"a field without arguments", call("", headerName, name, "Mcp-Param-Region", "eu"), "Mcp-Param-Region does not match the body"},
		{"a value that is an object", call(`{"region":{}}`, headerName, name, "Mcp-Param-Region", "{}"), "Mcp-Param-Region does not match the body"},
		{"an integer written another way", call(`{"qty":4.2e1}`, headerName, name, "Mcp-Param-Qty", "42.0"), ""},
		{"another integer", call(`{"qty":42}`, headerName, name, "Mcp-Param-Qty", "43"), "Mcp-Param-qty does not match the body"},
		{"an integer in words", call(`{"qty":42}`, headerName, name, "Mcp-Param-Qty", "0x2a"), "Mcp-Param-qty does not match the body"},
		{"another boolean", call(`{"gift":true}`, headerName, name, "Mcp-Param-Gift", "false"), "Mcp-Param-Gift does not match the body"},
		{"a boolean as a number", call(`{"gift":true}`, headerName, name, "Mcp-Param-Gift", "1"), "Mcp-Param-Gift does not match the body"},
		{"a nested value that differs", call(`{"ship":{"to":"a"}}`, headerName, name, "Mcp-Param-Ship-To", "b"), "Mcp-Param-Ship-To does not match the body"},
		{"a nested value whose parent is no object", call(`{"ship":"a"}`, headerName, name, "Mcp-Param-Ship-To", "a"), "Mcp-Param-Ship-To does not match the body"},
		{"a field that the tool does not ask for", call("", headerName, name, "Mcp-Param-Color", "red"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := handle(t, f, tc.x)
			if tc.want == "" {
				if r.Status != http.StatusOK || r.Code != "" {
					t.Errorf("answer %d %s, want the result", r.Status, r.Body)
				}
				return
			}
			if e := errorOf(t, r, http.StatusBadRequest); e.Error.Code != rpcHeaderMismatch || e.Error.Message != "Header mismatch: "+tc.want || string(e.ID) != "7" {
				t.Errorf("error %d %q with id %s, want %d %q", e.Error.Code, e.Error.Message, e.ID, rpcHeaderMismatch, tc.want)
			}
			if tc.x.Internals != nil {
				t.Errorf("%d internal requests ran", len(tc.x.Internals))
			}
		})
	}
	// An earlier version has none of these fields, so one that is there says
	// nothing.
	x := reply(earlier("tools/call", `{"name":"créer","arguments":{"region":"eu"}}`), http.StatusOK, "ok")
	x.Hdr.Set(headerMethod, "tools/list")
	x.Hdr.Set("Mcp-Param-Region", "us")
	if r := handle(t, f, x); r.Status != http.StatusOK || len(x.Internals) != 1 {
		t.Errorf("answer %d %s on 2025-11-25, want the result", r.Status, r.Body)
	}
}

// TestMeta: a request of 2026-07-28 says its version and what its client can do
// in _meta, once the header fields match; without one of them it is error -32602
// with status 400.
func TestMeta(t *testing.T) {
	f := server(t, orders)
	for _, tc := range []struct {
		name, params string
		want         int
	}{
		{"no params", ``, rpcInvalidParams},
		{"no _meta", `,"params":{}`, rpcInvalidParams},
		{"an empty _meta", `,"params":{"_meta":{}}`, rpcInvalidParams},
		{"a _meta that is no object", `,"params":{"_meta":["` + metaVersion + `"]}`, rpcInvalidParams},
		{"no version", `,"params":{"_meta":{"` + metaCapabilities + `":{}}}`, rpcInvalidParams},
		{"a version that is no string", `,"params":{"_meta":{"` + metaVersion + `":20260728,"` + metaCapabilities + `":{}}}`, rpcInvalidParams},
		{"no capabilities", `,"params":{"_meta":{"` + metaVersion + `":"2026-07-28"}}`, rpcInvalidParams},
		{"capabilities that are no object", `,"params":{"_meta":{"` + metaVersion + `":"2026-07-28","` + metaCapabilities + `":[]}}`, rpcInvalidParams},
		{"both in the wrong place", `,"params":{"` + metaVersion + `":"2026-07-28","` + metaCapabilities + `":{}}`, rpcInvalidParams},
		{"both, one in escapes", `,"params":{"_meta":{"io.modelcontextprotocol\u002fprotocolVersion":"2026-07-28","` + metaCapabilities + `":{"x":[{}]},"other":1}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := request(`{"jsonrpc":"2.0","id":7,"method":"tools/list"`+tc.params+`}`, headerVersion, versionStateless, headerMethod, "tools/list")
			r := handle(t, f, x)
			if tc.want == 0 {
				if r.Status != http.StatusOK {
					t.Errorf("answer %d %s, want the result", r.Status, r.Body)
				}
				return
			}
			if e := errorOf(t, r, http.StatusBadRequest); e.Error.Code != tc.want || string(e.ID) != "7" {
				t.Errorf("error %d with id %s, want %d", e.Error.Code, e.ID, tc.want)
			}
		})
	}
	// An earlier version asks for no _meta.
	if r := handle(t, f, earlier("tools/list", `{"_meta":{"progressToken":1}}`)); r.Status != http.StatusOK {
		t.Errorf("answer %d %s on 2025-11-25, want the result", r.Status, r.Body)
	}
}

// TestCheckOrder: where more than one thing is wrong, the answer names the first
// of the order the design gives: JSON, message, version, header fields, _meta,
// then the method itself.
func TestCheckOrder(t *testing.T) {
	f := server(t, orders)
	for _, tc := range []struct {
		name string
		x    *filtertest.Exchange
		want int
	}{
		{"no JSON and no version", request(`{`), rpcParse},
		{"a batch and no version", request(`[]`), rpcInvalidRequest},
		{"an unknown method and no version", request(`{"jsonrpc":"2.0","id":1,"method":"x"}`), rpcHeaderMismatch},
		{"an unknown method and an unknown version", request(`{"jsonrpc":"2.0","id":1,"method":"x"}`, headerVersion, "x"), rpcUnsupportedVersion},
		{"an unknown method, no Mcp-Method and no _meta", request(`{"jsonrpc":"2.0","id":1,"method":"x"}`, headerVersion, versionStateless), rpcHeaderMismatch},
		{"an unknown method and no _meta", request(`{"jsonrpc":"2.0","id":1,"method":"x"}`, headerVersion, versionStateless, headerMethod, "x"), rpcInvalidParams},
		{"an unknown tool, no Mcp-Name", stateless("tools/call", `,"name":"x"`), rpcHeaderMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if e := errorOf(t, handle(t, f, tc.x), http.StatusBadRequest); e.Error.Code != tc.want {
				t.Errorf("error %d, want %d", e.Error.Code, tc.want)
			}
		})
	}
}

// TestHeaderText: a header value stands for itself or for what the MCP encoding
// of it holds, and nothing that no client may send stands for anything.
func TestHeaderText(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"", "", true},
		{"get order\tnow~!", "get order\tnow~!", true},
		{"=?base64??=", "", true},
		{"=?base64?SGk=?=", "Hi", true},
		{"=?base64?PT9iYXNlNjQ/YT89?=", "=?base64?a?=", true},
		{"=?base64?SGk=", "=?base64?SGk=", true},
		{"=?BASE64?SGk=?=", "=?BASE64?SGk=?=", true},
		{"x=?base64?SGk=?=", "x=?base64?SGk=?=", true},
		{"=?base64?SGl=?=", "", false},
		{"=?base64?SGk?=", "", false},
		{"=?base64?S Gk=?=", "", false},
		{"=?base64?/w==?=", "", false},
		{"=?base64?_-8=?=", "", false},
		{"é", "", false},
		{"a\x7f", "", false},
		{"a\x01", "", false},
	} {
		got, ok := headerText(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("headerText(%q) = %q, %v, want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestSameNumber: two literals are the same number whatever their form, without
// a loss of digits and without the memory that a huge exponent would take.
func TestSameNumber(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"42", "42", true},
		{"42", "42.0", true},
		{"42", "4.2e1", true},
		{"42", "4.2E+01", true},
		{"42", "420e-1", true},
		{"0", "-0", true},
		{"0", "0.000", true},
		{"0", "0e99", true},
		{"100", "1e2", true},
		{"0.001", "1e-3", true},
		{"-5", "-5.0", true},
		{"1e2147483646", "10e2147483645", true},
		{"42", "-42", false},
		{"42", "4.2", false},
		{"42", "420", false},
		{"9007199254740993", "9007199254740992", false},
		{"1", "10e-2", false},
		{"0", "1e-99", false},
		{"1e999999999999", "1e999999999999", true},
		{"1e999999999999", "10e999999999998", false},
		{"1", "1." + strings.Repeat("0", maxNumberText), false},
	} {
		if got := sameNumber(tc.a, tc.b); got != tc.want {
			t.Errorf("sameNumber(%.40s, %.40s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := sameNumber(tc.b, tc.a); got != tc.want {
			t.Errorf("sameNumber(%.40s, %.40s) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}
