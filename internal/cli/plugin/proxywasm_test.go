// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// filterProject is a plugin.yaml of a filter, with the line that says where its module
// comes from.
func filterProject(from, phases, caps string) string {
	return "format: ruralz.plugin-project.v1\nname: demo\n" + from + "\nabi: proxy-wasm\nphases: " + phases + "\ncapabilities: " + caps + "\n"
}

// headerFilter is a filter that sets x-filter in the headers of a request, and answers
// 403 to a body, which it logs. It imports functions that a Node does not serve.
func headerFilter() []byte {
	g := ht.NewFilter("0.2.1", "proxy_add_header_map_value", "proxy_get_buffer_bytes", "proxy_send_local_response", "proxy_log", "proxy_http_call", "proxy_register_shared_queue")
	body := g.Out()
	g.On("proxy_on_request_headers", nil, g.Drop("proxy_add_header_map_value", 0, "x-filter", "yes"), ht.I32Const(0))
	g.On("proxy_on_request_body", nil,
		g.Drop("proxy_get_buffer_bytes", 0, 0, ht.LocalGet(1), body),
		g.Drop("proxy_log", 2, ht.Addr(uint32(body)), ht.I32Load(0), ht.Addr(uint32(body)+4), ht.I32Load(0)),
		g.Drop("proxy_send_local_response", 403, "denied", "no bodies", ht.Pairs(), -1),
		ht.I32Const(1))
	return g.Encode()
}

// TestFilterProjectProblems: what plugin.yaml may hold with each ABI, every problem at
// its position, with exit code 2.
func TestFilterProjectProblems(t *testing.T) {
	const phases, caps = "[onRequestHeaders]", "[]"
	native := strings.Replace(project(phases, caps), "language: rust", "module: demo.wasm", 1)
	for _, tc := range []struct {
		name string
		// release is the milestone the build serves, M4 for 0.
		release    int
		body, want string
	}{
		{name: "the ABI in a release that does not serve it", release: 3, body: filterProject("language: rust", phases, caps), want: "4:6: abi proxy-wasm is Planned (M4: Traffic and Plugins)\n"},
		{name: "an unknown ABI", body: strings.Replace(project(phases, caps), "ruralz.plugin.v1", "ruralz.plugin.v2", 1), want: "4:6: abi must be ruralz.plugin.v1 or proxy-wasm\n"},
		{name: "an unknown ABI in a release without filters", release: 3, body: strings.Replace(project(phases, caps), "ruralz.plugin.v1", "ruralz.plugin.v2", 1), want: "4:6: abi must be ruralz.plugin.v1\n"},
		{name: "a module of Plugin ABI v1", body: native, want: "3:9: module is for a project of abi proxy-wasm\n"},
		{name: "a module beside a language", body: filterProject("module: demo.wasm\nlanguage: rust", phases, caps), want: "3:9: module names a filter that is built already, in place of language\n"},
		{name: "a module outside the project", body: filterProject("module: ../demo.wasm", phases, caps), want: `3:9: module "../demo.wasm" is no path inside the project` + "\n"},
		{name: "a module that is no text", body: filterProject("module: 7", phases, caps), want: "3:9: module must be a non-empty string\n"},
		{name: "neither a language nor a module", body: filterProject("limits: {}", phases, caps), want: "1:1: language is required, or module for a filter that is built already\n"},
		{name: "no language and an unknown ABI", body: "format: ruralz.plugin-project.v1\nname: demo\nabi: x\nphases: " + phases + "\n", want: "1:1: language is required\n"},
		{name: "a language without an SDK of the ABI", body: filterProject("language: typescript", phases, caps), want: "3:11: a filter of abi proxy-wasm is written in rust or go, and another toolchain's is named by module\n"},
		{
			name: "a key of the host", body: filterProject("language: rust", phases, caps) + "configSchema:\n  properties:\n    k: {x-ruralz-key: {algorithm: HS256, operations: [hmac]}}\n",
			want: "8:3: configSchema: x-ruralz-key at config.k: ",
		},
		{
			name: "a config as text for a guest of Plugin ABI v1", body: project(phases, caps) + "configSchema:\n  additionalProperties: false\n  properties:\n    rules: {type: string, x-ruralz-raw: true}\n",
			want: "8:3: configSchema: x-ruralz-raw at config.rules: ",
		},
		{name: "a root ID for a guest of Plugin ABI v1", body: project(phases, caps) + "rootId: deny\n", want: "7:9: rootId is for a project of abi proxy-wasm\n"},
		{name: "a root ID before the ABI that has none", body: "rootId: deny\n" + project(phases, caps), want: "1:9: rootId is for a project of abi proxy-wasm\n"},
		{name: "an empty root ID", body: filterProject("language: rust", phases, caps) + "rootId: \"\"\n", want: "7:9: rootId must be a non-empty string\n"},
		{name: "a root ID that is no text", body: filterProject("language: rust", phases, caps) + "rootId: 7\n", want: "7:9: rootId must be a non-empty string\n"},
		{name: "a root ID with a control character", body: filterProject("language: rust", phases, caps) + `rootId: "de\tny"` + "\n", want: `7:9: rootId "de\tny": a root ID has no control characters` + "\n"},
		{
			name: "a root ID of more bytes than a Plugin takes", body: filterProject("language: rust", phases, caps) + "rootId: " + strings.Repeat("ö", 129) + "\n",
			want: `7:9: rootId "` + strings.Repeat("ö", 129) + `": a root ID has at most 256 bytes, and this one has 258` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeProject(t, tc.body, nil)
			o := serving(cmp.Or(tc.release, 4))
			o.Compile = compileTo(headerFilter())
			r := execute(t, o, nil, "plugin", "build", dir)
			if r.code != command.ExitNoResult || !strings.Contains(r.stderr, filepath.Join(dir, ProjectFile)+":"+tc.want) {
				t.Errorf("build = %d %q, want 2 with %q", r.code, r.stderr, tc.want)
			}
		})
	}
	t.Run("a root ID beside an ABI of a later release", func(t *testing.T) {
		dir := writeProject(t, filterProject("language: rust", phases, caps)+"rootId: deny\n", nil)
		if r := execute(t, serving(3), nil, "plugin", "build", dir); r.code != command.ExitNoResult || strings.Contains(r.stderr, "rootId") {
			t.Errorf("build = %d %q, want 2 with the problem of the ABI alone", r.code, r.stderr)
		}
	})
}

// TestFilterBuild: a filter of a project in Rust or Go, or one that is built already, is
// checked as an activation does; the command prints the version of its ABI, the Phases
// that it has a callback for and the Capabilities that its imports could use, whatever
// the project lists, and warns of the functions that a Node does not serve.
func TestFilterBuild(t *testing.T) {
	const (
		states  = "abi: proxy-wasm 0.2.1\nphases: onRequestHeaders, onRequestBody, onUpstreamRequest\n"
		uses    = "capabilities: request.body.read, response.body.read, response.send, request.headers.write, response.headers.write, log.write\n"
		warning = "ruralz plugin: warning: the filter imports functions that a Node does not serve, should it call them: proxy_http_call, proxy_register_shared_queue\n"
	)
	for _, from := range []string{"language: rust", "language: go", "module: dist/demo.wasm"} {
		t.Run(from, func(t *testing.T) {
			dir := writeProject(t, filterProject(from, "[onRequestHeaders]", "[request.headers.write]"), nil)
			o := serving(4)
			if strings.HasPrefix(from, "module") {
				writeModule(t, dir, headerFilter())
			} else {
				o.Compile = compileTo(headerFilter())
			}
			r := execute(t, o, nil, "plugin", "build", dir)
			mod := filepath.ToSlash(filepath.Join(dir, "build", "demo.wasm"))
			if r.code != command.ExitOK || r.stderr != warning || !strings.HasPrefix(r.stdout, fmt.Sprintf("%s: %d bytes, sha256:", mod, len(headerFilter()))) || !strings.HasSuffix(r.stdout, "\n"+states+uses) {
				t.Errorf("build = %d\n%s\nstderr %q\nwant it to end with\n%s%s\nand warn %q", r.code, r.stdout, r.stderr, states, uses, warning)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "build", "demo.wasm")); err != nil || !bytes.Equal(b, headerFilter()) { //nolint:gosec // G304: the test's own project.
				t.Errorf("the module was not written: %v", err)
			}
			r = execute(t, o, nil, "plugin", "build", dir, "--output", "json")
			var got struct {
				ABI, ABIVersion string
				Phases          []string
				Capabilities    []string
				Unserved        []string
			}
			if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.ABI != "proxy-wasm" || got.ABIVersion != "0.2.1" || len(got.Phases) != 3 || len(got.Capabilities) != 6 ||
				!slices.Equal(got.Unserved, []string{"proxy_http_call", "proxy_register_shared_queue"}) {
				t.Errorf("build --output json = %q (%v)", r.stdout, err)
			}
		})
	}
	t.Run("a Phase without a callback", func(t *testing.T) {
		o := serving(4)
		o.Compile = compileTo(headerFilter())
		r := execute(t, o, nil, "plugin", "build", writeProject(t, filterProject("language: rust", "[onRequestHeaders, onLog]", "[]"), nil))
		if r.code != command.ExitNegative || !strings.Contains(r.stderr, "RZ-CFG-028: spec.phases lists onLog, and the Plugin artifact does not export its callback proxy_on_log") {
			t.Errorf("build = %d %q, want 1 naming RZ-CFG-028", r.code, r.stderr)
		}
	})
	t.Run("a guest of Plugin ABI v1", func(t *testing.T) {
		o := serving(4)
		o.Compile = compileTo(headerGuest())
		r := execute(t, o, nil, "plugin", "build", writeProject(t, filterProject("language: rust", "[onRequestHeaders]", "[]"), nil))
		if r.code != command.ExitNegative || !strings.Contains(r.stderr, "RZ-CFG-028") || !strings.Contains(r.stderr, "set spec.abi to ruralz.plugin.v1") {
			t.Errorf("build = %d %q, want 1 naming the ABI", r.code, r.stderr)
		}
	})
	for language, want := range map[string]string{
		LanguageRust: "cargo is not on PATH: a Rust Plugin builds with cargo",
		LanguageGo:   "go is not on PATH: a filter in Go builds with the Go toolchain",
	} {
		t.Run("a missing "+language+" toolchain", func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			if r := execute(t, serving(4), nil, "plugin", "build", writeProject(t, filterProject("language: "+language, "[onRequestHeaders]", "[]"), nil)); r.code != command.ExitNoResult || !strings.Contains(r.stderr, want) {
				t.Errorf("build = %d %q, want 2 naming %q", r.code, r.stderr, want)
			}
		})
	}
	t.Run("the help", func(t *testing.T) {
		for _, verb := range []string{"build", "push", "inspect"} {
			for release, want := range map[int]bool{3: false, 4: true} {
				if r := execute(t, serving(release), nil, "plugin", verb, "--help"); r.code != command.ExitOK || strings.Contains(r.stdout, "proxy-wasm") != want {
					t.Errorf("%s --help of M%d = %d\n%s\nwant it to name proxy-wasm: %t", verb, release, r.code, r.stdout, want)
				}
			}
		}
	})
}

// writeModule writes bin as the module dist/demo.wasm of the project dir.
func writeModule(t *testing.T, dir string, bin []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "demo.wasm"), bin, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFilterModuleRefuses: a module that is not there, one that a symbolic link puts
// outside the project, and one past the size of a Plugin artifact.
func TestFilterModuleRefuses(t *testing.T) {
	body := filterProject("module: dist/demo.wasm", "[onRequestHeaders]", "[]")
	t.Run("no file", func(t *testing.T) {
		if r := execute(t, serving(4), nil, "plugin", "build", writeProject(t, body, nil)); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "cannot read the module of demo: ") {
			t.Errorf("build = %d %q, want 2", r.code, r.stderr)
		}
	})
	t.Run("a directory", func(t *testing.T) {
		dir := writeProject(t, body, nil)
		if err := os.MkdirAll(filepath.Join(dir, "dist", "demo.wasm"), 0o750); err != nil {
			t.Fatal(err)
		}
		if r := execute(t, serving(4), nil, "plugin", "build", dir); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "cannot read the module of demo: ") {
			t.Errorf("build = %d %q, want 2", r.code, r.stderr)
		}
	})
	t.Run("a link out of the project", func(t *testing.T) {
		dir, outside := writeProject(t, body, nil), t.TempDir()
		writeModule(t, outside, headerFilter())
		if err := os.Symlink(filepath.Join(outside, "dist"), filepath.Join(dir, "dist")); err != nil {
			t.Skipf("no symbolic link: %v", err)
		}
		if r := execute(t, serving(4), nil, "plugin", "build", dir); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "cannot read the module of demo: ") {
			t.Errorf("build = %d %q, want 2", r.code, r.stderr)
		}
	})
	t.Run("too large", func(t *testing.T) {
		dir := writeProject(t, body, nil)
		writeModule(t, dir, make([]byte, hub.MaxPluginBytes+1))
		if r := execute(t, serving(4), nil, "plugin", "build", dir); r.code != command.ExitNegative || !strings.Contains(r.stderr, hub.CodePluginStructure+": ") {
			t.Errorf("build = %d %q, want 1 naming %s", r.code, r.stderr, hub.CodePluginStructure)
		}
	})
}

// TestFilterPluginTest: ruralz plugin test runs a filter in the Phases of a case, with
// what it changes, answers and logs, and says why one does not start.
func TestFilterPluginTest(t *testing.T) {
	cases := `format: ruralz.plugintest.v1
name: demo
cases:
  - name: sets the header
    phases: [onRequestHeaders, onRequestBody]
    expect:
      result: continue
      requestHeaders: {x-filter: "yes"}
  - name: refuses a body
    request: {method: POST, body: hello}
    phases: [onRequestHeaders, onRequestBody]
    expect:
      result: respond
      response: {status: 403, body: no bodies}
      logs: [hello]
`
	body := filterProject("language: rust", "[onRequestHeaders, onRequestBody]", "[request.headers.write, request.body.read, response.send, log.write]")
	dir := writeProject(t, body, map[string]string{"plugin.yaml": cases})
	o := serving(4)
	o.Compile = compileTo(headerFilter())
	if r := execute(t, o, nil, "plugin", "test", dir); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "2/2 cases passed\n") {
		t.Errorf("test = %d\n%s%s", r.code, r.stdout, r.stderr)
	}

	g := ht.NewFilter("0.2.1", "proxy_log")
	g.On("proxy_on_configure", nil, g.Drop("proxy_log", 4, "no rules"), ht.I32Const(0))
	g.On("proxy_on_request_headers", nil, ht.I32Const(0))
	g.On("proxy_on_request_body", nil, ht.I32Const(0))
	o.Compile = compileTo(g.Encode())
	r := execute(t, o, nil, "plugin", "test", dir)
	if want := `: sets the header: the Plugin does not activate: RZ-CFG-051`; r.code != command.ExitNegative || !strings.Contains(r.stdout, want) || !strings.Contains(r.stdout, `; the guest logged "no rules"`+"\n") {
		t.Errorf("test = %d\n%s\nwant 1 with %q and what the filter logged", r.code, r.stdout, want)
	}
}

// TestFilterPluginTestRootID: ruralz plugin test runs the cases with the rootId of the
// project, which picks the root context of the filter: the same artifact refuses a
// request, marks it, or does nothing without one and with one that it does not know.
func TestFilterPluginTestRootID(t *testing.T) {
	o := serving(4)
	o.Compile = compileTo(ht.RootFilter("0.2.1", "deny", "mark").Encode())
	for _, tc := range []struct{ name, field, expect string }{
		{name: "the root context that refuses", field: "rootId: deny\n", expect: "{result: respond, response: {status: 403, body: deny}}"},
		{name: "the root context that marks", field: "rootId: mark\n", expect: "{result: continue, requestHeaders: {x-filter: mark}}"},
		{name: "no root ID", expect: "{result: continue, requestHeaders: {x-filter: null}}"},
		{name: "a root ID that the filter does not know", field: "rootId: denies\n", expect: "{result: continue, requestHeaders: {x-filter: null}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := filterProject("language: rust", "[onRequestHeaders]", "[response.send, request.headers.write]") + tc.field
			c := "format: ruralz.plugintest.v1\nname: roots\ncases:\n  - name: a request\n    phases: [onRequestHeaders]\n    expect: " + tc.expect + "\n"
			if r := execute(t, o, nil, "plugin", "test", writeProject(t, body, map[string]string{"roots.yaml": c})); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
				t.Errorf("test = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// TestFilterPluginTestEndsAPause: a request that a filter with a timer never goes on
// with ends after the time that a Route gives one, so the case ends too. The time of a
// call is longer, so that the advance does not end the call.
func TestFilterPluginTestEndsAPause(t *testing.T) {
	g := ht.NewFilter("0.2.1", "proxy_set_tick_period_milliseconds")
	g.On("proxy_on_configure", nil, g.Drop("proxy_set_tick_period_milliseconds", 1_000_000), ht.I32Const(1))
	g.On("proxy_on_request_headers", nil, ht.I32Const(1))
	c := "format: ruralz.plugintest.v1\nname: x\ncases:\n  - name: y\n    phases: [onRequestHeaders]\n    expect: {result: cannotDecide, code: RZ-PLG-011}\n"
	dir := writeProject(t, filterProject("language: rust", "[onRequestHeaders]", "[clock.read]")+"limits: {timeout: 1m}\n", map[string]string{"x.yaml": c})
	base := clocktest.New(fixedNow())
	o := serving(4)
	o.Compile, o.Clock = compileTo(g.Encode()), base
	done := make(chan result, 1)
	go func() { done <- execute(t, o, nil, "plugin", "test", dir) }()
	at := fixedNow().Add(15 * time.Second)
	if err := base.BlockUntilDue(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	base.Set(at)
	if r := <-done; r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
		t.Errorf("test = %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// TestFilterPushAndInspect: a filter is published like any Plugin, with no PDK version,
// and read back with the version of its ABI and the functions that a Node does not serve.
// A release that does not serve the ABI says so, and a module of another ABI than the
// ArtifactConfig names is told.
func TestFilterPushAndInspect(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	o := serving(4)
	o.Registry = signing.RegistryOptions{RootCAs: reg.RootCAs()}
	dir := writeProject(t, filterProject("module: dist/demo.wasm", "[onRequestHeaders]", "[request.headers.write]"), nil)
	writeModule(t, dir, headerFilter())
	k := newSigningKey(t)
	ref := reg.Host() + "/acme/demo:1.0.0"
	if r := execute(t, o, nil, "plugin", "push", ref, dir, "--key", k.keyFile, "--trust-policy-file", k.trustFile); r.code != command.ExitOK || !strings.HasPrefix(r.stdout, ref+"@sha256:") {
		t.Fatalf("push = %d %q %q", r.code, r.stdout, r.stderr)
	}
	r := execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile)
	want := "abi           proxy-wasm\nabiVersion    0.2.1\nrootId        \nphases        onRequestHeaders, onRequestBody, onUpstreamRequest\n" +
		"capabilities  request.body.read, response.body.read, response.send, request.headers.write, response.headers.write, log.write\n" +
		"unserved      proxy_http_call, proxy_register_shared_queue\npdkVersion    \nconfigSchema  none\n"
	if r.code != command.ExitOK || r.stderr != "" || !strings.Contains(r.stdout, want) {
		t.Errorf("inspect = %d %q\n%s\nwant it to hold\n%s", r.code, r.stderr, r.stdout, want)
	}
	r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile, "--output", "json")
	var got struct {
		ABI, ABIVersion string
		Unserved        []string
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.ABI != "proxy-wasm" || got.ABIVersion != "0.2.1" || len(got.Unserved) != 2 {
		t.Errorf("inspect --output json = %q (%v)", r.stdout, err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/other"}, o.Registry)
	if err != nil {
		t.Fatal(err)
	}
	other := reg.Host() + "/acme/other@" + pluginartifact.Push(t.Context(), t, repo, headerFilter(), pluginartifact.Options{}).Digest.String()
	if r := execute(t, o, nil, "plugin", "inspect", other, "--trust-policy-file", k.trustFile); r.code != command.ExitOK || !strings.Contains(r.stderr, "the ArtifactConfig names the ABI ruralz.plugin.v1; the module is built for proxy-wasm\n") {
		t.Errorf("inspect of a filter whose ArtifactConfig names Plugin ABI v1 = %d %q, want 0 and a line that tells it", r.code, r.stderr)
	}
	older := serving(3)
	older.Registry = o.Registry
	if r := execute(t, older, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "abi proxy-wasm is Planned (M4: Traffic and Plugins) and not in this build") {
		t.Errorf("inspect by a release without filters = %d %q, want 2 naming the milestone", r.code, r.stderr)
	}
}

// TestFilterPushRootID: ruralz plugin push records the rootId of a filter in its
// ArtifactConfig and tells the one that the Plugin in a Bundle needs, in text on the
// standard error, as the standard output is the image alone, and in JSON as a member.
// ruralz plugin inspect shows it. Without a rootId none of them names one.
func TestFilterPushRootID(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	o := serving(4)
	o.Registry = signing.RegistryOptions{RootCAs: reg.RootCAs()}
	o.Compile = compileTo(ht.RootFilter("0.2.1", "deny path/größe", "mark").Encode())
	k := newSigningKey(t)
	push := func(ref, field string, args ...string) result {
		t.Helper()
		dir := writeProject(t, filterProject("language: rust", "[onRequestHeaders]", "[response.send, request.headers.write]")+field, nil)
		r := execute(t, o, nil, append([]string{"plugin", "push", ref, dir, "--key", k.keyFile, "--trust-policy-file", k.trustFile}, args...)...)
		if r.code != command.ExitOK {
			t.Fatalf("push = %d %q", r.code, r.stderr)
		}
		return r
	}
	type pushed struct {
		Reference, Digest string
		RootID            *string `json:"rootId"`
	}
	for _, tc := range []struct{ name, tag, field, id, notice string }{
		{
			name: "with a root ID", tag: "with", field: "rootId: deny path/größe\n", id: "deny path/größe",
			notice: `ruralz plugin push: a Plugin with this image needs rootId "deny path/größe"` + "\n",
		},
		{name: "without one", tag: "without"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := reg.Host() + "/acme/roots:" + tc.tag
			if r := push(ref, tc.field); !strings.HasPrefix(r.stdout, ref+"@sha256:") || strings.Count(r.stdout, "\n") != 1 || r.stderr != tc.notice {
				t.Errorf("push = %q and on standard error %q, want the image and %q", r.stdout, r.stderr, tc.notice)
			}
			r := push(ref, tc.field, "--output", "json")
			var p pushed
			if err := json.Unmarshal([]byte(r.stdout), &p); err != nil || r.stderr != "" || p.Reference != ref+"@"+p.Digest || (p.RootID != nil) != (tc.id != "") || p.RootID != nil && *p.RootID != tc.id {
				t.Errorf("push --output json = %s (%v) and on standard error %q, want rootId %q", r.stdout, err, r.stderr, tc.id)
			}
			r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile)
			if want := "\nabiVersion    0.2.1\nrootId        " + tc.id + "\nphases        "; r.code != command.ExitOK || r.stderr != "" || !strings.Contains(r.stdout, want) {
				t.Errorf("inspect = %d %q\n%s\nwant it to hold %q", r.code, r.stderr, r.stdout, want)
			}
			r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile, "--output", "json")
			var got pushed
			if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.RootID == nil || *got.RootID != tc.id {
				t.Errorf("inspect --output json = %s (%v), want rootId %q", r.stdout, err, tc.id)
			}
		})
	}
	t.Run("the root ID of an artifact of another tool", func(t *testing.T) {
		ref := pushArtifact(t, reg, headerFilter(), `{"abi":"proxy-wasm","phases":["onRequestHeaders"],"rootId":"deny\u001b[2K\rmark"}`)
		r := execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile)
		if r.code != command.ExitOK || strings.ContainsAny(r.stdout+r.stderr, "\x1b\r") || !strings.Contains(r.stdout, "\nrootId        deny\ufffd[2K\ufffdmark\n") {
			t.Errorf("inspect = %d %q\n%q\nwant the root ID without a control character", r.code, r.stderr, r.stdout)
		}
	})
}
