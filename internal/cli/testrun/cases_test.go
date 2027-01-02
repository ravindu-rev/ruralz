// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// decode loads the case file content, written to dir, as a build that serves
// what serves says does, and returns its files and the problems it prints.
func decode(t *testing.T, dir, content string, serves func(milestone.Item) bool) ([]*caseFile, string) {
	t.Helper()
	file := write(t, dir, "cases.yaml", content)
	var stderr bytes.Buffer
	files, err := loadCases(t.Context(), command.NewIO(io.Discard, &stderr, nil, epoch, "linux"), []string{file}, serves)
	if (err != nil) != (stderr.Len() > 0) {
		t.Fatalf("loadCases = %v with problems %q", err, stderr.String())
	}
	return files, stderr.String()
}

// load is decode of a case file without problems.
func load(t *testing.T, dir, content string) []*caseFile {
	t.Helper()
	files, problems := decode(t, dir, content, milestone.Preview().Serves)
	if problems != "" {
		t.Fatalf("problems of the case file:\n%s", problems)
	}
	return files
}

// caseFileOf returns a case file with the one case c, in flow style.
func caseFileOf(c string) string {
	return "format: ruralz.test.v1\nname: n\ncases:\n  - " + c + "\n"
}

// TestCaseFileProblems checks what each member may hold: a case file has the
// one problem of the row, at the place that ^ marks.
func TestCaseFileProblems(t *testing.T) {
	const (
		get     = "request: {method: GET, path: /x}"
		ok      = "expect: {status: 200}"
		call    = "request: {path: /shop.cart.v1.CartService/GetCart}"
		ws      = "name: c, protocol: websocket, request: {path: /ws}"
		stepOf  = "a step must be an object with either send or expect"
		content = "must be an object with one of text, json and base64"
	)
	for _, tc := range []struct{ name, one, want string }{
		{"no name", "^{" + get + ", " + ok + "}", "name is required"},
		{"no request", "^{name: c, " + ok + "}", "request is required"},
		{"no expect of http", "^{name: c, " + get + "}", "expect is required"},
		{"unknown member of a case", "{name: c, ^timeout: 1s, " + get + ", " + ok + "}", `unknown field "timeout"`},

		{"repeat below 1", "{name: c, repeat: ^0, " + get + ", " + ok + "}", "repeat must be an integer from 1 to 1000"},
		{"repeat above 1,000", "{name: c, repeat: ^1001, " + get + ", " + ok + "}", "repeat must be an integer from 1 to 1000"},
		{"repeat of a string", `{name: c, repeat: ^"2", ` + get + ", " + ok + "}", "repeat must be an integer from 1 to 1000"},
		{"repeat of a fraction", "{name: c, repeat: ^1.5, " + get + ", " + ok + "}", "repeat must be an integer from 1 to 1000"},

		{"unknown protocol", "{name: c, protocol: ^http3, request: {whatever: 1}}", "protocol must be http, sse, grpc, websocket, mqtt or message"},
		{"protocol of a number", "{name: c, protocol: ^1, request: {whatever: 1}}", "protocol must be http, sse, grpc, websocket, mqtt or message"},
		{"protocol after what it decides", "{name: c, request: {^method: GET, path: /a.B/C}, protocol: grpc}", "method is for protocols http and sse, not grpc"},

		{"tls of a boolean", "{name: c, tls: ^true, " + get + ", " + ok + "}", "tls must be an object"},
		{"tls that turns the check off", "{name: c, tls: {^insecureSkipVerify: true}, " + get + ", " + ok + "}", `unknown field "insecureSkipVerify"`},
		{"empty sni", `{name: c, tls: {sni: ^""}, ` + get + ", " + ok + "}", "sni must be a non-empty string"},
		{"certificate inline", "{name: c, tls: {caCertificate: ^ca.pem}, " + get + ", " + ok + "}", "caCertificate must be {file: PATH}"},
		{"certificate outside", "{name: c, tls: {caCertificate: {file: ^../ca.pem}}, " + get + ", " + ok + "}", "caCertificate file must be a path inside the case file's directory"},
		{"key outside", "{name: c, tls: {clientCertificate: {file: c.pem}, clientKey: {file: ^/etc/key.pem}}, " + get + ", " + ok + "}", "clientKey file must be a path inside the case file's directory"},
		{"certificate without its key", "{name: c, tls: ^{clientCertificate: {file: c.pem}}, " + get + ", " + ok + "}", "clientCertificate and clientKey must be set together"},
		{"key without its certificate", "{name: c, tls: ^{clientKey: {file: k.pem}}, " + get + ", " + ok + "}", "clientCertificate and clientKey must be set together"},

		{"request of a string", "{name: c, request: ^GET /x, " + ok + "}", "request must be an object"},
		{"unknown member of a request", "{name: c, request: {method: GET, path: /x, ^query: a}, " + ok + "}", `unknown field "query"`},
		{"no method of sse", "{name: c, protocol: sse, request: ^{path: /x}}", "method is required"},
		{"no path of grpc", "{name: c, protocol: grpc, request: ^{messages: []}}", "path is required"},
		{"no path of websocket", "{name: c, protocol: websocket, request: ^{headers: {}}}", "path is required"},
		{"body of grpc", "{name: c, protocol: grpc, request: {path: /a.B/C, ^body: x}}", "body is for protocols http, sse, mqtt and message, not grpc"},
		{"json of websocket", "{name: c, protocol: websocket, request: {path: /ws, ^json: {}}}", "json is for protocols http, sse, mqtt and message, not websocket"},
		{"method of websocket", "{name: c, protocol: websocket, request: {^method: GET, path: /ws}}", "method is for protocols http and sse, not websocket"},
		{"messages of http", "{name: c, request: {method: GET, path: /x, ^messages: []}, " + ok + "}", "messages is for protocol grpc, not http"},
		{"descriptors of sse", "{name: c, protocol: sse, request: {method: GET, path: /x, ^descriptors: {file: a}}}", "descriptors is for protocol grpc, not sse"},
		{"subprotocols of http", "{name: c, request: {method: GET, path: /x, ^subprotocols: [a]}, " + ok + "}", "subprotocols is for protocol websocket, not http"},

		{"path without a method", "{name: c, protocol: grpc, request: {path: ^/shop.cart.v1.CartService}}", "path must be /<package>.<Service>/<Method>"},
		{"path with a query", `{name: c, protocol: grpc, request: {path: ^"/a.B/C?x=1"}}`, "path must be /<package>.<Service>/<Method>"},
		{"path with a third segment", "{name: c, protocol: grpc, request: {path: ^/a.B/C/D}}", "path must be /<package>.<Service>/<Method>"},
		{"relative path of websocket", "{name: c, protocol: websocket, request: {path: ^ws}}", "path must start with /"},
		{"messages of an object", "{name: c, protocol: grpc, request: {path: /a.B/C, messages: ^{}}}", "messages must be a list"},
		{"descriptors of a string", "{name: c, protocol: grpc, request: {path: /a.B/C, descriptors: ^a.binpb}}", "descriptors must be {file: PATH}"},
		{"descriptors outside", "{name: c, protocol: grpc, request: {path: /a.B/C, descriptors: {file: ^../a.binpb}}}", "descriptors file must be a path inside the case file's directory"},
		{"no subprotocol", "{name: c, protocol: websocket, request: {path: /ws, subprotocols: ^[]}}", "subprotocols must be a list of at least one name"},
		{"subprotocol of two words", `{name: c, protocol: websocket, request: {path: /ws, subprotocols: [^"a b"]}}`, "a subprotocol must be a token"},
		{"subprotocol twice", "{name: c, protocol: websocket, request: {path: /ws, subprotocols: [a, b, ^a]}}", `subprotocol "a" is listed twice`},
		{"header Upgrade of websocket", "{name: c, protocol: websocket, request: {path: /ws, headers: {^Upgrade: h2c}}}", `header "Upgrade" is set by the WebSocket handshake`},
		{"header Connection of websocket", "{name: c, protocol: websocket, request: {path: /ws, headers: {^connection: close}}}", `header "connection" is set by the WebSocket handshake`},
		{"handshake key", "{name: c, protocol: websocket, request: {path: /ws, headers: {^Sec-WebSocket-Key: x}}}", `header "Sec-WebSocket-Key" is set by the WebSocket handshake`},
		{"handshake name that is no token", `{name: c, protocol: websocket, request: {path: /ws, headers: {^"Sec-WebSocket-\e[2J\nx.yaml:1:1": x}}}`, `header name "Sec-WebSocket-\x1b[2J\nx.yaml:1:1" is not a field-name token`},
		{"subprotocol by header", "{name: c, protocol: websocket, request: {path: /ws, headers: {^Sec-WebSocket-Protocol: x}}}", `header "Sec-WebSocket-Protocol" is set by subprotocols`},

		{"steps of http", "{name: c, ^steps: [{send: {text: a}}], " + get + ", " + ok + "}", "steps is for protocol websocket, not http"},
		{"no step", "{" + ws + ", steps: ^[]}", "steps must be a list of at least one step"},
		{"empty step", "{" + ws + ", steps: [^{}]}", stepOf},
		{"step that sends and expects", "{" + ws + ", steps: [^{send: {text: a}, expect: {text: b}}]}", stepOf},
		{"unknown step", "{" + ws + ", steps: [^{wait: 1s}]}", stepOf},
		{"step without a message", "{" + ws + ", steps: [{send: ^{}}]}", "send " + content},
		{"step with two forms", "{" + ws + ", steps: [{expect: ^{text: a, json: 1}}]}", "expect " + content},
		{"step of a string", "{" + ws + ", steps: [{expect: ^hello}]}", "expect " + content},
		{"unknown form of a message", "{" + ws + ", steps: [{send: {^xml: a}}]}", `unknown field "xml"`},
		{"text of a number", "{" + ws + ", steps: [{send: {text: ^1}}]}", "text must be a string"},
		{"base64 without padding", "{" + ws + ", steps: [{send: {base64: ^YQ}}]}", "base64 must be a string in standard base64 with padding"},
		{"base64 of a number", "{" + ws + ", steps: [{expect: {base64: ^1234}}]}", "base64 must be a string in standard base64 with padding"},
		{"steps after a refusal", "^{" + ws + ", steps: [{send: {text: a}}], expect: {status: 401}}", "steps and closeCode need an open session, whose status is 101"},
		{"close code after a refusal", "^{" + ws + ", expect: {status: 401, closeCode: 1000}}", "steps and closeCode need an open session, whose status is 101"},

		{"empty expect of http", "{name: c, " + get + ", expect: ^{}}", "expect must be an object with any of status, headers, json and bodyContains"},
		{"empty expect of grpc", "{name: c, protocol: grpc, " + call + ", expect: ^{}}", "expect must be an object with any of status, headers, grpcStatus, messages and trailers"},
		{"empty expect of sse", "{name: c, protocol: sse, " + get + ", expect: ^{}}", "expect must be an object with any of status, headers and events"},
		{"empty expect of websocket", "{" + ws + ", expect: ^{}}", "expect must be an object with any of status, headers and closeCode"},
		{"unknown member of expect", "{name: c, " + get + ", expect: {^state: 200}}", `unknown field "state"`},
		{"code of http", "{name: c, " + get + ", expect: {^code: RZ-RT-001}}", "code is for protocol message, not http"},
		{"reasonCode of websocket", "{" + ws + ", expect: {^reasonCode: 0}}", "reasonCode is for protocol mqtt, not websocket"},
		{"topic of http", "{name: c, request: {method: GET, path: /x, ^topic: a}, " + ok + "}", "topic is for protocols mqtt and message, not http"},
		{"grpcStatus of http", "{name: c, " + get + ", expect: {^grpcStatus: 0}}", "grpcStatus is for protocol grpc, not http"},
		{"trailers of sse", "{name: c, protocol: sse, " + get + ", expect: {^trailers: {a: b}}}", "trailers is for protocol grpc, not sse"},
		{"events of websocket", "{" + ws + ", expect: {^events: [{}]}}", "events is for protocol sse, not websocket"},
		{"closeCode of grpc", "{name: c, protocol: grpc, " + call + ", expect: {^closeCode: 1000}}", "closeCode is for protocol websocket, not grpc"},
		{"json of an sse expect", "{name: c, protocol: sse, " + get + ", expect: {^json: {}}}", "json is for protocol http, not sse"},
		{"bodyContains of grpc", "{name: c, protocol: grpc, " + call + ", expect: {^bodyContains: x}}", "bodyContains is for protocol http, not grpc"},
		{"grpcStatus above 16", "{name: c, protocol: grpc, " + call + ", expect: {grpcStatus: ^17}}", "grpcStatus must be an integer from 0 to 16"},
		{"grpcStatus below 0", "{name: c, protocol: grpc, " + call + ", expect: {grpcStatus: ^-1}}", "grpcStatus must be an integer from 0 to 16"},
		{"grpcStatus by name", "{name: c, protocol: grpc, " + call + ", expect: {grpcStatus: ^NOT_FOUND}}", "grpcStatus must be an integer from 0 to 16"},
		{"expected messages of an object", "{name: c, protocol: grpc, " + call + ", expect: {messages: ^{}}}", "messages must be a list"},
		{"trailers of a list", "{name: c, protocol: grpc, " + call + ", expect: {trailers: ^[]}}", "trailers must be an object"},
		{"trailer name", `{name: c, protocol: grpc, ` + call + `, expect: {trailers: {^"a b": c}}}`, `trailer name "a b" is not a field-name token`},
		{"trailer from a file", "{name: c, protocol: grpc, " + call + ", expect: {trailers: {a: ^{file: b}}}}", `trailer "a" must be a string`},
		{"expected header from a file", "{name: c, " + get + ", expect: {headers: {a: ^{file: b}}}}", `header "a" must be a string`},
		{"no event", "{name: c, protocol: sse, " + get + ", expect: {events: ^[]}}", "events must be a list of at least one event"},
		{"event of a string", "{name: c, protocol: sse, " + get + ", expect: {events: [^created]}}", "an event must be an object with any of event, id, data and json"},
		{"unknown member of an event", "{name: c, protocol: sse, " + get + ", expect: {events: [{^type: a}]}}", `unknown field "type"`},
		{"event id of a number", "{name: c, protocol: sse, " + get + ", expect: {events: [{id: ^7}]}}", "id must be a string"},
		{"close code below 1000", "{" + ws + ", expect: {closeCode: ^999}}", "closeCode must be an integer from 1000 to 4999"},
		{"close code above 4999", "{" + ws + ", expect: {closeCode: ^5000}}", "closeCode must be an integer from 1000 to 4999"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkProblem(t, tc.one, tc.want) })
	}
}

// checkProblem checks that a case file with the one case one has the one problem
// want, at the place that ^ marks.
func checkProblem(t *testing.T, one, want string) {
	t.Helper()
	dir := t.TempDir()
	content, place := marked(filepath.Join(dir, "cases.yaml"), one)
	if _, got := decode(t, dir, content, milestone.Preview().Serves); got != place+want+"\n" {
		t.Errorf("problems\n%swant\n%s%s", got, place, want)
	}
}

// marked returns the content of the case file file with the one case one, without
// the mark ^ in it, and how a problem at that mark begins.
func marked(file, one string) (content, place string) {
	before, after, _ := strings.Cut(caseFileOf(one), "^")
	return before + after, fmt.Sprintf("%s:%d:%d: ", file, strings.Count(before, "\n")+1, len(before)-strings.LastIndex(before, "\n"))
}

// TestProblemsPrintOnOneLine checks that a case file from somebody else can
// neither drive the terminal with its problems nor add a line that looks like
// another one, wherever a problem quotes it.
func TestProblemsPrintOnOneLine(t *testing.T) {
	const forged = "\\e[2K\\r\\nother.yaml:1:1: "
	for name, one := range map[string]string{
		"a header name":              `{name: c, request: {method: GET, path: /x, headers: {"a` + forged + `": b}}, expect: {status: 200}}`,
		"a header of the handshake":  `{name: c, protocol: websocket, request: {path: /ws, headers: {"Sec-WebSocket-` + forged + `": b}}}`,
		"a trailer name":             `{name: c, protocol: grpc, request: {path: /a.B/C}, expect: {trailers: {"a` + forged + `": b}}}`,
		"an unknown member":          `{name: c, "a` + forged + `": 1, request: {method: GET, path: /x}, expect: {status: 200}}`,
		"a method":                   `{name: c, request: {method: "GET` + forged + `", path: /x}, expect: {status: 200}}`,
		"a topic":                    `{name: c, protocol: mqtt, request: {topic: "a` + forged + `"}}`,
		"a header of a message":      `{name: c, protocol: mqtt, request: {topic: a, headers: {"a` + forged + `": b}}}`,
		"text that turns the output": "{name: c, \"a\u202eb\": 1, request: {method: GET, path: /x}, expect: {status: 200}}",
		"a key of the YAML itself":   `{name: c, "a` + forged + `": 1, "a` + forged + `": 1}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, got := decode(t, t.TempDir(), caseFileOf(one), milestone.Preview().Serves)
			line, ok := strings.CutSuffix(got, "\n")
			if !ok || line == "" || line != command.Printable(line) {
				t.Errorf("problems %q, want one printable line", got)
			}
		})
	}
}

// TestCasesThatABuildDoesNotServe checks that a build refuses each member and
// each protocol it does not serve with the tag of the track that delivers it,
// and serves the rest of a track's items as soon as the track has exited.
func TestCasesThatABuildDoesNotServe(t *testing.T) {
	release := milestone.Serving{Release: 2}
	gateway := milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}}
	grpc := milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI, milestone.GRPCGraphQL}}
	current := milestone.Serving{Release: 3}
	messages := milestone.Serving{Release: 3, Exited: []milestone.Track{milestone.EventIngress}}
	const rest = "request: {method: GET, path: /x}, expect: {status: 200}}"
	for _, tc := range []struct {
		name   string
		build  milestone.Serving
		one    string
		served string
	}{
		{"protocol http", release, "{name: c, protocol: http, " + rest, "protocol http is Planned (M3: AI gateway)"},
		{"protocol sse", release, "{name: c, protocol: sse, request: {method: GET, path: /x}}", "protocol sse is Planned (M3: AI gateway)"},
		{"protocol grpc", release, "{name: c, protocol: grpc, request: {path: /a.B/C}}", "protocol grpc is Planned (M3: gRPC and GraphQL)"},
		{"protocol websocket", release, "{name: c, protocol: websocket, request: {path: /ws}}", "protocol websocket is Planned (M3: WebSocket and SSE)"},
		{"protocol of no name", release, "{name: c, protocol: soap, request: {path: /ws}}", "protocol is Planned (M3: AI gateway)"},
		{"repeat", release, "{name: c, repeat: 2, " + rest, "repeat is Planned (M3: AI gateway)"},
		{"tls", release, "{name: c, tls: {}, " + rest, "tls is Planned (M3: AI gateway)"},
		{"steps", release, "{name: c, steps: [], " + rest, "steps is Planned (M3: AI gateway)"},
		{"grpcStatus of an http case", release, "{name: c, request: {method: GET, path: /x}, expect: {grpcStatus: 0}}", "grpcStatus is for protocol grpc, which is Planned (M3: gRPC and GraphQL)"},
		{"a released case", release, "{name: c, " + rest, ""},

		{"protocol sse once its track exited", gateway, "{name: c, protocol: sse, request: {method: GET, path: /x}}", ""},
		{"repeat and tls once their track exited", gateway, "{name: c, repeat: 2, tls: {}, " + rest, ""},
		{"protocol grpc before its track exits", gateway, "{name: c, protocol: grpc, request: {path: /a.B/C}}", "protocol grpc is Planned (M3: gRPC and GraphQL)"},
		{"steps of an http case before websocket is served", gateway, "{name: c, steps: [], " + rest, "steps is for protocol websocket, which is Planned (M3: WebSocket and SSE)"},
		{"messages of an http case before grpc is served", gateway, "{name: c, request: {method: GET, path: /x, messages: []}, expect: {status: 200}}", "messages is for protocol grpc, which is Planned (M3: gRPC and GraphQL)"},

		{"protocol grpc once its track exited", grpc, "{name: c, protocol: grpc, request: {path: /a.B/C}}", ""},
		{"protocol websocket before its track exits", grpc, "{name: c, protocol: websocket, request: {path: /ws}}", "protocol websocket is Planned (M3: WebSocket and SSE)"},

		{"protocol mqtt", current, "{name: c, protocol: mqtt, request: {topic: a}}", "protocol mqtt is Planned (M4: Event ingress)"},
		{"protocol message", current, "{name: c, protocol: message, request: {topic: a}}", "protocol message is Planned (M4: Event ingress)"},
		{"protocol of no name before the messages are served", current, "{name: c, protocol: soap, request: {path: /ws}}", "protocol must be http, sse, grpc or websocket"},
		{"body of a grpc case before the messages are served", current, "{name: c, protocol: grpc, request: {path: /a.B/C, body: x}}", "body is for protocols http and sse, not grpc"},
		{"topic of an http case before the messages are served", current, "{name: c, request: {method: GET, path: /x, topic: a}, expect: {status: 200}}", "topic is for protocols mqtt and message, which are Planned (M4: Event ingress)"},
		{"qos of an http case before the messages are served", current, "{name: c, request: {method: GET, path: /x, qos: 1}, expect: {status: 200}}", "qos is for protocol mqtt, which is Planned (M4: Event ingress)"},
		{"protocol mqtt once its track exited", messages, "{name: c, protocol: mqtt, request: {topic: a}}", ""},
		{"protocol message once its track exited", messages, "{name: c, protocol: message, request: {topic: a}}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := decode(t, t.TempDir(), caseFileOf(tc.one), tc.build.Serves)
			if tc.served == "" {
				if got != "" {
					t.Errorf("problems %q, want none", got)
				}
				return
			}
			if !strings.HasSuffix(got, ": "+tc.served+"\n") || strings.Count(got, "\n") != 1 {
				t.Errorf("problems %q, want the one %q", got, tc.served)
			}
		})
	}
}

// TestTheBuildDecidesWithoutOptions checks that the command asks the build it
// is when its options do not say what is served.
func TestTheBuildDecidesWithoutOptions(t *testing.T) {
	file := write(t, t.TempDir(), "cases.yaml", caseFileOf("{name: c, repeat: 2, request: {method: GET, path: /x}, expect: {status: 200}}"))
	r := executeWith(t, Options{}, "linux", "--target", "http://127.0.0.1:1", file)
	refused := strings.Contains(r.stderr, "repeat is Planned (M3: AI gateway)")
	if served := milestone.Current().Serves(milestone.Item{Milestone: 3, Track: milestone.AI}); refused == served {
		t.Errorf("a build that serves the track: %t, refused repeat: %t\n%s%s", served, refused, r.stdout, r.stderr)
	}
}

// TestExpectDefaults checks what a case expects without saying so.
func TestExpectDefaults(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name, one string
		want      expect
	}{
		{"http checks what it says", "{name: c, request: {method: GET, path: /x}, expect: {bodyContains: a}}", expect{bodyContains: new("a")}},
		{"sse", "{name: c, protocol: sse, request: {method: GET, path: /x}}", expect{status: 200}},
		{"sse with events alone", "{name: c, protocol: sse, request: {method: GET, path: /x}, expect: {events: [{}]}}", expect{status: 200, events: []event{{}}}},
		{"grpc", "{name: c, protocol: grpc, request: {path: /a.B/C}}", expect{status: 200, grpcStatus: &zero}},
		{"grpc of another HTTP status", "{name: c, protocol: grpc, request: {path: /a.B/C}, expect: {status: 415}}", expect{status: 415}},
		{"websocket", "{name: c, protocol: websocket, request: {path: /ws}}", expect{status: 101}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := load(t, t.TempDir(), caseFileOf(tc.one))
			if got := files[0].cases[0].exp; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("expect = %+v, want %+v", got, tc.want)
			}
			if got := files[0].cases[0].repeat; got != 1 {
				t.Errorf("repeat = %d, want 1", got)
			}
		})
	}
}

// TestCaseMembers checks what the members of every protocol hold once read.
func TestCaseMembers(t *testing.T) {
	dir := t.TempDir()
	files := load(t, dir, `format: ruralz.test.v1
name: members
cases:
  - name: call
    protocol: grpc
    repeat: 3
    tls: {sni: api.shop.example, caCertificate: {file: ./tls/ca.pem}, clientCertificate: {file: tls/c.pem}, clientKey: {file: tls/k.pem}}
    request:
      path: /shop.cart.v1.CartService/GetCart
      headers: {x-tenant: a}
      descriptors: {file: ./cart.binpb}
      messages: [{cartId: "42"}, {}]
    expect: {status: 200, grpcStatus: 5, messages: [], trailers: {x-cost: "1"}}
  - name: session
    protocol: websocket
    request: {path: "/ws?room=1", subprotocols: [chat.v2, chat.v1]}
    steps:
      - send: {text: ""}
      - send: {json: {n: 1.50}}
      - expect: {base64: AAE=}
    expect: {closeCode: 4001, headers: {sec-websocket-protocol: chat.v1}}
  - name: stream
    protocol: sse
    request: {method: POST, path: /events, json: {after: 7}}
    expect: {events: [{event: created, id: "7", data: "", json: null}, {}]}
`)
	five := 5
	file := func(text string) *localFile {
		return &localFile{dir: dir, name: filepath.FromSlash(text), text: text}
	}
	want := []*testCase{
		{
			name: "call", protocol: protocolGRPC, repeat: 3,
			tls: &tlsFiles{sni: "api.shop.example", ca: file("./tls/ca.pem"), cert: file("tls/c.pem"), key: file("tls/k.pem")},
			req: request{
				path: "/shop.cart.v1.CartService/GetCart", headers: []header{{name: "x-tenant", value: "a"}},
				descriptors: file("./cart.binpb"), messages: []any{map[string]any{"cartId": "42"}, map[string]any{}},
			},
			exp: expect{status: 200, grpcStatus: &five, messages: []any{}, trailers: []header{{name: "x-cost", value: "1"}}},
		},
		{
			name: "session", protocol: protocolWebSocket, repeat: 1,
			req: request{path: "/ws?room=1", subprotocols: []string{"chat.v2", "chat.v1"}},
			steps: []sessionStep{
				{send: true, message: content{as: "text"}},
				{send: true, message: content{as: "json", json: map[string]any{"n": json.Number("1.50")}}},
				{message: content{as: "base64", bytes: []byte{0, 1}}},
			},
			exp: expect{status: 101, closeCode: 4001, headers: []header{{name: "sec-websocket-protocol", value: "chat.v1"}}},
		},
		{
			name: "stream", protocol: protocolSSE, repeat: 1,
			req: request{method: "POST", path: "/events", json: map[string]any{"after": json.Number("7")}, hasJSON: true},
			exp: expect{status: 200, events: []event{{event: new("created"), id: new("7"), data: new(""), hasJSON: true}, {}}},
		},
	}
	for i, got := range files[0].cases {
		if got.pos == (tree.Pos{}) || got.req.pos == (tree.Pos{}) || (got.tls != nil && got.tls.pos == (tree.Pos{})) {
			t.Errorf("case %s has no position of its protocol, its request or its tls", got.name)
		}
		got.pos, got.req.pos = tree.Pos{}, tree.Pos{}
		if got.tls != nil {
			got.tls.pos = tree.Pos{}
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("case %d\n%+v\nwant\n%+v", i, got, want[i])
		}
	}
}
