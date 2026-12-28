// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// specs is where the specifications of federation are.
const specs = "https://specs.apollo.dev/"

// feature is one specification that the schema definition of a supergraph
// links, with @link in federation version 2 and with @core in version 1. Its
// types and directives begin with its name, or with the one the link gives
// it, and two underscores.
type feature struct {
	// spec is the URL of the specification without its version, name the
	// last part of it, and version the version, such as v0.3.
	spec    string
	name    string
	version string
	// prefix is what the names of the feature's elements begin with, and
	// imports holds those that go by a name of their own, with an @ before
	// the name of a directive.
	prefix  string
	imports map[string]string
	// purpose is SECURITY or EXECUTION for a feature that a reader without
	// it must not serve the document without.
	purpose string
	offset  int
}

// directive returns the name that the feature's directive goes by.
func (f *feature) directive(name string) string {
	switch local, ok := f.imports["@"+name]; {
	case ok:
		return strings.TrimPrefix(local, "@")
	case name == f.name:
		return f.prefix
	default:
		return f.prefix + "__" + name
	}
}

// owns reports whether the type called name belongs to the feature.
func (f *feature) owns(name string) bool {
	if strings.HasPrefix(name, f.prefix+"__") {
		return true
	}
	for _, local := range f.imports {
		if local == name {
			return true
		}
	}
	return false
}

// features are the specifications that a supergraph links. The fields after
// the first are those of them that say something to the planner, or nil.
type features struct {
	all          []feature
	join         *feature
	inaccessible *feature
	context      *feature
	cost         *feature
	// first is set for a supergraph of federation version 1.
	first bool
}

// own reports whether the type called name belongs to a linked feature, not
// to the graph.
func (fs *features) own(name string) bool {
	return slices.ContainsFunc(fs.all, func(f feature) bool { return f.owns(name) })
}

// hides reports whether ds keep what they are on from clients. A directive
// called inaccessible does so without its link too.
func (fs *features) hides(ds []syntax.Directive) bool {
	if syntax.FindDirective(ds, "inaccessible") != nil {
		return true
	}
	return fs.inaccessible != nil && syntax.FindDirective(ds, fs.inaccessible.directive("inaccessible")) != nil
}

// readFeatures reads what the schema definition links, and reports each
// feature that the document cannot be served without and Ruralz lacks.
func (r *reader) readFeatures() {
	const hint = "compose the subgraphs outside Ruralz and pin the supergraph SDL that the composition writes"
	var schema *syntax.Definition
	for i := range r.schema.Definitions {
		if d := &r.schema.Definitions[i]; d.Kind == syntax.SchemaDefinition && !d.Extend {
			schema = d
			break
		}
	}
	if schema == nil {
		r.report(0, "the document is no supergraph: it has no schema definition that links the join specification", hint)
		return
	}
	for i := range schema.Directives {
		d := &schema.Directives[i]
		if d.Name != "link" && d.Name != "core" {
			continue
		}
		if f, ok := r.readFeature(d); ok {
			r.features.all = append(r.features.all, f)
		}
	}
	for i := range r.features.all {
		r.useFeature(&r.features.all[i])
	}
	if r.features.join == nil && len(r.findings) == 0 {
		r.report(schema.Offset, "the document is no supergraph: its schema definition links no join specification", hint)
	}
}

// readFeature reads one @link or @core. One without a URL links nothing.
func (r *reader) readFeature(d *syntax.Directive) (feature, bool) {
	link := text(d, "url")
	if d.Name == "core" {
		link = text(d, "feature")
	}
	if link == "" {
		r.report(d.Offset, "@"+d.Name+" names no specification", "")
		return feature{}, false
	}
	f := feature{purpose: text(d, "for"), offset: d.Offset}
	f.spec = strings.TrimSuffix(link, "/")
	if i := strings.LastIndexByte(f.spec, '/'); isVersion(f.spec[i+1:]) {
		f.spec, f.version = f.spec[:max(i, 0)], f.spec[i+1:]
	}
	f.name = f.spec[strings.LastIndexByte(f.spec, '/')+1:]
	if f.prefix = text(d, "as"); f.prefix == "" {
		f.prefix = f.name
	}
	if v := d.Argument("import"); v != nil {
		f.imports = map[string]string{}
		for i := range v.List {
			switch e := &v.List[i]; e.Kind {
			case syntax.StringValue:
				f.imports[e.Text] = e.Text
			case syntax.ObjectValue:
				name, as := e.Field("name"), e.Field("as")
				if name == nil {
					continue
				}
				f.imports[name.Text] = name.Text
				if as != nil && as.Text != "" {
					f.imports[name.Text] = as.Text
				}
			default:
			}
		}
	}
	return f, true
}

// isVersion reports whether s is a version such as v0.3.
func isVersion(s string) bool {
	major, minor, ok := strings.Cut(strings.TrimPrefix(s, "v"), ".")
	digits := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
	return ok && strings.HasPrefix(s, "v") && digits(major) && digits(minor)
}

// useFeature keeps f where the reader looks for it, or reports what Ruralz
// would not do of it.
func (r *reader) useFeature(f *feature) {
	fs := &r.features
	known := func(into **feature, versions ...string) {
		switch {
		case !slices.Contains(versions, f.version):
			r.report(f.offset, "the supergraph links version "+quote(f.version)+" of the specification "+quote(f.name)+", which Ruralz does not read", "Ruralz reads "+strings.Join(versions, ", "))
		case *into != nil:
			r.report(f.offset, "the supergraph links the specification "+quote(f.name)+" twice", "")
		default:
			*into = f
		}
	}
	name, federation := strings.CutPrefix(f.spec, specs)
	if !federation {
		name = ""
	}
	switch name {
	case "link", "core", "tag", "cacheTag":
	case "join":
		known(&fs.join, "v0.1", "v0.2", "v0.3", "v0.4", "v0.5")
		fs.first = f.version == "v0.1"
	case "inaccessible":
		known(&fs.inaccessible, "v0.1", "v0.2")
	case "context":
		known(&fs.context, "v0.1")
	case "cost":
		// Only sizes of lists are read of it, which bound no less when
		// they are not known.
		if fs.cost == nil && f.version == "v0.1" {
			fs.cost = f
		}
	case "authenticated", "requiresScopes", "policy":
		r.report(f.offset, "the supergraph restricts access with @"+f.name+", which Ruralz does not enforce", "guard the Route with auth and authz Policies, and compose the supergraph without the directive")
	case "source", "connect":
		r.report(f.offset, "the supergraph has data sources that are no GraphQL services, by the specification "+quote(f.name), "Ruralz calls graphql Upstreams alone")
	default:
		if f.purpose != "" {
			r.report(f.offset, "the supergraph needs the specification "+quote(f.spec)+" for "+f.purpose+", which Ruralz does not have", "")
		}
	}
}

// text returns the string or enum value that d gives its argument name, or
// the empty string.
func text(d *syntax.Directive, name string) string {
	if v := d.Argument(name); v != nil && (v.Kind == syntax.StringValue || v.Kind == syntax.EnumValue) {
		return v.Text
	}
	return ""
}

// boolean returns the boolean that d gives its argument name, or otherwise.
func boolean(d *syntax.Directive, name string, otherwise bool) bool {
	if v := d.Argument(name); v != nil && v.Kind == syntax.BooleanValue {
		return v.Text == "true"
	}
	return otherwise
}
