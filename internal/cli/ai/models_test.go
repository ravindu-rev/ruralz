// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// modelsTable is the table of modelsBundle.
const modelsTable = `AIMODEL       STRATEGY  CANDIDATE  PROVIDER        DIALECT    REGION  MODEL              WEIGHT  INPUT  OUTPUT  CURRENCY  WHEN
draft         fallback  only       anthropic-prod  anthropic  us      claude-input-only  -       1      -       USD       -
support-chat  weighted  primary    anthropic-prod  anthropic  us      claude-sonnet-4-5  9       3      15      USD       -
support-chat  weighted  backup     openai-prod     openai     -       gpt-4.1-mini       0       -      -       -         ai.estimatedInputTokens < 100000 && region == "eu"
`

// modelsJSON is the JSON array of modelsBundle.
const modelsJSON = `[
  {
    "aiModel": "draft",
    "strategy": "fallback",
    "candidate": "only",
    "provider": "anthropic-prod",
    "dialect": "anthropic",
    "region": "us",
    "model": "claude-input-only",
    "price": {
      "currency": "USD",
      "version": "2026-09-01",
      "inputPerMillionTokens": "1"
    }
  },
  {
    "aiModel": "support-chat",
    "strategy": "weighted",
    "candidate": "primary",
    "provider": "anthropic-prod",
    "dialect": "anthropic",
    "region": "us",
    "model": "claude-sonnet-4-5",
    "weight": 9,
    "price": {
      "currency": "USD",
      "version": "2026-09-01",
      "inputPerMillionTokens": "3",
      "outputPerMillionTokens": "15",
      "cachedInputPerMillionTokens": "0.3",
      "cacheWriteInputPerMillionTokens": "3.75",
      "extendedCacheWriteInputPerMillionTokens": "6",
      "longPrompt": {
        "aboveTokens": 200000,
        "inputPerMillionTokens": "6",
        "outputPerMillionTokens": "22.5",
        "cachedInputPerMillionTokens": "0.6"
      }
    }
  },
  {
    "aiModel": "support-chat",
    "strategy": "weighted",
    "candidate": "backup",
    "provider": "openai-prod",
    "dialect": "openai",
    "model": "gpt-4.1-mini",
    "weight": 0,
    "when": "ai.estimatedInputTokens < 100000 &&\n  region == \"eu\"\n"
  }
]
`

// header is the table without a candidate.
const header = "AIMODEL  STRATEGY  CANDIDATE  PROVIDER  DIALECT  REGION  MODEL  WEIGHT  INPUT  OUTPUT  CURRENCY  WHEN\n"

// TestModelsFormats lists a Bundle directory and a one-file Bundle in every
// output format: the AIModels by name, whatever file holds them, and each
// one's candidates in its own order.
func TestModelsFormats(t *testing.T) {
	files := modelsBundle()
	dir := writeBundle(t, files)
	file := writeFile(t, "rendered.yaml", docs(files["ruralz.yaml"], files["ai/a-support.yaml"], files["ai/b-draft.yaml"]))
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"the default", nil, modelsTable},
		{"text", []string{"--output", "text"}, modelsTable},
		{"json", []string{"--output", "json"}, modelsJSON},
	} {
		for src, path := range map[string]string{"a directory": dir, "one file": file} {
			t.Run(tc.name+" of "+src, func(t *testing.T) {
				run(t, nil, append([]string{"ai", "models", path}, tc.args...)...).want(t, tc.name, command.ExitOK, tc.want, "")
			})
		}
	}
}

// TestModelsOfTheWorkingDirectory reads the Bundle of the working directory
// without a DIR.
func TestModelsOfTheWorkingDirectory(t *testing.T) {
	t.Chdir(writeBundle(t, modelsBundle()))
	run(t, nil, "ai", "models").want(t, "no DIR", command.ExitOK, modelsTable, "")
}

// TestModelsOfTheExample lists the AIModel of examples/shop-bundle.
func TestModelsOfTheExample(t *testing.T) {
	run(t, nil, "ai", "models", "../../../examples/shop-bundle").want(t, "examples/shop-bundle", command.ExitOK,
		`AIMODEL       STRATEGY  CANDIDATE  PROVIDER        DIALECT    REGION  MODEL              WEIGHT  INPUT  OUTPUT  CURRENCY  WHEN
support-chat  fallback  primary    anthropic-prod  anthropic  us      claude-sonnet-4-5  -       3      15      USD       -
support-chat  fallback  secondary  openai-prod     openai     us      gpt-4.1-mini       -       -      -       -         ai.estimatedInputTokens < 100000
`, "")
}

// TestModelsNone prints the header alone, or an empty array, for a Bundle
// without an AIModel.
func TestModelsNone(t *testing.T) {
	dir := writeBundle(t, map[string]string{"ruralz.yaml": gatewayDoc, "ai.yaml": openaiDoc})
	run(t, nil, "ai", "models", dir).want(t, "text", command.ExitOK, header, "")
	run(t, nil, "ai", "models", "--output", "json", dir).want(t, "json", command.ExitOK, "[]\n", "")
}

// TestModelsUnprintable keeps a table on one line per candidate and shows
// no control or bidirectional formatting character of a name, which the
// JSON form carries as the Bundle has it.
func TestModelsUnprintable(t *testing.T) {
	dir := writeBundle(t, map[string]string{"ruralz.yaml": gatewayDoc, "ai.yaml": docs(openaiDoc, `apiVersion: ruralz/v1alpha1
kind: AIModel
metadata: {name: chat}
spec:
  strategy: fallback
  candidates:
    - {name: "a\tb", provider: openai-prod, model: "gpt\u001b[31m\u202e\nx"}
`)})
	run(t, nil, "ai", "models", dir).want(t, "text", command.ExitOK,
		"AIMODEL  STRATEGY  CANDIDATE  PROVIDER     DIALECT  REGION  MODEL        WEIGHT  INPUT  OUTPUT  CURRENCY  WHEN\n"+
			"chat     fallback  a b        openai-prod  openai   -       gpt\ufffd[31m\ufffd x  -       -      -       -         -\n", "")
	r := run(t, nil, "ai", "models", "--output", "json", dir)
	var rows []struct{ Candidate, Model string }
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("json = %q, %v", r.stdout, err)
	}
	if rows[0].Candidate != "a\tb" || rows[0].Model != "gpt\x1b[31m\u202e\nx" {
		t.Errorf("json holds %q and %q", rows[0].Candidate, rows[0].Model)
	}
}

// overlaid is modelsBundle with an overlay prod that takes the candidate
// backup of support-chat out and names its model by ${MODEL}.
func overlaid() map[string]string {
	files := modelsBundle()
	files["ai/a-support.yaml"] = strings.Replace(supportDoc, "model: claude-sonnet-4-5", "model: \"${MODEL:-claude-sonnet-4-5}\"", 1)
	files["overlays/prod/models.yaml"] = `apiVersion: ruralz/v1alpha1
kind: AIModel
metadata: {name: support-chat}
spec:
  candidates:
    - {name: backup, $patch: delete}
`
	return files
}

// prodTable is the table of overlaid for the Environment prod.
const prodTable = `AIMODEL       STRATEGY  CANDIDATE  PROVIDER        DIALECT    REGION  MODEL              WEIGHT  INPUT  OUTPUT  CURRENCY  WHEN
draft         fallback  only       anthropic-prod  anthropic  us      claude-input-only  -       1      -       USD       -
support-chat  weighted  primary    anthropic-prod  anthropic  us      claude-opus-4-1    9       -      -       -         -
`

// environments is a file of the Environments staging and prod.
const environments = `apiVersion: ruralz/v1alpha1
kind: Environment
metadata: {name: staging}
spec: {}
---
apiVersion: ruralz/v1alpha1
kind: Environment
metadata: {name: prod}
spec:
  variables: {MODEL: claude-opus-4-1}
`

// TestModelsOfAnEnvironment renders for --env with its overlay and its
// variables, from a file or from Ruralz Control, and without it with the
// process environment's variables.
func TestModelsOfAnEnvironment(t *testing.T) {
	dir, envs := writeBundle(t, overlaid()), writeFile(t, "environments.yaml", environments)
	run(t, nil, "ai", "models", dir, "--env", "prod", "--environments", envs).want(t, "--environments", command.ExitOK, prodTable, "")
	run(t, []string{"MODEL=claude-input-only"}, "ai", "models", dir).want(t, "the process environment", command.ExitOK,
		strings.Replace(modelsTable, "claude-sonnet-4-5  9       3      15 ", "claude-input-only  9       1      -  ", 1), "")

	c := resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/environments/{name}": resttest.JSON(http.StatusOK, `{"name":"prod","spec":{"variables":{"MODEL":"claude-opus-4-1"}},"clusters":[]}`),
	})
	run(t, nil, append([]string{"ai", "models", dir, "--env", "prod"}, c.Args()...)...).want(t, "--control", command.ExitOK, prodTable, "")
	if got, want := c.Lines(), []string{"GET /api/v1/environments/prod"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// TestModelsInvalidBundle exits 2 for a Bundle that does not validate, its
// diagnostics on standard error and nothing on standard output, whatever
// the format; a warning alone leaves the list and exits 0.
func TestModelsInvalidBundle(t *testing.T) {
	files := modelsBundle()
	files["ai/a-support.yaml"] = strings.Replace(supportDoc, "provider: openai-prod", "provider: openai-pord", 1)
	dir := writeBundle(t, files)
	const finding = `ai/a-support.yaml:9:17 error RZ-CFG-009 AIModel/support-chat spec.candidates[name=backup].provider: ` +
		`AIProvider "openai-pord" not found (did you mean "openai-prod"?)` + "\n"
	for _, format := range []string{"text", "json"} {
		run(t, nil, "ai", "models", "--output", format, dir).want(t, format, command.ExitNoResult, "", finding)
	}
	r := run(t, nil, "ai", "models", t.TempDir())
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz.yaml error RZ-CFG-016: ") {
		t.Errorf("a directory without ruralz.yaml = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}

	files = modelsBundle()
	files["ai/a-support.yaml"] = strings.Replace(supportDoc, "model: gpt-4.1-mini", "model: \"${MODEL_TOKEN:-gpt-4.1-mini}\"", 1)
	r = run(t, nil, "ai", "models", writeBundle(t, files))
	if r.code != command.ExitOK || r.stdout != modelsTable || !strings.Contains(r.stderr, " warning RZ-CFG-013 AIModel/support-chat ") {
		t.Errorf("a warning = exit %d, stdout\n%s\nstderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestModelsUnreadable exits 2 for a source that cannot be read.
func TestModelsUnreadable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	r := run(t, nil, "ai", "models", missing)
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz ai models: cannot read "+missing+": ") {
		t.Errorf("a missing source = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	envs := writeFile(t, "environments.yaml", "")
	run(t, nil, "ai", "models", writeBundle(t, modelsBundle()), "--env", "prod", "--environments", envs).
		want(t, "a file without an Environment", command.ExitNoResult, "", "ruralz ai models: no Environment in "+envs+"\n")
}

// errFull is a full disk behind standard output.
var errFull = errors.New("no space left on device")

// full refuses every write.
type full struct{}

func (full) Write([]byte) (int, error) { return 0, errFull }

// TestModelsUnwritten exits 2 when the list cannot be written.
func TestModelsUnwritten(t *testing.T) {
	dir := writeBundle(t, modelsBundle())
	for _, format := range []string{"text", "json"} {
		runTo(t, full{}, nil, "ai", "models", "--output", format, dir).want(t, format, command.ExitNoResult, "",
			"ruralz ai models: write standard output: no space left on device\n")
	}
}

// revisions is a Ruralz Control that holds rev, recorded for prod, and
// answers its content with content.
func revisions(t *testing.T, rev revision.Revision, content []byte) *resttest.Control {
	t.Helper()
	held := func(r *http.Request) bool {
		env := r.URL.Query().Get("environment")
		return env == "" || env == "prod"
	}
	return resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/revisions": func(w http.ResponseWriter, r *http.Request) {
			body := `{"revisions":[]}`
			if held(r) && r.URL.Query().Get("digestPrefix") == rev.Digest.Hex()[:12] {
				body = `{"revisions":[{"digest":"` + rev.Digest.String() + `"}]}`
			}
			resttest.JSON(http.StatusOK, body)(w, r)
		},
		"GET /api/v1/revisions/{digest}/content": func(w http.ResponseWriter, r *http.Request) {
			if !held(r) || r.PathValue("digest") != rev.Digest.String() {
				resttest.Problem(http.StatusNotFound, "RZ-CP-025", "Revision "+r.PathValue("digest")+" is not found")(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.ruralz.canonical.v1+json")
			_, _ = w.Write(content)
		},
	})
}

// TestModelsOfARevision lists a Revision of Ruralz Control as it lists the
// Bundle the Revision was built from, named by its digest or its first 12
// hex digits, of any Environment or of the one of --env.
func TestModelsOfARevision(t *testing.T) {
	rev := build(t, writeBundle(t, modelsBundle()))
	digest, short := rev.Digest.String(), rev.Digest.Short()
	content := "GET /api/v1/revisions/" + digest + "/content"
	for _, tc := range []struct {
		name     string
		args     []string
		want     string
		requests []string
	}{
		{"a digest", []string{"--revision", digest}, modelsTable, []string{content}},
		{"a digest, as JSON", []string{"--revision", digest, "--output", "json"}, modelsJSON, []string{content}},
		{"a digest of an Environment", []string{"--revision", digest, "--env", "prod"}, modelsTable, []string{content + "?environment=prod"}},
		{
			"rev-",
			[]string{"--revision", short},
			modelsTable,
			[]string{"GET /api/v1/revisions?digestPrefix=" + short[len("rev-"):] + "&limit=2", content},
		},
		{
			"rev- of an Environment",
			[]string{"--revision", short, "--env", "prod"},
			modelsTable,
			[]string{"GET /api/v1/revisions?digestPrefix=" + short[len("rev-"):] + "&environment=prod&limit=2", content + "?environment=prod"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := revisions(t, rev, rev.Content)
			run(t, nil, slices.Concat([]string{"ai", "models"}, tc.args, c.Args())...).want(t, tc.name, command.ExitOK, tc.want, "")
			if got := c.Lines(); !slices.Equal(got, tc.requests) {
				t.Errorf("requests\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.requests, "\n"))
			}
		})
	}
}

// TestModelsOfARevisionWithPins lists a Revision whose Bundle pins a file:
// its content names the file by digest alone, which Ruralz Control held
// against the file when it recorded the Revision.
func TestModelsOfARevisionWithPins(t *testing.T) {
	const document = "{ shop }"
	hash := sha256.Sum256([]byte(document))
	trusted := `{"` + hex.EncodeToString(hash[:]) + `":"` + document + `"}`
	files := modelsBundle()
	files["trusted.json"] = trusted
	files[".ruralzignore"] = "trusted.json\n"
	files["trusted.yaml"] = `apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: trusted}
spec:
  type: validation.graphql
  config:
    trustedDocuments: {file: trusted.json, digest: "` + revision.Sum([]byte(trusted)).String() + `"}
`
	rev := build(t, writeBundle(t, files))
	c := revisions(t, rev, rev.Content)
	run(t, nil, slices.Concat([]string{"ai", "models", "--revision", rev.Digest.String()}, c.Args())...).
		want(t, "a Revision that pins a file", command.ExitOK, modelsTable, "")
}

// TestModelsRevisionRefusals exits 2 for a Revision Ruralz Control does not
// hold, printing its problem document with --output json, and for content
// that does not hash to the digest.
func TestModelsRevisionRefusals(t *testing.T) {
	files := modelsBundle()
	rev := build(t, writeBundle(t, files))
	delete(files, "ai/a-support.yaml")
	other := build(t, writeBundle(t, files))
	digest, short := rev.Digest.String(), rev.Digest.Short()
	c := revisions(t, rev, other.Content)
	list := func(args ...string) result {
		return run(t, nil, slices.Concat([]string{"ai", "models"}, args, c.Args())...)
	}
	list("--revision", other.Digest.String()).want(t, "an unknown digest", command.ExitNoResult, "",
		"ruralz ai models: RZ-CP-025: Revision "+other.Digest.String()+" is not found\n")
	list("--revision", other.Digest.Short()).want(t, "an unknown rev-", command.ExitNoResult, "",
		"ruralz ai models: no Revision is "+other.Digest.Short()+"\n")
	list("--revision", short, "--env", "staging").want(t, "rev- of another Environment", command.ExitNoResult, "",
		"ruralz ai models: no Revision of Environment staging is "+short+"\n")
	list("--revision", digest, "--env", "staging").want(t, "a digest of another Environment", command.ExitNoResult, "",
		"ruralz ai models: RZ-CP-025: Revision "+digest+" is not found\n")
	r := list("--revision", other.Digest.String(), "--output", "json")
	var doc struct{ Code string }
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc.Code != "RZ-CP-025" || r.code != command.ExitNoResult {
		t.Errorf("json = exit %d, %q, %v; want 2 and the problem document", r.code, r.stdout, err)
	}
	r = list("--revision", digest)
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, "error RZ-CFG-027") {
		t.Errorf("content of another Revision = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestModelsUsage refuses the flag combinations that name no Bundle, two,
// or something that would have no effect.
func TestModelsUsage(t *testing.T) {
	dir, envs := writeBundle(t, modelsBundle()), writeFile(t, "environments.yaml", environments)
	digest := "sha256:" + strings.Repeat("ab", 32)
	control := []string{"--control", "https://control.example:8090"}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"two DIRs", []string{dir, dir}, "unexpected argument " + strconv.Quote(dir)},
		{"--env with nothing that holds it", []string{dir, "--env", "prod"}, "--env needs --environments, or --control and --token-file to read the Environment from Ruralz Control"},
		{"an empty --env", []string{dir, "--env", "", "--environments", envs}, "--env needs an Environment name"},
		{"an empty --environments", []string{dir, "--env", "prod", "--environments", ""}, "--environments needs a file"},
		{"--environments without --env", []string{dir, "--environments", envs}, "--environments needs --env: ruralz ai models renders one Environment"},
		{"--control without a use", append([]string{dir}, control...), "--control serves --revision, and --env without --environments"},
		{"--token-file beside --environments", []string{dir, "--env", "prod", "--environments", envs, "--token-file", "token"}, "--token-file serves --revision, and --env without --environments"},
		{"--ca-file without a use", []string{dir, "--ca-file", "ca.pem"}, "--ca-file serves --revision, and --env without --environments"},
		{"another output format", []string{dir, "--output", "yaml"}, `unsupported --output "yaml" (want text or json)`},
		{"--revision and DIR", append([]string{dir, "--revision", digest}, control...), "--revision takes the place of DIR: give it or " + dir + ", not both"},
		{"--revision and --environments", append([]string{"--revision", digest, "--env", "prod", "--environments", envs}, control...), "--environments applies to DIR: a Revision is rendered already"},
		{"--revision without --control", []string{"--revision", digest}, "--revision needs --control and --token-file: a Revision is read from Ruralz Control"},
		{"--revision without --token-file", append([]string{"--revision", digest}, control...), "--token-file is required"},
		{"--revision with an empty --env", append([]string{"--revision", digest, "--env", ""}, control...), "--env needs an Environment name"},
		{"an empty --revision", append([]string{"--revision", ""}, control...), `--revision "": name the Revision by its digest, sha256:<64 hex>, or as rev-<12 hex>`},
		{"a short digest", append([]string{"--revision", "sha256:abab"}, control...), `--revision "sha256:abab": name the Revision by its digest, sha256:<64 hex>, or as rev-<12 hex>`},
		{"a tag", append([]string{"--revision", "latest"}, control...), `--revision "latest": name the Revision by its digest, sha256:<64 hex>, or as rev-<12 hex>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, nil, append([]string{"ai", "models"}, tc.args...)...).want(t, tc.name, command.ExitNoResult, "",
				"ruralz ai models: "+tc.want+"\nRun 'ruralz ai models --help' for usage.\n")
		})
	}
}

// TestModelsMilestone: the release does not serve ruralz ai models before
// the AI gateway track exits, and a build that serves it lists it in the
// help of its noun.
func TestModelsMilestone(t *testing.T) {
	var out, errOut strings.Builder
	sio := command.NewIO(&out, &errOut, nil, epoch, "linux")
	args := []string{"ai", "models", "--help"}
	before := milestone.Serving{Release: 2}
	if code := command.Execute(t.Context(), sio, "ruralz", command.Serve(Specs(Options{}), before), args); code != command.ExitNoResult ||
		out.String() != "" || errOut.String() != "ruralz ai models is Planned (M3: AI gateway) and not in this build\n" {
		t.Errorf("before the track exits = exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	r := run(t, nil, "ai", "--help")
	if r.code != command.ExitOK || !strings.Contains(r.stdout, "  models  List AIModel candidates\n") {
		t.Errorf("ruralz ai --help = exit %d, %q", r.code, r.stdout)
	}
}

// update rewrites the golden files: go test ./internal/cli/ai -update.
var update = flag.Bool("update", false, "rewrite testdata golden files")

// TestModelsHelp pins the help of ruralz ai models.
func TestModelsHelp(t *testing.T) {
	path := filepath.Join("testdata", "models-help.golden")
	if *update {
		if err := os.WriteFile(path, []byte(run(t, nil, "ai", "models", "--help").stdout), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	run(t, nil, "ai", "models", "--help").want(t, "--help", command.ExitOK, string(want), "")
}
