// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package convert

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

const (
	v1  = v1alpha1.APIVersion
	v1b = v1beta1.APIVersion
)

// TestDefaultFor: a build serves the apiVersions its milestones deliver.
// ruralz/v1beta1 is Planned (M3) without a track, so no exit of a track
// serves it, only the exit of the milestone and a preview build, and the
// default registry is this build's. An unserved apiVersion is RZ-CFG-007
// with a hint that names the served ones alone, and a build warns of a
// version that the table deprecates only once it serves its successor.
func TestDefaultFor(t *testing.T) {
	notice, listed := Deprecated(v1)
	tracks := []milestone.Track{milestone.AI, milestone.GRPCGraphQL, milestone.WebSocketSSE, milestone.HTTP3}
	for _, tc := range []struct {
		name string
		s    milestone.Serving
		want []string
	}{
		{"M2", milestone.Serving{Release: 2}, []string{v1}},
		{"every track of M3 exited", milestone.Serving{Release: 2, Exited: tracks}, []string{v1}},
		{"M3 exited", milestone.Serving{Release: 3}, []string{v1, v1b}},
		{"the preview build", milestone.Serving{Release: 2, InProgress: true}, []string{v1, v1b}},
	} {
		r := DefaultFor(tc.s)
		if got := r.Served(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: Served() = %v, want %v", tc.name, got, tc.want)
		}
		for _, v := range []string{v1, v1b} {
			served := slices.Contains(tc.want, v)
			c, ok := r.Converter(v)
			if r.Serves(v) != served || ok != served || ok && c.APIVersion() != v {
				t.Errorf("%s: Serves(%s) = %v, Converter = %v, %v, want served %v", tc.name, v, r.Serves(v), c, ok, served)
			}
			d, unserved := r.CheckServed(v)
			if unserved == served {
				t.Errorf("%s: CheckServed(%s) = %v, want %v", tc.name, v, unserved, !served)
			}
			if want := "served apiVersions: " + strings.Join(tc.want, ", "); unserved && (d.Code != CodeUnserved || d.Hint != want || d.Message != `apiVersion "`+v+`" is not served by this release`) {
				t.Errorf("%s: CheckServed(%s) = %+v, want RZ-CFG-007 with the hint %q", tc.name, v, d, want)
			}
		}
		res := &tree.Resource{APIVersion: v1, ID: tree.ID{Kind: "Route", Name: "r"}, Root: mustParse(t, `{"apiVersion": "ruralz/v1alpha1"}`)}
		if got, want := len(r.Deprecations(nil, res, nil)) == 1, listed && r.Serves(notice.Replacement); got != want {
			t.Errorf("%s: %s is deprecated: %t, want %t", tc.name, v1, got, want)
		}
	}
	r := Default()
	if got, want := r.Served(), DefaultFor(milestone.Current()).Served(); !slices.Equal(got, want) {
		t.Errorf("Default().Served() = %v, want what this build serves, %v", got, want)
	}
	if HubAPIVersion != v1 {
		t.Errorf("HubAPIVersion = %q, want %q", HubAPIVersion, v1)
	}
	// Served returns a copy.
	s := r.Served()
	s[0] = "x"
	if r.Served()[0] != v1 {
		t.Error("Served exposes the registry's slice")
	}
}

// TestVersions holds the table of apiVersions to what is true of each row:
// the hub's is the first and served by every build, each has its schema
// embedded, and a build serves one exactly when it serves the item that
// Planned names, the zero Item for an apiVersion that the table lacks.
func TestVersions(t *testing.T) {
	all := versions()
	if v := all[0]; v.converter.APIVersion() != HubAPIVersion || !v.planned.IsZero() {
		t.Errorf("the first apiVersion is %s, %s; want the hub's, planned for nothing", v.converter.APIVersion(), v.planned)
	}
	seen := map[string]bool{}
	for _, v := range all {
		name := v.converter.APIVersion()
		if seen[name] {
			t.Errorf("%s is listed twice", name)
		}
		seen[name] = true
		if _, err := schemaidx.EmbeddedOf(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for m := range milestone.Last + 1 {
			s := milestone.Serving{Release: m}
			if got, want := DefaultFor(s).Serves(name), s.Serves(Planned(name)); got != want {
				t.Errorf("a release of M%d serves %s: %t, and Planned is %s", m, name, got, Planned(name))
			}
		}
	}
	if got := Planned(v1b); got != (milestone.Item{Milestone: 3}) {
		t.Errorf("Planned(%s) = %s, want M3", v1b, got)
	}
	if got := Planned("ruralz/v1alpha0"); !got.IsZero() {
		t.Errorf("Planned of an apiVersion the table lacks = %s, want none", got)
	}
}

// TestLifecycleNamesServed holds the release's deprecation table to the
// lifecycle of an apiVersion: from the release that ships its successor on
// it warns, naming the release that removes it and the successor, and not
// before.
func TestLifecycleNamesServed(t *testing.T) {
	served, lc := DefaultFor(milestone.Released()), lifecycle()
	var order []string
	for _, v := range versions() {
		if name := v.converter.APIVersion(); served.Serves(name) {
			order = append(order, name)
		}
	}
	for i, name := range order {
		n, deprecated := lc.APIVersions[name]
		switch {
		case i+1 < len(order) && (!deprecated || n.Removal == "" || n.Replacement != order[len(order)-1]):
			t.Errorf("the release serves %s, so %s is deprecated, and its row is %+v: lifecycle() names the release that removes it and %s",
				order[i+1], name, n, order[len(order)-1])
		case i+1 == len(order) && deprecated:
			t.Errorf("%s is deprecated in %+v, and the release serves no successor", name, n)
		}
	}
	for name := range lc.APIVersions {
		if !served.Serves(name) {
			t.Errorf("%s is deprecated and not served: remove its row", name)
		}
	}
	for name := range lc.Fields {
		if !served.Serves(name) {
			t.Errorf("fields of %s are deprecated and the release does not serve it: remove their rows", name)
		}
	}
	// Deprecated reads the table, and knows of no other apiVersion.
	for _, name := range append(order, "ruralz/v1alpha0") {
		want, deprecated := lc.APIVersions[name]
		if n, ok := Deprecated(name); ok != deprecated || n != want {
			t.Errorf("Deprecated(%s) = %+v, %v, want %+v, %v", name, n, ok, want, deprecated)
		}
	}
}

// TestAt: a run at the schema levels of another version serves only the
// apiVersions they name. One they leave out is RZ-CFG-007 that says so, in
// every use of the registry, and one that nobody serves is not blamed on
// the levels. Nil levels leave the registry as it is. A deprecation stays
// (TestAtDeprecations holds which do not).
func TestAt(t *testing.T) {
	full, err := NewRegistry(Lifecycle{APIVersions: map[string]Notice{v1: {Removal: "9.9.9"}}}, V1alpha1(), V1beta1())
	if err != nil {
		t.Fatal(err)
	}
	if full.At(nil) != full {
		t.Error("At(nil) returned another registry")
	}
	before := full.At(map[string]int{v1: 2, "ruralz/v1": 0})
	if got := before.Served(); !slices.Equal(got, []string{v1}) || before.Serves(v1b) || !before.Serves(v1) {
		t.Errorf("Served() = %v, want %s alone", got, v1)
	}
	if got := full.Served(); !slices.Equal(got, []string{v1, v1b}) {
		t.Errorf("At changed the registry it narrows: Served() = %v", got)
	}
	doc := mustParse(t, `{"apiVersion": "ruralz/v1beta1", "kind": "Route", "metadata": {"name": "r"}, "spec": {}}`)
	for name, run := range map[string]func() diag.List{
		"CheckServed": func() diag.List { d, _ := before.CheckServed(v1b); return diag.List{d} },
		"ToHub":       func() diag.List { _, ds := before.ToHub(v1b, "Route", doc, false); return ds },
		"FromHub":     func() diag.List { _, ds := before.FromHub(v1b, "Route", doc, false); return ds },
		"Convert":     func() diag.List { _, ds := before.Convert(v1b, v1, "Route", doc, false); return ds },
		// Levels that already left it out leave it out for good.
		"twice": func() diag.List { d, _ := before.At(map[string]int{v1: 2}).CheckServed(v1b); return diag.List{d} },
	} {
		ds := run()
		if len(ds) != 1 || ds[0].Code != CodeUnserved || ds[0].Path.String() != "apiVersion" ||
			ds[0].Message != `apiVersion "ruralz/v1beta1" is not served at the schema levels in force` || ds[0].Hint != "served apiVersions: ruralz/v1alpha1" {
			t.Errorf("%s = %+v, want one RZ-CFG-007 that names the levels", name, ds)
		}
	}
	if _, ds := before.Convert(v1, v1b, "Route", doc, false); len(ds) != 1 || ds[0].Message != `target apiVersion "ruralz/v1beta1" is not served at the schema levels in force` {
		t.Errorf("Convert to it = %+v", ds)
	}
	if d, _ := before.CheckServed("ruralz/v9"); d.Message != `apiVersion "ruralz/v9" is not served by this release` {
		t.Errorf("CheckServed(ruralz/v9) = %+v, want no word of the levels", d)
	}
	res := &tree.Resource{APIVersion: v1, ID: tree.ID{Kind: "Route", Name: "r"}, Root: mustParse(t, `{"apiVersion": "ruralz/v1alpha1"}`)}
	if ds := before.Deprecations(nil, res, nil); len(ds) != 1 {
		t.Errorf("Deprecations = %+v, want the warning of the whole registry", ds)
	}
	if none := full.At(map[string]int{}); len(none.Served()) != 0 {
		t.Errorf("at no level at all, Served() = %v", none.Served())
	}
}

// TestAtDeprecations: at levels that leave out the successor of a deprecated
// apiVersion nothing could be written in its place, so it is not deprecated
// there; every other deprecation stays, and so does the table of the registry
// that At narrows.
func TestAtDeprecations(t *testing.T) {
	const gone = "ruralz/v1alpha0"
	lc := Lifecycle{
		APIVersions: map[string]Notice{
			gone: {Removal: "8.8.8", Replacement: "ruralz/v0"}, v1: {Removal: "9.9.9", Replacement: v1b}, v1b: {Removal: "9.9.9"},
		},
		Fields: map[string]map[string]Notice{v1: {"spec.timeout": {Removal: "9.9.9"}}},
	}
	full, err := NewRegistry(lc, fixedConverter{identity{version: gone}}, V1alpha1(), V1beta1())
	if err != nil {
		t.Fatal(err)
	}
	idx := hubIndex(t)
	for _, tt := range []struct {
		name   string
		levels map[string]int
		want   map[string][]string
	}{
		{"no levels", nil, map[string][]string{gone: {"apiVersion"}, v1: {"apiVersion", "spec.timeout"}, v1b: {"apiVersion"}}},
		{"levels of each", map[string]int{gone: 0, v1: 2, v1b: 0}, map[string][]string{gone: {"apiVersion"}, v1: {"apiVersion", "spec.timeout"}, v1b: {"apiVersion"}}},
		// The release does not serve what replaces gone either, so its
		// notice does not rest on the levels.
		{"levels without the successor", map[string]int{gone: 0, v1: 2}, map[string][]string{gone: {"apiVersion"}, v1: {"spec.timeout"}}},
	} {
		r := full.At(tt.levels)
		for version, want := range tt.want {
			root := mustParse(t, `{"apiVersion": "`+version+`", "kind": "Route", "metadata": {"name": "r"}, "spec": {"timeout": "5s"}}`)
			var got []string
			for _, d := range r.Deprecations(idx, &tree.Resource{APIVersion: version, ID: tree.ID{Kind: "Route", Name: "r"}, Root: root}, nil) {
				got = append(got, d.Path.String())
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s warns at %q, want %q", tt.name, version, got, want)
			}
		}
	}
}

// TestNewest: a registry names the newest apiVersion it serves, by the order
// of its converters and not by name, and none that is deprecated while it
// serves one that is not.
func TestNewest(t *testing.T) {
	deprecating := func(versions ...string) Lifecycle {
		lc := Lifecycle{APIVersions: map[string]Notice{}}
		for _, v := range versions {
			lc.APIVersions[v] = Notice{Removal: "9.9.9"}
		}
		return lc
	}
	registry := func(lc Lifecycle, versions ...string) *Registry {
		cs := make([]Converter, len(versions))
		for i, v := range versions {
			cs[i] = fixedConverter{identity{version: v}}
		}
		r, err := NewRegistry(lc, cs...)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tt := range []struct {
		name string
		r    *Registry
		want string
	}{
		{"the zero registry", &Registry{}, ""},
		{"one version", registry(Lifecycle{}, v1), v1},
		{"one version, deprecated", registry(deprecating(v1), v1), v1},
		{"the last converter", registry(Lifecycle{}, v1, v1b), v1b},
		{"the last converter, first by name", registry(Lifecycle{}, v1, v1b, "ruralz/v1"), "ruralz/v1"},
		{"a deprecated one before it", registry(deprecating(v1), v1, v1b), v1b},
		{"a deprecated one after it", registry(deprecating(vTest), v1, vTest), v1},
		{"nothing but deprecated ones", registry(deprecating(v1, v1b), v1, v1b), v1b},
		{"at levels that leave the newest out", registry(deprecating(v1), v1, v1b).At(map[string]int{v1: 2}), v1},
		{"at levels of each", registry(deprecating(v1), v1, v1b).At(map[string]int{v1b: 0, v1: 2}), v1b},
		{"at no level at all", registry(Lifecycle{}, v1).At(map[string]int{}), ""},
		{"a build of milestone M2", DefaultFor(milestone.Serving{Release: 2}), v1},
		{"a build of milestone M3", DefaultFor(milestone.Serving{Release: 3}), v1b},
	} {
		if got := tt.r.Newest(); got != tt.want {
			t.Errorf("%s: Newest() = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestAlike: a resource converts by its apiVersion alone between two served
// versions that both have the hub's fields, and between no others.
func TestAlike(t *testing.T) {
	full := preview()
	moved, err := NewRegistry(Lifecycle{}, V1alpha1(), fixedConverter{identity{version: v1b}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		r    *Registry
		a, b string
		want bool
	}{
		{"both have the hub's fields", full, v1, v1b, true},
		{"a version and itself", full, v1b, v1b, true},
		{"one nobody serves", full, v1, "ruralz/v9", false},
		{"one the levels leave out", full.At(map[string]int{v1: 0}), v1, v1b, false},
		{"one with a converter that changes fields", moved, v1, v1b, false},
		{"the same from the other side", moved, v1b, v1, false},
	} {
		if got := tt.r.Alike(tt.a, tt.b); got != tt.want {
			t.Errorf("%s: Alike(%s, %s) = %v, want %v", tt.name, tt.a, tt.b, got, tt.want)
		}
	}
}

// TestZeroRegistry covers the zero Registry as its doc states it (the
// zero Registry passed to defaults.New is refused there): it serves no
// apiVersion, the hub's included, and every conversion through it is
// RZ-CFG-007 at apiVersion with an empty served list, never a panic; it
// has no lifecycle table, so it warns about nothing.
func TestZeroRegistry(t *testing.T) {
	var r Registry
	if r.Serves(HubAPIVersion) || len(r.Served()) != 0 {
		t.Errorf("zero Registry serves %v, hub %v", r.Served(), r.Serves(HubAPIVersion))
	}
	if c, ok := r.Converter(HubAPIVersion); ok || c != nil {
		t.Errorf("Converter(hub) = %v, %v", c, ok)
	}
	doc := mustParse(t, `{"apiVersion": "ruralz/v1alpha1", "kind": "Route", "metadata": {"name": "r"}, "spec": {}}`)
	for name, run := range map[string]func() diag.List{
		"CheckServed": func() diag.List { d, _ := r.CheckServed(v1); return diag.List{d} },
		"ToHub":       func() diag.List { _, ds := r.ToHub(v1, "Route", doc, false); return ds },
		"FromHub":     func() diag.List { _, ds := r.FromHub(v1, "Route", doc, false); return ds },
		"Convert":     func() diag.List { _, ds := r.Convert(v1, v1, "Route", doc, false); return ds },
	} {
		ds := run()
		if len(ds) != 1 || ds[0].Code != CodeUnserved || ds[0].Path.String() != "apiVersion" || ds[0].Hint != "served apiVersions: " {
			t.Errorf("%s = %+v, want one RZ-CFG-007 at apiVersion", name, ds)
		}
	}
	res := &tree.Resource{APIVersion: v1, ID: tree.ID{Kind: "Route", Name: "r"}, Root: doc}
	if ds := r.Deprecations(nil, res, nil); len(ds) != 0 {
		t.Errorf("Deprecations = %+v, want none", ds)
	}
}

// fixedConverter is a converter for tests with a settable apiVersion.
type fixedConverter struct {
	identity
}

func TestNewRegistry(t *testing.T) {
	other := fixedConverter{identity{version: "ruralz/v1beta1"}}
	tests := []struct {
		name string
		cs   []Converter
		ok   bool
	}{
		{"hub only", []Converter{V1alpha1()}, true},
		{"two versions", []Converter{other, V1alpha1()}, true},
		{"nil converter", []Converter{V1alpha1(), nil}, false},
		{"empty apiVersion", []Converter{V1alpha1(), fixedConverter{}}, false},
		{"duplicate", []Converter{V1alpha1(), V1alpha1()}, false},
		{"no hub", []Converter{other}, false},
		{"none", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRegistry(Lifecycle{}, tc.cs...)
			if tc.ok {
				if err != nil {
					t.Fatalf("NewRegistry: %v", err)
				}
				if !slices.IsSorted(r.Served()) || len(r.Served()) != len(tc.cs) {
					t.Errorf("Served() = %v", r.Served())
				}
				return
			}
			if !errors.Is(err, ErrRegistry) {
				t.Errorf("NewRegistry error = %v, want ErrRegistry", err)
			}
		})
	}
}

// TestToHubIdentity checks that the conversion of each apiVersion keeps the
// tree, its member order and positions, changes only the apiVersion member
// and strips the conversion-data annotation.
func TestToHubIdentity(t *testing.T) {
	for _, from := range []string{v1, v1b} {
		src := `{"apiVersion": "` + from + `", "kind": "Route",
 "metadata": {"name": "a", "annotations": {"team": "x", "ruralz.io/conversion-data": "{}"}},
 "spec": {"upstreams": [{"name": "u"}], "match": {"path": {"prefix": "/"}}}}`
		doc := mustParse(t, src)
		want := mustParse(t, strings.NewReplacer(`, "ruralz.io/conversion-data": "{}"`, "", from, HubAPIVersion).Replace(src))
		out, ds := preview().ToHub(from, "Route", doc, false)
		if len(ds) != 0 {
			t.Fatalf("%s: ToHub diagnostics: %v", from, ds)
		}
		if !equal(out, want) {
			t.Errorf("%s: ToHub = %s\nwant %s", from, dump(out), dump(want))
		}
		spec, _ := out.Get("spec")
		if spec.Members[0].Key != "upstreams" {
			t.Errorf("%s: member order changed: %s", from, dump(spec))
		}
		orig := mustParse(t, src)
		origSpec, _ := orig.Get("spec")
		if !samePositions(spec, origSpec) {
			t.Errorf("%s: positions changed", from)
		}
	}
}

func TestStripConversionData(t *testing.T) {
	tests := []struct {
		name, in, want string
		stripped       bool
	}{
		{
			"only member removes annotations",
			`{"metadata": {"name": "a", "annotations": {"ruralz.io/conversion-data": "{}"}}}`,
			`{"metadata": {"name": "a"}}`, true,
		},
		{
			"other annotations stay",
			`{"metadata": {"annotations": {"a": "1", "ruralz.io/conversion-data": "{}", "b": "2"}}}`,
			`{"metadata": {"annotations": {"a": "1", "b": "2"}}}`, true,
		},
		{
			"empty annotations authored stay",
			`{"metadata": {"annotations": {}}}`,
			`{"metadata": {"annotations": {}}}`, false,
		},
		{"no metadata", `{"spec": {}}`, `{"spec": {}}`, false},
		{"no annotations", `{"metadata": {"name": "a"}}`, `{"metadata": {"name": "a"}}`, false},
		{"annotations not a map", `{"metadata": {"annotations": "x"}}`, `{"metadata": {"annotations": "x"}}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := mustParse(t, tc.in)
			if got := StripConversionData(doc); got != tc.stripped {
				t.Errorf("StripConversionData = %v, want %v", got, tc.stripped)
			}
			if want := mustParse(t, tc.want); !equal(doc, want) {
				t.Errorf("got %s, want %s", dump(doc), dump(want))
			}
		})
	}
}

// TestUnserved checks that an unserved apiVersion is RZ-CFG-007 with the
// served apiVersions in the hint.
func TestUnserved(t *testing.T) {
	r := Default()
	doc := mustParse(t, `{"apiVersion": "ruralz/v9", "kind": "Route"}`)
	tests := []struct {
		name string
		run  func() diag.List
		msg  string
	}{
		{"ToHub", func() diag.List { _, ds := r.ToHub("ruralz/v9", "Route", doc, false); return ds }, `apiVersion "ruralz/v9" is not served`},
		{"FromHub", func() diag.List { _, ds := r.FromHub("ruralz/v9", "Route", doc, false); return ds }, `apiVersion "ruralz/v9" is not served`},
		{"Convert from", func() diag.List { _, ds := r.Convert("ruralz/v9", v1, "Route", doc, true); return ds }, `apiVersion "ruralz/v9" is not served`},
		{"Convert to", func() diag.List { _, ds := r.Convert(v1, "ruralz/v9", "Route", doc, true); return ds }, `target apiVersion "ruralz/v9" is not served`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds := tc.run()
			if len(ds) != 1 || ds[0].Code != CodeUnserved || ds[0].Severity != diag.SeverityError {
				t.Fatalf("diagnostics = %v, want one %s error", ds, CodeUnserved)
			}
			if !strings.Contains(ds[0].Message, tc.msg) {
				t.Errorf("message %q, want it to contain %q", ds[0].Message, tc.msg)
			}
			if !strings.Contains(ds[0].Hint, "served apiVersions: "+v1) {
				t.Errorf("hint %q names no served apiVersion", ds[0].Hint)
			}
			if ds[0].Path.String() != "apiVersion" {
				t.Errorf("path %q, want apiVersion", ds[0].Path.String())
			}
		})
	}
	if _, bad := r.CheckServed(v1); bad {
		t.Error("CheckServed(v1alpha1) reported")
	}
	d, _ := r.CheckServed("ruralz/v1alpa1")
	if !strings.HasPrefix(d.Hint, "did you mean "+v1+"?") {
		t.Errorf("hint %q has no nearest match", d.Hint)
	}
}

// TestConvertPartial checks that a partial overlay document with $patch
// entries and unsubstituted ${VAR} text converts between every two served
// apiVersions, both ways and to its own, with nothing but its apiVersion
// changed: same members, order and positions.
func TestConvertPartial(t *testing.T) {
	src := `{"apiVersion": "ruralz/v1alpha1", "kind": "Gateway", "metadata": {"name": "edge"},
 "spec": {"listeners": [{"name": "http", "$patch": "delete"}],
  "policies": [{"$patch": "replace"}, {"name": "b"}],
  "admin": {"port": "${ADMIN_PORT:-9901}"}, "stateStore": {"timeout": "$${literal}"}}}`
	for _, from := range []string{v1, v1b} {
		for _, to := range []string{v1, v1b} {
			in := mustParse(t, src)
			setAPIVersion(in, from)
			out, ds := preview().Convert(from, to, "Gateway", in, true)
			if len(ds) != 0 {
				t.Fatalf("%s to %s: Convert diagnostics: %v", from, to, ds)
			}
			want := mustParse(t, src)
			setAPIVersion(want, to)
			if !equal(out, want) || !samePositions(out, want) {
				t.Errorf("%s to %s: Convert = %s\nwant %s", from, to, dump(out), dump(want))
			}
			// A partial document without apiVersion or metadata converts too.
			frag := mustParse(t, `{"spec": {"timeout": "${T}"}}`)
			out, ds = preview().Convert(from, to, "Route", frag, true)
			if len(ds) != 0 || !equal(out, mustParse(t, `{"spec": {"timeout": "${T}"}}`)) {
				t.Errorf("%s to %s: Convert fragment = %s, %v", from, to, dump(out), ds)
			}
		}
	}
}

// betaConverter is a test spoke ruralz/v1test whose resources lack the hub
// field spec.timeout of a Route: FromHub moves it into the conversion-data
// annotation and ToHub restores it and consumes the annotation. It also
// renames the hub field spec.upstreams to spec.backends. The annotation
// records which of metadata and annotations FromHub created, so ToHub
// removes exactly those.
type betaConverter struct{}

const vTest = "ruralz/v1test"

func (betaConverter) APIVersion() string { return vTest }

func (betaConverter) ToHub(kind string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	spec, ok := doc.Get("spec")
	if kind != "Route" || !ok {
		return doc, nil
	}
	renameMember(spec, "backends", "upstreams")
	meta, ok := doc.Get("metadata")
	if !ok {
		return doc, nil
	}
	ann, ok := meta.Get("annotations")
	if !ok {
		return doc, nil
	}
	data, ok := ann.Get(ConversionDataAnnotation)
	if !ok || !strings.HasPrefix(data.Text, "timeout=") {
		return doc, nil
	}
	value, flags, _ := strings.Cut(strings.TrimPrefix(data.Text, "timeout="), ";")
	spec.Set("timeout", data.Pos, &tree.Node{Kind: tree.KindString, Text: value, Pos: data.Pos})
	ann.Delete(ConversionDataAnnotation)
	if strings.Contains(flags, "ann") {
		meta.Delete("annotations")
	}
	if strings.Contains(flags, "meta") {
		doc.Delete("metadata")
	}
	return doc, nil
}

func (betaConverter) FromHub(kind string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	spec, ok := doc.Get("spec")
	if kind != "Route" || !ok {
		return doc, nil
	}
	renameMember(spec, "upstreams", "backends")
	timeout, ok := spec.Get("timeout")
	if !ok {
		return doc, nil
	}
	spec.Delete("timeout")
	flags := ""
	meta, ok := doc.Get("metadata")
	if !ok {
		meta = &tree.Node{Kind: tree.KindMap}
		doc.Set("metadata", tree.Pos{}, meta)
		flags += "meta"
	}
	ann, ok := meta.Get("annotations")
	if !ok {
		ann = &tree.Node{Kind: tree.KindMap}
		meta.Set("annotations", tree.Pos{}, ann)
		flags += "ann"
	}
	ann.Set(ConversionDataAnnotation, timeout.Pos, &tree.Node{Kind: tree.KindString, Text: "timeout=" + timeout.Text + ";" + flags, Pos: timeout.Pos})
	return doc, nil
}

func renameMember(n *tree.Node, from, to string) {
	for i := range n.Members {
		if n.Members[i].Key == from {
			n.Members[i].Key = to
		}
	}
}

// TestConversionDataRoundTrip checks that a newer-only field survives a
// down-conversion in the annotation, is restored by the up-conversion,
// and that the annotation never reaches the hub form.
func TestConversionDataRoundTrip(t *testing.T) {
	r, err := NewRegistry(Lifecycle{}, V1alpha1(), betaConverter{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	src := `{"apiVersion": "ruralz/v1alpha1", "kind": "Route", "metadata": {"name": "a"},
 "spec": {"upstreams": [{"name": "u"}], "timeout": "5s"}}`
	down, ds := r.Convert(v1, vTest, "Route", mustParse(t, src), false)
	if len(ds) != 0 {
		t.Fatalf("down diagnostics: %v", ds)
	}
	wantDown := mustParse(t, `{"apiVersion": "ruralz/v1test", "kind": "Route",
 "metadata": {"name": "a", "annotations": {"ruralz.io/conversion-data": "timeout=5s;ann"}},
 "spec": {"backends": [{"name": "u"}]}}`)
	if !equal(down, wantDown) {
		t.Fatalf("down = %s\nwant %s", dump(down), dump(wantDown))
	}
	up, ds := r.Convert(vTest, v1, "Route", down, false)
	if len(ds) != 0 {
		t.Fatalf("up diagnostics: %v", ds)
	}
	if want := mustParse(t, src); !equivalent(up, want) {
		t.Errorf("round trip = %s\nwant %s", dump(up), dump(want))
	}
	// An authored empty annotations object survives the round trip.
	withEmpty := strings.Replace(src, `{"name": "a"}`, `{"name": "a", "annotations": {}}`, 1)
	down, _ = r.Convert(v1, vTest, "Route", mustParse(t, withEmpty), false)
	up, _ = r.Convert(vTest, v1, "Route", down, false)
	if want := mustParse(t, withEmpty); !equivalent(up, want) {
		t.Errorf("round trip with empty annotations = %s\nwant %s", dump(up), dump(want))
	}
}

// faultConverter fails every conversion.
type faultConverter struct{ identity }

func (faultConverter) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return doc, diag.List{{Code: "RZ-CFG-005", Severity: diag.SeverityError, Message: "cannot convert"}}
}

func (faultConverter) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return doc, diag.List{{Code: "RZ-CFG-005", Severity: diag.SeverityError, Message: "cannot convert back"}}
}

func TestConverterErrors(t *testing.T) {
	r, err := NewRegistry(Lifecycle{}, V1alpha1(), faultConverter{identity{version: vTest}})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	src := `{"apiVersion": "ruralz/v1test", "kind": "Route", "metadata": {"name": "a", "annotations": {"ruralz.io/conversion-data": "x"}}}`
	doc := mustParse(t, src)
	out, ds := r.Convert(vTest, v1, "Route", doc, false)
	if len(ds) != 1 || ds[0].Message != "cannot convert" {
		t.Fatalf("Convert diagnostics = %v", ds)
	}
	// A failed ToHub neither rewrites apiVersion nor strips.
	if !equal(out, mustParse(t, src)) {
		t.Errorf("failed ToHub changed the tree: %s", dump(out))
	}
	_, ds = r.Convert(v1, vTest, "Route", mustParse(t, src), false)
	if len(ds) != 1 || ds[0].Message != "cannot convert back" {
		t.Errorf("FromHub diagnostics = %v", ds)
	}
}

// TestDeprecations covers the RZ-CFG-025 warnings from the lifecycle table,
// none for an empty table.
func TestDeprecations(t *testing.T) {
	idx := hubIndex(t)
	src := `{"apiVersion": "ruralz/v1alpha1", "kind": "Route", "metadata": {"name": "a"},
 "spec": {"match": {"path": {"prefix": "/"}}, "upstreams": [{"name": "u", "weight": 2}, {"name": "v"}], "timeout": "5s"}}`
	files := &tree.FileTable{}
	fid := files.Add(tree.File{Path: "routes/a.json", Role: tree.RoleBase})
	root, err := parse(src, fid)
	if err != nil {
		t.Fatal(err)
	}
	res := &tree.Resource{ID: tree.ID{Kind: "Route", Name: "a"}, APIVersion: v1, Root: root, Start: root.Pos}
	if ds := undeprecated(t).Deprecations(idx, res, files); len(ds) != 0 {
		t.Errorf("empty lifecycle reported %v", ds)
	}
	lc := Lifecycle{
		APIVersions: map[string]Notice{v1: {Removal: "0.9.0", Replacement: "ruralz/v1beta1"}},
		Fields: map[string]map[string]Notice{v1: {
			"spec.upstreams[].weight": {Removal: "0.8.0"},
			"spec.timeout":            {Removal: "0.8.0", Replacement: "spec.deadline"},
		}},
	}
	r, err := NewRegistry(lc, V1alpha1())
	if err != nil {
		t.Fatal(err)
	}
	// The registry keeps its own copy of the table.
	lc.APIVersions[v1] = Notice{Removal: "changed"}
	lc.Fields[v1]["spec.timeout"] = Notice{Removal: "changed"}
	ds := r.Deprecations(idx, res, files)
	ds.Sort()
	var got []string
	for _, d := range ds {
		if d.Code != CodeDeprecated || d.Severity != diag.SeverityWarning || d.Resource == nil || d.Resource.Name != "a" {
			t.Errorf("unexpected diagnostic %+v", d)
		}
		got = append(got, string(d.AppendText(nil)))
	}
	want := []string{
		"routes/a.json:1:16 warning RZ-CFG-025 Route/a apiVersion: apiVersion ruralz/v1alpha1 is deprecated and is removed in 0.9.0 (use ruralz/v1beta1)",
		"routes/a.json:2:85 warning RZ-CFG-025 Route/a spec.upstreams[name=u].weight: field spec.upstreams[].weight is deprecated and is removed in 0.8.0",
		"routes/a.json:2:116 warning RZ-CFG-025 Route/a spec.timeout: field spec.timeout is deprecated and is removed in 0.8.0 (use spec.deadline)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Deprecations =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Without files, locations carry line and column only; nil inputs
	// report nothing.
	if ds := r.Deprecations(idx, res, nil); len(ds) != 3 || ds[0].File != "" || ds[0].Line != 1 {
		t.Errorf("Deprecations without files = %v", ds)
	}
	if ds := r.Deprecations(idx, nil, files); ds != nil {
		t.Errorf("Deprecations(nil) = %v", ds)
	}
	if ds := r.Deprecations(nil, res, files); len(ds) != 1 {
		t.Errorf("Deprecations without index = %v, want the apiVersion warning only", ds)
	}
}

func TestLocation(t *testing.T) {
	files := &tree.FileTable{}
	fid := files.Add(tree.File{Path: "a.yaml"})
	if got := location(files, tree.Pos{}, tree.Pos{}); got != (diag.Location{}) {
		t.Errorf("unknown = %+v", got)
	}
	if got := location(files, tree.Pos{}, tree.Pos{File: fid, Line: 2, Column: 3}); got.File != "a.yaml" || got.Line != 2 {
		t.Errorf("fallback = %+v", got)
	}
}

// resultConverter returns out from both directions, with warnings.
type resultConverter struct {
	identity
	out      func(doc *tree.Node) *tree.Node
	warnings int
}

func (c resultConverter) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return c.out(doc), c.diags()
}

func (c resultConverter) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return c.out(doc), c.diags()
}

func (c resultConverter) diags() diag.List {
	var ds diag.List
	for range c.warnings {
		ds = append(ds, diag.Diagnostic{Code: CodeDeprecated, Severity: diag.SeverityWarning, Message: "deprecated"})
	}
	return ds
}

// TestConverterResults covers the registry's check of what a converter
// returns (the extension point), so stage G never builds a resource with
// no tree. In each direction, for a whole resource and a partial
// document: no document is RZ-CFG-007, a scalar or a list for a whole
// resource object is RZ-CFG-007, both after the converter's own warnings
// and with the input returned unchanged; a partial document may become
// any document, and a nil input is the caller's.
func TestConverterResults(t *testing.T) {
	src := `{"apiVersion": "ruralz/v1test", "kind": "Route", "metadata": {"name": "a"}}`
	scalar := func(*tree.Node) *tree.Node { return &tree.Node{Kind: tree.KindString, Text: "x"} }
	list := func(*tree.Node) *tree.Node { return &tree.Node{Kind: tree.KindList} }
	none := func(*tree.Node) *tree.Node { return nil }
	same := func(doc *tree.Node) *tree.Node { return doc }
	tests := []struct {
		name    string
		out     func(*tree.Node) *tree.Node
		partial bool
		nilDoc  bool
		msg     string
	}{
		{"nil whole", none, false, false, "returned no document"},
		{"nil partial", none, true, false, "returned no document"},
		{"scalar whole", scalar, false, false, "returned a string instead of an object"},
		{"list whole", list, false, false, "returned a list instead of an object"},
		{"scalar partial", scalar, true, false, ""},
		{"identity whole", same, false, false, ""},
		{"nil input", none, false, true, ""},
	}
	for _, tc := range tests {
		for _, dir := range []string{"to the hub", "from the hub"} {
			t.Run(tc.name+" "+dir, func(t *testing.T) {
				r, err := NewRegistry(Lifecycle{}, V1alpha1(), resultConverter{identity{version: vTest}, tc.out, 2})
				if err != nil {
					t.Fatal(err)
				}
				var doc *tree.Node
				if !tc.nilDoc {
					doc = mustParse(t, src)
				}
				var out *tree.Node
				var ds diag.List
				if dir == "to the hub" {
					out, ds = r.ToHub(vTest, "Route", doc, tc.partial)
				} else {
					out, ds = r.FromHub(vTest, "Route", doc, tc.partial)
				}
				if tc.msg == "" {
					if ds.HasErrors() || len(ds) != 2 {
						t.Errorf("diagnostics = %v, want the two warnings", ds)
					}
					return
				}
				want := `the converter of apiVersion "ruralz/v1test" ` + tc.msg + " converting " + dir
				if len(ds) != 3 || ds[2].Code != CodeUnserved || ds[2].Severity != diag.SeverityError || ds[2].Message != want || len(ds[2].Path) != 0 {
					t.Fatalf("diagnostics = %v, want the two warnings and RZ-CFG-007 %q", ds, want)
				}
				if out != doc || !equal(out, mustParse(t, src)) {
					t.Errorf("result = %s, want the input unchanged", dump(out))
				}
			})
		}
	}
	// Through Convert, a nil hub stops before FromHub.
	r, err := NewRegistry(Lifecycle{}, V1alpha1(), resultConverter{identity{version: vTest}, none, 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, ds := r.Convert(vTest, v1, "Route", mustParse(t, src), false); len(ds) != 1 || ds[0].Code != CodeUnserved {
		t.Errorf("Convert with a nil hub = %v", ds)
	}
	if got := kindName(tree.Kind(99)); got != "value" {
		t.Errorf("kindName(99) = %q", got)
	}
	for k, want := range map[tree.Kind]string{tree.KindNull: "null", tree.KindBool: "boolean", tree.KindInt: "number", tree.KindFloat: "number", tree.KindMap: "object"} {
		if got := kindName(k); got != want {
			t.Errorf("kindName(%d) = %q, want %q", k, got, want)
		}
	}
}

// TestMessagesClipped covers the messages of the registry that quote an
// apiVersion, so a megabyte apiVersion never gives a megabyte message:
// CheckServed, ToHub, FromHub and Convert's target check clip it to 64
// code points.
func TestMessagesClipped(t *testing.T) {
	long := "ruralz/" + strings.Repeat("é", 1<<16)
	shown := `"` + "ruralz/" + strings.Repeat("é", 57) + `..."`
	r := Default()
	doc := mustParse(t, `{"kind": "Route"}`)
	for name, run := range map[string]func() diag.List{
		"CheckServed": func() diag.List { d, _ := r.CheckServed(long); return diag.List{d} },
		"ToHub":       func() diag.List { _, ds := r.ToHub(long, "Route", doc, false); return ds },
		"FromHub":     func() diag.List { _, ds := r.FromHub(long, "Route", doc, false); return ds },
		"Convert to":  func() diag.List { _, ds := r.Convert(v1, long, "Route", doc, false); return ds },
	} {
		ds := run()
		if len(ds) != 1 || len(ds[0].Message) > 200 || !strings.Contains(ds[0].Message, shown) {
			t.Errorf("%s: message of %d bytes %.120q, want it to show %s", name, len(ds[0].Message), ds[0].Message, shown)
		}
	}
	if got := clip("ruralz/v1"); got != "ruralz/v1" {
		t.Errorf("clip of a short value = %q", got)
	}
}
