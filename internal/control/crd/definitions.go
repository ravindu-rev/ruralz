// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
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
	// handed is what the Definer accepted last, which is not handed over
	// twice, and told the last definitions the log named as kept; both are
	// act's.
	handed controlstore.Digest
	told   string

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
	// them, and findings all of them in order, or that of a set past its
	// limits: with any, the set changes nothing.
	errs     map[diag.ResourceID]diag.List
	findings diag.List
	// refused are the errors for which the Definer applied nothing of a set
	// without findings.
	refused diag.List
	// held names the source of each definition another source holds, inForce
	// the objects that are in force as they are, and promoted the state of
	// each change that waits for approval, or got none.
	held     map[diag.ResourceID]fleet.SourceKind
	inForce  map[diag.ResourceID]bool
	promoted map[diag.ResourceID]fleet.PromotionState
	// changes are what the set changes, by kind, then name, and kept the
	// definitions the set dropped that another source still names.
	changes []fleet.DefinitionChange
	kept    []string
}

// act hands the set to the Definer, what it changes or the errors that
// keep all of it from applying: once for as long as both stay as they are,
// and again while the Definer refuses the set, whose reason may be gone. A
// set that changes nothing is handed over as well, as something may wait
// for approval that nobody wants any longer.
func (d *definitions) act(ctx context.Context, t taken) error {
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
	// What another source has waiting is the Definer's business too, once
	// that source no longer runs.
	b, err := json.Marshal([]any{t.source.Ref, st.changes, st.findings, d.w.o.Active(fleet.SourceGit)})
	if err != nil {
		return fmt.Errorf("definitions: %w", err)
	}
	hand := controlstore.Sum(b)
	if hand == d.handed && len(st.refused) == 0 {
		return nil
	}
	if err := d.w.o.Definer.Define(ctx, t.source, st.changes, st.findings); err != nil {
		return fmt.Errorf("define: %w", err)
	}
	d.handed = hand
	return nil
}

// judge derives the conditions of the objects of t from the definitions in
// force and the promotions that hold changes of the set.
func (d *definitions) judge(ctx context.Context, t taken) (judgment, error) {
	st, err := d.standing(ctx, t)
	if err != nil {
		return judgment{}, err
	}
	p := problems{by: st.errs}
	if t.over {
		p = problems{ended: st.findings}
	}
	first := append(slices.Clip(st.findings), st.refused...)
	return judgment{of: func(e *entry) []fleet.Condition {
		if kind, ok := st.held[e.id]; ok {
			text := "Another source, of kind " + string(kind) + ", defines this " + e.id.Kind
			return []fleet.Condition{failing(typeAccepted, fleet.ReasonInvalidSpec, text), unchecked(typeResolvedRefs, notAcceptedText), failing(typeProgrammed, fleet.ReasonRolloutPending, text)}
		}
		accepted, resolved := p.checks(e.id, func(l diag.List) string { return wording(l, false) })
		return []fleet.Condition{accepted, resolved, st.programmed(e.id, first)}
	}}, nil
}

// programmed returns Programmed of an object: whether its definition is in
// force, and else what it waits for. errs are the errors that hold the
// whole set back.
func (st *standing) programmed(id diag.ResourceID, errs diag.List) fleet.Condition {
	text := "The change is not applied yet"
	switch {
	case st.inForce[id]:
		return holding(typeProgrammed, definedText)
	case len(errs) > 0:
		text = "The definitions stay as they are, the objects have errors: " + wording(errs, true)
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
	var record fleet.Definitions
	if err := viewErr(d.w.o.Store, func(v controlstore.View) (err error) {
		if now, err = definitionsOf(v); err != nil {
			return err
		}
		if promotions, err = promotionsOf(v, t); err != nil {
			return err
		}
		record, _, err = fleet.DefinitionsOf(v, fleet.SourceCRD)
		return err
	}); err != nil {
		return nil, err
	}
	st.compare(t.snapshot, read, now, d.w.o.Active)
	if t.over {
		// What the set holds is no more than what arrived first.
		st.changes, st.kept, st.findings = nil, nil, diag.List{{
			Code: loader.CodeLimit, Severity: diag.SeverityError,
			Message: fmt.Sprintf("there are more than %d Environment and Cluster objects, or more than %d MiB of them", d.w.max.objects, d.w.max.bytes>>20),
		}}
	}
	st.mark(promotions)
	if len(st.findings) == 0 && record.Code != "" && record.Source.Ref == t.source.Ref {
		st.refuse(t.snapshot, record)
	}
	return st, nil
}

// refuse takes in the errors for which the Definer applied nothing of the
// set, such as a definition larger than one record holds.
func (st *standing) refuse(sn *snapshot, record fleet.Definitions) {
	var list diag.List
	if err := json.Unmarshal(record.Diagnostics, &list); err != nil || !list.HasErrors() {
		list = diag.List{{Code: record.Code, Severity: diag.SeverityError, Message: "the definitions were refused"}}
	}
	for _, d := range list {
		if d.Severity == diag.SeverityWarning {
			continue
		}
		st.refused = append(st.refused, d)
		if d.Resource != nil && sn.byID[*d.Resource] != nil {
			st.errs[*d.Resource] = append(st.errs[*d.Resource], d)
		}
	}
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
			DefinitionChange: fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: e.Name, Environment: &e.Spec, OverlayAt: e.OverlayAt},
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
// and what is wrong with them beside those. What a source that no longer
// runs defined is the objects' once they define it, and stays as it is
// before.
func (st *standing) compare(sn *snapshot, read *readObjects, now []definition, active func(fleet.SourceKind) bool) {
	inForce := make(map[diag.ResourceID]definition, len(now))
	from := map[string]string{} // each Environment, with the one it promotes from
	named := map[string]bool{}  // the Environments other sources name
	for _, d := range now {
		inForce[d.id] = d
		if d.source == fleet.SourceCRD || sn.byID[d.id] != nil && !active(d.source) {
			continue
		}
		name, _ := names(d.DefinitionChange)
		named[name] = true
		if d.Environment != nil {
			from[d.Name] = name
		}
	}
	for _, e := range sn.entries {
		if d, ok := inForce[e.id]; ok && d.source != fleet.SourceCRD && active(d.source) {
			st.held[e.id] = d.source
			delete(st.errs, e.id)
		} else if e.id.Kind == string(v1alpha1.KindEnvironment) {
			from[e.id.Name], _ = names(read.changes[e.id])
		}
	}
	cycles := loader.PromotionCycles(from)
	for _, e := range sn.entries {
		c, ok := read.changes[e.id]
		if _, held := st.held[e.id]; held {
			continue
		}
		if ok {
			st.references(e.id, c, from, cycles)
		}
		st.findings = append(st.findings, st.errs[e.id]...)
		if d, defined := inForce[e.id]; ok && defined && d.source == fleet.SourceCRD && same(c, d.DefinitionChange) {
			st.inForce[e.id] = true
		} else if ok {
			st.changes = append(st.changes, c)
		}
	}
	if len(st.findings) > 0 {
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
func (st *standing) references(id diag.ResourceID, c fleet.DefinitionChange, from map[string]string, cycles map[string]diag.Diagnostic) {
	name, path := names(c)
	if name == "" {
		return
	}
	d, cycle := cycles[id.Name]
	if _, ok := from[name]; !ok {
		d = diag.Diagnostic{Code: loader.CodeMissing, Severity: diag.SeverityError, Resource: &id, Path: path, Message: "Environment " + strconv.Quote(name) + " not found"}
		if near, ok := diag.Nearest(name, slices.Sorted(maps.Keys(from))); ok {
			d.Hint = "did you mean " + strconv.Quote(near) + "?"
		}
	} else if c.Environment == nil || !cycle {
		return
	}
	st.errs[id] = append(st.errs[id], d)
}

// mark notes the state of each change that a promotion holds.
func (st *standing) mark(promotions []fleet.Promotion) {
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
	for _, c := range st.changes {
		id := diag.ResourceID{Kind: string(c.Kind), Name: c.Name}
		if h, ok := by[id]; ok && same(c, h.change) {
			st.promoted[id] = h.state
		}
	}
}

// same reports whether two changes define the same. What else they say, as
// the gates each relaxes, follows from the definitions in force.
func same(a, b fleet.DefinitionChange) bool {
	x, errX := json.Marshal([]any{a.Kind, a.Name, a.Environment, a.Cluster, a.OverlayAt})
	y, errY := json.Marshal([]any{b.Kind, b.Name, b.Environment, b.Cluster, b.OverlayAt})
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
// file is; its errors name the object and the field, as no file holds it.
// The error is ctx's.
func definitionOf(ctx context.Context, views *schemaview.Set, e *entry) (fleet.DefinitionChange, diag.List, error) {
	c := fleet.DefinitionChange{Kind: v1alpha1.Kind(e.id.Kind), Name: e.id.Name}
	files := &tree.FileTable{}
	path := e.id.Kind + "/" + e.id.Name
	docs, errs, err := profile.Parse(ctx, e.text, files.Add(tree.File{Path: path, Role: tree.RoleEnvironments}), path, profile.FormatJSON, profile.Options{})
	if err != nil {
		return c, nil, err
	}
	if !errs.HasErrors() && len(docs) == 1 {
		res := &tree.Resource{ID: tree.ID{Kind: c.Kind, Name: c.Name}, APIVersion: convert.HubAPIVersion, Root: docs[0].Root, Start: docs[0].Start}
		found, _ := views.ValidateWith(res, files, schemaview.Options{})
		errs = append(errs, found...)
	}
	errs = slices.DeleteFunc(errs, func(d diag.Diagnostic) bool { return d.Severity == diag.SeverityWarning })
	if len(errs) > 0 {
		for i := range errs {
			errs[i].Location, errs[i].Resource = diag.Location{}, &e.id
		}
		return c, errs, nil
	}
	var doc struct {
		Spec json.RawMessage `json:"spec"`
	}
	err = json.Unmarshal(e.text, &doc)
	if err == nil && c.Kind == v1alpha1.KindEnvironment {
		c.Environment = &v1alpha1.EnvironmentSpec{}
		var named struct {
			Overlay *string `json:"overlay"`
		}
		if doc.Spec != nil {
			err = errors.Join(json.Unmarshal(doc.Spec, c.Environment), json.Unmarshal(doc.Spec, &named))
		}
		if named.Overlay != nil && *named.Overlay == "" {
			// An empty name is one the Bundle has no overlay of, which the
			// spec does not tell from no name.
			c.OverlayAt = &fleet.Position{}
		}
	} else if err == nil {
		c.Cluster = &v1alpha1.ClusterSpec{}
		err = json.Unmarshal(doc.Spec, c.Cluster)
	}
	if err != nil {
		// The schema and the Go type disagree on a value.
		return c, diag.List{{Code: loader.CodeEnvelope, Severity: diag.SeverityError, Resource: &e.id, Message: err.Error()}}, nil //nolint:nilerr // the finding carries the error.
	}
	return c, nil, nil
}
