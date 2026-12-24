// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
)

// environments answers the Environments envFile declares, as
// environments.get does.
func environments(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	timeout := map[string]string{"staging": "3s", "prod": "4s"}[name]
	if timeout == "" {
		resttest.Problem(http.StatusNotFound, "RZ-CP-025", "Environment "+name+" is not found")(w, r)
		return
	}
	resttest.JSON(http.StatusOK, `{"name":"`+name+`","spec":{"variables":{"TIMEOUT":"`+timeout+`"}},"clusters":[],"mixed":false,"builds":[]}`)(w, r)
}

// control serves environments and the operations of more.
func control(t *testing.T, more map[string]http.HandlerFunc) *resttest.Control {
	t.Helper()
	answers := map[string]http.HandlerFunc{"GET /api/v1/environments/{name}": environments}
	for pattern, h := range more {
		answers[pattern] = h
	}
	return resttest.New(t, answers)
}

// TestEnvironmentOfControl renders an Environment of Ruralz Control as every
// command renders the same one of --environments, reading each once.
func TestEnvironmentOfControl(t *testing.T) {
	dir, envs := writeBundle(t, simpleBundle()), envFile(t)
	for _, tc := range []struct {
		name string
		args []string
		read []string
	}{
		{"validate", []string{"validate", "--output", "json", "--env", "prod", dir}, []string{"prod"}},
		{"render", []string{"render", "--env", "prod", dir}, []string{"prod"}},
		{"render --effective", []string{"render", "--effective", "--env", "staging", dir}, []string{"staging"}},
		{"build", []string{"build", "--output", "json", "--env", "prod", dir}, []string{"prod"}},
		{"export", []string{"export", "openapi", dir, "--env", "prod"}, []string{"prod"}},
		{"audit", []string{"audit", "--output", "json", "--env", "prod", dir}, []string{"prod"}},
		{"diff --env", []string{"diff", "--env", "prod", dir, dir}, []string{"prod"}},
		{"diff --from-env", []string{"diff", "--from-env", "staging", "--to-env", "prod", dir, dir}, []string{"staging", "prod"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"bundle"}, tc.args...)
			file := run(t, append(args, "--environments", envs)...)
			c := control(t, nil)
			got := run(t, append(args, c.Args()...)...)
			got.want(t, tc.name, file.code, file.stdout, file.stderr)
			var want []string
			for _, name := range tc.read {
				want = append(want, "GET /api/v1/environments/"+name)
			}
			if lines := c.Lines(); !slices.Equal(lines, want) {
				t.Errorf("requests %q, want %q", lines, want)
			}
		})
	}
}

// TestEnvironmentOfControlRefused exits 2 for an Environment Ruralz Control
// does not hold, printing its problem document with --output json.
func TestEnvironmentOfControlRefused(t *testing.T) {
	c := control(t, nil)
	dir := writeBundle(t, simpleBundle())
	r := run(t, append([]string{"bundle", "build", "--env", "qa", dir}, c.Args()...)...)
	r.want(t, "text", command.ExitNoResult, "", "ruralz bundle build: RZ-CP-025: Environment qa is not found\n")
	r = run(t, append([]string{"bundle", "build", "--output", "json", "--env", "qa", dir}, c.Args()...)...)
	r.wantCode(t, "json", command.ExitNoResult)
	var doc struct{ Code string }
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc.Code != "RZ-CP-025" {
		t.Errorf("stdout = %q, %v, want the problem document", r.stdout, err)
	}
}

// recorded is a Revision of a fake Ruralz Control.
type recorded struct {
	rev          revision.Revision
	environments []string
	// content is what its content answers, nil for the Revision's.
	content []byte
}

// revisions serves the Revisions rs as revisions.list, get and content do.
func revisions(rs ...recorded) map[string]http.HandlerFunc {
	find := func(w http.ResponseWriter, r *http.Request) (recorded, bool) {
		env := r.URL.Query().Get("environment")
		for _, one := range rs {
			if one.rev.Digest.String() == r.PathValue("digest") && (env == "" || slices.Contains(one.environments, env)) {
				return one, true
			}
		}
		resttest.Problem(http.StatusNotFound, "RZ-CP-025", "Revision "+r.PathValue("digest")+" is not found")(w, r)
		return recorded{}, false
	}
	return map[string]http.HandlerFunc{
		"GET /api/v1/revisions": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			var got []string
			for _, one := range rs {
				d := one.rev.Digest
				if d.Hex()[:12] == q.Get("digestPrefix") && (q.Get("environment") == "" || slices.Contains(one.environments, q.Get("environment"))) {
					got = append(got, `{"digest":"`+d.String()+`"}`)
				}
			}
			resttest.JSON(http.StatusOK, `{"revisions":[`+strings.Join(got, ",")+`]}`)(w, r)
		},
		"GET /api/v1/revisions/{digest}": func(w http.ResponseWriter, r *http.Request) {
			if one, ok := find(w, r); ok {
				envs, _ := json.Marshal(one.environments)
				resttest.JSON(http.StatusOK, `{"digest":"`+one.rev.Digest.String()+`","environments":`+string(envs)+`}`)(w, r)
			}
		},
		"GET /api/v1/revisions/{digest}/content": func(w http.ResponseWriter, r *http.Request) {
			if one, ok := find(w, r); ok {
				content := one.content
				if content == nil {
					content = one.rev.Content
				}
				w.Header().Set("Content-Type", "application/vnd.ruralz.canonical.v1+json")
				_, _ = w.Write(content)
			}
		},
	}
}

// TestDiffRevisionSources compares Revisions of Ruralz Control, named by the
// digest or its first 12 hex digits, with a Bundle and with each other. The
// side names the Environment its flag looks in, else the one that records
// the Revision, when that is one.
func TestDiffRevisionSources(t *testing.T) {
	dir, envs := writeBundle(t, simpleBundle()), envFile(t)
	prod, staging := build(t, dir, envs, "prod"), build(t, dir, envs, "staging")
	shared := build(t, dir, "", "")
	rs := []recorded{
		{rev: prod, environments: []string{"prod"}},
		{rev: staging, environments: []string{"staging"}},
		{rev: shared, environments: []string{"dev", "qa"}},
	}
	at := func(d revision.Digest, query string) string { return "GET /api/v1/revisions/" + d.String() + query }
	lookup := func(d revision.Digest, env string) string {
		if env != "" {
			env = "&environment=" + env
		}
		return "GET /api/v1/revisions?digestPrefix=" + d.Hex()[:12] + env + "&limit=2"
	}
	for _, tc := range []struct {
		name string
		args []string
		code int
		// from and to are the Environments the sides name, the same for a
		// diff that names one, and requests the lines Ruralz Control got.
		from, to string
		requests []string
	}{
		{
			"rev- and a Bundle",
			[]string{prod.Digest.Short(), dir, "--to-env", "prod", "--environments", envs},
			command.ExitOK, "prod", "prod",
			[]string{lookup(prod.Digest, ""), at(prod.Digest, ""), at(prod.Digest, "/content")},
		},
		{
			"a digest",
			[]string{dir, staging.Digest.String()},
			command.ExitNegative, "staging", "staging",
			[]string{at(staging.Digest, ""), at(staging.Digest, "/content")},
		},
		{
			"two Revisions of one Environment flag each",
			[]string{staging.Digest.Short(), prod.Digest.Short(), "--from-env", "staging", "--to-env", "prod"},
			command.ExitNegative, "staging", "prod",
			[]string{
				lookup(staging.Digest, "staging"), at(staging.Digest, "/content?environment=staging"),
				lookup(prod.Digest, "prod"), at(prod.Digest, "/content?environment=prod"),
			},
		},
		{
			"a Revision two Environments record",
			[]string{shared.Digest.Short(), shared.Digest.String()},
			command.ExitOK, "", "",
			[]string{lookup(shared.Digest, ""), at(shared.Digest, ""), at(shared.Digest, "/content"), at(shared.Digest, ""), at(shared.Digest, "/content")},
		},
		{
			"the Environment of a Bundle side read from Ruralz Control",
			[]string{prod.Digest.String(), dir, "--env", "prod"},
			command.ExitOK, "prod", "prod",
			[]string{"GET /api/v1/environments/prod", at(prod.Digest, "/content?environment=prod")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := control(t, revisions(rs...))
			r := run(t, slices.Concat([]string{"bundle", "diff", "--output", "json"}, tc.args, c.Args())...)
			r.wantCode(t, tc.name, tc.code)
			d := decodeDiff(t, r.stdout)
			from, to := d.From["environment"], d.To["environment"]
			if d.Env != "" {
				from, to = d.Env, d.Env
			}
			if from != tc.from || to != tc.to {
				t.Errorf("Environments %q and %q, want %q and %q", from, to, tc.from, tc.to)
			}
			if lines := c.Lines(); !slices.Equal(lines, tc.requests) {
				t.Errorf("requests\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(tc.requests, "\n"))
			}
		})
	}
}

// TestDiffRevisionRefusals exits 2 for a Revision that is none, or more than
// one, of Ruralz Control, and for content that is not the Revision's.
func TestDiffRevisionRefusals(t *testing.T) {
	dir, envs := writeBundle(t, simpleBundle()), envFile(t)
	prod, staging := build(t, dir, envs, "prod"), build(t, dir, envs, "staging")
	short, digest := prod.Digest.Short(), prod.Digest.String()
	twins := control(t, map[string]http.HandlerFunc{"GET /api/v1/revisions": resttest.JSON(http.StatusOK,
		`{"revisions":[{"digest":"`+digest+`"},{"digest":"`+staging.Digest.String()+`"}]}`)})
	held := control(t, revisions(recorded{rev: prod, environments: []string{"prod"}}))
	for _, tc := range []struct {
		name string
		c    *resttest.Control
		args []string
		want string
	}{
		{"no match", control(t, revisions()), []string{short, dir}, "FROM " + short + ": no Revision is " + short + "\n"},
		{"no match in the Environment", held, []string{dir, short, "--to-env", "staging"}, "TO " + short + ": no Revision of Environment staging is " + short + "\n"},
		{"two matches", twins, []string{short, dir}, "FROM " + short + ": " + short + " names more than one Revision: give the full digest, sha256:<64 hex>\n"},
		{
			"two matches in the Environment", twins,
			[]string{short, prod.Digest.String(), "--from-env", "prod"},
			"FROM " + short + ": " + short + " names more than one Revision of Environment prod: give the full digest, sha256:<64 hex>\n",
		},
		{"an unknown digest", control(t, revisions()), []string{digest, dir}, "FROM " + digest + ": RZ-CP-025: Revision " + digest + " is not found\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, slices.Concat([]string{"bundle", "diff"}, tc.args, tc.c.Args())...).want(t, tc.name, command.ExitNoResult, "", "ruralz bundle diff: "+tc.want)
		})
	}

	forged := control(t, revisions(recorded{rev: prod, environments: []string{"prod"}, content: staging.Content}))
	r := run(t, append([]string{"bundle", "diff", "--output", "json", digest, dir}, forged.Args()...)...)
	r.wantCode(t, "content of another Revision", command.ExitNoResult)
	if missing := containsAll(r.stdout, `"code": "RZ-CFG-027"`, `"side": "from"`); len(missing) > 0 {
		t.Errorf("stdout lacks %q:\n%s", missing, r.stdout)
	}
}

// TestDiffRevisionUsage refuses a Revision without --control, and a REST API
// flag that neither side reads anything with.
func TestDiffRevisionUsage(t *testing.T) {
	dir, envs := writeBundle(t, simpleBundle()), envFile(t)
	const short = "rev-162af81f5de4"
	digest := "sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{short, dir}, "FROM " + short + ": a Revision is read from Ruralz Control, which --control and --token-file name"},
		{[]string{dir, digest, "--to-env", "prod", "--environments", envs}, "TO " + digest + ": a Revision is read from Ruralz Control, which --control and --token-file name"},
		{[]string{short, dir, "--control", "https://control.example:8090"}, "--token-file is required"},
		{[]string{dir, dir, "--control", "https://control.example:8090"}, "--control serves a Revision, and an Environment flag without --environments"},
		{[]string{dir, dir, "--env", "prod", "--environments", envs, "--token-file", "token"}, "--token-file serves a Revision, and an Environment flag without --environments"},
	} {
		run(t, append([]string{"bundle", "diff"}, tc.args...)...).want(t, strings.Join(tc.args, " "), command.ExitNoResult, "",
			"ruralz bundle diff: "+tc.want+"\nRun 'ruralz bundle diff --help' for usage.\n")
	}
}

// TestDiffRevisionTooLong refuses content past the source limit of a Bundle,
// rather than holding whatever comes.
func TestDiffRevisionTooLong(t *testing.T) {
	b := bounded{limit: 5}
	for _, tc := range []struct {
		write string
		ok    bool
	}{{"abc", true}, {"de", true}, {"", true}, {"f", false}} {
		if _, err := b.Write([]byte(tc.write)); (err == nil) != tc.ok {
			t.Errorf("Write(%q) = %v, want ok %v", tc.write, err, tc.ok)
		}
	}
	if b.buf.String() != "abcde" {
		t.Errorf("holds %q", b.buf.String())
	}
}

// pushSource is the source of the answer to a push.
const pushSource = `{"kind":"push","name":"api-token 01J of ana","ref":"sha256:ab","time":"2026-09-26T12:00:00Z","authors":[{"user":"ana","verified":true}]}`

// pushed answers a push that was recorded, with diagnostics unless that is
// empty.
func pushed(diagnostics string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if diagnostics != "" {
			diagnostics = `,"diagnostics":` + diagnostics
		}
		resttest.JSON(http.StatusCreated, `{"environment":"prod","digest":"sha256:ab","source":`+pushSource+`,"at":"2026-09-26T12:00:01Z"`+diagnostics+`}`)(w, r)
	}
}

// findings returns what Ruralz Control found in a pushed Bundle, as its
// answers carry it.
func findings(t *testing.T, severity diag.Severity) string {
	t.Helper()
	b, err := json.Marshal(diag.List{{
		Code: "RZ-CFG-051", Severity: severity, Message: "no such artifact", Location: diag.Location{File: "plugins.yaml", Line: 6, Column: 10},
		Resource: &diag.ResourceID{Kind: "Plugin", Name: "geo"}, Path: diag.Path{diag.Field("spec"), diag.Field("image")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sent is the body of a push.
type sent struct {
	Environment string            `json:"environment"`
	Digest      string            `json:"digest"`
	Files       []sourcetree.File `json:"files"`
}

// lastPush returns the one push c got, whose files render to its digest, as
// Ruralz Control checks.
func lastPush(t *testing.T, c *resttest.Control, envs string) sent {
	t.Helper()
	var got []sent
	for _, r := range c.Requests() {
		if r.Line == "POST /api/v1/revisions" {
			var s sent
			if err := json.Unmarshal([]byte(r.Body), &s); err != nil {
				t.Fatalf("the push: %v", err)
			}
			got = append(got, s)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d pushes, want 1", len(got))
	}
	tree, err := sourcetree.New(got[0].Files)
	if err != nil {
		t.Fatal(err)
	}
	p, err := sharedPipeline()
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(t.Context(), pipeline.Request{
		Source: loader.Source{FS: tree, Path: "."}, Environments: loader.Source{Path: envs}, Environment: got[0].Environment,
	})
	if err != nil || res.Validated == nil {
		t.Fatalf("the pushed files: %v, %v", err, res)
	}
	if d := res.Validated.Revision.Digest.String(); d != got[0].Digest {
		t.Errorf("the pushed files render to %s, not to the digest the push names, %s", d, got[0].Digest)
	}
	return got[0]
}

// TestPushControl sends the source files of a Bundle that stages A to C
// read, with the digest they render to, whatever form the Bundle has.
func TestPushControl(t *testing.T) {
	files := simpleBundle()
	files["overlays/prod/orders.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: {timeout: 7s}\n"
	files["overlays/staging/orders.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: {timeout: 3s}\n"
	files[".ruralzignore"] = "notes/\n"
	files["notes/draft.yaml"] = "not: a resource\n"
	files["README.md"] = "# Orders\n"
	files["logo.bin"] = "\xff\xfe"
	dir := writeBundle(t, files)
	envs := writeFile(t, "environments.yaml", environmentDoc("prod", "\n  overlay: prod\n  variables:\n    TIMEOUT: 4s"))
	rendered := run(t, "bundle", "render", dir, "--env", "prod", "--environments", envs)
	rendered.wantCode(t, "render", command.ExitOK)
	plain := writeFile(t, "environments.yaml", environmentDoc("prod", " {}"))
	object := `{"apiVersion": "ruralz/v1alpha1", "kind": "Gateway", "metadata": {"name": "edge"}, "spec": {"listeners": [{"name": "http", "protocol": "http", "port": 8080}]}}` + "\n"

	for _, tc := range []struct {
		name, arg, stdin, envs string
		digest                 revision.Digest
		files                  []string
	}{
		{"a directory", dir, "", envs, build(t, dir, envs, "prod").Digest, []string{
			".ruralzignore", "overlays/prod/orders.yaml", "overlays/staging/orders.yaml", "routes/orders.yaml", "ruralz.yaml", "upstreams.yaml",
		}},
		{"a one-file Bundle", writeFile(t, "all.yaml", rendered.stdout), "", plain, build(t, dir, envs, "prod").Digest, []string{"ruralz.yaml"}},
		{"standard input", "-", rendered.stdout, plain, build(t, dir, envs, "prod").Digest, []string{"ruralz.yaml"}},
		{"a one-file Bundle in JSON", writeFile(t, "gateway.json", object), "", plain, revision.Digest{}, []string{"ruralz.yaml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed("")})
			args := append([]string{"bundle", "push", tc.arg, "--env", "prod", "--environments", tc.envs}, c.Args()...)
			r := execute(t, withStdin(testOptions(), tc.stdin), nil, args...)
			r.wantCode(t, tc.name, command.ExitOK)
			got := lastPush(t, c, tc.envs)
			d, err := revision.Parse(got.Digest)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.digest.IsZero() && d != tc.digest {
				t.Errorf("digest %s, want %s", d, tc.digest)
			}
			if r.stdout != d.Short()+" "+d.String()+"\n" || r.stderr != "" {
				t.Errorf("printed %q and %q", r.stdout, r.stderr)
			}
			var paths []string
			for _, f := range got.Files {
				paths = append(paths, f.Path)
			}
			if got.Environment != "prod" || !slices.Equal(paths, tc.files) {
				t.Errorf("sent files %q for Environment %q, want %q for prod", paths, got.Environment, tc.files)
			}
		})
	}
}

// TestPushControlEnvironment renders for the Environment Ruralz Control
// holds when no --environments file says otherwise.
func TestPushControlEnvironment(t *testing.T) {
	c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed(findings(t, diag.SeverityWarning))})
	dir, envs := writeBundle(t, simpleBundle()), envFile(t)
	r := run(t, append([]string{"bundle", "push", dir, "--env", "prod", "--output", "json"}, c.Args()...)...)
	r.wantCode(t, "push", command.ExitOK)
	want := build(t, dir, envs, "prod").Digest
	if got := lastPush(t, c, envs); got.Digest != want.String() {
		t.Errorf("sent digest %s, want %s", got.Digest, want)
	}
	if lines := c.Lines(); !slices.Equal(lines, []string{"GET /api/v1/environments/prod", "POST /api/v1/revisions"}) {
		t.Errorf("requests %q", lines)
	}
	var out struct {
		Digest, Revision, Environment, At string
		Source                            struct{ Kind, Name string }
		Diagnostics                       diag.List
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout: %v\n%s", err, r.stdout)
	}
	if out.Digest != want.String() || out.Revision != want.Short() || out.Environment != "prod" || out.At != "2026-09-26T12:00:01Z" ||
		out.Source.Kind != "push" || out.Source.Name != "api-token 01J of ana" || len(out.Diagnostics) != 1 || out.Diagnostics[0].Severity != diag.SeverityWarning {
		t.Errorf("stdout = %s", r.stdout)
	}
	// What Ruralz Control found stands in for what the command found.
	if want := "plugins.yaml:6:10 warning RZ-CFG-051 Plugin/geo spec.image: no such artifact\n"; r.stderr != want {
		t.Errorf("stderr = %q, want %q", r.stderr, want)
	}
}

// TestPushControlFindsItInvalid exits 1 for a Bundle that Ruralz Control
// finds invalid, as for one the command does, with the diagnostics of the
// answer: as text lines, and in the object of --output json.
func TestPushControlFindsItInvalid(t *testing.T) {
	refused := resttest.ProblemWith(http.StatusUnprocessableEntity, "RZ-CFG-051", "the Bundle does not validate",
		`"diagnostics":`+findings(t, diag.SeverityError))
	c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": refused})
	args := append([]string{"bundle", "push", writeBundle(t, simpleBundle()), "--env", "prod"}, c.Args()...)
	const line = "plugins.yaml:6:10 error RZ-CFG-051 Plugin/geo spec.image: no such artifact\n"
	run(t, args...).want(t, "text", command.ExitNegative, "", line)
	r := run(t, append(args, "--output", "json")...)
	r.wantCode(t, "json", command.ExitNegative)
	var out struct {
		Digest      *string
		Environment string
		Diagnostics diag.List
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Digest != nil || out.Environment != "prod" || len(out.Diagnostics) != 1 {
		t.Errorf("stdout = %s, %v, want the finding and no digest", r.stdout, err)
	}
	if r.stderr != line {
		t.Errorf("stderr = %q, want the diagnostics", r.stderr)
	}
}

// TestPushControlRefused exits 2 for a push that Ruralz Control refuses for
// another reason than the Bundle, warnings of its render or not, and prints
// the problem document with --output json.
func TestPushControlRefused(t *testing.T) {
	const gated = "Environment prod requires approval"
	for _, tc := range []struct{ name, more, lines string }{
		{"no diagnostics", "", ""},
		{"warnings", `"diagnostics":` + findings(t, diag.SeverityWarning), "plugins.yaml:6:10 warning RZ-CFG-051 Plugin/geo spec.image: no such artifact\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": resttest.ProblemWith(http.StatusConflict, "RZ-CP-005", gated, tc.more)})
			args := append([]string{"bundle", "push", writeBundle(t, simpleBundle()), "--env", "prod"}, c.Args()...)
			run(t, args...).want(t, "text", command.ExitNoResult, "", tc.lines+"ruralz bundle push: RZ-CP-005: "+gated+"\n")
			r := run(t, append(args, "--output", "json")...)
			r.wantCode(t, "json", command.ExitNoResult)
			var doc struct {
				Code   string
				Status int
			}
			if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc.Code != "RZ-CP-005" || doc.Status != http.StatusConflict {
				t.Errorf("stdout = %s, %v, want the problem document", r.stdout, err)
			}
		})
	}
}

// TestPushControlInvalid sends nothing for a Bundle that does not validate,
// in either way it may fail, and exits 1; one that cannot be read exits 2.
func TestPushControlInvalid(t *testing.T) {
	broken := simpleBundle()
	broken["routes/orders.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: [\n"
	unresolved := simpleBundle()
	unresolved["routes/orders.yaml"] = routeDoc("orders", "nowhere", "")
	overlaid := writeFile(t, "environments.yaml", environmentDoc("prod", "\n  overlay: prod"))
	oneFile := writeFile(t, "gateway.yaml", gatewayDoc)
	for _, tc := range []struct {
		name, arg, stdin string
		code             int
		// envs is the --environments file, empty to read the Environment
		// from Ruralz Control.
		envs string
	}{
		{"a file that does not parse", writeBundle(t, broken), "", command.ExitNegative, ""},
		{"a reference to nothing", writeBundle(t, unresolved), "", command.ExitNegative, ""},
		{"no ruralz.yaml", writeBundle(t, map[string]string{"up.yaml": upstreamDoc("")}), "", command.ExitNegative, ""},
		{"JSON that does not parse", writeFile(t, "gateway.json", "{"), "", command.ExitNegative, ""},
		{"standard input that does not parse", "-", "spec: [\n", command.ExitNegative, ""},
		{"a one-file Bundle for an Environment that names an overlay", oneFile, "", command.ExitNegative, overlaid},
		{"a source that is not there", filepath.Join(t.TempDir(), "none"), "", command.ExitNoResult, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := control(t, nil)
			args := append([]string{"bundle", "push", tc.arg, "--env", "prod", "--output", "json"}, c.Args()...)
			if tc.envs != "" {
				args = append(args, "--environments", tc.envs)
			}
			r := execute(t, withStdin(testOptions(), tc.stdin), nil, args...)
			r.wantCode(t, tc.name, tc.code)
			if lines := c.Lines(); slices.Contains(lines, "POST /api/v1/revisions") {
				t.Errorf("requests %q, want no push", lines)
			}
			if tc.code != command.ExitNegative {
				if !strings.HasPrefix(r.stderr, "ruralz bundle push: cannot read "+tc.arg+": ") {
					t.Errorf("stderr = %q", r.stderr)
				}
				return
			}
			var out struct {
				Digest      *string
				Environment string
				Diagnostics diag.List
			}
			if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Digest != nil || out.Environment != "prod" || !out.Diagnostics.HasErrors() {
				t.Errorf("stdout = %s, %v, want its errors and no digest", r.stdout, err)
			}
		})
	}
}

// TestPushControlUnreadableAnswer keeps a push that was recorded a success
// when its warnings cannot be read.
func TestPushControlUnreadableAnswer(t *testing.T) {
	c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed(`{"no":"list"}`)})
	r := run(t, append([]string{"bundle", "push", writeBundle(t, simpleBundle()), "--env", "prod"}, c.Args()...)...)
	if r.code != command.ExitOK || !strings.HasPrefix(r.stderr, "warning: the diagnostics of the answer: ") {
		t.Errorf("push = exit %d, stderr %q", r.code, r.stderr)
	}
}
