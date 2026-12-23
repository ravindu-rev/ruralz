// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
)

// Tests of ruralz bundle build (docs/reference/01-cli-and-api-surface.md
// "Bundle verbs in detail", "Output formats and exit codes";
// docs/architecture/02-configuration-model.md "Canonical form and
// Revision").

// TestBuildPrintsDigest: one line, rev-<12 hex>, a space and the full
// digest of the Revision.
func TestBuildPrintsDigest(t *testing.T) {
	dir := writeBundle(t, simpleBundle())
	d := build(t, dir, "", "").Digest
	run(t, "bundle", "build", dir).want(t, "build", command.ExitOK, d.Short()+" "+d.String()+"\n", "")
	envs := envFile(t)
	p := build(t, dir, envs, "prod").Digest
	run(t, "bundle", "build", "--env", "prod", "--environments", envs, dir).
		want(t, "build --env prod", command.ExitOK, p.Short()+" "+p.String()+"\n", "")
	if p == d {
		t.Error("the prod Revision equals the one without an Environment, though TIMEOUT differs")
	}
}

// TestBuildJSON: --output json prints digest, revision, environment (only
// with --env) and diagnostics; a failed build leaves out digest and
// revision.
func TestBuildJSON(t *testing.T) {
	dir := writeBundle(t, simpleBundle())
	d := build(t, dir, "", "").Digest
	run(t, "bundle", "build", "--output", "json", dir).want(t, "build --output json", command.ExitOK, `{
  "digest": "`+d.String()+`",
  "revision": "`+d.Short()+`",
  "diagnostics": []
}
`, "")
	envs := envFile(t)
	p := build(t, dir, envs, "staging").Digest
	r := run(t, "bundle", "build", "--output", "json", "--env", "staging", "--environments", envs, dir)
	r.want(t, "build --output json --env staging", command.ExitOK, `{
  "digest": "`+p.String()+`",
  "revision": "`+p.Short()+`",
  "environment": "staging",
  "diagnostics": []
}
`, "")

	bad := writeBundle(t, typoBundle())
	r = run(t, "bundle", "build", "--output", "json", bad)
	r.wantCode(t, "failed build", command.ExitNegative)
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\n%s", err, r.stdout)
	}
	if _, ok := got["digest"]; ok {
		t.Error("a failed build prints a digest")
	}
	if _, ok := got["revision"]; ok {
		t.Error("a failed build prints a revision")
	}
	if !strings.Contains(string(got["diagnostics"]), `"code": "RZ-CFG-009"`) {
		t.Errorf("diagnostics = %s", got["diagnostics"])
	}
	if r.stderr != typoLine+"\n" {
		t.Errorf("stderr = %q, want the diagnostic as a text line", r.stderr)
	}
}

// TestBuildWarnings: warnings print on standard error in every mode and
// sit in the JSON object's diagnostics; the build succeeds.
func TestBuildWarnings(t *testing.T) {
	dir := writeBundle(t, warningBundle())
	r := run(t, "bundle", "build", dir)
	r.wantCode(t, "build", command.ExitOK)
	if !strings.HasPrefix(r.stdout, "rev-") || len(lines(r.stdout)) != 1 || !strings.Contains(r.stderr, " warning RZ-CFG-013 ") {
		t.Errorf("stdout %q, stderr %q", r.stdout, r.stderr)
	}
	r = run(t, "bundle", "build", "--output", "json", dir)
	if r.code != command.ExitOK || !strings.Contains(r.stdout, `"code": "RZ-CFG-013"`) || !strings.Contains(r.stdout, `"digest": "sha256:`) ||
		!strings.Contains(r.stderr, " warning RZ-CFG-013 ") {
		t.Errorf("JSON: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestBuildFails: an invalid Bundle exits 1 with its diagnostics on
// standard error and nothing on standard output.
func TestBuildFails(t *testing.T) {
	dir := writeBundle(t, typoBundle())
	run(t, "bundle", "build", dir).want(t, "build", command.ExitNegative, "", typoLine+"\n")
}

// TestBuildEncodingLimit: a Bundle whose canonical encoding passes the
// source limit, which no Node would accept as a Snapshot, fails with
// RZ-CFG-001 although its source text is within it
// (docs/architecture/04-control-plane-and-gitops.md "Flow control").
func TestBuildEncodingLimit(t *testing.T) {
	doc := gatewayDoc
	for i := range 20 {
		doc += fmt.Sprintf("---\n{apiVersion: ruralz/v1alpha1, kind: Upstream, metadata: {name: u%d}, spec: {protocol: http, endpoints: [{address: \"a:80\"}]}}\n", i)
	}
	dir := writeBundle(t, map[string]string{"ruralz.yaml": doc})
	size := len(build(t, dir, "", "").Content)
	for _, tt := range []struct {
		limit, code int
	}{{size, command.ExitOK}, {size - 1, command.ExitNegative}} {
		if len(doc) > tt.limit {
			t.Fatalf("the source has %d bytes and its encoding %d: the test needs a larger encoding", len(doc), size)
		}
		p, err := newPipelineWithLimits(loader.Limits{MaxSourceBytes: int64(tt.limit)})
		if err != nil {
			t.Fatal(err)
		}
		o := testOptions()
		o.pipelineFunc = func(Options) (*pipeline.Pipeline, error) { return p, nil }
		r := execute(t, o, nil, "bundle", "build", dir)
		r.wantCode(t, fmt.Sprintf("a limit of %d bytes", tt.limit), tt.code)
		if tt.code != command.ExitOK && (r.stdout != "" || !strings.Contains(r.stderr, fmt.Sprintf("error RZ-CFG-001: the canonical encoding of the Bundle has %d bytes", size))) {
			t.Errorf("stdout %q, stderr %q, want RZ-CFG-001", r.stdout, r.stderr)
		}
	}
}

// TestBuildForgeCI runs the two commands a forge's CI checks a pull request
// with (docs/architecture/04-control-plane-and-gitops.md "Change detection
// and pull request validation"): control/environments.yaml may hold
// Clusters beside its Environments, validate reports a failure in any
// Environment, and build gives each its Revision.
func TestBuildForgeCI(t *testing.T) {
	repo := t.TempDir()
	write := func(name, text string) {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range simpleBundle() {
		write("bundle/"+name, text)
	}
	write("control/environments.yaml", docs(
		"apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata:\n  name: staging\nspec:\n  variables: {TIMEOUT: 1s}\n",
		"apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata:\n  name: prod\nspec:\n  promotion: {from: staging, requireApproval: true}\n  variables: {TIMEOUT: 2s}\n",
		"apiVersion: ruralz/v1alpha1\nkind: Cluster\nmetadata:\n  name: eu\nspec:\n  environment: prod\n",
	))
	envs, dir := filepath.Join(repo, "control", "environments.yaml"), filepath.Join(repo, "bundle")
	run(t, "bundle", "validate", "--environments", envs, dir).want(t, "validate", command.ExitOK, "", "")
	for _, env := range []string{"staging", "prod"} {
		d := build(t, dir, envs, env).Digest
		run(t, "bundle", "build", "--env", env, "--environments", envs, dir).want(t, "build "+env, command.ExitOK, d.Short()+" "+d.String()+"\n", "")
	}
	write("control/environments.yaml", docs(
		"apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata:\n  name: staging\nspec:\n  variables: {TIMEOUT: 1s}\n",
		"apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata:\n  name: prod\nspec:\n  variables: {TIMEOUT: soon}\n",
	))
	r := run(t, "bundle", "validate", "--environments", envs, dir)
	r.wantCode(t, "validate a change that breaks prod", command.ExitNegative)
	if !strings.Contains(r.stdout, "prod") || strings.Contains(r.stdout, "staging") {
		t.Errorf("stdout = %q, want a finding of prod alone", r.stdout)
	}
}

// TestBuildOutputFile: --output-file receives the ruralz.canonical.v1
// content, which hashes to the printed digest; a failed build writes none.
func TestBuildOutputFile(t *testing.T) {
	dir := writeBundle(t, simpleBundle())
	rev := build(t, dir, "", "")
	out := filepath.Join(t.TempDir(), "revision.json")
	run(t, "bundle", "build", "--output-file", out, dir).
		want(t, "build --output-file", command.ExitOK, rev.Digest.Short()+" "+rev.Digest.String()+"\n", "")
	got := readFile(t, out)
	if got != string(rev.Content) || revision.Sum([]byte(got)) != rev.Digest {
		t.Errorf("--output-file holds %q, want the canonical content of %s", got, rev.Digest)
	}
	if !strings.HasPrefix(got, `{"format":"ruralz.canonical.v1","resources":[`) {
		t.Errorf("--output-file is not ruralz.canonical.v1 content: %q", got)
	}
	failed := filepath.Join(t.TempDir(), "failed.json")
	run(t, "bundle", "build", "--output-file", failed, writeBundle(t, typoBundle())).wantCode(t, "failed build", command.ExitNegative)
	if _, err := os.Stat(failed); !os.IsNotExist(err) {
		t.Errorf("a failed build wrote --output-file: %v", err)
	}
	r := run(t, "bundle", "build", "--output-file", filepath.Join(t.TempDir(), "missing", "x.json"), dir)
	r.wantCode(t, "build into a missing directory", command.ExitNoResult)
	if r.stdout != "" {
		t.Errorf("a build whose --output-file failed printed %q", r.stdout)
	}
}

// TestBuildOnlineStage: without --offline the online stage runs, failing
// a Plugin whose artifact cannot be fetched with RZ-CFG-028, so a Bundle
// with a Plugin exits 1 and prints no digest; --offline skips it, and a
// Bundle without Plugins passes it. A fetched artifact meets the Plugin
// host a Node runs: one its Plugin.spec admits builds, one importing a
// Host Function spec.capabilities does not grant fails with RZ-CFG-050.
func TestBuildOnlineStage(t *testing.T) {
	files := simpleBundle()
	files["plugins.yaml"] = pluginDoc
	dir := writeBundle(t, files)
	run(t, "bundle", "build", dir).want(t, "build", command.ExitNegative, "",
		`plugins.yaml:6:10 error RZ-CFG-028 Plugin/geo spec.image: Plugin "geo" cannot be fetched: this run has no registry access`+"\n")
	rev := build(t, dir, "", "")
	run(t, "bundle", "build", "--offline", dir).want(t, "build --offline", command.ExitOK, rev.Digest.Short()+" "+rev.Digest.String()+"\n", "")
	run(t, "bundle", "build", writeBundle(t, simpleBundle())).wantCode(t, "build without Plugins", command.ExitOK)

	headers := ht.NewGuest()
	headers.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	execute(t, withPlugin(headers.Encode()), nil, "bundle", "build", dir).
		want(t, "build with a fetched Plugin", command.ExitOK, rev.Digest.Short()+" "+rev.Digest.String()+"\n", "")
	writer := ht.NewGuest("request_header_set")
	writer.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	r := execute(t, withPlugin(writer.Encode()), nil, "bundle", "build", dir)
	r.wantCode(t, "build with a Capability excess", command.ExitNegative)
	if !strings.Contains(r.stderr, "plugins.yaml:9:17 error RZ-CFG-050 Plugin/geo spec.capabilities:") {
		t.Errorf("stderr = %q, want RZ-CFG-050 at spec.capabilities", r.stderr)
	}
}

// withPlugin returns options whose online stage fetches bin for every
// Plugin and checks it on the Plugin host, without a registry.
func withPlugin(bin []byte) Options {
	o := testOptions()
	o.pipelineFunc = NewPipeline
	o.fetchersFunc = func(context.Context) (ociclient.Fetchers, error) {
		return ociclient.Fetchers{Plugins: staticPlugin(bin)}, nil
	}
	return o
}

// staticPlugin fetches one binary for every image.
type staticPlugin []byte

func (s staticPlugin) Fetch(context.Context, string) ([]byte, error) { return s, nil }

// TestBuildStandardInput: "-" builds the one-file Bundle read from
// standard input; its Revision equals the directory's.
func TestBuildStandardInput(t *testing.T) {
	dir := writeBundle(t, simpleBundle())
	rendered := run(t, "bundle", "render", dir).stdout
	d := build(t, dir, "", "").Digest
	execute(t, withStdin(testOptions(), rendered), nil, "bundle", "build", "-").
		want(t, "build -", command.ExitOK, d.Short()+" "+d.String()+"\n", "")
}

// TestBuildColors: diagnostics on a terminal standard error are colored;
// the digest line never is.
func TestBuildColors(t *testing.T) {
	o := testOptions()
	o.terminal = func(io.Writer) bool { return true }
	r := execute(t, o, nil, "bundle", "build", writeBundle(t, typoBundle()))
	if !strings.Contains(r.stderr, ansiRed+"error"+ansiReset) {
		t.Errorf("stderr = %q, want a red severity", r.stderr)
	}
	r = execute(t, o, nil, "bundle", "build", writeBundle(t, simpleBundle()))
	if strings.Contains(r.stdout, "\x1b") {
		t.Errorf("the digest line is colored: %q", r.stdout)
	}
}
