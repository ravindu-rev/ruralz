// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// roundTripper is a transport over a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// scriptedBody is a response body whose reads each run the next of its
// functions, which return what comes; then it is at its end.
type scriptedBody struct{ reads []func() (string, error) }

func (b *scriptedBody) Read(p []byte) (int, error) {
	if len(b.reads) == 0 {
		return 0, io.EOF
	}
	read := b.reads[0]
	b.reads = b.reads[1:]
	part, err := read()
	return copy(p, part), err
}

func (*scriptedBody) Close() error { return nil }

// targetAt returns the target base with the time of clk.
func targetAt(t *testing.T, base string, clk clock.Clock) *target {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	tg := newTarget(addresses{plain: u, secure: u, mqtt: u, mqtts: u}, clk, nil)
	t.Cleanup(tg.close)
	return tg
}

// through makes every case without tls go through rt.
func (t *target) through(rt http.RoundTripper) *target {
	for _, p := range []protocol{protocolHTTP, protocolGRPC, protocolWebSocket} {
		t.clients[p] = &client{Client: &http.Client{Transport: rt}, conns: &connections{}}
	}
	return t
}

// failures runs the one case of the case file content, in dir, against tg.
func failures(t *testing.T, tg *target, dir, content string) []string {
	t.Helper()
	return tg.runCase(t.Context(), load(t, dir, content)[0].cases[0])
}

// check fails the test unless a case ended as want: nil for a passed one.
func check(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("failures\n%q\nwant\n%q", got, want)
	}
}

// TestLateAnswersFail checks that what comes once the time of a run is up
// meets no expectation, though it matches them all: an answer, the end of a
// body, an event and the end of a call.
func TestLateAnswersFail(t *testing.T) {
	const (
		httpCase = "{name: c, request: {method: GET, path: /x}, expect: {status: 200, bodyContains: part}}"
		sseCase  = "{name: c, protocol: sse, request: {method: GET, path: /x}, expect: {events: [{data: a}, {data: b}]}}"
		grpcCase = "{name: c, protocol: grpc, request: {path: /a.B/C}}"
		wsCase   = "{name: c, protocol: websocket, request: {path: /ws}}"
	)
	frame := "\x00\x00\x00\x00\x00"
	for _, tc := range []struct {
		name, one string
		status    int
		header    http.Header
		// early answers after the time is up, reads are those of the body
		// with late, which lets the time run out.
		early bool
		reads func(late func(part string, err error) func() (string, error)) []func() (string, error)
		want  string
	}{
		{name: "an http response", one: httpCase, status: 200, early: true, want: "no response within 30s"},
		{
			name: "an http body that ends with the time", one: httpCase, status: 200,
			reads: func(late func(string, error) func() (string, error)) []func() (string, error) {
				return []func() (string, error){late("part", io.EOF)}
			},
			want: "the response body did not end within 30s",
		},
		{
			name: "the first event", one: sseCase, status: 200, header: http.Header{"Content-Type": {"text/event-stream"}},
			reads: func(late func(string, error) func() (string, error)) []func() (string, error) {
				return []func() (string, error){late("data: a\n\ndata: b\n\n", nil)}
			},
			want: "0 of 2 events came within 30s",
		},
		{
			name: "the second event", one: sseCase, status: 200, header: http.Header{"Content-Type": {"text/event-stream"}},
			reads: func(late func(string, error) func() (string, error)) []func() (string, error) {
				return []func() (string, error){func() (string, error) { return "data: a\n\n", nil }, late("data: b\n\n", nil)}
			},
			want: "1 of 2 events came within 30s",
		},
		{
			name: "the end of a call", one: grpcCase, status: 200, header: http.Header{"Content-Type": {"application/grpc"}},
			reads: func(late func(string, error) func() (string, error)) []func() (string, error) {
				return []func() (string, error){func() (string, error) { return frame, nil }, late("", io.EOF)}
			},
			want: "the response did not end within 30s, after 1 message",
		},
		{name: "a gRPC response", one: grpcCase, status: 200, early: true, want: "no response within 30s"},
		{name: "a WebSocket handshake", one: wsCase, status: 101, early: true, want: "no response within 30s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			tg := targetAt(t, "https://gateway.example", clk).through(roundTripper(func(r *http.Request) (*http.Response, error) {
				if tc.early {
					clk.Advance(RequestTimeout)
				}
				body := &scriptedBody{}
				if tc.reads != nil {
					body.reads = tc.reads(func(part string, err error) func() (string, error) {
						return func() (string, error) {
							clk.Advance(RequestTimeout)
							return part, err
						}
					})
				}
				header := tc.header.Clone()
				if header == nil {
					header = http.Header{}
				}
				return &http.Response{
					StatusCode: tc.status, ProtoMajor: 2, Header: header, Body: body, ContentLength: -1, Request: r,
					Trailer: http.Header{"Grpc-Status": {"0"}},
				}, nil
			}))
			check(t, failures(t, tg, t.TempDir(), caseFileOf(tc.one)), tc.want)
		})
	}
}

// TestTheTimeEndsARequest checks that RequestTimeout ends a run against a
// target that never answers, whatever its protocol.
func TestTheTimeEndsARequest(t *testing.T) {
	arrived := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	for name, one := range map[string]string{
		"http":      "{name: c, request: {method: GET, path: /x}, expect: {status: 200}}",
		"sse":       "{name: c, protocol: sse, request: {method: GET, path: /x}}",
		"grpc":      "{name: c, protocol: grpc, request: {path: /a.B/C}}",
		"websocket": "{name: c, protocol: websocket, request: {path: /ws}}",
	} {
		t.Run(name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			advanced := make(chan struct{})
			go func() {
				defer close(advanced)
				<-arrived
				clk.Advance(RequestTimeout)
			}()
			check(t, failures(t, targetAt(t, srv.URL, clk), t.TempDir(), caseFileOf(one)), "no response within 30s")
			<-advanced
		})
	}
}

// TestACanceledRunReportsNoCase checks that a run whose context ends during a
// case ends with that cause, and reports neither that case nor a later one.
func TestACanceledRunReportsNoCase(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/second" {
			cancel()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	files := load(t, t.TempDir(), `format: ruralz.test.v1
name: n
cases:
  - {name: first, request: {method: GET, path: /first}, expect: {status: 200}}
  - {name: second, request: {method: GET, path: /second}, expect: {status: 200}}
  - {name: third, request: {method: GET, path: /third}, expect: {status: 200}}
`)
	var reported []string
	_, err := targetAt(t, srv.URL, still()).run(ctx, files, func(r result) error {
		reported = append(reported, r.Case)
		return nil
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(reported, []string{"first"}) {
		t.Errorf("run = %v with the reports %q, want canceled after first", err, reported)
	}
}

// TestRepeat checks that a case with repeat runs as often as it says while its
// runs meet expect, and ends at the first that does not, which the failures
// name.
func TestRepeat(t *testing.T) {
	served := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cases run one after another, so no two requests come together.
		served[r.URL.Path]++
		if r.URL.Path == "/limited" && served[r.URL.Path] > 3 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(srv.Close)
	file := write(t, t.TempDir(), "cases.yaml", `format: ruralz.test.v1
name: n
cases:
  - {name: always, repeat: 20, request: {method: GET, path: /open}, expect: {status: 200}}
  - {name: once, repeat: 1, request: {method: GET, path: /open}, expect: {status: 404}}
  - {name: limited, repeat: 100, request: {method: GET, path: /limited}, expect: {status: 200, headers: {x-left: "0"}}}
  - {name: after, request: {method: GET, path: /limited}, expect: {status: 429}}
`)
	r := execute(t, "linux", "--target", srv.URL, file)
	want := "PASS " + file + ": always\n" +
		"FAIL " + file + ": once: status 200, want 404\n" +
		"FAIL " + file + `: limited: run 1 of 100: header x-left missing, want "0"` + "\n" +
		"FAIL " + file + ": after: status 200, want 429\n1/4 cases passed\n"
	if r.code != command.ExitNegative || r.stdout != want {
		t.Errorf("exit %d\n%s%s\nwant\n%s", r.code, r.stdout, r.stderr, want)
	}
	if served["/open"] != 21 || served["/limited"] != 2 {
		t.Errorf("requests %v, want 21 of /open and 2 of /limited", served)
	}
	clear(served)
	write(t, filepath.Dir(file), "cases.yaml", caseFileOf("{name: limited, repeat: 100, request: {method: GET, path: /limited}, expect: {status: 200}}"))
	r = execute(t, "linux", "--target", srv.URL, "--output", "json", file)
	var got result
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("JSON output %q: %v", r.stdout, err)
	}
	check(t, got.Failures, "run 4 of 100: status 429, want 200")
	if served["/limited"] != 4 {
		t.Errorf("the case sent %d requests, want 4", served["/limited"])
	}
}

// TestBodiesAreBounded checks that a case holds no more of a response body
// than its bound, 64 MiB, and reads none of a body it expects nothing of.
func TestBodiesAreBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/endless" {
			for {
				if _, err := io.WriteString(w, strings.Repeat("x", 1<<10)); err != nil {
					return
				}
			}
		}
		_, _ = io.WriteString(w, `"`+strings.TrimPrefix(r.URL.Path, "/")+`"`) //nolint:gosec // G705: the answer of a test's server.
	}))
	t.Cleanup(srv.Close)
	tg := targetAt(t, srv.URL, still())
	if tg.held != 64<<20 || formatSize(tg.held) != "64 MiB" {
		t.Errorf("a case holds %d bytes, %s, want 64 MiB", tg.held, formatSize(tg.held))
	}
	tg.held = 8
	dir := t.TempDir()
	check(t, failures(t, tg, dir, caseFileOf("{name: c, request: {method: GET, path: /123456}, expect: {json: '123456'}}")))
	check(t, failures(t, tg, dir, caseFileOf("{name: c, request: {method: GET, path: /1234567}, expect: {json: '1234567'}}")),
		"the response body is larger than 8 bytes")
	check(t, failures(t, tg, dir, caseFileOf("{name: c, request: {method: GET, path: /endless}, expect: {status: 201, bodyContains: x}}")),
		"status 200, want 201", "the response body is larger than 8 bytes")
	check(t, failures(t, tg, dir, caseFileOf("{name: c, request: {method: GET, path: /endless}, expect: {status: 200}}")))
}

// TestBodyIsOneJSONValue checks that expect.json refuses a body that holds
// anything after its first value, a stray bracket included.
func TestBodyIsOneJSONValue(t *testing.T) {
	bodies := map[string]string{
		"/value": " {\"a\": 1}\r\n", "/two": `{"a": 1} {"a": 1}`, "/brace": `{"a": 1}}`, "/bracket": `{"a": 1}]`,
		"/word": `{"a": 1}x`, "/none": "", "/cut": `{"a": 1`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, bodies[r.URL.Path])
	}))
	t.Cleanup(srv.Close)
	for path := range bodies {
		t.Run(path, func(t *testing.T) {
			want := []string{"body is not one JSON value"}
			if path == "/value" {
				want = nil
			}
			check(t, failures(t, targetAt(t, srv.URL, still()), t.TempDir(),
				caseFileOf("{name: c, request: {method: GET, path: "+path+"}, expect: {json: {a: 1}}}")), want...)
		})
	}
}

// TestRequestBody checks what an http and an sse case send: body as it is, and
// json without the escapes of HTML and with its type, which a header changes.
func TestRequestBody(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	for _, tc := range []struct{ name, one, body, contentType string }{
		{"body", "{name: c, request: {method: PUT, path: /x, body: \"a\\n\"}, expect: {status: 404}}", "a\n", ""},
		{"json", "{name: c, request: {method: PUT, path: /x, json: {q: a<b&c}}, expect: {status: 404}}", `{"q":"a<b&c"}`, "application/json"},
		{"json null", "{name: c, request: {method: PUT, path: /x, json: null}, expect: {status: 404}}", "null", "application/json"},
		{"json with a type", "{name: c, request: {method: PUT, path: /x, json: [1], headers: {content-type: application/merge-patch+json}}, expect: {status: 404}}", "[1]", "application/merge-patch+json"},
		{"json of sse", "{name: c, protocol: sse, request: {method: POST, path: /x, json: {stream: true}}, expect: {status: 404}}", `{"stream":true}`, "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, ts.srv.URL, still()), dir, caseFileOf(tc.one)))
			reqs := ts.requests()
			if got := reqs[len(reqs)-1]; got.body != tc.body || got.header.Get("Content-Type") != tc.contentType {
				t.Errorf("the target got %q of type %q, want %q of type %q", got.body, got.header.Get("Content-Type"), tc.body, tc.contentType)
			}
		})
	}
}

// TestSecretsStayOutOfFailures checks that a failure never repeats the value
// of a header read from a file, wherever the target repeats it: it names the
// file. The credential of an Authorization header is as secret as the whole.
func TestSecretsStayOutOfFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		_, credential, _ := strings.Cut(auth, " ")
		w.Header().Set("X-Echo", auth)
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]any{
			"token": credential, "note": "got " + auth + ", key " + r.Header.Get("X-Key"), credential: "name", "list": []string{credential},
		})
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "secrets/token", "Bearer s3cr3t-token\r\n")
	write(t, dir, "key", "s3cr3t")
	got := failures(t, targetAt(t, srv.URL, still()), dir, caseFileOf(
		"{name: c, request: {method: GET, path: /x, headers: {authorization: {file: ./secrets/token}, x-key: {file: key}}}, "+
			"expect: {headers: {x-echo: none}, json: {token: a, note: b, list: 1}}}"))
	check(t, got,
		`header x-echo is "{file: ./secrets/token}", want "none"`,
		`json.list is ["{file: ./secrets/token}"], want 1`,
		`json.note is "got {file: ./secrets/token}, key {file: key}", want "b"`,
		`json.token is "{file: ./secrets/token}", want "a"`)
}

// TestNumbersHideSecrets checks that a secret made of digits stays out of a
// failure when the target repeats it as a number.
func TestNumbersHideSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pin := r.Header.Get("X-Pin")
		_, _ = io.WriteString(w, `{"pin": `+pin+`, "pins": [`+pin+`, 7], "order": 9`+pin+`.50, "count": 12}`) //nolint:gosec // G705: the answer of a test's server.
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "pin", "123456\n")
	const one = "{name: c, request: {method: GET, path: /x, headers: {x-pin: {file: pin}}}, expect: {json: %s}}"
	tg := targetAt(t, srv.URL, still())
	check(t, failures(t, tg, dir, caseFileOf(fmt.Sprintf(one, "{pin: 1, pins: a, order: 2, count: 3}"))),
		"json.count is 12, want 3",
		`json.order is "9{file: pin}.50", want 2`,
		`json.pin is "{file: pin}", want 1`,
		`json.pins is ["{file: pin}",7], want "a"`)
	check(t, failures(t, tg, dir, caseFileOf(fmt.Sprintf(one, "{pin: 123456, pins: [123456, 7.0]}"))))
}

// TestWhiteSpaceAroundASecret checks that a value is hidden as the target
// repeats it: HTTP takes the white space around it away on the way there.
func TestWhiteSpaceAroundASecret(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]string{"got": "<" + r.Header.Get("X-Key") + r.Header.Get("Authorization") + ">"})
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	for _, tc := range []struct{ name, header, content, want string }{
		{"a line break", "x-key", "s3cr3t\r\n", "<{file: key}>"},
		{"a space before a line break", "x-key", "s3cr3t \r\n", "<{file: key}>"},
		{"tabs and spaces on both sides", "x-key", "\t s3cr3t \t\n", "<{file: key}>"},
		{"a credential", "authorization", " Bearer  s3cr3t \n", "<{file: key}>"},
		{"spaces alone", "x-key", "   ", "<>"},
		{"a line break alone", "x-key", "\r\n", "<>"},
		{"nothing", "x-key", "", "<>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "key", tc.content)
			check(t, failures(t, targetAt(t, srv.URL, still()), dir, caseFileOf(
				"{name: c, request: {method: GET, path: /x, headers: {"+tc.header+": {file: key}}}, expect: {json: {got: a}}}")),
				`json.got is "`+tc.want+`", want "a"`)
		})
	}
}

// TestSecretsThatJSONEscapes checks that a secret stays out of a text in which
// the target spells it as a JSON string does, whichever escapes it chose.
func TestSecretsThatJSONEscapes(t *testing.T) {
	const key = "a\"b\\c/d&\u00e9"
	s := secrets(nil).with("x-key", key, &localFile{text: "key"})
	for name, spelled := range map[string]string{
		"as it is":           `{"key":"` + key + `"`,
		"the least escapes":  `{"note": {"key": "a\"b\\c/d&\u00e9"}, "n": 1.50}`,
		"every escape":       `["\u0061\u0022b\u005cc\/d\u0026\u00E9"]`,
		"JSON in a string":   `{"inner": "{\"key\":\"a\\\"b\\\\c/d&\u00e9\"}"}`,
		"a name of a member": `{"a\"b\\c/d&\u00e9": true}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := s.hide(spelled)
			if strings.Count(got, "{file: key}") != 1 || strings.Contains(got, "d&") || strings.Contains(got, "u0026") {
				t.Errorf("hide = %s, want {file: key} in the place of the secret", got)
			}
		})
	}
	const other = `{"key": "a\"b", "n": 1.50}`
	if got := s.hide(other); got != other {
		t.Errorf("hide = %s, want the text without a secret as it is, %s", got, other)
	}
}

// TestHeaderFiles checks which files a header value comes from: a regular file
// of at most 64 MiB, without one final newline, read once for every run.
func TestHeaderFiles(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	write(t, dir, "value", "a\n\n")
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(write(t, dir, "big", ""), maxHeld+1); err != nil {
		t.Fatal(err)
	}
	header := func(file string) string {
		return caseFileOf("{name: c, repeat: 2, request: {method: GET, path: /x, headers: {x-value: {file: " + file + "}}}, expect: {status: 404}}")
	}
	tg := targetAt(t, ts.srv.URL, still())
	check(t, failures(t, tg, dir, header("./folder")), "header x-value: ./folder is no regular file")
	check(t, failures(t, tg, dir, header("big")), "header x-value: big is larger than 64 MiB")
	got := failures(t, tg, dir, header("missing"))
	if len(got) != 1 || !strings.HasPrefix(got[0], "header x-value: ") || strings.Contains(got[0], "run 1") {
		t.Errorf("a missing file: %q, want one failure of the header before any run", got)
	}
	if n := len(ts.requests()); n != 0 {
		t.Fatalf("%d requests went out without their header", n)
	}
	write(t, dir, "value", "a\r\n")
	check(t, failures(t, tg, dir, header("value")))
	for _, r := range ts.requests() {
		if v := r.header.Get("X-Value"); v != "a" {
			t.Errorf("the header is %q, want a", v)
		}
	}
}

// TestPathThatFormsNoURL checks that the failure names the case's path and
// keeps the target's password out.
func TestPathThatFormsNoURL(t *testing.T) {
	tg := targetAt(t, "http://user:s3cr3t@127.0.0.1:1/base", still())
	check(t, failures(t, tg, t.TempDir(), caseFileOf("{name: c, request: {method: GET, path: /%zz}, expect: {status: 200}}")),
		`path "/%zz" does not form a URL: invalid URL escape "%zz"`)
}

// TestTransportErrors checks the failure of a request without a response: it
// says why, and keeps the target's password out.
func TestTransportErrors(t *testing.T) {
	tg := targetAt(t, "http://user:s3cr3t@gateway.example", still()).through(roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	}))
	for name, tc := range map[string]struct{ one, want string }{
		"http":      {"{name: c, request: {method: GET, path: /x}, expect: {status: 200}}", `request failed: Get "http://user:***@gateway.example/x": connection refused`},
		"sse":       {"{name: c, protocol: sse, request: {method: GET, path: /x}}", `request failed: Get "http://user:***@gateway.example/x": connection refused`},
		"grpc":      {"{name: c, protocol: grpc, request: {path: /a.B/C}}", `request failed: Post "http://user:***@gateway.example/a.B/C": connection refused`},
		"websocket": {"{name: c, protocol: websocket, request: {path: /ws}}", `request failed: Get "http://user:***@gateway.example/ws": connection refused`},
	} {
		t.Run(name, func(t *testing.T) {
			check(t, failures(t, tg, t.TempDir(), caseFileOf(tc.one)), tc.want)
		})
	}
}

// TestResultsPrintOnOneLine checks that a case name with an escape sequence and
// a line break, and a target that sends them, print no line of their own.
func TestResultsPrintOnOneLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"note":"\u001b[2K\r\nPASS","b\u001b[2K\nPASS":1}`)
	}))
	t.Cleanup(srv.Close)
	const forged = `\e[2K\r\nPASS x: y`
	file := write(t, t.TempDir(), "cases.yaml", `format: ruralz.test.v1
name: n
cases:
  - {name: "a`+forged+`", request: {method: GET, path: /x}, expect: {status: 200}}
  - {name: "b`+forged+`", request: {method: GET, path: /x}, expect: {json: {note: a, "c`+forged+`": 1}}}
`)
	want := "PASS " + file + ": a\ufffd[2K\ufffd\ufffdPASS x: y\n" +
		"FAIL " + file + ": b\ufffd[2K\ufffd\ufffdPASS x: y: json.c\ufffd[2K\ufffd\ufffdPASS x: y missing; " +
		`json.note is "\u001b[2K\r\nPASS", want "a"` + "\n1/2 cases passed\n"
	if r := execute(t, "linux", "--target", srv.URL, file); r.stdout != want {
		t.Errorf("text output\n%q\nwant\n%q", r.stdout, want)
	}
}

// TestOutputOfUnprintableText checks that text output cannot drive the
// terminal, whatever the target or the case file says, and that JSON output
// carries it as received.
func TestOutputOfUnprintableText(t *testing.T) {
	const reversed = "a\u202eb"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"note":"`+reversed+`"}`)
	}))
	t.Cleanup(srv.Close)
	file := write(t, t.TempDir(), "cases.yaml", `format: ruralz.test.v1
name: n
cases:
  - {name: "passes `+reversed+`", request: {method: GET, path: /x}, expect: {status: 200}}
  - {name: "fails `+reversed+`", request: {method: GET, path: /x}, expect: {json: {note: b}}}
`)
	want := "PASS " + file + ": passes a\ufffdb\nFAIL " + file + ": fails a\ufffdb: json.note is \"a\ufffdb\", want \"b\"\n1/2 cases passed\n"
	if r := execute(t, "linux", "--target", srv.URL, file); r.stdout != want {
		t.Errorf("text output %q, want %q", r.stdout, want)
	}
	r := execute(t, "linux", "--target", srv.URL, "--output", "json", file)
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	var passed, failed result
	if err := errors.Join(dec.Decode(&passed), dec.Decode(&failed)); err != nil {
		t.Fatalf("JSON output %q: %v", r.stdout, err)
	}
	if passed.Case != "passes "+reversed || !passed.Passed || failed.Case != "fails "+reversed ||
		!slices.Equal(failed.Failures, []string{`json.note is "` + reversed + `", want "b"`}) {
		t.Errorf("JSON output %+v and %+v", passed, failed)
	}
}
