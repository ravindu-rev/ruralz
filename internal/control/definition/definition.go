// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package definition applies the Environments and Clusters a source defines
// (docs/architecture/04-control-plane-and-gitops.md "Applying
// definitions"), such as the control/ directory of the Git source. A change
// that relaxes a gate waits for approval as a promotion of kind
// definitions, which the Rollout engine applies once it is approved; every
// other change applies at once, in the entry that audits it. Apply derives
// what to do from the definitions in force and the promotions that wait, so
// it may run at any time and a new leader continues.
package definition

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes of the findings this package adds to the loader's.
const (
	codeLimit     = "RZ-CFG-001"
	codeDuplicate = "RZ-CFG-008"
	codeMissing   = "RZ-CFG-009"
	codeCycle     = "RZ-CFG-022"
)

const (
	// maxDiagnosticsBytes bounds the findings a record keeps (target).
	maxDiagnosticsBytes = 256 << 10
	// maxRecordBytes bounds one definition, and the changes one promotion
	// holds, as JSON (target): the record of either fits one entry of the
	// Control Store with the audit entries beside it.
	maxRecordBytes = 256 << 10
	// maxBatchBytes bounds what one entry applies; a change to more
	// definitions applies in several.
	maxBatchBytes = 512 << 10
	// applyAttempts bounds how often Apply reads the state anew when a
	// record changed under it, as when an approver acts at the same time.
	applyAttempts = 3
)

// Store is what an Applier needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
}

// Options configure an Applier.
type Options struct {
	Store Store
	// Active reports whether a kind of source defines Environments and
	// Clusters at present. The definitions of one that does not belong to
	// whichever source does; nil is every kind.
	Active func(fleet.SourceKind) bool
	// Clock times what Apply records; nil is clock.Real().
	Clock clock.Clock
	// Logger receives what Apply did; nil discards.
	Logger *slog.Logger
}

// Applier applies definitions. It writes only on the leader.
type Applier struct {
	o   Options
	log *slog.Logger
}

// New returns an Applier.
func New(o Options) *Applier {
	if o.Active == nil {
		o.Active = func(fleet.SourceKind) bool { return true }
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Applier{o: o, log: o.Logger.With(slog.String(catalog.KeyComponent, "definitions"))}
}

// Change is all that a source defines, at one of its changes.
type Change struct {
	Set Set
	// Findings are what the source's reader found: with an error among
	// them, the change applies nothing.
	Findings diag.List
	// Source is the change; its authors are those of every change since the
	// one in force, fleet.Definitions.InForce.
	Source fleet.Source
	// Actor names the source in audit entries.
	Actor audit.Actor
}

// Apply brings the definitions in force to what c defines, and returns how
// they stand then. What relaxes a gate is queued for approval, in place of
// what an earlier change of the source still has waiting. A change with
// findings applies nothing and leaves what waits as it is. When the Control
// Store takes no write, Apply fails and is to be called again.
func (a *Applier) Apply(ctx context.Context, c Change) (fleet.Definitions, error) {
	var err error
	for range applyAttempts {
		var d fleet.Definitions
		if d, err = a.apply(ctx, c); !errors.Is(err, controlstore.ErrRejected) {
			return d, err
		}
	}
	return fleet.Definitions{}, err
}

// inForce is what the Control Store holds of definitions.
type inForce struct {
	// all is every definition, and own those of the source that applies,
	// with the modify index of each record and the kind of source of the
	// others.
	all, own Set
	index    map[resource]uint64
	others   map[resource]fleet.SourceKind
	// unbuilt are, per Environment, the authors of its record when no
	// Revision was recorded since: a change to it keeps them.
	unbuilt map[string][]fleet.Author
	record  fleet.Definitions
	// recordIndex is the record's modify index.
	recordIndex uint64
	// waiting are the source's promotions that wait for approval, with
	// their modify indexes, and last is the newest promotion's ID.
	waiting []waiting
	last    string
}

type resource struct {
	kind v1alpha1.Kind
	name string
}

type waiting struct {
	fleet.Promotion
	index uint64
}

// read returns what is in force, as a source of kind sees it.
func (a *Applier) read(kind fleet.SourceKind) (*inForce, error) {
	s := &inForce{all: newSet(), own: newSet(), index: map[resource]uint64{}, others: map[resource]fleet.SourceKind{}, unbuilt: map[string][]fleet.Author{}}
	var failed error
	err := a.o.Store.View(func(v controlstore.View) {
		failed = s.load(v, func(k fleet.SourceKind) bool { return k == kind || !a.o.Active(k) }, kind)
	})
	if err == nil {
		err = failed
	}
	if err != nil {
		return nil, fmt.Errorf("definition: %w", err)
	}
	return s, nil
}

// load fills s from the committed state.
func (s *inForce) load(v controlstore.View, own func(fleet.SourceKind) bool, kind fleet.SourceKind) error {
	if err := each(v, fleet.BucketEnvironments, "", func(e fleet.Environment, index uint64) {
		s.all.Environments[e.Name] = e.Spec
		id := resource{v1alpha1.KindEnvironment, e.Name}
		if s.index[id] = index; own(e.Source.Kind) {
			s.own.Environments[e.Name] = e.Spec
		} else {
			s.others[id] = e.Source.Kind
		}
		if len(e.Authors) > 0 {
			s.unbuilt[e.Name] = e.Authors
		}
	}); err != nil {
		return err
	}
	for name := range s.unbuilt {
		since := s.index[resource{v1alpha1.KindEnvironment, name}]
		if err := each(v, fleet.BucketBuilds, fleet.Under(name), func(b fleet.Build, index uint64) {
			if index > since && b.Succeeded() {
				delete(s.unbuilt, name)
			}
		}); err != nil {
			return err
		}
	}
	if err := each(v, fleet.BucketClusters, "", func(c fleet.Cluster, index uint64) {
		s.all.Clusters[c.Name] = c.Spec
		id := resource{v1alpha1.KindCluster, c.Name}
		if s.index[id] = index; own(c.Source.Kind) {
			s.own.Clusters[c.Name] = c.Spec
		} else {
			s.others[id] = c.Source.Kind
		}
	}); err != nil {
		return err
	}
	if err := each(v, fleet.BucketPromotions, "", func(p fleet.Promotion, index uint64) {
		s.last = p.ID
		if p.Kind == fleet.PromotionDefinitions && p.State == fleet.PromotionAwaitingApproval && own(p.Source.Kind) {
			s.waiting = append(s.waiting, waiting{p, index})
		}
	}); err != nil {
		return err
	}
	var err error
	s.record, s.recordIndex, err = fleet.DefinitionsOf(v, kind)
	return err
}

// each decodes the records of a bucket whose keys start with prefix, in key
// order.
func each[T any](v controlstore.View, bucket, prefix string, fn func(rec T, index uint64)) error {
	var failed error
	v.Records(bucket, prefix, func(r controlstore.Record) bool {
		var rec T
		if err := json.Unmarshal(r.Value, &rec); err != nil {
			failed = fmt.Errorf("record %s/%s: %w", bucket, r.Key, err)
			return false
		}
		fn(rec, r.ModifyIndex)
		return true
	})
	return failed
}

// apply is one attempt of Apply.
func (a *Applier) apply(ctx context.Context, c Change) (fleet.Definitions, error) {
	s, err := a.read(c.Source.Kind)
	if err != nil {
		return fleet.Definitions{}, err
	}
	c.Source = c.Source.Bounded()
	now := a.o.Clock.Now().UTC()
	next := fleet.Definitions{Source: c.Source, At: now, InForce: s.record.InForce}
	again := s.recordIndex != 0 && s.record.Source.Name == c.Source.Name && s.record.Source.Ref == c.Source.Ref
	if again {
		next.Source, next.At = s.record.Source, s.record.At
	}
	b := &batch{a: a, c: c, now: now}
	findings, apply, held, err := s.plan(c)
	if err != nil {
		return fleet.Definitions{}, err
	}
	if findings.HasErrors() {
		next.Code = findings.FirstErrorCode()
		if next.Diagnostics, err = findings.Compact(maxDiagnosticsBytes); err != nil {
			return fleet.Definitions{}, fmt.Errorf("definition: %w", err)
		}
		if again {
			next.Held, next.Promotion = s.record.Held, s.record.Promotion
		}
		if !again || s.record.Code != next.Code {
			b.audit(audit.ActionDefinitionChanged, audit.ResultFailure, "Definitions at "+c.Source.Describe()+": "+next.Code)
		}
		return next, b.finish(ctx, s, next)
	}
	if err := b.definitions(ctx, s, apply); err != nil {
		return fleet.Definitions{}, err
	}
	if next.Diagnostics, err = findings.Compact(maxDiagnosticsBytes); err != nil {
		return fleet.Definitions{}, fmt.Errorf("definition: %w", err)
	}
	if err := b.promotion(ctx, s, &next, held, again); err != nil {
		return fleet.Definitions{}, err
	}
	return next, b.finish(ctx, s, next)
}

// plan returns the changes c makes to the definitions in force, those that
// apply now and those that wait for approval, or the findings that keep all
// of them from applying.
func (s *inForce) plan(c Change) (findings diag.List, apply, held []fleet.DefinitionChange, err error) {
	findings = append(diag.List(nil), c.Findings...)
	if findings.HasErrors() {
		return findings, nil, nil, nil
	}
	findings = append(findings, s.conflicts(c.Set)...)
	if findings.HasErrors() {
		return findings, nil, nil, nil
	}
	all, err := changes(s.own, c.Set, s.all)
	if err != nil {
		return nil, nil, nil, err
	}
	for i, d := range all {
		if d.Environment != nil {
			all[i].Authors = s.unbuilt[d.Name]
		}
	}
	apply, held = split(s.all, all)
	for _, d := range all {
		size, err := sizeOf(d)
		if err != nil {
			return nil, nil, nil, err
		}
		if size > maxRecordBytes {
			findings = append(findings, finding(codeLimit, d.Kind, d.Name, "the definition holds more than "+limitText+" of JSON"))
		}
	}
	size, err := sizeOf(held)
	if err != nil {
		return nil, nil, nil, err
	}
	if size > maxRecordBytes && !findings.HasErrors() {
		findings = append(findings, diag.Diagnostic{
			Code: codeLimit, Severity: diag.SeverityError,
			Message: "the " + strconv.Itoa(len(held)) + " changes that wait for approval hold more than " + limitText + " of JSON: make them in several commits",
		})
	}
	return findings, apply, held, nil
}

// limitText is maxRecordBytes in messages.
const limitText = "256 KiB"

// sizeOf returns the size of v as JSON.
func sizeOf(v any) (int, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return 0, fmt.Errorf("definition: %w", err)
	}
	return len(b), nil
}

// conflicts returns the findings about definitions of another source: a
// name it defines too, RZ-CFG-008, and a reference of its that set breaks.
func (s *inForce) conflicts(set Set) diag.List {
	var out diag.List
	whole := set.clone()
	for id, kind := range s.others {
		switch id.kind {
		case v1alpha1.KindEnvironment:
			if _, ok := set.Environments[id.name]; ok {
				out = append(out, finding(codeDuplicate, id.kind, id.name, "Environment "+strconv.Quote(id.name)+" is defined by the "+string(kind)+" source too"))
			}
			whole.Environments[id.name] = s.all.Environments[id.name]
		default:
			if _, ok := set.Clusters[id.name]; ok {
				out = append(out, finding(codeDuplicate, id.kind, id.name, "Cluster "+strconv.Quote(id.name)+" is defined by the "+string(kind)+" source too"))
			}
			whole.Clusters[id.name] = s.all.Clusters[id.name]
		}
	}
	if len(out) == 0 && len(s.others) > 0 {
		for _, b := range whole.broken() {
			if b.cycle {
				out = append(out, finding(codeCycle, b.kind, b.name, "promotion.from of Environment "+strconv.Quote(b.name)+" is on a cycle with Environments of another source"))
			} else {
				out = append(out, finding(codeMissing, b.kind, b.name, string(b.kind)+" "+strconv.Quote(b.name)+" of another source names Environment "+strconv.Quote(b.to)+", which this one no longer defines"))
			}
		}
	}
	out.Sort()
	return out
}

// finding is an error about a definition as a whole.
func finding(code string, kind v1alpha1.Kind, name, message string) diag.Diagnostic {
	return diag.Diagnostic{Code: code, Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: string(kind), Name: name}, Message: message}
}

// batch gathers what an Apply writes and commits it in entries of a bounded
// size.
type batch struct {
	a       *Applier
	c       Change
	now     time.Time
	ops     []controlstore.Op
	entries []audit.Entry
	bytes   int
}

// entryBytes is about what an audit entry or an op holds beside its target
// or its value.
const entryBytes = 512

// audit adds an audit entry of the source to the entry under way.
func (b *batch) audit(action, result, target string) {
	b.entries = append(b.entries, audit.Entry{Time: b.now, Actor: b.c.Actor, Action: action, Target: target, Result: result})
	b.bytes += len(target) + entryBytes
}

// add adds an op that writes size bytes, committing what the batch holds
// first when both together pass an entry's bound.
func (b *batch) add(ctx context.Context, op controlstore.Op, size int) error {
	if len(b.ops) > 0 && b.bytes+size > maxBatchBytes {
		if err := b.commit(ctx); err != nil {
			return err
		}
	}
	b.ops = append(b.ops, op)
	b.bytes += size + entryBytes
	return nil
}

// definitions writes the changes that apply now, each under the
// precondition that its record is as s read it, so nothing is lost to an
// approval at the same time.
func (b *batch) definitions(ctx context.Context, s *inForce, changes []fleet.DefinitionChange) error {
	ops, err := fleet.DefinitionOps(changes, b.c.Source, b.now)
	if err != nil {
		return fmt.Errorf("definition: %w", err)
	}
	for i, op := range ops {
		cond := fleet.Unchanged(s.index[resource{changes[i].Kind, changes[i].Name}])
		size, verb := 0, ""
		switch o := op.(type) {
		case controlstore.Put:
			o.Cond = cond
			op, size = o, len(o.Value)
		case controlstore.Delete:
			o.Cond = cond
			op, verb = o, " deleted"
		}
		if err := b.add(ctx, op, size); err != nil {
			return err
		}
		b.audit(audit.ActionDefinitionChanged, audit.ResultSuccess, string(changes[i].Kind)+" "+changes[i].Name+verb+" at "+b.c.Source.Describe())
	}
	return nil
}

// promotion queues the changes held for approval, in place of what the
// source had waiting, and says so in next. The same changes of the same
// change of the source are queued once, so a rejected one is not queued
// again before the source changes.
func (b *batch) promotion(ctx context.Context, s *inForce, next *fleet.Definitions, held []fleet.DefinitionChange, again bool) error {
	if len(held) == 0 {
		next.InForce = b.c.Source.Ref
	} else {
		// Who changed an Environment before is no part of what is held: a
		// build in the meantime does not queue a rejected change again.
		changes := slices.Clone(held)
		for i := range changes {
			changes[i].Authors = nil
		}
		encoded, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("definition: %w", err)
		}
		next.Held = controlstore.Sum(encoded)
	}
	reason := "replaced at " + b.c.Source.Describe()
	if len(held) > 0 && again && s.record.Held == next.Held {
		next.Promotion = s.record.Promotion
	} else if len(held) > 0 {
		last, _ := ulid.Parse(s.last) // the zero ULID, which every other follows, without a promotion.
		id, err := ulid.After(last, b.now, rand.Reader)
		if err != nil {
			return fmt.Errorf("definition: %w", err)
		}
		p := fleet.Promotion{
			ID: id.String(), Kind: fleet.PromotionDefinitions, Source: b.c.Source, Changes: held,
			State: fleet.PromotionAwaitingApproval, Needs: b.c.Source.ApprovalsNeeded(), At: b.now, UpdatedAt: b.now,
		}
		op, err := fleet.Put(fleet.BucketPromotions, p.ID, p, controlstore.Cond{Absent: true})
		if err != nil {
			return err
		}
		if err := b.add(ctx, op, len(op.Value)); err != nil {
			return err
		}
		b.audit(audit.ActionRolloutChanged, audit.ResultSuccess, fmt.Sprintf("Promotion %s of %d definitions at %s waits for approval", p.ID, len(held), b.c.Source.Describe()))
		next.Promotion, reason = p.ID, "replaced by promotion "+p.ID
	}
	for _, w := range s.waiting {
		if w.ID == next.Promotion {
			continue
		}
		p := w.Promotion
		p.State, p.Reason, p.UpdatedAt = fleet.PromotionReplaced, reason, b.now
		op, err := fleet.Put(fleet.BucketPromotions, p.ID, p, fleet.Unchanged(w.index))
		if err != nil {
			return err
		}
		if err := b.add(ctx, op, len(op.Value)); err != nil {
			return err
		}
		b.audit(audit.ActionRolloutChanged, audit.ResultSuccess, "Promotion "+p.ID+" of definitions at "+p.Source.Describe()+" "+reason)
	}
	return nil
}

// finish commits what is left, with the record when it changed.
func (b *batch) finish(ctx context.Context, s *inForce, next fleet.Definitions) error {
	was, err := json.Marshal(s.record)
	if err != nil {
		return fmt.Errorf("definition: %w", err)
	}
	is, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("definition: %w", err)
	}
	if s.recordIndex != 0 && string(was) == string(is) && len(b.ops) == 0 {
		return nil
	}
	op, err := fleet.Put(fleet.BucketDefinitions, string(b.c.Source.Kind), next, fleet.Unchanged(s.recordIndex))
	if err != nil {
		return err
	}
	if err := b.add(ctx, op, len(op.Value)); err != nil {
		return err
	}
	return b.commit(ctx)
}

// commit commits what the batch gathered as one entry.
func (b *batch) commit(ctx context.Context) error {
	p := controlstore.Proposal{Ops: b.ops}
	if len(b.entries) > 0 {
		var entries [][]byte
		for _, e := range b.entries {
			encoded, err := e.Encode()
			if err != nil {
				return fmt.Errorf("definition: %w", err)
			}
			entries = append(entries, encoded)
		}
		p.Ops = append(p.Ops, controlstore.AppendAudit{Entries: entries})
	}
	if _, err := b.a.o.Store.Propose(ctx, p); err != nil {
		return fmt.Errorf("definition: apply the definitions at %s: %w", b.c.Source.Describe(), err)
	}
	for _, e := range b.entries {
		level := slog.LevelInfo
		if e.Result != audit.ResultSuccess {
			level = slog.LevelWarn
		}
		b.a.log.Log(ctx, level, "definitions changed", slog.String(catalog.KeyReference, e.Target))
	}
	b.ops, b.entries, b.bytes = nil, nil, 0
	return nil
}
