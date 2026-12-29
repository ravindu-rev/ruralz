// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

func epoch() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) }

// sharedPipeline is the pipeline of every test, of a build that serves the
// milestone in progress: compiling the embedded schema views takes a while, so
// the tests share it.
var sharedPipeline = sync.OnceValues(func() (*pipeline.Pipeline, error) {
	serving := milestone.Preview()
	return bundle.NewPipeline(bundle.Options{Clock: clocktest.New(epoch()), Serving: &serving})
})

// result is what one command.Execute returned.
type result struct {
	code           int
	stdout, stderr string
}

// run executes ruralz args... with environ over the ai noun of a build that
// serves the milestone in progress.
func run(t *testing.T, environ []string, args ...string) result {
	t.Helper()
	return runWith(t, Options{}, environ, args...)
}

// runWith is run with the options o.
func runWith(t *testing.T, o Options, environ []string, args ...string) result {
	t.Helper()
	var out bytes.Buffer
	r := runTo(t, o, &out, environ, args...)
	r.stdout = out.String()
	return r
}

// runTo is runWith with standard output on w, which the result leaves out.
// Without a clock or a pipeline of its own, o gets those of the tests.
func runTo(t *testing.T, o Options, w io.Writer, environ []string, args ...string) result {
	t.Helper()
	if o.Clock == nil {
		o.Clock = clocktest.New(epoch())
	}
	if o.Pipeline == nil {
		p, err := sharedPipeline()
		if err != nil {
			t.Fatal(err)
		}
		o.Pipeline = p
	}
	var errOut bytes.Buffer
	specs := command.Serve(Specs(o), milestone.Preview())
	code := command.Execute(t.Context(), command.NewIO(w, &errOut, environ, epoch, "linux"), "ruralz", specs, args)
	return result{code: code, stderr: errOut.String()}
}

// want fails unless r has the exit code, standard output and standard error
// given.
func (r result) want(t *testing.T, what string, code int, stdout, stderr string) {
	t.Helper()
	if r.code != code || r.stdout != stdout || r.stderr != stderr {
		t.Errorf("%s = exit %d\n--- stdout ---\n%s\n--- stderr ---\n%s\nwant exit %d\n--- stdout ---\n%s\n--- stderr ---\n%s",
			what, r.code, r.stdout, r.stderr, code, stdout, stderr)
	}
}

// update rewrites the golden files: go test ./internal/cli/ai -update.
var update = flag.Bool("update", false, "rewrite testdata golden files")

// golden returns the content of the golden file name, which it writes from
// got first with -update.
func golden(t *testing.T, name, got string) string {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: a golden file of the package.
	if err != nil {
		t.Fatal(err)
	}
	return string(want)
}

// errFull is a full disk behind standard output.
var errFull = errors.New("no space left on device")

// full refuses every write.
type full struct{}

func (full) Write([]byte) (int, error) { return 0, errFull }

// writeFile writes the file name in a new directory and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeBundle writes a Bundle directory of files, slash path to content, and
// returns its path.
func writeBundle(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// build runs the Bundle at path, for no Environment, and returns its
// Revision, failing the test unless the run is clean.
func build(t *testing.T, path string) revision.Revision {
	t.Helper()
	p, err := sharedPipeline()
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(t.Context(), pipeline.Request{Source: loader.Source{Path: path}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Validated == nil || len(res.Diagnostics) > 0 {
		t.Fatalf("the run of %s has %d diagnostics", path, len(res.Diagnostics))
	}
	return res.Validated.Revision
}

// docs joins YAML documents into one stream.
func docs(ds ...string) string { return strings.Join(ds, "---\n") }

// gatewayDoc is the Gateway of the test Bundles.
const gatewayDoc = `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: http, protocol: http, port: 8080}
`

// anthropicDoc is a priced AIProvider that says where it processes data.
const anthropicDoc = `apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: anthropic-prod}
spec:
  dialect: anthropic
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_ANTHROPIC}}
  region: us
  pricing:
    currency: USD
    version: "2026-09-01"
    models:
      - model: claude-sonnet-4-5
        inputPerMillionTokens: "3.00"
        outputPerMillionTokens: "15.00"
        cachedInputPerMillionTokens: "0.30"
        cacheWriteInputPerMillionTokens: "3.75"
        extendedCacheWriteInputPerMillionTokens: "6.00"
        longPrompt:
          aboveTokens: 200000
          inputPerMillionTokens: "6.00"
          outputPerMillionTokens: "22.50"
          cachedInputPerMillionTokens: "0.60"
      - model: claude-small-2026
        inputPerMillionTokens: "1.00"
        outputPerMillionTokens: "5.00"
`

// openaiDoc is an AIProvider without prices and without a region.
const openaiDoc = `apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: openai-prod}
spec:
  dialect: openai
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_OPENAI}}
`

// supportDoc is an AIModel whose candidates are not in the order of their
// names, the last with an expression of two lines.
const supportDoc = `apiVersion: ruralz/v1alpha1
kind: AIModel
metadata: {name: support-chat}
spec:
  strategy: weighted
  candidates:
    - {name: primary, provider: anthropic-prod, model: claude-sonnet-4-5, weight: 9}
    - name: backup
      provider: openai-prod
      model: gpt-4.1-mini
      weight: 0
      when: |
        ai.estimatedInputTokens < 100000 &&
          region == "eu"
`

// draftDoc is an AIModel named before support-chat, with one candidate, which
// has no weight.
const draftDoc = `apiVersion: ruralz/v1alpha1
kind: AIModel
metadata: {name: draft}
spec:
  strategy: fallback
  candidates:
    - {name: only, provider: anthropic-prod, model: claude-small-2026}
`

// modelsBundle is a Bundle of two AIModels, support-chat before draft in
// file order.
func modelsBundle() map[string]string {
	return map[string]string{
		"ruralz.yaml":       gatewayDoc,
		"ai/a-support.yaml": supportDoc,
		"ai/b-draft.yaml":   docs(draftDoc, anthropicDoc, openaiDoc),
	}
}
