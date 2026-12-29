// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// What a release says of the apiVersions themselves follows its own tables
// (internal/config/convert), and so does what it says of a feature that it does
// not serve (internal/config/registry), while an entry of the corpus keeps the
// apiVersion it was added in, and its outputs
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests"). So the
// corpus pins every finding of a run but three things, which the suite holds to
// those tables in every run that it compares with the corpus or writes there
// (suite.pins):
//
//   - the warning of a deprecated apiVersion, exactly one for each resource
//     written in it (suite.owed);
//   - the warning of what the release does not serve, exactly one for each use
//     of it (suite.owed);
//   - the served apiVersions that the hint about another one lists
//     (sameOutput).
//
// Every path is compared with all that ruralz reports, each of them included
// (suite.agree).

// servedHint begins the list of the served apiVersions in a hint of
// RZ-CFG-007.
const servedHint = "served apiVersions: "

// reads returns how r is read: by the pipeline of the release, or by that of
// the stand-ins.
func (s *suite) reads(r run) reading {
	if r.standIns {
		return reading{p: s.standIn}
	}
	return reading{p: s.cli}
}

// deprecated returns the apiVersions that a run of rd warns of, each with its
// notice: those of the release's deprecation table whose successor is served
// too, or those of the stand-ins' table.
func (s *suite) deprecated(rd reading) map[string]convert.Notice {
	if rd.p == s.standIn {
		return s.stands.lifecycle.APIVersions
	}
	out, served := map[string]convert.Notice{}, rd.p.Converters().At(rd.levels)
	for _, v := range served.Served() {
		if n, ok := convert.Deprecated(v); ok && served.Serves(n.Replacement) {
			out[v] = n
		}
	}
	return out
}

// versionWarning returns the warning for res, whose apiVersion is deprecated
// with notice n.
func versionWarning(n convert.Notice, res *tree.Resource, files *tree.FileTable) diag.Diagnostic {
	at, _ := res.Root.Get("apiVersion")
	return diag.Diagnostic{
		Code: convert.CodeDeprecated, Severity: diag.SeverityWarning, Location: files.Location(at.Pos),
		Resource: &diag.ResourceID{Kind: string(res.ID.Kind), Name: res.ID.Name}, Path: diag.Path{diag.Field("apiVersion")},
		Message: "apiVersion " + res.APIVersion + " is deprecated and is removed in " + n.Removal, Hint: "use " + n.Replacement,
	}
}

// isVersionWarning reports whether d is the warning of a deprecated
// apiVersion.
func isVersionWarning(d diag.Diagnostic) bool {
	return d.Code == convert.CodeDeprecated && d.Path.String() == "apiVersion"
}

// owed returns the warnings that the run r of rd owes its author by the tables
// of the release, in the order a run reports them: for a deprecated apiVersion
// one for each Environment of its environments file, and one for each resource
// that stage G converts, those that an overlay adds included; and one for each
// use of what the release does not serve in such a resource. What an earlier
// stage refuses has its errors alone, and an overlay's patch names the
// apiVersion of the resource it patches, which has the warning. reported are the
// findings of the run.
func (s *suite) owed(ctx context.Context, rd reading, r run, reported diag.List) (diag.List, error) {
	o := owing{p: rd.p, table: s.deprecated(rd), views: s.stands.served, reported: reported}
	if r.standIns {
		o.views = s.stands.views
	}
	b, err := rd.p.Parse(ctx, loaderSource(r.bundle))
	if err != nil {
		return nil, err
	}
	if r.environments == "" {
		return o.render(ctx, b, nil)
	}
	out, err := o.environments(ctx, r.environments)
	if err != nil {
		return nil, err
	}
	envs, err := rd.p.ReadEnvironments(ctx, environmentsSource(r.environments))
	if err != nil {
		return nil, err
	}
	names := []string{r.env}
	if r.env == "" {
		names = envs.FileOrder()
	}
	for _, name := range names {
		// One that cannot be used ends the run before stage D.
		env, _ := envs.Select(name)
		if env == nil {
			continue
		}
		ds, err := o.render(ctx, b, env)
		if err != nil {
			return nil, err
		}
		for i := range ds {
			if r.env == "" {
				ds[i].Environment = name
			}
		}
		out = append(out, ds...)
	}
	if r.env != "" {
		out.Sort()
	}
	return out, nil
}

// owing finds the warnings that a run owes (suite.owed): by the deprecation
// table and the served features of its pipeline p, with the schemas that stage F
// validates with.
type owing struct {
	p        *pipeline.Pipeline
	table    map[string]convert.Notice
	views    *schemaview.Set
	reported diag.List
}

// refuses reports whether stage F refuses res.
func (o owing) refuses(res *tree.Resource, files *tree.FileTable) bool {
	ds, _ := o.views.ValidateWith(res, files, schemaview.Options{})
	return ds.HasErrors()
}

// version returns the warning for the apiVersion of res, none for one that is
// not deprecated.
func (o owing) version(res *tree.Resource, files *tree.FileTable) diag.List {
	n, ok := o.table[res.APIVersion]
	if !ok {
		return nil
	}
	return diag.List{versionWarning(n, res, files)}
}

// environments returns the warnings for the Environments of an environments
// file, of which the first of a name counts.
func (o owing) environments(ctx context.Context, file string) (diag.List, error) {
	data, err := os.ReadFile(file) //nolint:gosec // G304: a file of the corpus or of a test.
	if err != nil {
		return nil, err
	}
	name, files := filepath.Base(file), &tree.FileTable{}
	format, _ := profile.FormatOf(name)
	docs, _, err := profile.Parse(ctx, data, files.Add(tree.File{Path: name, Role: tree.RoleEnvironments}), name, format, profile.Options{})
	if err != nil {
		return nil, err
	}
	var out diag.List
	seen := map[string]bool{}
	for _, d := range docs {
		if res := resourceOf(d); res.ID.Kind == v1alpha1.KindEnvironment && !seen[res.ID.Name] {
			seen[res.ID.Name] = true
			if !o.refuses(res, files) {
				out = append(out, o.version(res, files)...)
			}
		}
	}
	out.Sort()
	return out, nil
}

// render returns the warnings for the resources of b rendered for env, nil for
// a render without --env over an empty variable set.
func (o owing) render(ctx context.Context, b *loader.Bundle, env *loader.Environment) (diag.List, error) {
	res, err := b.Render(ctx, env, subst.Map{})
	if err != nil {
		return nil, err
	}
	refused := map[tree.ID]bool{}
	refuse := func(d diag.Diagnostic) {
		if d.Resource != nil && d.Severity != diag.SeverityWarning {
			refused[tree.ID{Kind: v1alpha1.Kind(d.Resource.Kind), Name: d.Resource.Name}] = true
		}
	}
	for _, d := range res.Diagnostics {
		// These two name a resource that stays: the first declaration of an
		// identity, and a Gateway in the wrong place.
		if d.Code != loader.CodeDuplicate && d.Code != loader.CodeGateway {
			refuse(d)
		}
	}
	for _, d := range o.reported {
		// Stage F refuses a field above the schema level of the run too.
		if d.Code == pipeline.CodeNewer {
			refuse(d)
		}
	}
	var out diag.List
	for _, r := range res.Resources {
		if r == nil || refused[r.ID] || o.refuses(r, res.Files) {
			continue
		}
		unserved, err := o.unserved(r, res.Files)
		if err != nil {
			return nil, err
		}
		out = append(append(out, o.version(r, res.Files)...), unserved...)
	}
	out.Sort()
	return out, nil
}

// pins returns what the corpus pins of o, what the run r of rd reports: every
// finding but the warnings for deprecated apiVersions and for what the release
// does not serve. The error says where o departs from the tables of the release:
// it gives other warnings of the two than one for each that it owes (owed), or
// lists other apiVersions than the served ones. The deprecation table of the
// stand-ins changes with no release, so the corpus pins its warnings too.
func (s *suite) pins(ctx context.Context, rd reading, r run, o outcome) (outcome, error) {
	var ds diag.List
	if err := json.Unmarshal(o.json, &ds); err != nil {
		return o, err
	}
	// The findings read back as they are, so that what is left of them has the
	// bytes that the run printed.
	if again, err := outcomeOf(ds, o.digest); err != nil {
		return o, err
	} else if !bytes.Equal(again.text, o.text) || !bytes.Equal(again.json, o.json) {
		return o, fmt.Errorf("the two forms of the findings differ:\n%s\nand, from JSON,\n%s", o.text, again.text)
	}
	owed, err := s.owed(ctx, rd, r, ds)
	if err != nil {
		return o, err
	}
	var warned, rest diag.List
	for _, d := range ds {
		version, unserved := isVersionWarning(d), isUnserved(d)
		if version || unserved {
			warned = append(warned, d)
		}
		if !unserved && (!version || r.standIns) {
			rest = append(rest, d)
		}
	}
	var wrong []error
	if got, want := texts(warned), texts(owed); got != want {
		wrong = append(wrong, fmt.Errorf("the warnings that follow the release are\n%swant one for each resource in a deprecated apiVersion and one for each use of what the release does not serve\n%s", got, want))
	}
	served := strings.Join(rd.p.Converters().At(rd.levels).Served(), ", ")
	for _, d := range ds {
		if _, list, ok := strings.Cut(d.Hint, servedHint); ok && list != served {
			wrong = append(wrong, fmt.Errorf("a hint lists the served apiVersions %s, want %s: %s", list, served, d.AppendText(nil)))
		}
	}
	out, err := outcomeOf(rest, o.digest)
	return out, errors.Join(append(wrong, err)...)
}

// pinned is pins, which fails t for an outcome that departs from the tables of
// the release.
func (s *suite) pinned(t testing.TB, rd reading, r run, o outcome) outcome {
	t.Helper()
	out, err := s.pins(t.Context(), rd, r, o)
	if err != nil {
		t.Errorf("%s for %q: %v", r.bundle, r.env, err)
	}
	return out
}

// sameOutput reports whether got is the output want of the corpus: byte for
// byte, but for the apiVersions that the hint about one that is not served
// lists. The corpus has those of the release that added the entry (pins checks
// those of this one).
func sameOutput(got, want []byte) bool {
	if bytes.Equal(got, want) {
		return true
	}
	list := regexp.MustCompile(servedHint + `ruralz/v[0-9a-z]+(?:, ruralz/v[0-9a-z]+)*`)
	same := []byte(servedHint + "some")
	return bytes.Equal(list.ReplaceAll(got, same), list.ReplaceAll(want, same))
}

// versionedBundle returns the files of a Bundle and an environments file whose
// every document names apiVersion: a Gateway and an Upstream in one file, a
// Route in JSON with the timeout given, an overlay for the Environment prod that
// patches the Upstream and adds another one, and two Environments.
func versionedBundle(apiVersion, timeout string) map[string]string {
	files := map[string]string{
		corpus.BundleDir + "/" + bundleRoot: "apiVersion: VERSION\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n" +
			"    - name: http\n      protocol: http\n      port: 8080\n---\n" +
			"apiVersion: VERSION\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n" +
			"  endpoints:\n    - address: \"orders.shop.svc:8080\"\n",
		corpus.BundleDir + "/routes/orders.json": `{"kind": "Route", "apiVersion": "VERSION", "metadata": {"name": "orders"},` + "\n" +
			` "spec": {"match": {"path": {"prefix": "/orders"}}, "timeout": ` + timeout + `, "upstreams": [{"name": "orders"}]}}` + "\n",
		corpus.BundleDir + "/overlays/prod/upstreams.yaml": "apiVersion: VERSION\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 2s\n---\n" +
			"apiVersion: VERSION\nkind: Upstream\nmetadata:\n  name: stock\nspec:\n  protocol: http\n" +
			"  endpoints:\n    - address: \"stock.shop.svc:8080\"\n",
		corpus.EnvironmentsFile: "apiVersion: VERSION\nkind: Environment\nmetadata:\n  name: prod\nspec: {}\n---\n" +
			"apiVersion: VERSION\nkind: Environment\nmetadata:\n  name: staging\nspec: {}\n",
	}
	for name, text := range files {
		files[name] = strings.ReplaceAll(text, "VERSION", apiVersion)
	}
	return files
}

// TestDeprecatedAPIVersions has every path report a Bundle (versionedBundle)
// that is written in each apiVersion the release serves. One in the release's
// deprecation table gets RZ-CFG-025 once for each resource and each Environment,
// where it names its apiVersion: in YAML and in JSON, for a resource that an
// overlay adds and none for a patch, and for each Environment of a run of all.
// A resource that its schema refuses has its error alone. Any other apiVersion
// gets no finding. The corpus pins none of the warnings.
func TestDeprecatedAPIVersions(t *testing.T) {
	s := mustSuite(t)
	table := s.deprecated(reading{p: s.cli})
	for _, v := range s.cli.Converters().Served() {
		notice, deprecated := table[v]
		// warnings returns the text form of the warnings at what in the
		// Environment env of a run of all.
		warnings := func(env string, at ...string) string {
			var b strings.Builder
			for _, what := range at {
				if !deprecated {
					break
				}
				place, resource, _ := strings.Cut(what, " ")
				b.WriteString(place + " warning RZ-CFG-025 " + resource + " apiVersion: apiVersion " + v + " is deprecated and is removed in " + notice.Removal + " (use " + notice.Replacement + ")")
				if env != "" {
					b.WriteString(" [environment=" + env + "]")
				}
				b.WriteString("\n")
			}
			return b.String()
		}
		const (
			prod, staging = "environments.yaml:1:13 Environment/prod", "environments.yaml:7:13 Environment/staging"
			stock         = "overlays/prod/upstreams.yaml:8:13 Upstream/stock"
			route         = "routes/orders.json:1:33 Route/orders"
			gateway       = "ruralz.yaml:1:13 Gateway/edge"
			upstream      = "ruralz.yaml:11:13 Upstream/orders"
			refused       = "routes/orders.json:2:64 error RZ-CFG-005 Route/orders spec.timeout: must be a Go duration such as 50ms\n"
		)
		for _, tc := range []struct {
			name, timeout string
			// environments has the run read the environments file, for env.
			environments bool
			env          string
			want, own    string
		}{
			{"without an Environment", `"1s"`, false, "", warnings("", route, gateway, upstream), ""},
			{"an Environment with an overlay", `"1s"`, true, "prod", warnings("", prod, staging, stock, route, gateway, upstream), ""},
			{
				"every Environment", `"1s"`, true, "",
				warnings("", prod, staging) + warnings("prod", stock, route, gateway, upstream) + warnings("staging", route, gateway, upstream), "",
			},
			{
				"a resource that its schema refuses", `true`, false, "",
				refused + warnings("", gateway, upstream), refused,
			},
		} {
			t.Run(v+" "+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeFiles(t, dir, versionedBundle(v, tc.timeout))
				r := run{bundle: filepath.Join(dir, corpus.BundleDir), env: tc.env}
				if tc.environments {
					r.environments = filepath.Join(dir, corpus.EnvironmentsFile)
				}
				o := s.agreeAll(t, r)
				if string(o.text) != tc.want {
					t.Errorf("ruralz reports\n%s\nwant\n%s", o.text, tc.want)
				}
				if own := s.pinned(t, s.reads(r), r, o); string(own.text) != tc.own {
					t.Errorf("the corpus would pin\n%s\nwant\n%s", own.text, tc.own)
				}
			})
		}
	}
}

// TestPins checks what the suite refuses about apiVersions (pins), on the
// stand-ins, whose table deprecates one in every release, and on the fixture of
// an apiVersion that is not served.
func TestPins(t *testing.T) {
	s := mustSuite(t)
	const deprecated, unserved = "RZ-CFG-025-deprecated-api-version", "RZ-CFG-007-unserved-api-version"
	second := func(ds diag.List) diag.List { return append(ds, ds[0]) }
	change := func(f func(d *diag.Diagnostic)) func(diag.List) diag.List {
		return func(ds diag.List) diag.List {
			f(&ds[0])
			return ds
		}
	}
	for _, tc := range []struct {
		name, fixture string
		change        func(diag.List) diag.List
		// want is a part of what is wrong, "" for nothing.
		want string
	}{
		{"as reported", deprecated, func(ds diag.List) diag.List { return ds }, ""},
		{"no warning", deprecated, func(diag.List) diag.List { return nil }, "does not serve\nruralz.yaml:11:13 warning RZ-CFG-025 Upstream/orders"},
		{"two warnings of one resource", deprecated, second, "want one for each resource"},
		{"another release", deprecated, change(func(d *diag.Diagnostic) { d.Message = strings.Replace(d.Message, standInRemoval, "0.8.0", 1) }), "is removed in 0.8.0"},
		{"another place", deprecated, change(func(d *diag.Diagnostic) { d.Line = 1 }), "ruralz.yaml:1:13"},
		{"an error", deprecated, change(func(d *diag.Diagnostic) { d.Severity = diag.SeverityError }), "ruralz.yaml:11:13 error RZ-CFG-025"},
		{"the served apiVersions", unserved, func(ds diag.List) diag.List { return ds }, ""},
		{"other apiVersions than the served ones", unserved, change(func(d *diag.Diagnostic) { d.Hint = servedHint + "ruralz/v9" }), "a hint lists the served apiVersions ruralz/v9, want ruralz/v1alpha1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := entryNamed(s, corpus.NegativeDir+"/"+tc.fixture)
			if e == nil {
				t.Fatalf("the corpus holds no %s", tc.fixture)
			}
			r := fixtureRun(s, e)
			o, err := facadeOutcome(t.Context(), s.reads(r).p, r)
			if err != nil {
				t.Fatal(err)
			}
			if o, err = outcomeOf(tc.change(o.list), ""); err != nil {
				t.Fatal(err)
			}
			_, err = s.pins(t.Context(), s.reads(r), r, o)
			if got := fmt.Sprint(err); (tc.want == "") != (err == nil) || !strings.Contains(got, tc.want) {
				t.Errorf("pins = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// TestSameOutput checks which outputs of a later release are those the corpus
// holds: the same bytes, or a hint that lists more served apiVersions.
func TestSameOutput(t *testing.T) {
	const pinned = `x.yaml:1:13 error RZ-CFG-007 Route/a apiVersion: apiVersion "ruralz/v9" is not served by this release (served apiVersions: ruralz/v1alpha1)` + "\n"
	for _, tc := range []struct {
		name, got string
		want      bool
	}{
		{"the same", pinned, true},
		{"another list", strings.Replace(pinned, "ruralz/v1alpha1", "ruralz/v1alpha1, ruralz/v1beta1", 1), true},
		{"no list", strings.Replace(pinned, " (served apiVersions: ruralz/v1alpha1)", "", 1), false},
		{"an empty list", strings.Replace(pinned, "ruralz/v1alpha1", "", 1), false},
		{"another apiVersion refused", strings.Replace(pinned, "ruralz/v9", "ruralz/v8", 1), false},
		{"another finding", pinned + pinned, false},
	} {
		if got := sameOutput([]byte(tc.got), []byte(pinned)); got != tc.want {
			t.Errorf("%s: sameOutput(%q) = %t, want %t", tc.name, tc.got, got, tc.want)
		}
	}
}

// checkShown returns a problem for each place where text, the file name, writes
// a resource in another apiVersion than newest, in YAML, in JSON or in prose,
// and the number of places that write one. A Kubernetes object is in the
// version of ruralz.io that goes with newest.
func checkShown(name, text, newest string) (problems []string, shown int) {
	written := regexp.MustCompile(`apiVersion"?:\s*"?(ruralz(?:\.io)?)/([0-9a-z]+)`)
	for i, line := range strings.Split(text, "\n") {
		for _, m := range written.FindAllStringSubmatch(line, -1) {
			shown++
			if "ruralz/"+m[2] != newest {
				problems = append(problems, fmt.Sprintf("%s:%d: a resource in %s/%s, and the newest apiVersion that the release serves is %s", name, i+1, m[1], m[2], newest))
			}
		}
	}
	return problems, shown
}

// TestDocumentedAPIVersion holds README.md, every document and the README of
// every example and PDK to the newest apiVersion that the release serves, the
// one that a user is to write
// (docs/architecture/02-configuration-model.md "apiVersion versioning and
// migration"), as TestExampleTree holds examples/.
func TestDocumentedAPIVersion(t *testing.T) {
	s := mustSuite(t)
	newest, resources := convert.Default().Newest(), 0
	checkout := os.DirFS(s.root)
	for _, root := range []string{"README.md", "docs", examplesDir, "sdk"} {
		err := fs.WalkDir(checkout, root, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && (d.Name() == "target" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")):
				return fs.SkipDir // What a build leaves in a checkout.
			case d.IsDir() || !strings.HasSuffix(p, ".md"):
				return nil
			}
			text, err := fs.ReadFile(checkout, p)
			if err != nil {
				return err
			}
			problems, shown := checkShown(p, string(text), newest)
			for _, problem := range problems {
				t.Error(problem)
			}
			resources += shown
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if resources == 0 {
		t.Error("no document shows a resource")
	}
}

// TestCheckShown checks what checkShown takes for a resource, and that it finds
// each one that is not in the newest apiVersion.
func TestCheckShown(t *testing.T) {
	const older, newest = v1alpha1.APIVersion, v1beta1.APIVersion
	object := func(apiVersion string) string { return strings.Replace(apiVersion, "ruralz/", "ruralz.io/", 1) }
	for _, tc := range []struct {
		name, text string
		want       []string
		shown      int
	}{
		{"the newest", "apiVersion: " + newest + "\nkind: Route\n", nil, 1},
		{"an older one", "```yaml\napiVersion: " + older + "\nkind: Route\n---\napiVersion: " + newest + "\n```\n", []string{"x.md:2: a resource in " + older}, 2},
		{"JSON", `{"kind": "Route", "apiVersion": "` + older + `"}` + "\n" + `{"apiVersion":"` + older + `"}`, []string{"x.md:1: a resource in " + older, "x.md:2: a resource in " + older}, 2},
		{"prose", "The envelope (`apiVersion: " + older + "`, `kind`) and `apiVersion: " + newest + "`", []string{"x.md:1: a resource in " + older}, 2},
		{"a Kubernetes object", "apiVersion: " + object(newest) + "\n---\n  apiVersion:   " + object(older), []string{"x.md:3: a resource in " + object(older)}, 2},
		{"another API group", "apiVersion: rbac.authorization.k8s.io/v1\napiVersion: v1\n", nil, 0},
		{"a version by itself", "`" + older + "` is deprecated\n| `apiVersion` | `" + older + "` |\n", nil, 0},
	} {
		got, shown := checkShown("x.md", tc.text, newest)
		for i := range tc.want {
			tc.want[i] += ", and the newest apiVersion that the release serves is " + newest
		}
		if !slices.Equal(got, tc.want) || shown != tc.shown {
			t.Errorf("%s: checkShown = %q, %d, want %q, %d", tc.name, got, shown, tc.want, tc.shown)
		}
	}
}

// TestWithDefinitions checks where the findings of the definitions stand among
// those of a build for one of their Environments: where a run of ruralz that
// reads both reports them, each with its own bytes.
func TestWithDefinitions(t *testing.T) {
	finding := func(file, line string) string {
		return `{"code":"RZ-CFG-025","severity":"warning","file":"` + file + `","line":` + line + `,"message":"a <b>"}`
	}
	const left = `{"code":"RZ-CFG-001","severity":"error","message":"more"}`
	first, second := finding(controlDefinitions, "1"), finding(controlDefinitions, "9")
	between := finding(controlDefinitions, "6")
	ai, root := finding("ai/models.yaml", "3"), finding(bundleRoot, "2")
	array := func(findings ...string) string { return "[" + strings.Join(findings, ",") + "]" }
	for _, tc := range []struct{ name, definitions, build, want string }{
		{"neither", "", "", array()},
		{"a build alone", "", array(ai, root), array(ai, root)},
		{"definitions alone", array(first, second), array(), array(first, second)},
		{"between the files of the Bundle", array(first, second), array(ai, root), array(ai, first, second, root)},
		{"after them", array(first, second), array(ai), array(ai, first, second)},
		{"around a finding of the build about the Environment", array(first, second), array(between, root), array(first, between, second, root)},
		{"before what a record leaves out", array(first, second), array(ai, left), array(ai, first, second, left)},
	} {
		definitions, err := findingsOf(json.RawMessage(tc.definitions))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		build, err := findingsOf(json.RawMessage(tc.build))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := arrayOf(withDefinitions(definitions, build)); string(got) != tc.want {
			t.Errorf("%s: withDefinitions = %s, want %s", tc.name, got, tc.want)
		}
	}
	for _, bad := range []string{"{", `["x"]`} {
		if got, err := findingsOf(json.RawMessage(bad)); err == nil {
			t.Errorf("findingsOf(%s) = %v, want an error", bad, got)
		}
	}
}

// TestUndefinedLike checks what a path of ruralz-control is held to for an
// environments file that Ruralz Control refuses: the findings of ruralz in
// that file, wherever it is, and none in the Bundle, which there is no
// Environment to build for.
func TestUndefinedLike(t *testing.T) {
	const envs, root = "RZ-CFG-022", "RZ-CFG-006"
	for _, tc := range []struct{ environments, name string }{
		{environmentsName, environmentsName},
		{controlDir + "/" + environmentsName, controlDefinitions},
	} {
		r := run{bundle: filepath.Join("dir", "bundle"), environments: filepath.Join("dir", filepath.FromSlash(tc.environments))}
		reported, err := outcomeOf(diag.List{
			{Code: envs, Severity: diag.SeverityError, Location: diag.Location{File: tc.name, Line: 7}, Message: "a cycle"},
			{Code: root, Severity: diag.SeverityError, Location: diag.Location{File: bundleRoot, Line: 1}, Message: "a field"},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, held := range []struct {
			path outcome
			want []string
		}{
			{outcome{}, []string{envs, root}},
			{outcome{recorded: true}, []string{envs, root}},
			{outcome{undefined: true}, []string{envs}},
			{outcome{recorded: true, undefined: true}, []string{envs}},
		} {
			o, err := reported.like(r, held.path)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, d := range o.list {
				got = append(got, d.Code)
			}
			if !slices.Equal(got, held.want) {
				t.Errorf("%s: recorded %t, undefined %t: held to %v, want %v", tc.environments, held.path.recorded, held.path.undefined, got, held.want)
			}
		}
	}
}
