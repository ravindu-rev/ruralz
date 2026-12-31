// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What a release does not serve is an RZ-CFG-040 error on a Node, once it has
// the digest, and a warning in ruralz for each use in a source Bundle, in the
// same words (docs/architecture/02-configuration-model.md "Diagnostics and
// source map"). Ruralz Control gives neither. So suite.agree compares the other
// paths with what else ruralz reports, and holds the errors of a Node to the
// warnings.

// isUnserved reports whether d is about what the release does not serve.
func isUnserved(d diag.Diagnostic) bool { return d.Code == registry.CodeUnserved }

// unserved splits o, what ruralz reports: it returns the outcome without the
// warnings of what the release does not serve, and for each the text line with
// which a Node refuses the Revision.
func (o outcome) unserved() (outcome, []string, error) {
	var ds, rest diag.List
	if err := json.Unmarshal(o.json, &ds); err != nil {
		return o, nil, err
	}
	var refusals []string
	for _, d := range ds {
		if !isUnserved(d) {
			rest = append(rest, d)
			continue
		}
		d.Severity = diag.SeverityError
		refusals = append(refusals, string(d.AppendText(nil)))
	}
	out, err := outcomeOf(rest, o.digest)
	return out, refusals, err
}

// refusals returns the lines of after that refuse a Revision for what the
// release does not serve.
func refusals(after []string) []string {
	return slices.DeleteFunc(slices.Clone(after), func(line string) bool { return !strings.Contains(line, " error "+registry.CodeUnserved+" ") })
}

// unserved returns the warnings for what res uses and the release does not
// serve: a kind, a field, an enum value or a Policy type, each where res names
// it.
func (o owing) unserved(res *tree.Resource, files *tree.FileTable) (diag.List, error) {
	root, ds := o.p.Converters().ToHub(res.APIVersion, string(res.ID.Kind), res.Root.Clone(), false)
	if ds.HasErrors() {
		return nil, nil
	}
	reg := o.p.Registry()
	out, err := reg.CheckFeatures(o.p.HubIndex(), res.ID.Kind, res.ID.Name, root, files.Location)
	if err != nil {
		return nil, err
	}
	if at, ok := root.At(diag.Path{diag.Field("spec"), diag.Field("type")}); ok && res.ID.Kind == v1alpha1.KindPolicy {
		p := &v1alpha1.Policy{}
		p.Metadata.Name, p.Spec.Type = res.ID.Name, v1alpha1.PolicyType(at.Text)
		if d, bad := reg.CheckServed(p); bad {
			d.Location = files.Location(at.Pos)
			out = append(out, d)
		}
	}
	for i := range out {
		out[i].Severity = diag.SeverityWarning
	}
	return out, nil
}

// unservedBundle returns the files of a Bundle and an environments file that
// every stage takes and whose Revision a Node of this release refuses: an
// Upstream that speaks Kafka, which is Planned (M4: Event publishing), and another one that the
// overlay for the Environment prod adds. more is the end of the first one.
func unservedBundle(more string) map[string]string {
	files := map[string]string{
		corpus.BundleDir + "/" + bundleRoot: "apiVersion: VERSION\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n" +
			"    - name: http\n      protocol: http\n      port: 8080\n---\n" +
			"apiVersion: VERSION\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: kafka\n" +
			"  endpoints:\n    - address: \"127.0.0.1:9092\"\n  messaging:\n    topic: orders\n" + more,
		corpus.BundleDir + "/overlays/prod/upstreams.yaml": "apiVersion: VERSION\nkind: Upstream\nmetadata:\n  name: stock\nspec:\n  protocol: kafka\n" +
			"  endpoints:\n    - address: \"127.0.0.1:9093\"\n  messaging:\n    topic: stock\n",
		corpus.EnvironmentsFile: "apiVersion: VERSION\nkind: Environment\nmetadata:\n  name: prod\nspec: {}\n---\n" +
			"apiVersion: VERSION\nkind: Environment\nmetadata:\n  name: staging\nspec: {}\n",
	}
	// The newest apiVersion has no warning of its own.
	for name, text := range files {
		files[name] = strings.ReplaceAll(text, "VERSION", convert.Default().Newest())
	}
	return files
}

// unservedWarning returns the text line of the warning for one use in a Bundle
// of unservedBundle.
func unservedWarning(at, what, env string) string {
	line := at + ": " + what + " is not served by this release (Planned (M4: Event publishing))"
	if env != "" {
		line += " [environment=" + env + "]"
	}
	return line + "\n"
}

// TestUnservedWarnings has every path report a Bundle that uses what this
// release does not serve (unservedBundle). ruralz warns of each use where the
// Bundle names it, for each Environment of a run of all, and not in a resource
// that its schema refuses; the other binaries report what else it finds, and a
// Node refuses the Revision for the same uses (suite.agree). The corpus pins
// none of the warnings.
func TestUnservedWarnings(t *testing.T) {
	s := mustSuite(t)
	base := func(env string) string {
		return unservedWarning("ruralz.yaml:16:13 warning RZ-CFG-040 Upstream/orders spec.protocol", `protocol "kafka"`, env) +
			unservedWarning("ruralz.yaml:20:5 warning RZ-CFG-040 Upstream/orders spec.messaging", `field "messaging"`, env)
	}
	overlay := func(env string) string {
		return unservedWarning("overlays/prod/upstreams.yaml:6:13 warning RZ-CFG-040 Upstream/stock spec.protocol", `protocol "kafka"`, env) +
			unservedWarning("overlays/prod/upstreams.yaml:10:5 warning RZ-CFG-040 Upstream/stock spec.messaging", `field "messaging"`, env)
	}
	const refused = `ruralz.yaml:21:3 error RZ-CFG-006 Upstream/orders spec.unknown: unknown field "unknown"` + "\n"
	for _, tc := range []struct {
		name, more string
		// environments has the run read the environments file, for env.
		environments bool
		env          string
		want, own    string
	}{
		{"without an Environment", "", false, "", base(""), ""},
		{"an Environment with an overlay", "", true, "prod", overlay("") + base(""), ""},
		{"every Environment", "", true, "", overlay("prod") + base("prod") + base("staging"), ""},
		{"a resource that its schema refuses", "  unknown: 1\n", false, "", refused, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, unservedBundle(tc.more))
			r := run{bundle: filepath.Join(dir, corpus.BundleDir), env: tc.env}
			if tc.environments {
				r.environments = filepath.Join(dir, corpus.EnvironmentsFile)
			}
			o := s.agreeAll(t, r)
			if string(o.text) != tc.want {
				t.Errorf("ruralz reports\n%s\nwant\n%s", o.text, tc.want)
			}
			if own := s.pinned(t, s.reads(r), r, o); string(own.text) != tc.own || own.digest != o.digest {
				t.Errorf("the corpus would pin %q and\n%s\nwant %q and\n%s", own.digest, own.text, o.digest, tc.own)
			}
		})
	}
}

// TestPinsUnserved checks what the suite refuses about the warnings of what the
// release does not serve (pins).
func TestPinsUnserved(t *testing.T) {
	s := mustSuite(t)
	dir := t.TempDir()
	writeFiles(t, dir, unservedBundle(""))
	r := run{bundle: filepath.Join(dir, corpus.BundleDir)}
	const first = "ruralz.yaml:16:13 warning RZ-CFG-040 Upstream/orders spec.protocol"
	for _, tc := range []struct {
		name   string
		change func(ds diag.List) diag.List
		// want is a part of what is wrong, "" for nothing.
		want string
	}{
		{"as reported", func(ds diag.List) diag.List { return ds }, ""},
		{"no warning", func(diag.List) diag.List { return nil }, "one for each use of what the release does not serve\n" + first},
		{"one of two uses", func(ds diag.List) diag.List { return ds[1:] }, "one for each use of what the release does not serve\n" + first},
		{"two warnings of one use", func(ds diag.List) diag.List { return append(ds[:1:1], ds...) }, first + `: protocol "kafka" is not served by this release (Planned (M4: Event publishing))` + "\n" + first},
		{"other words", func(ds diag.List) diag.List { ds[0].Message = "not yet"; return ds }, first + ": not yet"},
		{"an error", func(ds diag.List) diag.List { ds[0].Severity = diag.SeverityError; return ds }, strings.Replace(first, "warning", "error", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := facadeOutcome(t.Context(), s.cli, r)
			if err != nil {
				t.Fatal(err)
			}
			if o, err = outcomeOf(tc.change(o.list), o.digest); err != nil {
				t.Fatal(err)
			}
			_, err = s.pins(t.Context(), s.reads(r), r, o)
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("pins = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// TestRefusals checks which lines of a Node's findings after the digest are held
// to the warnings of ruralz, and that a warning becomes such a line.
func TestRefusals(t *testing.T) {
	unserved := diag.Diagnostic{
		Code: registry.CodeUnserved, Severity: diag.SeverityWarning, Location: diag.Location{File: "a.yaml", Line: 2, Column: 3},
		Resource: &diag.ResourceID{Kind: "Upstream", Name: "u"}, Message: "x is not served",
	}
	other := diag.Diagnostic{Code: "RZ-CFG-013", Severity: diag.SeverityWarning, Message: "a variable, unlike RZ-CFG-040"}
	o, err := outcomeOf(diag.List{unserved, other}, "sha256:1")
	if err != nil {
		t.Fatal(err)
	}
	rest, lines, err := o.unserved()
	if err != nil {
		t.Fatal(err)
	}
	const refusal = "a.yaml:2:3 error RZ-CFG-040 Upstream/u: x is not served"
	if string(rest.text) != string(other.AppendText(nil))+"\n" || rest.digest != o.digest || !slices.Equal(lines, []string{refusal}) {
		t.Errorf("unserved() = %q with %q and %q, want %q and %q", rest.text, rest.digest, lines, other.AppendText(nil), refusal)
	}
	if got := refusals([]string{"error RZ-CFG-026 Plugin/p: RZ-CFG-040", refusal}); !slices.Equal(got, []string{refusal}) {
		t.Errorf("refusals = %q, want %q", got, refusal)
	}
}
