// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// CodeNewer is RZ-CFG-024: a field or an enum value above the schema level
// a run renders at.
const CodeNewer = "RZ-CFG-024"

// Levels returns the schema level of every apiVersion this binary serves:
// what a run without Request.Levels renders at.
func (p *Pipeline) Levels() map[string]int {
	out := map[string]int{}
	for _, v := range p.conv.Served() {
		if idx, ok := p.schemas.Index(v); ok {
			out[v] = idx.Level()
		}
	}
	return out
}

// levelOf returns the level a run renders idx's apiVersion at: levels has
// it, or idx's own, which is also the most a run renders at.
func levelOf(levels map[string]int, idx *schemaidx.Index) int {
	if l, ok := levels[idx.APIVersion()]; ok {
		return min(l, idx.Level())
	}
	return idx.Level()
}

// newerFields reports, as RZ-CFG-024, every field r sets, and every enum
// value it sets a field to, that is above the level the run renders its
// apiVersion at: a release of that level does not know the field, whatever
// its value, or the value. A Revision has the levels of the hub
// (docs/architecture/02-configuration-model.md "Version skew"), so a field
// of a resource in another apiVersion is held against the hub's too, at the
// level it has there.
func (p *Pipeline) newerFields(r *tree.Resource, files *tree.FileTable, levels map[string]int) diag.List {
	idx, ok := p.schemas.Index(r.APIVersion)
	if !ok {
		return nil // RZ-CFG-007 at stage C.
	}
	w := newerWalk{r: r, files: files, level: levelOf(levels, idx), max: p.limits.MaxDiagnostics + 1}
	if w.level < idx.Level() {
		w.resource(idx)
	}
	if len(w.ds) > 0 || idx == p.hub || levelOf(levels, p.hub) == p.hub.Level() {
		return w.ds
	}
	inHub := *r
	var failed diag.List
	if inHub.Root, failed = p.conv.ToHub(r.APIVersion, string(r.ID.Kind), r.Root.Clone(), false); failed.HasErrors() {
		return nil // Stage G converts r and reports them.
	}
	w = newerWalk{r: &inHub, files: files, level: levelOf(levels, p.hub), max: w.max, form: p.hub.APIVersion()}
	w.resource(p.hub)
	return w.ds
}

// newerWalk walks one resource with its schema; path is where it is.
type newerWalk struct {
	r     *tree.Resource
	files *tree.FileTable
	level int
	max   int
	// form is the hub's apiVersion for a resource converted to it, "" for
	// one in its own.
	form string
	path diag.Path
	ds   diag.List
}

// resource walks the whole resource with the schema idx has of its kind.
func (w *newerWalk) resource(idx *schemaidx.Index) {
	if s, ok := idx.Resource(string(w.r.ID.Kind)); ok {
		w.value(w.r.Root, s)
	}
}

// value walks n, a value of schema s that passed stage F.
func (w *newerWalk) value(n *tree.Node, s *schemaidx.Node) {
	if n == nil {
		return
	}
	switch n.Kind {
	case tree.KindMap:
		s = s.Select(n)
		for i := range n.Members {
			m := &n.Members[i]
			c, ok := s.Property(m.Key)
			if !ok {
				if c, ok = s.Values(); !ok {
					continue // open content belongs to no level.
				}
			}
			w.path = append(w.path, diag.Field(m.Key))
			switch {
			case c.Since() > w.level:
				w.report("field", m.KeyPos, c.Since())
			case w.newer(m.Value, c):
				w.report("value", m.Value.Pos, c.ValueSince(m.Value.Text))
			default:
				w.value(m.Value, c)
			}
			w.path = w.path[:len(w.path)-1]
		}
	case tree.KindList:
		c, ok := s.Items()
		if !ok {
			return
		}
		for i, item := range n.Items {
			w.path = append(w.path, schemaidx.ItemElem(s, item, i))
			if w.newer(item, c) {
				w.report("value", item.Pos, c.ValueSince(item.Text))
			} else {
				w.value(item, c)
			}
			w.path = w.path[:len(w.path)-1]
		}
	default:
	}
}

// newer reports whether n, a value of schema s, is an enum value above the
// level.
func (w *newerWalk) newer(n *tree.Node, s *schemaidx.Node) bool {
	return n != nil && n.Kind == tree.KindString && s.ValueSince(n.Text) > w.level
}

// report records what stands at pos, a field or a value of schema level
// since.
func (w *newerWalk) report(what string, pos tree.Pos, since int) {
	if len(w.ds) >= w.max {
		return
	}
	at, of := strconv.Itoa(since), ""
	if w.form != "" {
		at, of = at+" of "+w.form+", the form of every Revision", " of it"
	}
	w.ds = append(w.ds, diag.Diagnostic{
		Code: CodeNewer, Severity: diag.SeverityError, Location: w.files.Location(pos),
		Resource: w.r.ID.ResourceID(), Path: append(diag.Path(nil), w.path...),
		Message: what + " is at schema level " + at + ", and this Bundle is rendered at level " + strconv.Itoa(w.level) + of,
	})
}
