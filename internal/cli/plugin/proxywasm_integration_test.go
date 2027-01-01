// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// filterSources are the filters of the corpus of the proxy-wasm adapter.
var filterSources = filepath.Join("..", "..", "..", "test", "conformance", "plugin", "proxywasm", "testdata")

// TestFilterToolchains: ruralz plugin build compiles a filter in Rust for the target of
// the SDK's examples and one in Go with the Go toolchain, prints what the module states,
// and ruralz plugin test runs it. A filter in Go has the same digest wherever it is
// built, in a directory under version control too. A missing toolchain skips, unless
// RURALZ_TEST_PDK_TOOLCHAINS is required.
func TestFilterToolchains(t *testing.T) {
	const config = "configSchema:\n  type: object\n  additionalProperties: false\n  properties:\n    text: {type: string, x-ruralz-raw: true}\n"
	t.Run(LanguageRust, func(t *testing.T) {
		workspace := filepath.Join(filterSources, "filters")
		pluginbuild.Check(t, pluginbuild.CargoFetched(t.Context(), workspace, filterRustTarget))
		t.Setenv("CARGO_NET_OFFLINE", "true")
		target := t.TempDir()
		t.Setenv("CARGO_TARGET_DIR", target)
		dir := writeProject(t, strings.Replace(filterProject("language: rust", "[onRequestHeaders]", "[request.headers.write, log.write]"), "name: demo", "name: team-header", 1)+config,
			map[string]string{"team.yaml": `format: ruralz.plugintest.v1
name: team-header
cases:
  - name: sets the header of its configuration
    config: {text: "x-team: payments"}
    request: {headers: {x-team: other}}
    phases: [onRequestHeaders]
    expect: {result: continue, requestHeaders: {x-team: payments}}
`})
		writeUnder(t, dir, "Cargo.toml", []byte(`[package]
name = "team-header"
version = "1.0.0"
edition = "2024"

[lib]
crate-type = ["cdylib"]

[dependencies]
log = "0.4"
proxy-wasm = "=0.2.7"
`))
		for to, from := range map[string]string{"Cargo.lock": "Cargo.lock", "rust-toolchain.toml": "rust-toolchain.toml", "src/lib.rs": "headers/src/lib.rs"} {
			copyUnder(t, dir, to, filepath.Join(workspace, filepath.FromSlash(from)))
		}
		r := execute(t, serving(4), os.Environ(), "plugin", "build", dir)
		if r.code != command.ExitOK || !strings.Contains(r.stdout, "\nabi: proxy-wasm 0.2.1\nphases: onRequestHeaders, ") || !strings.Contains(r.stderr, "the filter imports functions that a Node does not serve, should it call them: proxy_dequeue_shared_queue, ") {
			t.Fatalf("build = %d\n%s%s", r.code, r.stdout, r.stderr)
		}
		if _, err := os.Stat(filepath.Join(target, "wasm32-wasip1", "release", "team_header.wasm")); err != nil {
			t.Errorf("the filter is not built for WASI: %v", err)
		}
		if r := execute(t, serving(4), os.Environ(), "plugin", "test", dir); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
			t.Errorf("test = %d\n%s%s", r.code, r.stdout, r.stderr)
		}
	})
	t.Run(LanguageGo, func(t *testing.T) {
		if _, err := exec.LookPath("go"); err != nil {
			pluginbuild.Check(t, pluginbuild.ErrNoToolchain)
		}
		write := func() string {
			dir := writeProject(t, filterProject("language: go", "[onRequestHeaders]", "[request.headers.read, request.headers.write, log.write, clock.read, random.read]")+config,
				map[string]string{"greeting.yaml": `format: ruralz.plugintest.v1
name: greeting
cases:
  - name: greets by name
    config: {text: "hello {name}"}
    request: {headers: {x-name: Ada}}
    phases: [onRequestHeaders]
    expect: {result: continue, requestHeaders: {x-greeting: hello Ada}}
`})
			for _, name := range []string{"go.mod", "main.go"} {
				copyUnder(t, dir, name, filepath.Join(filterSources, "go", "greeting", name))
			}
			return dir
		}
		dir, other := write(), write()
		if out, err := exec.CommandContext(t.Context(), "git", "init", "--quiet", other).CombinedOutput(); err != nil { //nolint:gosec // G204: git on the test's own directory.
			t.Fatalf("git init: %v\n%s", err, out)
		}
		r := execute(t, serving(4), nil, "plugin", "build", dir)
		want := "\nabi: proxy-wasm 0.2.1\nphases: onRequestHeaders, onUpstreamRequest\n" +
			"capabilities: request.body.read, request.headers.read, response.body.read, request.headers.write, response.headers.write, log.write, clock.read, random.read, request.metadata.read, response.headers.read\n"
		if r.code != command.ExitOK || !strings.HasSuffix(r.stdout, want) || r.stderr != "" {
			t.Fatalf("build = %d\n%s%s\nwant it to end with%s", r.code, r.stdout, r.stderr, want)
		}
		if again := execute(t, serving(4), nil, "plugin", "build", other); again.code != command.ExitOK || digestOf(t, again.stdout) != digestOf(t, r.stdout) {
			t.Errorf("the same sources in another directory = %d\n%s%s\nwant the digest of\n%s", again.code, again.stdout, again.stderr, r.stdout)
		}
		if r := execute(t, serving(4), nil, "plugin", "test", dir); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
			t.Errorf("test = %d\n%s%s", r.code, r.stdout, r.stderr)
		}
	})
}

// digestOf returns the digest in the first line that ruralz plugin build prints.
func digestOf(t *testing.T, printed string) string {
	t.Helper()
	line, _, _ := strings.Cut(printed, "\n")
	_, digest, ok := strings.Cut(line, "sha256:")
	if !ok {
		t.Fatalf("no digest in %q", line)
	}
	return digest
}

// copyUnder copies the file from to a slash-separated path below dir.
func copyUnder(t *testing.T, dir, name, from string) {
	t.Helper()
	data, err := os.ReadFile(from) //nolint:gosec // G304: a file of this checkout.
	if err != nil {
		t.Fatal(err)
	}
	writeUnder(t, dir, name, data)
}
