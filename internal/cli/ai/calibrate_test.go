// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// TestCalibrateDialects has every dialect count the text for a model by the
// call that its provider documents, with the credential where the dialect
// takes it.
func TestCalibrateDialects(t *testing.T) {
	const arn = "arn:aws:bedrock:eu-central-1:111122223333:inference-profile/eu.anthropic.claude-sonnet-4-5-20250929-v1:0"
	for _, tc := range []struct {
		dialect              v1alpha1.AIDialect
		model, endpoint, uri string
		body                 string
	}{
		{
			v1alpha1.AIDialectOpenAI, "gpt-4.1-mini", "POST /v1/responses/input_tokens", "/v1/responses/input_tokens",
			`{"input":"` + testPrompt + `","model":"gpt-4.1-mini"}`,
		},
		{
			v1alpha1.AIDialectAnthropic, "claude-sonnet-4-5", "POST /v1/messages/count_tokens", "/v1/messages/count_tokens",
			`{"messages":[{"content":"` + testPrompt + `","role":"user"}],"model":"claude-sonnet-4-5"}`,
		},
		{
			v1alpha1.AIDialectGemini, "gemini-2.5-pro", "POST /v1beta/models/{model}:countTokens", "/v1beta/models/gemini-2.5-pro:countTokens",
			`{"contents":[{"parts":[{"text":"` + testPrompt + `"}],"role":"user"}]}`,
		},
		{
			v1alpha1.AIDialectBedrock, arn, "POST /model/{modelId}/count-tokens",
			"/model/arn:aws:bedrock:eu-central-1:111122223333:inference-profile%2Feu.anthropic.claude-sonnet-4-5-20250929-v1:0/count-tokens",
			`{"input":{"converse":{"messages":[{"content":[{"text":"` + testPrompt + `"}],"role":"user"}]}}}`,
		},
		{
			v1alpha1.AIDialectMistral, "mistral-large-latest", "POST /v1/responses/input_tokens", "/v1/responses/input_tokens",
			`{"input":"` + testPrompt + `","model":"mistral-large-latest"}`,
		},
		{
			v1alpha1.AIDialectOllama, "llama3.1:8b", "POST /api/chat", "/api/chat",
			`{"messages":[{"content":"` + testPrompt + `","role":"user"}],"model":"llama3.1:8b","options":{"num_predict":1},"stream":false,"truncate":false}`,
		},
	} {
		t.Run(string(tc.dialect), func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: tc.dialect, Models: []string{tc.model}})
			auth := mockai.AuthKey
			if tc.dialect == v1alpha1.AIDialectOllama {
				auth = mockai.AuthNone
			}
			l.provider("main", tc.dialect, s.URL(), keyOf(tc.dialect), tc.model)
			l.calibrate("--output", "json").want(t, "calibrate", command.ExitOK, ratioJSON([3]string{"main", tc.model, "1.5"}), "")
			calls := s.Calls()
			if len(calls) != 1 {
				t.Fatalf("%d calls, want 1", len(calls))
			}
			c := calls[0]
			if c.Problem != "" || c.Endpoint != tc.endpoint || c.URI != tc.uri || c.Auth != auth || c.Stream || string(c.Body) != tc.body {
				t.Errorf("the call = %s, %s, authenticated by %q, stream %v, problem %q, body\n%s\nwant %s, %s, %q and\n%s",
					c.Endpoint, c.URI, c.Auth, c.Stream, c.Problem, c.Body, tc.endpoint, tc.uri, auth, tc.body)
			}
		})
	}
}

// ratioJSON is what calibrate prints with --output json for rows of
// provider, model and ratio.
func ratioJSON(rows ...[3]string) string {
	var b strings.Builder
	b.WriteString("[")
	for i, r := range rows {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "\n  {\n    \"provider\": %q,\n    \"model\": %q,\n    \"ratio\": %q\n  }", r[0], r[1], r[2])
	}
	b.WriteString("\n]\n")
	return b.String()
}

// TestCalibrateFormats prints a row per provider and model that any AIModel
// names, in the order of their names, and measures a pair that several
// candidates name once and a provider that none names never.
func TestCalibrateFormats(t *testing.T) {
	l := newLab(t)
	counts := map[string]int{"openai": 5, "anthropic": 6}
	servers := map[string]*mockai.Server{}
	for name, dialect := range map[string]v1alpha1.AIDialect{"openai": v1alpha1.AIDialectOpenAI, "anthropic": v1alpha1.AIDialectAnthropic, "unused": v1alpha1.AIDialectOpenAI} {
		servers[name] = l.mock(mockai.Config{Dialect: dialect, Count: func(string) int64 { return int64(counts[name]) }})
	}
	l.provider("openai", v1alpha1.AIDialectOpenAI, servers["openai"].URL(), ownKey, "gpt-b", "gpt-a")
	l.provider("anthropic", v1alpha1.AIDialectAnthropic, servers["anthropic"].URL(), ownKey, "claude")
	l.provider("unused", v1alpha1.AIDialectOpenAI, servers["unused"].URL(), "{apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET}}}")
	l.docs = append(l.docs, "apiVersion: ruralz/v1alpha1\nkind: AIModel\nmetadata: {name: again}\nspec:\n  strategy: fallback\n  candidates:\n"+
		"    - {name: one, provider: anthropic, model: claude}\n    - {name: two, provider: openai, model: gpt-a}\n")
	l.calibrate().want(t, "yaml, the default", command.ExitOK,
		ratioDoc("anthropic", "claude", "1.5")+"---\n"+ratioDoc("openai", "gpt-a", "1.25")+"      - model: gpt-b\n        ratio: \"1.25\"\n", "")
	l.calibrate("--output", "yaml").want(t, "yaml", command.ExitOK,
		ratioDoc("anthropic", "claude", "1.5")+"---\n"+ratioDoc("openai", "gpt-a", "1.25")+"      - model: gpt-b\n        ratio: \"1.25\"\n", "")
	l.calibrate("--output", "json").want(t, "json", command.ExitOK,
		ratioJSON([3]string{"anthropic", "claude", "1.5"}, [3]string{"openai", "gpt-a", "1.25"}, [3]string{"openai", "gpt-b", "1.25"}), "")
	for name, want := range map[string]int{"openai": 3 * 2, "anthropic": 3 * 1, "unused": 0} {
		if calls := servers[name].Calls(); len(calls) != want {
			t.Errorf("%d calls of %s in three runs, want %d", len(calls), name, want)
		}
	}
}

// TestCalibrateOthers measures the other models when one fails, whatever the
// format, and exits 2.
func TestCalibrateOthers(t *testing.T) {
	l := newLab(t)
	works, down := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI}), l.mock(mockai.Config{Dialect: v1alpha1.AIDialectGemini})
	if err := down.SetAnswer(mockai.CountTokens, mockai.Answer{Failure: mockai.Overloaded}); err != nil {
		t.Fatal(err)
	}
	l.provider("works", v1alpha1.AIDialectOpenAI, works.URL(), ownKey, "a")
	l.provider("down", v1alpha1.AIDialectGemini, down.URL(), ownKey, "a", "b")
	const cause = ": the provider failed or has no capacity (HTTP status 503)\n"
	failures := "ruralz ai calibrate: AIProvider down, model a" + cause + "ruralz ai calibrate: AIProvider down, model b" + cause
	l.calibrate().want(t, "yaml", command.ExitNoResult, ratioDoc("works", "a", "1.5"), failures)
	l.calibrate("--output", "json").want(t, "json", command.ExitNoResult, ratioJSON([3]string{"works", "a", "1.5"}), failures)

	l.candidates = l.candidates[1:]
	l.calibrate().want(t, "yaml without a ratio", command.ExitNoResult, "", failures)
	l.calibrate("--output", "json").want(t, "json without a ratio", command.ExitNoResult, "[]\n", failures)
}

// TestCalibratePastes: the output is an overlay of the Bundle as it is, and
// its lines below spec go into the resource, whatever the model's name looks
// like in YAML; the estimator then finds the ratio.
func TestCalibratePastes(t *testing.T) {
	models := []string{"llama3.1:8b", "123", "true", "a: b # c", "-", `"q"`, "x'y", "~", "é", "\x1b[31m\u202e\nx"}
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, models...)
	dir := l.bundle()
	r := l.run(dir, "--prompts", writeFile(t, "prompts.txt", testPrompt))
	if r.code != command.ExitOK || r.stderr != "" {
		t.Fatalf("calibrate = exit %d, stderr %q", r.code, r.stderr)
	}
	bundle, err := os.ReadFile(filepath.Join(dir, "ruralz.yaml")) //nolint:gosec // G304: a file of this test.
	if err != nil {
		t.Fatal(err)
	}
	_, below, ok := strings.Cut(r.stdout, "\nspec:\n")
	pasted := strings.Replace(string(bundle), "spec:\n  dialect: openai\n", "spec:\n  dialect: openai\n"+below, 1)
	if !ok || pasted == string(bundle) {
		t.Fatalf("nothing to paste in\n%s", r.stdout)
	}
	overlaid := writeBundle(t, map[string]string{"ruralz.yaml": string(bundle), "overlays/prod/estimates.yaml": r.stdout})
	for name, req := range map[string]pipeline.Request{
		"pasted": {Source: loader.Source{Path: writeBundle(t, map[string]string{"ruralz.yaml": pasted})}},
		"overlay": {
			Source: loader.Source{Path: overlaid}, Environment: "prod",
			Environments: loader.Source{Path: writeFile(t, "environments.yaml", environments)},
		},
	} {
		p, err := sharedPipeline()
		if err != nil {
			t.Fatal(err)
		}
		res, err := p.Run(t.Context(), req)
		if err != nil || res.Validated == nil || len(res.Diagnostics) > 0 {
			t.Fatalf("%s: %v, diagnostics %v", name, err, res.Diagnostics)
		}
		found, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: "main"})
		p1, _ := hub.Object[v1alpha1.AIProvider](found)
		for _, m := range models {
			if got, err := estimate.RatioOf(p1.Spec.TokenEstimate, m); err != nil || got != 1_500_000_000 {
				t.Errorf("%s: the ratio of %q = %d, %v; want 1.5", name, m, got, err)
			}
		}
	}
}

// TestCalibrateVersions prints each AIProvider in the apiVersion that the
// Bundle writes it in, so that the output is an overlay of a Bundle that mixes
// the versions: one in another version than its base is RZ-CFG-030.
func TestCalibrateVersions(t *testing.T) {
	c, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: c,
		Converters: versions.All(), Now: clocktest.New(epoch()).Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	alpha := func(doc string) string { return versions.In(v1alpha1.APIVersion, doc) }
	beta := func(doc string) string { return versions.In(v1beta1.APIVersion, doc) }
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("newer", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a", "b")
	l.provider("older", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
	l.docs[1], l.docs[2] = beta(l.docs[1]), alpha(l.docs[2])
	dir := l.bundle()
	r := runWith(t, Options{Clock: l.clk, TLS: l.tls, Pipeline: p}, l.environ, "ai", "calibrate", dir, "--prompts", writeFile(t, "prompts.txt", testPrompt))
	r.want(t, "calibrate", command.ExitOK, beta(ratioDoc("newer", "a", "1.5"))+"      - model: b\n        ratio: \"1.5\"\n---\n"+alpha(ratioDoc("older", "a", "1.5")), "")
	overlay := filepath.Join(dir, "overlays", "prod")
	if err := os.MkdirAll(overlay, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overlay, "estimates.yaml"), []byte(r.stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(t.Context(), pipeline.Request{
		Source: loader.Source{Path: dir}, Environment: "prod", Environments: loader.Source{Path: writeFile(t, "environments.yaml", environments)},
	})
	if err != nil || res.Validated == nil || len(res.Diagnostics) > 0 {
		t.Fatalf("the output as an overlay: %v, diagnostics %v", err, res.Diagnostics)
	}
	for _, name := range []string{"newer", "older"} {
		found, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: name})
		if a, ok := hub.Object[v1alpha1.AIProvider](found); !ok || a.Spec.TokenEstimate == nil {
			t.Errorf("the overlay gives %s no tokenEstimate", name)
		}
	}
}

// TestCalibrateNames prints a model's name on one line of standard error
// whatever it holds, and carries it as it is in JSON.
func TestCalibrateNames(t *testing.T) {
	const model = "gpt\x1b[31m\u202e\nx"
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	if err := s.Enqueue(mockai.CountTokens, mockai.Answer{Failure: mockai.UnknownModel}); err != nil {
		t.Fatal(err)
	}
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, model)
	l.calibrate().want(t, "a failure", command.ExitNoResult, "",
		failed("gpt\ufffd[31m\ufffd\ufffdx", "the provider has no such model, or no count endpoint at this baseUrl (HTTP status 404)"))
	var rows []ratioRow
	if r := l.calibrate("--output", "json"); json.Unmarshal([]byte(r.stdout), &rows) != nil || len(rows) != 1 || rows[0].Model != model {
		t.Errorf("json = %q", r.stdout)
	}
}

// TestCalibrateNothing exits 0 for a Bundle whose AIModels name nothing to
// measure, and says so.
func TestCalibrateNothing(t *testing.T) {
	l := newLab(t)
	l.provider("idle", v1alpha1.AIDialectOpenAI, "", "{apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET}}}")
	const note = "the Bundle has no AIModel, so there is nothing to measure\n"
	l.calibrate().want(t, "yaml", command.ExitOK, "", note)
	l.calibrate("--output", "json").want(t, "json", command.ExitOK, "[]\n", note)
}

// TestCalibrateSample measures with the sample when --prompts names no text:
// prose, code and other languages in about 1,450 tokens, which fit the
// smallest default context of an ollama server.
func TestCalibrateSample(t *testing.T) {
	l := newLab(t)
	e, err := estimate.New(l.clk)
	if err != nil {
		t.Fatal(err)
	}
	own := e.Count([]byte(sample))
	if own < 1400 || own > 1500 || strings.ContainsRune(sample, '\r') {
		t.Errorf("the sample has %d tokens and %d bytes", own, len(sample))
	}
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, Count: func(text string) int64 {
		if text != sample {
			t.Errorf("the provider got %d bytes that are not the sample", len(text))
		}
		return 2 * own
	}})
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
	l.run(l.bundle()).want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "2.0"), "")
}

// TestCalibratePrompts measures with the text of --prompts, as it is but for
// a byte order mark, and refuses a file that holds none, without a call and
// without repeating it.
func TestCalibratePrompts(t *testing.T) {
	utf16 := func(order string, s string) string {
		b := order
		for _, r := range s {
			if order == "\xff\xfe" {
				b += string([]byte{byte(r), 0}) //nolint:gosec // G115: the test's text is ASCII.
			} else {
				b += string([]byte{0, byte(r)}) //nolint:gosec // G115: the test's text is ASCII.
			}
		}
		return b
	}
	longest := strings.Repeat("a b\n", maxPromptsBytes/4)
	for _, tc := range []struct {
		name, content string
		// sent is what the provider gets, and refusal why it gets nothing.
		sent, refusal string
	}{
		{"a text", " two\r\nlines \n", " two\r\nlines \n", ""},
		{"other languages", "日本語 und Übermut 🚲", "日本語 und Übermut 🚲", ""},
		{"a byte order mark", "\ufeffhello", "hello", ""},
		{"the longest", longest, longest, ""},
		{"one byte more", longest + "a", "", "it is longer than 1 MiB"},
		{"empty", "", "", "it holds no text"},
		{"white space", " \r\n\t\n", "", "it holds no text"},
		{"a byte order mark alone", "\ufeff", "", "it holds no text"},
		{"bytes that are no UTF-8", "secret \xff\xfa", "", "it is not UTF-8 text"},
		{"UTF-16", utf16("\xff\xfe", "secret"), "", "it is UTF-16 text: convert it to UTF-8 first"},
		{"UTF-16 with the high byte first", utf16("\xfe\xff", "secret"), "", "it is UTF-16 text: convert it to UTF-8 first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			sent := make(chan string, 1)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, Count: func(text string) int64 {
				sent <- text
				return 1 << 20
			}})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
			file := writeFile(t, "prompts.txt", tc.content)
			r := l.run(l.bundle(), "--prompts", file)
			if tc.refusal != "" {
				r.want(t, "calibrate", command.ExitNoResult, "",
					"ruralz ai calibrate: --prompts "+file+": "+tc.refusal+"\nRun 'ruralz ai calibrate --help' for usage.\n")
				if len(s.Calls()) != 0 {
					t.Error("the provider was called")
				}
				return
			}
			if r.code != command.ExitOK || r.stderr != "" {
				t.Fatalf("calibrate = exit %d, stderr %q", r.code, r.stderr)
			}
			if got := <-sent; got != tc.sent {
				t.Errorf("the provider got %d bytes, want %d", len(got), len(tc.sent))
			}
		})
	}
	l := newLab(t)
	missing := filepath.Join(t.TempDir(), "none.txt")
	r := l.run(l.bundle(), "--prompts", missing)
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz ai calibrate: cannot read "+missing+": ") {
		t.Errorf("a file that is not there = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	dir := t.TempDir()
	if r := l.run(l.bundle(), "--prompts", dir); r.code != command.ExitNoResult || !strings.HasPrefix(r.stderr, "ruralz ai calibrate: cannot read "+dir+": ") {
		t.Errorf("a directory = exit %d, stderr %q", r.code, r.stderr)
	}
}

// TestCalibrateSource exits 2 for a Bundle that cannot be read or is
// invalid, with its diagnostics on standard error, and calls nobody; a
// warning alone does not stop it. Without DIR it reads the working
// directory.
func TestCalibrateSource(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
	missing := filepath.Join(t.TempDir(), "none")
	if r := l.run(missing); r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz ai calibrate: ") || !strings.Contains(r.stderr, missing) {
		t.Errorf("a DIR that is not there = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	candidate := l.candidates[0]
	l.candidates[0] = strings.Replace(candidate, "provider: main", "provider: mian", 1)
	for _, format := range []string{"yaml", "json"} {
		l.calibrate("--output", format).want(t, "an invalid Bundle", command.ExitNoResult, "",
			"ruralz.yaml:22:28 error RZ-CFG-009 AIModel/chat spec.candidates[name=c0].provider: AIProvider \"mian\" not found (did you mean \"main\"?)\n")
	}
	if calls := s.Calls(); len(calls) != 0 {
		t.Errorf("%d calls for a Bundle that is none", len(calls))
	}
	l.candidates[0] = strings.Replace(candidate, `model: "a"`, `model: "${MODEL_TOKEN:-a}"`, 1)
	if r := l.calibrate(); r.code != command.ExitOK || r.stdout != ratioDoc("main", "a", "1.5") || !strings.Contains(r.stderr, " warning RZ-CFG-013 AIModel/chat ") {
		t.Errorf("a warning = exit %d, stdout\n%s\nstderr %q", r.code, r.stdout, r.stderr)
	}
	l.candidates[0] = candidate
	t.Chdir(l.bundle())
	l.run().want(t, "without DIR", command.ExitOK, ratioDoc("main", "a", "0.01"), "")
}

// TestCalibrateUnwritten exits 2 when the ratios cannot be written.
func TestCalibrateUnwritten(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
	for _, format := range []string{"yaml", "json"} {
		runTo(t, l.options(), full{}, l.environ, "ai", "calibrate", "--output", format, l.bundle()).want(t, format, command.ExitNoResult, "",
			"ruralz ai calibrate: write standard output: no space left on device\n")
	}
}

// TestCalibrateUsage refuses flags that name nothing, no one Environment or
// something that would have no effect.
func TestCalibrateUsage(t *testing.T) {
	dir, envs := writeBundle(t, modelsBundle()), writeFile(t, "environments.yaml", environments)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"two DIRs", []string{dir, dir}, "unexpected argument " + strconv.Quote(dir)},
		{"an empty --prompts", []string{dir, "--prompts", ""}, "--prompts needs a file"},
		{"an empty --secret-overrides", []string{dir, "--secret-overrides", ""}, "--secret-overrides needs a file"},
		{"--env with nothing that holds it", []string{dir, "--env", "prod"}, "--env needs --environments, or --control and --token-file to read the Environment from Ruralz Control"},
		{"an empty --env", []string{dir, "--env", "", "--environments", envs}, "--env needs an Environment name"},
		{"an empty --environments", []string{dir, "--env", "prod", "--environments", ""}, "--environments needs a file"},
		{"--environments without --env", []string{dir, "--environments", envs}, "--environments needs --env: ruralz ai calibrate renders one Environment"},
		{"--control without a use", []string{dir, "--control", "https://control.example:8090"}, "--control serves --env without --environments"},
		{"another output format", []string{dir, "--output", "text"}, `unsupported --output "text" (want yaml or json)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, nil, append([]string{"ai", "calibrate"}, tc.args...)...).want(t, tc.name, command.ExitNoResult, "",
				"ruralz ai calibrate: "+tc.want+"\nRun 'ruralz ai calibrate --help' for usage.\n")
		})
	}
	r := run(t, []string{"RURALZ_FETCH_ALLOW=everything"}, "ai", "calibrate", dir)
	r.want(t, "an unusable RURALZ_FETCH_ALLOW", command.ExitNoResult, "",
		"ruralz ai calibrate: egress: invalid RURALZ_FETCH_ALLOW entry: RURALZ_FETCH_ALLOW entry 1 (\"everything\"): not an IP address, a CIDR prefix or env-proxy\n")
}

// TestCalibrateMilestone: the release does not serve ruralz ai calibrate
// before the AI gateway track exits, and a build that serves it lists it in
// the help of its noun.
func TestCalibrateMilestone(t *testing.T) {
	var out, errOut strings.Builder
	specs := command.Serve(Specs(Options{}), milestone.Serving{Release: 2})
	code := command.Execute(t.Context(), command.NewIO(&out, &errOut, nil, epoch, "linux"), "ruralz", specs, []string{"ai", "calibrate"})
	if code != command.ExitNoResult || out.String() != "" || errOut.String() != "ruralz ai calibrate is Planned (M3: AI gateway) and not in this build\n" {
		t.Errorf("before the track exits = exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if r := run(t, nil, "ai", "--help"); r.code != command.ExitOK || !strings.Contains(r.stdout, "  calibrate  Measure tokenEstimate ratios with each provider's own token counts\n") {
		t.Errorf("ruralz ai --help = exit %d, %q", r.code, r.stdout)
	}
}

// TestRatio rounds up to two decimals and never to zero.
func TestRatio(t *testing.T) {
	for _, tc := range []struct {
		tokens, own int64
		want        string
	}{
		{4, 4, "1.0"},
		{8, 4, "2.0"},
		{6, 4, "1.5"},
		{5, 4, "1.25"},
		{105, 100, "1.05"},
		{1310, 1000, "1.31"},
		{1311, 1000, "1.32"},
		{1301, 1000, "1.31"},
		{1300, 1000, "1.3"},
		{1999, 1000, "2.0"},
		{99, 100, "0.99"},
		{9, 10, "0.9"},
		{991, 1000, "1.0"},
		{1, 1 << 20, "0.01"},
		{100001, 10000, "10.01"},
		{math.MaxInt64 / 1024, 1, "9007199254740991.0"},
	} {
		if got := ratio(tc.tokens, tc.own); got != tc.want {
			t.Errorf("ratio(%d, %d) = %s, want %s", tc.tokens, tc.own, got, tc.want)
		}
	}
}
