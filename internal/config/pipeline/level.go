// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// CodeNewer is RZ-CFG-024: a field above the schema level a run renders
// at.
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

// newerFields reports, as RZ-CFG-024, every field r sets that is above the
// level the run renders its apiVersion at: a release of that level does not
// know the field, whatever its value.
func (p *Pipeline) newerFields(r *tree.Resource, files *tree.FileTable, levels map[string]int) diag.List {
	idx, ok := p.schemas.Index(r.APIVersion)
	if !ok {
		return nil // RZ-CFG-007 at stage C.
	}
	w := newerWalk{r: r, files: files, level: levelOf(levels, idx), max: p.limits.MaxDiagnostics + 1}
	if w.level == idx.Level() {
		return nil
	}
	if s, ok := idx.Resource(string(r.ID.Kind)); ok {
		w.value(r.Root, s)
	}
	return w.ds
}

// newerWalk walks one resource with its schema; path is where it is.
type newerWalk struct {
	r     *tree.Resource
	files *tree.FileTable
	level int
	max   int
	path  diag.Path
	ds    diag.List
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
			if c.Since() > w.level {
				w.report(m, c.Since())
			} else {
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
			w.value(item, c)
			w.path = w.path[:len(w.path)-1]
		}
	default:
	}
}

// report records member m, a field of schema level since.
func (w *newerWalk) report(m *tree.Member, since int) {
	if len(w.ds) >= w.max {
		return
	}
	w.ds = append(w.ds, diag.Diagnostic{
		Code: CodeNewer, Severity: diag.SeverityError, Location: w.files.Location(m.KeyPos),
		Resource: w.r.ID.ResourceID(), Path: append(diag.Path(nil), w.path...),
		Message: "field is at schema level " + strconv.Itoa(since) + ", and this Bundle is rendered at level " + strconv.Itoa(w.level),
	})
}
