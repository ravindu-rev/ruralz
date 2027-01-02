// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// epoch is the fixed time of every invocation.
func epoch() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }

// still returns a clock that stays at epoch: what runs on it has all the time
// it takes, however slow the machine is.
func still() clock.Clock { return clocktest.New(epoch()) }

// result of one invocation.
type invocation struct {
	code           int
	stdout, stderr string
}

// execute runs ruralz test run args... on goos to its end, as a build that
// serves the milestone in progress runs it.
func execute(t *testing.T, goos string, args ...string) invocation {
	t.Helper()
	return executeWith(t, Options{Serves: milestone.Preview().Serves}, goos, args...)
}

// executeWith is execute with the options o, on a clock that stands still
// unless they have another.
func executeWith(t *testing.T, o Options, goos string, args ...string) invocation {
	t.Helper()
	if o.Clock == nil {
		o.Clock = still()
	}
	var stdout, stderr bytes.Buffer
	sio := command.NewIO(&stdout, &stderr, nil, epoch, goos)
	code := command.Execute(t.Context(), sio, "ruralz", Specs(o), append([]string{"test", "run"}, args...))
	return invocation{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// write writes content to name under dir, creating directories.
func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// seen is one request the target server received.
type seen struct {
	method, path, rawQuery, host string
	header                       http.Header
	body                         string
}

// targetServer answers by path and records every request.
type targetServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []seen
}

func newTargetServer(t *testing.T) *targetServer {
	t.Helper()
	ts := &targetServer{}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ts.mu.Lock()
		ts.reqs = append(ts.reqs, seen{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, host: r.Host, header: r.Header.Clone(), body: string(b)})
		ts.mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/orders/42":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Add("X-Tag", "a")
			w.Header().Add("X-Tag", "b")
			_, _ = io.WriteString(w, `{"order":{"id":"42","total":10.50,"items":[{"sku":"x"},{"sku":"y"}]},"extra":true}`)
		case "/api/v1/moved":
			w.Header().Set("Location", "/api/v1/orders/42")
			w.WriteHeader(http.StatusFound)
		case "/api/v1/echo":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "echo: "+string(b))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *targetServer) requests() []seen {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]seen(nil), ts.reqs...)
}

// passing is a case file whose cases all pass against targetServer.
//
//nolint:gosec // G101: a test case file naming a header file, not a credential
const passing = `format: ruralz.test.v1
name: orders
cases:
  - name: reads an order
    request:
      method: GET
      path: /orders/42?expand=items
      headers:
        host: api.shop.example
        authorization: {file: ./token}
    expect:
      status: 200
      headers:
        content-type: application/json
        X-Tag: a, b
      json:
        order: {id: "42", total: 10.5, items: [{sku: x}, {sku: y}]}
  - name: redirect is not followed
    request:
      method: GET
      path: /moved
    expect:
      status: 302
      headers:
        location: /api/v1/orders/42
  - name: echoes a json body
    request:
      method: POST
      path: /echo
      json: {a: 1}
    expect:
      bodyContains: 'echo: {"a":1}'
`

// TestTargetRun runs passing cases against --target: the case path joins
// the target's path, host sets the Host field, a header file is read
// without its final newline, a json body gets its Content-Type, a
// redirect is not followed, json is a subset match comparing numbers by
// value, and the output is one PASS line per case and the summary.
func TestTargetRun(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	write(t, dir, "token", "Bearer abc\n")
	file := write(t, dir, "orders.yaml", passing)
	r := execute(t, "linux", "--target", ts.srv.URL+"/api/v1/", file)
	want := "PASS " + file + ": reads an order\nPASS " + file + ": redirect is not followed\nPASS " + file + ": echoes a json body\n3/3 cases passed\n"
	if r.code != command.ExitOK || r.stdout != want {
		t.Fatalf("exit %d\n%s\nstderr %s\nwant\n%s", r.code, r.stdout, r.stderr, want)
	}
	reqs := ts.requests()
	if len(reqs) != 3 {
		t.Fatalf("server got %d requests", len(reqs))
	}
	first := reqs[0]
	if first.path != "/api/v1/orders/42" || first.rawQuery != "expand=items" || first.host != "api.shop.example" || first.header.Get("Authorization") != "Bearer abc" {
		t.Errorf("first request = %+v", first)
	}
	if third := reqs[2]; third.header.Get("Content-Type") != "application/json" || third.body != `{"a":1}` {
		t.Errorf("json request = %+v", third)
	}
}

// TestTargetFailuresAndJSON checks failing cases: every failure named,
// exit 1, and the JSON form one object per case.
func TestTargetFailuresAndJSON(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	file := write(t, dir, "fail.yaml", `format: ruralz.test.v1
name: failing
cases:
  - name: wrong everything
    request: {method: GET, path: /orders/42}
    expect:
      status: 201
      headers: {content-type: text/plain, x-missing: v}
      json: {order: {id: 42, items: [{sku: x}]}, absent: 1}
      bodyContains: nowhere
`)
	r := execute(t, "linux", "--target", ts.srv.URL+"/api/v1", file)
	if r.code != command.ExitNegative {
		t.Fatalf("exit %d, want 1\n%s%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{
		"FAIL " + file + ": wrong everything: status 200, want 201",
		`header content-type is "application/json", want "text/plain"`,
		`header x-missing missing, want "v"`,
		"json.absent missing",
		`json.order.id is "42", want 42`,
		"json.order.items has 2 elements, want 1",
		`body does not contain "nowhere"`,
		"0/1 cases passed",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	r = execute(t, "linux", "--target", ts.srv.URL+"/api/v1", "--output", "json", file)
	var got result
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &got); err != nil {
		t.Fatalf("JSON output %q: %v", r.stdout, err)
	}
	if got.File != file || got.Name != "failing" || got.Case != "wrong everything" || got.Passed || len(got.Failures) != 7 || got.Revision != "" {
		t.Errorf("JSON result = %+v", got)
	}
}

// TestLoadDirectory reads a directory recursively in lexical order,
// taking only case files.
func TestLoadDirectory(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	one := `format: ruralz.test.v1
name: %s
cases:
  - name: c
    request: {method: GET, path: /moved}
    expect: {status: 302}
`
	b := write(t, dir, "b/second.yml", strings.Replace(one, "%s", "second", 1))
	a := write(t, dir, "a.yaml", strings.Replace(one, "%s", "first", 1))
	write(t, dir, "values.yaml", "replicas: 3\n")
	write(t, dir, "notes.txt", "format: ruralz.test.v1\n")
	r := execute(t, "linux", "--target", ts.srv.URL+"/api/v1", dir)
	want := "PASS " + a + ": c\nPASS " + b + ": c\n2/2 cases passed\n"
	if r.code != command.ExitOK || r.stdout != want {
		t.Errorf("exit %d\n%s%s\nwant\n%s", r.code, r.stdout, r.stderr, want)
	}
	if r := execute(t, "linux", "--target", ts.srv.URL, filepath.Join(dir, "values.yaml")); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "not a case file") {
		t.Errorf("a named non-case file: exit %d %s", r.code, r.stderr)
	}
	empty := t.TempDir()
	if r := execute(t, "linux", "--target", ts.srv.URL, empty); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "no ruralz.test.v1 case file") {
		t.Errorf("no case files: exit %d %s", r.code, r.stderr)
	}
}

// TestInvalidCaseFiles prints every problem with its position and exits
// 2 before any case runs.
func TestInvalidCaseFiles(t *testing.T) {
	ts := newTargetServer(t)
	dir := t.TempDir()
	file := write(t, dir, "bad.yaml", `format: ruralz.test.v1
name: bad
extra: 1
cases:
  - name: c
    request: {method: "GE T", path: orders, body: x, json: {}}
    expect: {status: 999, bodyContains: x}
  - request: {method: GET, path: /x}
    expect: {}
`)
	r := execute(t, "linux", "--target", ts.srv.URL, file)
	if r.code != command.ExitNoResult || r.stdout != "" {
		t.Fatalf("exit %d stdout %q", r.code, r.stdout)
	}
	for _, want := range []string{
		file + `:3:1: unknown field "extra"`,
		`method "GE T" is not an HTTP method token`,
		"path must start with /",
		"a request holds at most one of body and json",
		"status must be an integer from 100 to 599",
		"name is required",
		"expect must be an object",
	} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	if n := len(ts.requests()); n != 0 {
		t.Errorf("%d cases ran despite the problems", n)
	}
}

// TestHeaderFilesStayInside: a header file is a path inside the case
// file's directory: an absolute or escaping path is a problem before any
// case runs, and a symbolic link leading outside fails its case without
// reading the file.
func TestHeaderFilesStayInside(t *testing.T) {
	ts := newTargetServer(t)
	outside := t.TempDir()
	write(t, outside, "secret", "runner secret")
	dir := t.TempDir()
	for _, p := range []string{filepath.Join(outside, "secret"), "../secret"} {
		file := write(t, dir, "bad.yaml", `format: ruralz.test.v1
name: bad
cases:
  - name: c
    request:
      method: GET
      path: /moved
      headers: {authorization: {file: '`+p+`'}}
    expect: {status: 302}
`)
		r := execute(t, "linux", "--target", ts.srv.URL+"/api/v1", file)
		if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "must be a path inside the case file's directory") {
			t.Errorf("file %q: exit %d stderr %q", p, r.code, r.stderr)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	file := write(t, dir, "link.yaml", `format: ruralz.test.v1
name: link
cases:
  - name: c
    request:
      method: GET
      path: /moved
      headers: {authorization: {file: ./link}}
    expect: {status: 302}
`)
	r := execute(t, "linux", "--target", ts.srv.URL+"/api/v1", file)
	if r.code != command.ExitNegative || !strings.Contains(r.stdout, "FAIL "+file+": c: header authorization:") {
		t.Errorf("symlink out: exit %d stdout %q", r.code, r.stdout)
	}
	for _, req := range ts.requests() {
		if strings.Contains(req.header.Get("Authorization"), "runner secret") {
			t.Error("a file outside the case file's directory reached the target")
		}
	}
}

// TestUsage checks the flag rules.
func TestUsage(t *testing.T) {
	dir := t.TempDir()
	file := write(t, dir, "c.yaml", passing)
	for _, tc := range []struct {
		name string
		goos string
		args []string
		want string
	}{
		{"neither", "linux", []string{file}, "one of --bundle and --target is required"},
		{"both", "linux", []string{"--bundle", dir, "--target", "http://127.0.0.1:1", file}, "exclude each other"},
		{"bad target", "linux", []string{"--target", "ftp://x", file}, `--target "ftp://x" is neither an http or https URL without query or fragment nor mqtt://HOST[:PORT] or mqtts://HOST[:PORT]`},
		{"target with a query", "linux", []string{"--target", "http://x/?a=1", file}, "is neither an http or https URL"},
		{"target without a host", "linux", []string{"--target", "mqtt://:1883", file}, "nor mqtt://HOST[:PORT]"},
		{"target for devices with a path", "linux", []string{"--target", "mqtt://x/a", file}, "nor mqtt://HOST[:PORT]"},
		{"target for devices with a user", "linux", []string{"--target", "mqtts://u:p@x", file}, "nor mqtt://HOST[:PORT]"},
		{"target for devices with a query", "linux", []string{"--target", "mqtt://x?", file}, "nor mqtt://HOST[:PORT]"},
		{"target for devices with a fragment", "linux", []string{"--target", "mqtt://x#a", file}, "nor mqtt://HOST[:PORT]"},
		{"launch flag with target", "linux", []string{"--target", "http://127.0.0.1:1", "--ruralzd", "/x", file}, "--ruralzd needs --bundle"},
		{"control with target", "linux", []string{"--target", "http://127.0.0.1:1", "--control", "https://control.example:8090", file}, "--control needs --bundle"},
		{"token file with target", "linux", []string{"--target", "http://127.0.0.1:1", "--token-file", "/x", file}, "--token-file needs --bundle"},
		{"CA file with target", "linux", []string{"--target", "http://127.0.0.1:1", "--ca-file", "/x", file}, "--ca-file needs --bundle"},
		{"memory State Store with target", "linux", []string{"--target", "http://127.0.0.1:1", "--memory-state-store", file}, "--memory-state-store needs --bundle"},
		{"control that serves nothing", "linux", []string{"--bundle", dir, "--control", "https://control.example:8090", "--token-file", "/x", file}, "--control"},
		{"bundle on windows", "windows", []string{"--bundle", dir, file}, "--bundle is not planned on windows"},
		{"env without environments", "linux", []string{"--bundle", dir, "--env", "staging", file}, "--env needs --environments"},
		{"no cases", "linux", []string{"--target", "http://127.0.0.1:1"}, "CASES"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execute(t, tc.goos, tc.args...)
			if r.code != command.ExitNoResult || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("exit %d stderr %q, want 2 and %q", r.code, r.stderr, tc.want)
			}
		})
	}
}

// TestTargetsThatABuildDoesNotServe: a build without cases that are messages
// refuses a target for devices with the tag of the track that delivers them, and
// speaks of no such target otherwise.
func TestTargetsThatABuildDoesNotServe(t *testing.T) {
	file := write(t, t.TempDir(), "c.yaml", passing)
	o := Options{Serves: milestone.Serving{Release: 3}.Serves}
	for target, want := range map[string]string{
		"mqtt://127.0.0.1":  `--target "mqtt://127.0.0.1": an mqtt or mqtts URL is Planned (M4: Event ingress)`,
		"mqtts://127.0.0.1": `--target "mqtts://127.0.0.1": an mqtt or mqtts URL is Planned (M4: Event ingress)`,
		"ftp://x":           `--target "ftp://x" is not an http or https URL without query or fragment`,
	} {
		if r := executeWith(t, o, "linux", "--target", target, file); r.code != command.ExitNoResult || !strings.Contains(r.stderr, want+"\n") {
			t.Errorf("--target %s: exit %d stderr %q, want 2 and %q", target, r.code, r.stderr, want)
		}
	}
}

// TestHelp checks that the help says where cases with tls and those that are
// messages go in a build that sends them, and nothing of them in any other.
func TestHelp(t *testing.T) {
	const bundleFlag, targetFlag = "Launch a local ruralzd on this Bundle and send the cases to its first http listener", "Send the cases to this http or https URL"
	for _, tc := range []struct {
		name          string
		serves        func(milestone.Item) bool
		tls, messages bool
		want          []string
	}{
		{"a build that serves messages", milestone.Preview().Serves, true, true, []string{
			bundleFlag + ", those with tls to its first https one, and messages to its first mqtt or mqtts one or its event sources\n",
			targetFlag + ", or mqtt cases to this mqtt or mqtts one\n",
			"its event sources, which then connect to no broker. Prints one line per",
		}},
		{"a build that serves tls", milestone.Serving{Release: 3}.Serves, true, false, []string{
			bundleFlag + ", those with tls to its first https one\n", targetFlag + "\n",
			"listener, and those with tls on its first https one. Prints one line per",
		}},
		{"a build that does not", func(milestone.Item) bool { return false }, false, false, []string{
			bundleFlag + "\n", targetFlag + "\n", "listener. Prints one line per case",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := executeWith(t, Options{Serves: tc.serves}, "linux", "--help")
			if r.code != command.ExitOK || strings.Contains(r.stdout, "tls") != tc.tls || strings.Contains(r.stdout, "mqtt") != tc.messages {
				t.Errorf("exit %d, help\n%s", r.code, r.stdout)
			}
			for _, want := range tc.want {
				if !strings.Contains(r.stdout, want) {
					t.Errorf("help\n%s\nlacks %q", r.stdout, want)
				}
			}
		})
	}
}

// TestBundleEnvironmentOfControl: --bundle renders for the --env of Ruralz
// Control where no --environments file is given: the values of that
// Environment decide whether the Bundle is valid, before anything is
// launched, and a refusal exits 2.
func TestBundleEnvironmentOfControl(t *testing.T) {
	dir := t.TempDir()
	file := write(t, dir, "c.yaml", passing)
	write(t, dir, "bundle/ruralz.yaml", `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec: {listeners: [{name: http, protocol: http, port: 8080}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: moved}
spec: {match: {path: {prefix: "${OLD_PREFIX}"}}, redirect: {status: 308, prefix: /new}}
`)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctl := resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/environments/staging": resttest.JSON(http.StatusOK, `{"name":"staging","spec":{"variables":{"OLD_PREFIX":"no-slash"}}}`),
		"GET /api/v1/environments/prod":    resttest.Problem(http.StatusNotFound, "RZ-CP-025", "no Environment prod"),
	})
	for _, tc := range []struct {
		env  string
		code int
		want string
	}{
		{"staging", command.ExitNegative, "Route/moved"},
		{"prod", command.ExitNoResult, "ruralz test run: RZ-CP-025: no Environment prod\n"},
	} {
		r := execute(t, "linux", append([]string{"--bundle", filepath.Join(dir, "bundle"), "--env", tc.env, "--ruralzd", exe, file}, ctl.Args()...)...)
		if r.code != tc.code || r.stdout != "" || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("--env %s: exit %d, stdout %q, stderr %q; want %d and %q", tc.env, r.code, r.stdout, r.stderr, tc.code, tc.want)
		}
	}
	if got, want := ctl.Lines(), []string{"GET /api/v1/environments/staging", "GET /api/v1/environments/prod"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// TestSubset checks the json subset rules.
func TestSubset(t *testing.T) {
	n := func(s string) json.Number { return json.Number(s) }
	for _, tc := range []struct {
		name      string
		want, got any
		ok        bool
	}{
		{"extra members", map[string]any{"a": n("1")}, map[string]any{"a": n("1.0"), "b": true}, true},
		{"number value", n("1e2"), n("100"), true},
		{"number differs", n("1"), n("2"), false},
		{"array length", []any{n("1")}, []any{n("1"), n("2")}, false},
		{"array elements", []any{map[string]any{"x": "y"}}, []any{map[string]any{"x": "y", "z": nil}}, true},
		{"null", nil, nil, true},
		{"type", "1", n("1"), false},
	} {
		if got := len(secrets(nil).subset("json", tc.want, tc.got)) == 0; got != tc.ok {
			t.Errorf("%s: subset = %v, want %v", tc.name, got, tc.ok)
		}
	}
}
