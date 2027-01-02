// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// declaration is a type, a struct field, a constant, a variable or a
// function of a source package, as compareVersions compares it.
type declaration struct {
	// pos is its place, "pkg/config/<version>/<file>.go:<line>".
	pos string
	// what says what it is: "type", "field", "constant" and so on.
	what string
	// code is its Go code without comments: a field's type and tag, a
	// constant's type and value, a function's text.
	code string
	// doc holds its description and its markers, one per element.
	doc []string
}

// sourcePackage is what a version's source package declares, by name: a
// field as "RouteSpec.Match", a method as "Duration.MarshalJSON()".
type sourcePackage struct {
	name         string
	declarations map[string]declaration
	// order is the order of a struct's fields and of a type's constants,
	// which the schema's required and enum lists take, by type name.
	order map[string][]string
}

// readPackage reads the declarations of the package of configuration types
// in dir. Every mention of the package's own apiVersion reads
// "ruralz/<version>", and the markers +ruralz:since and +ruralz:celSince are
// left out: a schema level belongs to one apiVersion.
func readPackage(t *testing.T, dir string) sourcePackage {
	t.Helper()
	files, err := sourceFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := sourcePackage{name: filepath.Base(dir), declarations: map[string]declaration{}, order: map[string][]string{}}
	own := func(s string) string {
		return strings.ReplaceAll(s, "ruralz/"+p.name, "ruralz/<version>")
	}
	for _, path := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		code := func(node any) string {
			var b bytes.Buffer
			if err := format.Node(&b, fset, node); err != nil {
				t.Fatal(err)
			}
			return own(b.String())
		}
		add := func(name, what, code string, at token.Pos, group *ast.CommentGroup) {
			doc, err := parseDoc(group)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			d := declaration{
				pos:  fmt.Sprintf("pkg/config/%s/%s:%d", p.name, filepath.Base(path), fset.Position(at).Line),
				what: what, code: code,
			}
			if doc.description != "" {
				d.doc = append(d.doc, "the comment "+own(doc.description))
			}
			for _, m := range doc.markers {
				if m.name != "since" && m.name != "celSince" {
					d.doc = append(d.doc, "the marker "+strings.TrimSuffix(markerPrefix+m.name+"="+m.value, "="))
				}
			}
			p.declarations[name] = d
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name := d.Name.Name + "()"
				if d.Recv != nil {
					name = strings.TrimPrefix(code(d.Recv.List[0].Type), "*") + "." + name
				}
				doc := d.Doc
				d.Doc = nil
				add(name, "function", code(d), d.Pos(), doc)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					doc := d.Doc
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Doc != nil {
							doc = s.Doc
						}
						st, isStruct := s.Type.(*ast.StructType)
						if !isStruct {
							add(s.Name.Name, "type", code(s.Type), s.Pos(), doc)
							continue
						}
						add(s.Name.Name, "type", "struct", s.Pos(), doc)
						for _, field := range st.Fields.List {
							text, name := code(field.Type), ""
							if len(field.Names) == 1 {
								name = field.Names[0].Name
							} else {
								name = text // embedded
							}
							if field.Tag != nil {
								text += " " + field.Tag.Value
							}
							add(s.Name.Name+"."+name, "field", text, field.Pos(), field.Doc)
							p.order[s.Name.Name] = append(p.order[s.Name.Name], s.Name.Name+"."+name)
						}
					case *ast.ValueSpec:
						if len(d.Specs) > 1 || s.Doc != nil {
							doc = s.Doc
						}
						name, typ := s.Names[0].Name, ""
						if s.Type != nil {
							typ = code(s.Type)
						}
						text := typ + " ="
						for _, v := range s.Values {
							text += " " + code(v)
						}
						add(name, map[token.Token]string{token.CONST: "constant", token.VAR: "variable"}[d.Tok], text, s.Pos(), doc)
						p.order[typ] = append(p.order[typ], name)
					default:
					}
				}
			default:
			}
		}
	}
	return p
}

// regenerate ends every message of compareVersions.
const regenerate = "; then run `go generate ./pkg/config/...` and commit both packages with api/schema"

// compareVersions reports how the source packages of an apiVersion and its
// successor differ, one message per declaration, sorted, each naming the
// file and what to do. A type missing in one package stands for its fields
// and methods.
func compareVersions(a, b sourcePackage) []string {
	var out []string
	missing := func(in, from sourcePackage, level string) {
		for name, d := range from.declarations {
			if _, ok := in.declarations[name]; ok {
				continue
			}
			if owner, _, member := strings.Cut(name, "."); member && in.declarations[owner].what == "" {
				continue
			}
			what := d.what + " " + name
			if len(from.order[name]) > 0 {
				what += " with its fields or constants"
			}
			file := strings.TrimPrefix(d.pos[:strings.LastIndexByte(d.pos, ':')], "pkg/config/"+from.name+"/")
			out = append(out, fmt.Sprintf("%s: %s is missing in pkg/config/%s: add it to pkg/config/%s/%s as it stands here, %s%s",
				d.pos, what, in.name, in.name, file, level, regenerate))
		}
	}
	missing(b, a, "but with the +ruralz:since level that the next release ships of ruralz/"+b.name)
	missing(a, b, "but with the +ruralz:since level that the next release ships of ruralz/"+a.name)
	for name, da := range a.declarations {
		db, ok := b.declarations[name]
		if !ok {
			continue
		}
		var diffs []string
		if da.code != db.code {
			diffs = append(diffs, fmt.Sprintf("it is `%s` in %s and `%s` in %s", da.code, a.name, db.code, b.name))
		}
		only := func(from sourcePackage, these, those []string) {
			for _, line := range these {
				if !slices.Contains(those, line) {
					diffs = append(diffs, "only "+from.name+" has "+line)
				}
			}
		}
		only(a, da.doc, db.doc)
		only(b, db.doc, da.doc)
		if len(diffs) == 0 && !slices.Equal(da.doc, db.doc) {
			diffs = append(diffs, "its markers are in another order")
		}
		if len(diffs) > 0 {
			out = append(out, fmt.Sprintf("%s and %s: %s %s differs: %s: give both the same text%s",
				da.pos, db.pos, da.what, name, strings.Join(diffs, "; "), regenerate))
		}
	}
	for name, oa := range a.order {
		both := func(order []string, other sourcePackage) []string {
			return slices.DeleteFunc(slices.Clone(order), func(n string) bool {
				_, ok := other.declarations[n]
				return !ok
			})
		}
		ca, cb := both(oa, b), both(b.order[name], a)
		if i := slices.IndexFunc(ca, func(n string) bool { j := slices.Index(ca, n); return j < len(cb) && cb[j] != n }); i >= 0 {
			out = append(out, fmt.Sprintf("%s and %s: %s stands where %s has %s: give both packages the same order, which the schema's lists take%s",
				a.declarations[ca[i]].pos, b.declarations[cb[i]].pos, ca[i], b.name, cb[i], regenerate))
		}
	}
	slices.Sort(out)
	return out
}

// TestVersionsAgree is the guard against drift between the configuration
// versions: pkg/config/v1alpha1 and pkg/config/v1beta1 declare the same
// kinds, fields, types, constants, scalar functions, descriptions and
// markers, all but the schema levels +ruralz:since and +ruralz:celSince, so a
// change to one package alone cannot merge
// (docs/engineering/02-repository-layout-and-conventions.md "Schema
// generation from Go types"). Resources convert between the two versions as
// they stand, which holds only while the packages agree.
func TestVersionsAgree(t *testing.T) {
	all := versions()
	first := readPackage(t, sourceDir(all[0]))
	if n := len(first.declarations); n < 500 {
		t.Fatalf("read %d declarations of pkg/config/%s, want its hundreds of types, fields and constants", n, first.name)
	}
	for _, v := range all[1:] {
		for _, d := range compareVersions(first, readPackage(t, sourceDir(v))) {
			t.Error(d)
		}
	}
}

// TestCompareVersions proves the guard: one change to a copy of the source
// is one message, which names the place in both packages, the difference
// and what to do; a change of the schema level, of a comment that names the
// package's own apiVersion or of the file a type stands in is none.
func TestCompareVersions(t *testing.T) {
	const src = "package VERSION\n\n" +
		"// APIVersion is the apiVersion.\nconst APIVersion = \"ruralz/VERSION\"\n\n" +
		"// Mode is a mode.\ntype Mode string\n\nconst (\n\t// ModeA is one.\n\tModeA Mode = \"a\"\n\t// ModeB is another.\n\tModeB Mode = \"b\"\n)\n\n" +
		"// Spec is a spec of ruralz/VERSION.\n// +ruralz:atMostOneOf=one,two\ntype Spec struct {\n" +
		"\t// One is a field.\n\t// +ruralz:since=2\n\tOne string `json:\"one,omitempty\"`\n" +
		"\t// Two is a field.\n\t// +ruralz:impact=routing\n\tTwo *int32 `json:\"two,omitempty\"`\n}\n\n" +
		"// Gate is a gate.\ntype Gate struct {\n\t// When is an expression.\n\t// +ruralz:cel=request,now:bool\n\t// +ruralz:celSince=now:2\n\tWhen string `json:\"when,omitempty\"`\n}\n\n" +
		"// Valid reports whether m is known.\nfunc (m Mode) Valid() bool { return m == ModeA }\n"
	pkg := func(name string, edit func(string) string) sourcePackage {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(edit(strings.ReplaceAll(src, "VERSION", name))), 0o600); err != nil {
			t.Fatal(err)
		}
		return readPackage(t, dir)
	}
	same := func(s string) string { return s }
	replace := func(old, repl string) func(string) string {
		return func(s string) string {
			if strings.Count(s, old) != 1 {
				t.Fatalf("the source has %d of %q", strings.Count(s, old), old)
			}
			return strings.Replace(s, old, repl, 1)
		}
	}
	const both = "pkg/config/old/x.go:%d and pkg/config/new/x.go:%d: "
	for _, c := range []struct {
		name string
		edit func(string) string
		want string // empty when the packages agree
	}{
		{"nothing", same, ""},
		{"another level", replace("+ruralz:since=2", "+ruralz:since=1"), ""},
		{"no level", replace("\t// +ruralz:since=2\n", ""), ""},
		{"the level of a value", replace("\t// ModeB is another.\n", "\t// ModeB is another.\n\t// +ruralz:since=2\n"), ""},
		{"another level of a variable", replace("+ruralz:celSince=now:2", "+ruralz:celSince=now:1"), ""},
		{"no level of a variable", replace("\t// +ruralz:celSince=now:2\n", ""), ""},
		{
			"a field missing", replace("\t// Two is a field.\n\t// +ruralz:impact=routing\n\tTwo *int32 `json:\"two,omitempty\"`\n", ""),
			"pkg/config/old/x.go:24: field Spec.Two is missing in pkg/config/new: add it to pkg/config/new/x.go as it stands here, but with the +ruralz:since level that the next release ships of ruralz/new" + regenerate,
		},
		{
			"a field added", replace("\t// Two is a field.\n", "\t// Three is new.\n\t// +ruralz:since=1\n\tThree string `json:\"three,omitempty\"`\n\t// Two is a field.\n"),
			"pkg/config/new/x.go:24: field Spec.Three is missing in pkg/config/old: add it to pkg/config/old/x.go as it stands here, but with the +ruralz:since level that the next release ships of ruralz/old" + regenerate,
		},
		{
			"a type added", replace("// Valid reports", "// Extra is new.\ntype Extra struct {\n\t// Name is a field.\n\tName string `json:\"name\"`\n}\n\n// Set sets the name.\nfunc (e *Extra) Set(n string) { e.Name = n }\n\n// Valid reports"),
			"pkg/config/new/x.go:36: type Extra with its fields or constants is missing in pkg/config/old: add it to pkg/config/old/x.go as it stands here, but with the +ruralz:since level that the next release ships of ruralz/old" + regenerate,
		},
		{
			"a constant added", replace("\tModeB Mode = \"b\"\n", "\tModeB Mode = \"b\"\n\t// ModeC is new.\n\tModeC Mode = \"c\"\n"),
			"pkg/config/new/x.go:15: constant ModeC is missing in pkg/config/old: add it to pkg/config/old/x.go as it stands here, but with the +ruralz:since level that the next release ships of ruralz/old" + regenerate,
		},
		{
			"another type", replace("*int32", "*int64"),
			fmt.Sprintf(both, 24, 24) + "field Spec.Two differs: it is `*int32 `json:\"two,omitempty\"`` in old and `*int64 `json:\"two,omitempty\"`` in new: give both the same text" + regenerate,
		},
		{
			"another tag", replace("json:\"two", "json:\"second"),
			fmt.Sprintf(both, 24, 24) + "field Spec.Two differs: it is `*int32 `json:\"two,omitempty\"`` in old and `*int32 `json:\"second,omitempty\"`` in new: give both the same text" + regenerate,
		},
		{
			"another comment", replace("Two is a field", "Two is a changed field"),
			fmt.Sprintf(both, 24, 24) + "field Spec.Two differs: only old has the comment Two is a field.; only new has the comment Two is a changed field.: give both the same text" + regenerate,
		},
		{
			"a marker dropped", replace("\t// +ruralz:impact=routing\n", ""),
			fmt.Sprintf(both, 24, 23) + "field Spec.Two differs: only old has the marker +ruralz:impact=routing: give both the same text" + regenerate,
		},
		{
			"a marker added", replace("\t// ModeB is another.\n", "\t// ModeB is another.\n\t// +ruralz:planned=M3\n"),
			fmt.Sprintf(both, 13, 14) + "constant ModeB differs: only new has the marker +ruralz:planned=M3: give both the same text" + regenerate,
		},
		{
			"a type's marker", replace("atMostOneOf", "exactlyOneOf"),
			fmt.Sprintf(both, 18, 18) + "type Spec differs: only old has the marker +ruralz:atMostOneOf=one,two; only new has the marker +ruralz:exactlyOneOf=one,two: give both the same text" + regenerate,
		},
		{
			"another enum value", replace("\"b\"", "\"beta\""),
			fmt.Sprintf(both, 13, 13) + "constant ModeB differs: it is `Mode = \"b\"` in old and `Mode = \"beta\"` in new: give both the same text" + regenerate,
		},
		{
			"another function", replace("m == ModeA", "m == ModeB"),
			fmt.Sprintf(both, 36, 36) + "function Mode.Valid() differs: it is `func (m Mode) Valid() bool { return m == ModeA }` in old and `func (m Mode) Valid() bool { return m == ModeB }` in new: give both the same text" + regenerate,
		},
		{
			"another order", replace("\t// ModeA is one.\n\tModeA Mode = \"a\"\n\t// ModeB is another.\n\tModeB Mode = \"b\"\n", "\t// ModeB is another.\n\tModeB Mode = \"b\"\n\t// ModeA is one.\n\tModeA Mode = \"a\"\n"),
			fmt.Sprintf(both, 11, 11) + "ModeA stands where new has ModeB: give both packages the same order, which the schema's lists take" + regenerate,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(compareVersions(pkg("old", same), pkg("new", c.edit)), "\n")
			if got != c.want {
				t.Errorf("compareVersions =\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// TestVersionsAreSiblings checks that no version uses a type of another:
// either package can go away with its version
// (docs/engineering/02-repository-layout-and-conventions.md "Schema
// generation from Go types").
func TestVersionsAreSiblings(t *testing.T) {
	all := versions()
	for _, v := range all {
		files, err := os.ReadDir(sourceDir(v))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".go") {
				continue
			}
			src, err := parser.ParseFile(token.NewFileSet(), filepath.Join(sourceDir(v), f.Name()), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range src.Imports {
				if strings.Contains(imp.Path.Value, "/pkg/config/") {
					t.Errorf("pkg/config/%s/%s imports %s: a version declares every type itself", v.name, f.Name(), imp.Path.Value)
				}
			}
		}
		names := map[string]bool{}
		for _, typ := range slices.Concat(v.resources, v.configs, []reflect.Type{v.known.duration, v.known.byteSize, v.known.intOrString, v.known.jsonSchemaDoc, v.known.secretValue, v.known.secretRef, v.known.policyType}) {
			if want := "github.com/ravindu-rev/ruralz/pkg/config/" + v.name; typ.PkgPath() != want {
				t.Errorf("%s of %s is a type of %s, want %s", typ.Name(), v.apiVersion, typ.PkgPath(), want)
			}
			if names[typ.Name()] {
				t.Errorf("%s is listed twice for %s", typ.Name(), v.apiVersion)
			}
			names[typ.Name()] = true
		}
		if v.apiVersion != "ruralz/"+v.name || v.hub != (v.name == "v1alpha1") {
			t.Errorf("version %s has the apiVersion %q and hub %t", v.name, v.apiVersion, v.hub)
		}
		if len(v.resources) != len(all[0].resources) || len(v.configs) != len(all[0].configs) {
			t.Errorf("%s has %d kinds and %d Policy configs, %s %d and %d",
				v.apiVersion, len(v.resources), len(v.configs), all[0].apiVersion, len(all[0].resources), len(all[0].configs))
		}
	}
}

// TestViewsOfVersionsAgree checks the published schemas of the versions:
// they differ in the apiVersion, the source package their description names
// and the schema levels, and in nothing else.
func TestViewsOfVersionsAgree(t *testing.T) {
	const level = `"x-ruralz-since(?:": [0-9]+|-(?:values|variables)": \{[^}]*\})`
	since := regexp.MustCompile(`,\n *` + level + `|` + level + `,?\n *`)
	common := func(v version, w view) string {
		out, err := generate(versionInput(t, v), w)
		if err != nil {
			t.Fatal(err)
		}
		s := string(out)
		if n := strings.Count(s, `"`+v.apiVersion+`"`); n != len(v.resources)+1 {
			t.Errorf("%s view: %d apiVersion constants of %s, want one per kind and the root's", w, n, v.apiVersion)
		}
		return strings.ReplaceAll(since.ReplaceAllString(s, ""), "/"+v.name, "/<version>")
	}
	all := versions()
	for _, w := range []view{authoring, rendered} {
		want := common(all[0], w)
		for _, v := range all[1:] {
			if got := common(v, w); got != want {
				t.Errorf("the %s view of %s differs from the one of %s beyond the apiVersion and the levels", w, v.apiVersion, all[0].apiVersion)
			}
		}
	}
}

// TestVersionOfSource checks how a run finds its version: by the package
// clause of the sources, and never by a directory name.
func TestVersionOfSource(t *testing.T) {
	for _, v := range versions() {
		in, err := readInput(sourceDir(v))
		if err != nil || in.apiVersion != v.apiVersion || in.hub != v.hub {
			t.Errorf("readInput(%s) = %q, hub %t, %v", sourceDir(v), in.apiVersion, in.hub, err)
		}
	}
	dir := filepath.Join(t.TempDir(), "v1beta1")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readInput(dir); err == nil || !strings.Contains(err.Error(), "package v2 in ") || !strings.Contains(err.Error(), "is no configuration version: want v1alpha1 or v1beta1") {
		t.Errorf("a package of no version: err = %v", err)
	}
}

// TestPlannedOfEveryVersion checks that a planned field is refused whatever
// version it is written in: the serve check reads the hub form, so for each
// version the table's rows are at paths of the version's own schema too,
// and a run for any version refuses a marker the release has reached.
func TestPlannedOfEveryVersion(t *testing.T) {
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions() {
		idx, ok := set.Index(v.apiVersion)
		if !ok {
			t.Fatalf("no index of %s", v.apiVersion)
		}
		paths := map[string]bool{}
		for f := range idx.FieldsSeq() {
			paths[f.Kind+" "+f.Path] = true
		}
		rows, err := plannedTable(versionInput(t, v), milestone.Released())
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.path != "" && !paths[r.kind+" "+r.path] {
				t.Errorf("%s: no schema path %s of kind %s for the row %+v", v.apiVersion, r.path, r.kind, r)
			}
		}
		dir, reached, refusal := markedCopy(t, v)
		in, err := readInput(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plannedTable(in, reached); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("%s at a release that has reached a marker: err = %v, want %q", v.apiVersion, err, refusal)
		}
	}
}
