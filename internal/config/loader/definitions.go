// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Definition is one Environment or Cluster of a control/ directory.
type Definition struct {
	Kind v1alpha1.Kind
	Name string
	// Spec is the resource's spec in the hub form, as compact JSON, {}
	// without one.
	Spec json.RawMessage
	// Location is where metadata.name is written.
	Location diag.Location
	// Overlay is where an Environment writes spec.overlay, nil when it does
	// not.
	Overlay *diag.Location
}

// Definitions is a checked control/ directory: the Environments and
// Clusters Ruralz Control applies. It is immutable.
type Definitions struct {
	list []Definition
	keep *keeper
}

// Diagnostics returns the findings of the directory, sorted and capped. A
// list with an error means the directory is not to be applied.
func (d *Definitions) Diagnostics() diag.List { return d.keep.clone().result() }

// All returns the definitions that passed every check of their own, by kind
// and name.
func (d *Definitions) All() []Definition { return slices.Clone(d.list) }

// ReadDefinitions reads and checks a control/ directory with the rules of
// an --environments file (ReadEnvironments), for Clusters too
// (docs/architecture/02-configuration-model.md "Environment" and
// "Cluster"): every configuration file below it, found and read as a
// Bundle's are, holds Environments and Clusters and no other kind
// (RZ-CFG-007), each valid under the rendered schema (RZ-CFG-005,
// RZ-CFG-006) and declared once (RZ-CFG-008). Beyond the file's rules, the
// Environment a Cluster or a promotion.from names must be declared
// (RZ-CFG-009). promotion.from chains are acyclic (RZ-CFG-022). The error
// is ErrSource for a directory that cannot be read, or ctx's.
func (l *Loader) ReadDefinitions(ctx context.Context, src Source) (*Definitions, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o, err := open(src)
	if err != nil {
		return nil, err
	}
	defer o.close()
	if o.root == nil {
		return nil, fmt.Errorf("%w: %s is a file, not a directory of definitions", ErrSource, o.name)
	}
	r := &definitionsReader{l: l, files: &tree.FileTable{}, keep: newKeeper(l.limits.MaxDiagnostics), declared: map[tree.ID]*tree.Resource{}}
	out := &Definitions{keep: r.keep}
	srcs, err := r.read(ctx, o)
	if err != nil || r.stopped {
		return out, err
	}
	res, _, over, err := l.parse(ctx, srcs, r.keep, stepEnvironmentsParse, l.limits.MaxNodes(), l.nodeMessage("the definitions hold"))
	if err != nil || over {
		return out, err
	}
	for _, p := range res {
		r.tainted = r.tainted || p.failed
		if !r.collect(p.docs) {
			return out, nil
		}
	}
	valid := make([]bool, len(r.resources))
	err = l.parallel(ctx, len(r.resources), func(w *worker, i int) {
		ds, _ := l.views.ValidateWith(r.resources[i], r.files, schemaview.Options{MaxDiagnostics: l.limits.MaxDiagnostics, Yield: w.yield})
		if !ds.HasErrors() {
			ds = append(ds, l.hubForm(r.resources[i], r.files)...)
		}
		r.keep.add(stepEnvironments, r.docs+i, ds)
		valid[i] = !ds.HasErrors()
	})
	if err != nil {
		return nil, err
	}
	envs := &Environments{byName: map[string]*Environment{}}
	for i, res := range r.resources {
		if !valid[i] {
			continue
		}
		r.reference(i, res)
		def := Definition{Kind: res.ID.Kind, Name: res.ID.Name, Spec: json.RawMessage("{}"), Location: r.files.Location(namePos(res))}
		if spec, ok := res.Root.Get("spec"); ok && spec != nil && spec.Kind == tree.KindMap {
			var text bytes.Buffer
			if err := profile.EncodeJSON(&text, spec, profile.EncodeOptions{Verbatim: true, Compact: true}); err != nil {
				return nil, err
			}
			def.Spec = text.Bytes()
		}
		if res.ID.Kind == v1alpha1.KindEnvironment {
			env := environmentOf(res, r.files)
			if envs.byName[env.Name] = env; env.OverlayExplicit {
				def.Overlay = &env.OverlayLocation
			}
		}
		out.list = append(out.list, def)
	}
	envs.names = slices.Sorted(maps.Keys(envs.byName))
	envs.cycles(r.keep)
	slices.SortFunc(out.list, func(a, b Definition) int {
		return cmp.Or(strings.Compare(string(a.Kind), string(b.Kind)), strings.Compare(a.Name, b.Name))
	})
	return out, nil
}

// definitionsReader is the state of one ReadDefinitions.
type definitionsReader struct {
	l     *Loader
	files *tree.FileTable
	keep  *keeper
	// resources are the Environments and Clusters that passed the envelope
	// checks, in file and document order; docs counts the documents.
	resources []*tree.Resource
	docs      int
	// declared holds every Environment and Cluster a document names, and
	// tainted reports a document lost before its name was read: a missing
	// reference is reported only when neither explains it.
	declared map[tree.ID]*tree.Resource
	tainted  bool
	stopped  bool
}

// stop records a limit that ends the read.
func (r *definitionsReader) stop(d diag.Diagnostic) {
	r.keep.add(stepEnvironmentsParse, 0, diag.List{d})
	r.stopped = true
}

// read finds and reads the configuration files of the directory.
func (r *definitionsReader) read(ctx context.Context, o *opened) ([]*source, error) {
	limits := r.l.limits
	w := &walker{
		ctx: ctx, fsys: o.root, maxFiles: limits.MaxFiles, plain: true,
		maxBytes: limits.MaxSourceBytes, maxPatterns: limits.MaxIgnorePatterns,
	}
	if err := w.walk("", ""); err != nil {
		return nil, sourceError(ctx, err)
	}
	below := func(rel string) string { return join(o.name, rel) }
	if o.name == "." {
		below = func(rel string) string { return rel }
	}
	report := func(i int, d diag.Diagnostic) {
		d.File = below(d.File)
		r.keep.add(stepEnvironmentsParse, i, diag.List{d})
	}
	for i, f := range w.findings {
		report(i, f.d)
		r.tainted = r.tainted || f.lost
	}
	if w.stop != nil {
		w.stop.File = below(w.stop.File)
		r.stop(*w.stop)
		return nil, nil
	}
	used := w.used
	slices.SortFunc(w.files, func(a, c candidate) int { return strings.Compare(a.path, c.path) })
	var out []*source
	for i, c := range w.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		left := limits.MaxSourceBytes - used
		data, over, err := readFile(o.root, c.path, left)
		switch {
		case errors.Is(err, errNotRegular):
			report(i, entryDiagnostic(c.path, fs.ModeIrregular))
			r.tainted = true
			continue
		case err != nil:
			return nil, sourceError(ctx, err)
		case over:
			r.stop(sizeLimit(below(c.path), data, left, limits.MaxSourceBytes))
			return nil, nil
		}
		used += int64(len(data))
		s := &source{path: below(c.path), format: formatOf(c.path), data: data}
		s.id = r.files.Add(tree.File{Path: s.path, Role: tree.RoleEnvironments})
		if lfsPointer(data) {
			r.keep.add(stepEnvironmentsParse, i, diag.List{lfsFinding(s.path)})
			r.tainted = true
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// collect runs the envelope checks on the documents of one file. ok is
// false when the directory passes the resource limit, which ends the read.
func (r *definitionsReader) collect(docs []profile.Document) (ok bool) {
	for _, doc := range docs {
		i := r.docs
		r.docs++
		res, known, ds := r.l.envelope(doc, r.files)
		control := known && (res.ID.Kind == v1alpha1.KindEnvironment || res.ID.Kind == v1alpha1.KindCluster)
		prev := r.declared[res.ID]
		if control && prev == nil {
			r.declared[res.ID] = res
		}
		switch {
		case len(ds) > 0:
			r.keep.add(stepEnvironments, i, ds)
			r.tainted = r.tainted || !known
		case !control:
			r.keep.add(stepEnvironments, i, diag.List{{
				Code: CodeUnserved, Severity: diag.SeverityError, Location: r.files.Location(memberPos(res, "kind")),
				Resource: resourceID(res.ID), Path: diag.Path{diag.Field("kind")},
				Message: "kind " + quote(string(res.ID.Kind)) + " does not belong in control/, which holds Environment and Cluster resources",
			}})
		case prev != nil:
			r.keep.add(stepEnvironments, i, diag.List{{
				Code: CodeDuplicate, Severity: diag.SeverityError, Location: r.files.Location(namePos(res)),
				Resource: resourceID(res.ID), Path: diag.Path{diag.Field("metadata"), diag.Field("name")},
				Message: idText(res.ID) + " is declared twice",
				Related: []diag.Related{{Location: r.files.Location(namePos(prev)), Message: "first declared in"}},
			}})
		case len(r.resources) == r.l.limits.MaxResources:
			r.keep.add(stepEnvironments, i, diag.List{{
				Code: CodeLimit, Severity: diag.SeverityError, Location: r.files.Location(res.Start),
				Message: "control/ holds more than " + strconv.Itoa(r.l.limits.MaxResources) + " resources",
			}})
			return false
		default:
			r.resources = append(r.resources, res)
		}
	}
	return true
}

// reference checks the Environment that resource i names: promotion.from of
// an Environment, spec.environment of a Cluster.
func (r *definitionsReader) reference(i int, res *tree.Resource) {
	at := []string{"spec", "environment"}
	if res.ID.Kind == v1alpha1.KindEnvironment {
		at = []string{"spec", "promotion", "from"}
	}
	node, path := res.Root, diag.Path{}
	for _, name := range at {
		next, ok := node.Get(name)
		if !ok || next == nil {
			return
		}
		node, path = next, append(path, diag.Field(name))
	}
	if node.Kind != tree.KindString {
		return
	}
	if r.tainted || r.declared[tree.ID{Kind: v1alpha1.KindEnvironment, Name: node.Text}] != nil {
		return
	}
	d := diag.Diagnostic{
		Code: CodeMissing, Severity: diag.SeverityError, Location: r.files.Location(node.Pos), Resource: resourceID(res.ID), Path: path,
		Message: idText(res.ID) + " names Environment " + quote(node.Text) + ", which control/ does not declare",
	}
	var names []string
	for id := range r.declared {
		if id.Kind == v1alpha1.KindEnvironment {
			names = append(names, id.Name)
		}
	}
	slices.Sort(names)
	if near, ok := diag.Nearest(node.Text, names); ok {
		d.Hint = "did you mean " + strconv.Quote(near) + "?"
	}
	r.keep.add(stepCycles, i, diag.List{d})
}
