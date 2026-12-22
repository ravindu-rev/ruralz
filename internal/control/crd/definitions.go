// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// definitions applies the Environment and Cluster objects.
type definitions struct {
	w   *Watcher
	log *slog.Logger
	// handed is the last change the Definer accepted, which is not handed
	// over twice, and told the last definitions the log named as kept; both
	// are act's.
	handed, told string

	mu sync.Mutex
	// read is what the last set looked at says, and what is wrong with each
	// object of it by itself.
	read *readObjects
}

// readObjects is a set of Environment and Cluster objects as definitions.
type readObjects struct {
	of *snapshot
	// changes defines each object without an error, and errs holds the
	// errors of the others.
	changes map[diag.ResourceID]fleet.DefinitionChange
	errs    map[diag.ResourceID]diag.List
}

// standing is how a set of objects stands to the definitions in force.
type standing struct {
	// errs are the errors of each object, those of its references among
	// them, and first those of the first object with any.
	errs  map[diag.ResourceID]diag.List
	first diag.List
	// held names the source of each definition another source holds, inForce
	// the objects that are in force as they are, and promoted the state of
	// each change that waits for approval, or got none.
	held     map[diag.ResourceID]fleet.SourceKind
	inForce  map[diag.ResourceID]bool
	promoted map[diag.ResourceID]fleet.PromotionState
	// changes are what the set changes and no promotion holds, by kind, then
	// name, and kept the definitions the set dropped that another source
	// still names.
	changes []fleet.DefinitionChange
	kept    []string
}

// act hands the set's changes to the Definer, unless some object of it has
// an error.
func (d *definitions) act(ctx context.Context, t taken) error {
	if t.over {
		return nil
	}
	st, err := d.standing(ctx, t)
	if err != nil {
		return err
	}
	if kept := strings.Join(st.kept, ", "); kept != d.told {
		d.told = kept
		if kept != "" {
			d.log.WarnContext(ctx, "definitions kept without their kubernetes object, another source names them", slog.String(catalog.KeyResourceName, kept))
		}
	}
	if len(st.changes) == 0 {
		return nil
	}
	b, err := json.Marshal([]any{t.source.Ref, st.changes})
	if err != nil {
		return fmt.Errorf("definitions: %w", err)
	}
	if string(b) == d.handed {
		return nil
	}
	if err := d.w.o.Definer.Define(ctx, t.source, st.changes); err != nil {
		return fmt.Errorf("define: %w", err)
	}
	d.handed = string(b)
	return nil
}

// judge derives the conditions of the objects of t from the definitions in
// force and the promotions that hold changes of the set.
func (d *definitions) judge(ctx context.Context, t taken) (judgment, error) {
	st, err := d.standing(ctx, t)
	if err != nil {
		return judgment{}, err
	}
	p := problems{by: st.errs, first: st.first}
	if t.over {
		p = problems{ended: diag.List{{
			Code: loader.CodeLimit, Severity: diag.SeverityError,
			Message: fmt.Sprintf("there are more than %d Environment and Cluster objects, or more than %d MiB of them", d.w.max.objects, d.w.max.bytes>>20),
		}}}
		p.first = p.ended
	}
	return judgment{of: func(e *entry) []fleet.Condition {
		if kind, ok := st.held[e.id]; ok {
			text := "Another source, of kind " + string(kind) + ", defines this " + e.id.Kind
			return []fleet.Condition{failing(typeAccepted, fleet.ReasonInvalidSpec, text), unchecked(typeResolvedRefs, notAcceptedText), failing(typeProgrammed, fleet.ReasonRolloutPending, text)}
		}
		accepted, resolved := p.checks(e.id, func(l diag.List) string { return wording(l, false) })
		return []fleet.Condition{accepted, resolved, st.programmed(e.id, p.first)}
	}}, nil
}

// programmed returns Programmed of an object: whether its definition is in
// force, and else what it waits for. first are the errors that hold the
// whole set back.
func (st *standing) programmed(id diag.ResourceID, first diag.List) fleet.Condition {
	text := "The change is not applied yet"
	switch {
	case st.inForce[id]:
		return holding(typeProgrammed, definedText)
	case len(first) > 0:
		text = "The definitions stay as they are, the objects have errors: " + wording(first, true)
	case st.promoted[id] == fleet.PromotionAwaitingApproval:
		text = "The change relaxes a gate and awaits approval"
	case st.promoted[id] == fleet.PromotionRejected:
		text = "The change relaxes a gate and was rejected"
	}
	return failing(typeProgrammed, fleet.ReasonRolloutPending, text)
}

// standing compares t with what is committed.
func (d *definitions) standing(ctx context.Context, t taken) (*standing, error) {
	read, err := d.objects(ctx, t.snapshot)
	if err != nil {
		return nil, err
	}
	st := &standing{
		errs: maps.Clone(read.errs), held: map[diag.ResourceID]fleet.SourceKind{},
		inForce: map[diag.ResourceID]bool{}, promoted: map[diag.ResourceID]fleet.PromotionState{},
	}
	var now []definition
	var promotions []fleet.Promotion
	if err := viewErr(d.w.o.Store, func(v controlstore.View) (err error) {
		if now, err = definitionsOf(v); err != nil {
			return err
		}
		promotions, err = promotionsOf(v, t)
		return err
	}); err != nil {
		return nil, err
	}
	st.compare(t.snapshot, read, now)
	st.leaveOut(promotions)
	return st, nil
}

// definition is an Environment or Cluster in force.
type definition struct {
	fleet.DefinitionChange
	id     diag.ResourceID
	source fleet.SourceKind
}

// names returns the Environment a definition names, "" for none, and where.
func names(c fleet.DefinitionChange) (string, diag.Path) {
	switch {
	case c.Cluster != nil:
		return c.Cluster.Environment, diag.Path{diag.Field("spec"), diag.Field("environment")}
	case c.Environment != nil && c.Environment.Promotion != nil:
		return c.Environment.Promotion.From, diag.Path{diag.Field("spec"), diag.Field("promotion"), diag.Field("from")}
	default:
		return "", nil
	}
}

// definitionsOf returns every definition in force.
func definitionsOf(v controlstore.View) ([]definition, error) {
	environments, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
	if err != nil {
		return nil, err
	}
	clusters, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
	if err != nil {
		return nil, err
	}
	out := make([]definition, 0, len(environments)+len(clusters))
	for i := range environments {
		e := &environments[i]
		out = append(out, definition{
			DefinitionChange: fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: e.Name, Environment: &e.Spec},
			id:               diag.ResourceID{Kind: string(v1alpha1.KindEnvironment), Name: e.Name}, source: e.Source.Kind,
		})
	}
	for i := range clusters {
		c := &clusters[i]
		out = append(out, definition{
			DefinitionChange: fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: c.Name, Cluster: &c.Spec},
			id:               diag.ResourceID{Kind: string(v1alpha1.KindCluster), Name: c.Name}, source: c.Source.Kind,
		})
	}
	return out, nil
}

// promotionsOf returns the definitions promotions of t, those committed
// since it was taken, oldest first. One that completed holds nothing back.
func promotionsOf(v controlstore.View, t taken) ([]fleet.Promotion, error) {
	var out []fleet.Promotion
	var err error
	v.Records(fleet.BucketPromotions, "", func(r controlstore.Record) bool {
		if r.CreateIndex <= t.index {
			return true
		}
		var p fleet.Promotion
		if err = json.Unmarshal(r.Value, &p); err != nil {
			err = fmt.Errorf("promotion %s: %w", r.Key, err)
			return false
		}
		if p.Kind == fleet.PromotionDefinitions && p.Source.Kind == fleet.SourceCRD && p.Source.Ref == t.source.Ref && p.State != fleet.PromotionComplete {
			out = append(out, p)
		}
		return true
	})
	return out, err
}

// compare finds what the objects of sn change of the definitions in force,
// and what is wrong with them beside those.
func (st *standing) compare(sn *snapshot, read *readObjects, now []definition) {
	inForce := make(map[diag.ResourceID]definition, len(now))
	from := map[string]string{} // each Environment, with the one it promotes from
	named := map[string]bool{}  // the Environments other sources name
	for _, d := range now {
		inForce[d.id] = d
		if d.source == fleet.SourceCRD {
			continue
		}
		name, _ := names(d.DefinitionChange)
		named[name] = true
		if d.Environment != nil {
			from[d.Name] = name
		}
	}
	for _, e := range sn.entries {
		if d, ok := inForce[e.id]; ok && d.source != fleet.SourceCRD {
			st.held[e.id] = d.source
			delete(st.errs, e.id)
		} else if e.id.Kind == string(v1alpha1.KindEnvironment) {
			from[e.id.Name], _ = names(read.changes[e.id])
		}
	}
	circle := circles(from)
	for _, e := range sn.entries {
		c, ok := read.changes[e.id]
		if _, held := st.held[e.id]; held {
			continue
		}
		if ok {
			st.references(e.id, c, from, circle)
		}
		if errs := st.errs[e.id]; len(errs) > 0 && len(st.first) == 0 {
			st.first = errs
		}
		if d, defined := inForce[e.id]; ok && defined && same(c, d.DefinitionChange) {
			st.inForce[e.id] = true
		} else if ok {
			st.changes = append(st.changes, c)
		}
	}
	if len(st.first) > 0 {
		st.changes = nil
		return
	}
	for _, d := range now {
		if d.source != fleet.SourceCRD || sn.byID[d.id] != nil {
			continue
		}
		if d.Environment != nil && named[d.Name] {
			st.kept = append(st.kept, d.id.Kind+"/"+d.id.Name)
			continue
		}
		st.changes = append(st.changes, fleet.DefinitionChange{Kind: d.Kind, Name: d.Name})
	}
	slices.SortFunc(st.changes, func(a, b fleet.DefinitionChange) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
	})
}

// references adds the errors of the Environment a definition names: it has
// to be there (RZ-CFG-009), and a promotion path to end (RZ-CFG-022).
func (st *standing) references(id diag.ResourceID, c fleet.DefinitionChange, from map[string]string, circle map[string]bool) {
	name, path := names(c)
	if name == "" {
		return
	}
	d := diag.Diagnostic{Severity: diag.SeverityError, Resource: &id, Path: path}
	if _, ok := from[name]; !ok {
		d.Code, d.Message = loader.CodeMissing, "Environment "+strconv.Quote(name)+" not found"
		if near, ok := diag.Nearest(name, slices.Sorted(maps.Keys(from))); ok {
			d.Hint = "did you mean " + strconv.Quote(near) + "?"
		}
	} else if c.Environment != nil && circle[c.Name] {
		d.Code, d.Message = loader.CodeCycle, "promotion cycle: the promotion path of Environment "+strconv.Quote(c.Name)+" leads back to it"
		d.Hint = "promotion.from chains must end at an Environment without a promotion"
	} else {
		return
	}
	st.errs[id] = append(st.errs[id], d)
}

// circles returns the Environments whose promotion path leads back to
// them. from holds the Environment each one promotes from, "" for none.
func circles(from map[string]string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]string{} // each Environment walked, with where its walk began
	for start := range from {
		at := start
		for ; at != "" && seen[at] == ""; at = from[at] {
			seen[at] = start
		}
		// A walk that met itself went around: that part is the circle.
		if at != "" && seen[at] == start {
			for ; !out[at]; at = from[at] {
				out[at] = true
			}
		}
	}
	return out
}

// leaveOut takes the changes out that a promotion holds.
func (st *standing) leaveOut(promotions []fleet.Promotion) {
	type held struct {
		change fleet.DefinitionChange
		state  fleet.PromotionState
	}
	by := map[diag.ResourceID]held{}
	for _, p := range promotions {
		for _, c := range p.Changes {
			by[diag.ResourceID{Kind: string(c.Kind), Name: c.Name}] = held{c, p.State}
		}
	}
	st.changes = slices.DeleteFunc(st.changes, func(c fleet.DefinitionChange) bool {
		id := diag.ResourceID{Kind: string(c.Kind), Name: c.Name}
		h, ok := by[id]
		if !ok || !same(c, h.change) {
			return false
		}
		st.promoted[id] = h.state
		return true
	})
}

// same reports whether two changes define the same.
func same(a, b fleet.DefinitionChange) bool {
	a.Relaxes, b.Relaxes = nil, nil
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// objects reads the objects of sn as definitions, once per set.
func (d *definitions) objects(ctx context.Context, sn *snapshot) (*readObjects, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.read != nil && d.read.of == sn {
		return d.read, nil
	}
	views, err := d.w.views()
	if err != nil {
		return nil, err
	}
	out := &readObjects{of: sn, changes: map[diag.ResourceID]fleet.DefinitionChange{}, errs: map[diag.ResourceID]diag.List{}}
	for _, e := range sn.entries {
		c, errs, err := definitionOf(ctx, views, e)
		if err != nil {
			return nil, err
		}
		if len(errs) > 0 {
			out.errs[e.id] = errs
		} else {
			out.changes[e.id] = c
		}
	}
	d.read = out
	return out, nil
}

// definitionOf reads one object, checked against the schema as a control/
// file is. The error is ctx's.
func definitionOf(ctx context.Context, views *schemaview.Set, e *entry) (fleet.DefinitionChange, diag.List, error) {
	c := fleet.DefinitionChange{Kind: v1alpha1.Kind(e.id.Kind), Name: e.id.Name}
	files := &tree.FileTable{}
	path := e.id.Kind + "/" + e.id.Name
	docs, errs, err := profile.Parse(ctx, e.text, files.Add(tree.File{Path: path, Role: tree.RoleEnvironments}), path, profile.FormatJSON, profile.Options{})
	if err != nil {
		return c, nil, err
	}
	if !errs.HasErrors() && len(docs) == 1 {
		res := &tree.Resource{ID: tree.ID{Kind: c.Kind, Name: c.Name}, APIVersion: v1alpha1.APIVersion, Root: docs[0].Root, Start: docs[0].Start}
		found, _ := views.ValidateWith(res, files, schemaview.Options{})
		errs = append(errs, found...)
	}
	errs = slices.DeleteFunc(errs, func(d diag.Diagnostic) bool { return d.Severity == diag.SeverityWarning })
	if len(errs) > 0 {
		return c, errs, nil
	}
	var doc struct {
		Spec json.RawMessage `json:"spec"`
	}
	err = json.Unmarshal(e.text, &doc)
	if err == nil && c.Kind == v1alpha1.KindEnvironment {
		c.Environment = &v1alpha1.EnvironmentSpec{}
		if doc.Spec != nil {
			err = json.Unmarshal(doc.Spec, c.Environment)
		}
	} else if err == nil {
		c.Cluster = &v1alpha1.ClusterSpec{}
		err = json.Unmarshal(doc.Spec, c.Cluster)
	}
	if err != nil {
		// The schema and the Go type disagree on a value.
		return c, diag.List{{Code: loader.CodeEnvelope, Severity: diag.SeverityError, Message: err.Error()}}, nil
	}
	return c, nil, nil
}
