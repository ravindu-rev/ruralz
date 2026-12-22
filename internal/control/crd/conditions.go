// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The condition types (docs/architecture/02-configuration-model.md "Status
// conditions in the CRD path"), whose rules package fleet holds for every
// source.
const (
	typeAccepted     = fleet.ConditionAccepted
	typeResolvedRefs = fleet.ConditionResolvedRefs
	typeProgrammed   = fleet.ConditionProgrammed
)

// conditionTypes returns the conditions an object has, in the order they
// are written.
func conditionTypes() []string { return []string{typeAccepted, typeResolvedRefs, typeProgrammed} }

// holding is the condition typ of an object it holds for, its own reason.
func holding(typ, message string) fleet.Condition {
	return fleet.Condition{Type: typ, Status: fleet.ConditionTrue, Reason: typ, Message: message}
}

// failing is the condition typ of an object it does not hold for.
func failing(typ, reason, message string) fleet.Condition {
	return fleet.Condition{Type: typ, Status: fleet.ConditionFalse, Reason: reason, Message: message}
}

// unchecked is the condition typ of an object nobody can tell it of.
func unchecked(typ, message string) fleet.Condition {
	return fleet.Condition{Type: typ, Status: fleet.ConditionUnknown, Reason: fleet.ReasonNotChecked, Message: message}
}

// judgment is what the committed state says of a taken set's objects.
type judgment struct {
	// of returns the conditions an object is to have; a type it leaves out
	// stays as it is. It is nil while there is nothing to say.
	of func(e *entry) []fleet.Condition
	// nacks reports a Rollout that runs: a Node may refuse its Revision,
	// which no commit tells of.
	nacks bool
}

// conditions returns the conditions to write to an object that is to have
// found, nil when it has them. A condition of another type that Ruralz
// Control wrote before is among them, as a server-side apply takes away
// what it leaves out.
func (e *entry) conditions(found []fleet.Condition, now time.Time) []kube.Condition {
	var out []kube.Condition
	differs := false
	for _, typ := range conditionTypes() {
		has, ok := e.condition(typ)
		i := slices.IndexFunc(found, func(c fleet.Condition) bool { return c.Type == typ })
		if i < 0 {
			if ok {
				out = append(out, has)
			}
			continue
		}
		want := kube.Condition{
			Type: typ, Status: kube.ConditionStatus(found[i].Status), Reason: found[i].Reason, Message: clip(found[i].Message, MaxMessage),
			Generation: e.obj.Generation, Since: now.UTC().Truncate(time.Second),
		}
		if ok && has.Status == want.Status {
			want.Since = has.Since
		}
		differs = differs || !ok || has != want
		out = append(out, want)
	}
	if !differs {
		return nil
	}
	return out
}

// problems are the errors of a Bundle that did not validate.
type problems struct {
	// by holds the errors of each object, and first the first error of all.
	by    map[diag.ResourceID]diag.List
	first diag.List
	// ended is the error that may have ended the checks before every object
	// was looked at, empty for none.
	ended diag.List
}

// problemsOf sorts the errors of a failed build of sn by object: the
// resource an error names, else the object of the file it is in.
func problemsOf(sn *snapshot, build fleet.Build) problems {
	var list diag.List
	if err := json.Unmarshal(build.Diagnostics, &list); err != nil || !list.HasErrors() {
		list = diag.List{{Code: build.Code, Severity: diag.SeverityError, Message: "the build failed"}}
	}
	files := map[string][]diag.ResourceID{}
	for _, e := range sn.entries {
		files[e.path()] = append(files[e.path()], e.id)
	}
	p := problems{by: map[diag.ResourceID]diag.List{}}
	for _, d := range list {
		if d.Severity == diag.SeverityWarning {
			continue
		}
		p.first = append(p.first, d)
		about := files[d.File]
		if d.Resource != nil {
			about = nil
			if sn.byID[*d.Resource] != nil {
				about = []diag.ResourceID{*d.Resource}
			}
		}
		for _, id := range about {
			p.by[id] = append(p.by[id], d)
		}
		// A limit and an Environment that cannot be used end a run; a
		// Gateway too many or too few does not.
		environment := d.Resource != nil && d.Resource.Kind == string(v1alpha1.KindEnvironment)
		if d.Code == loader.CodeLimit || environment || len(about) == 0 && d.Code != loader.CodeGateway {
			p.ended = append(p.ended, d)
		}
	}
	if sn.over && len(p.ended) == 0 {
		p.ended = p.first
	}
	return p
}

// checks returns Accepted and ResolvedRefs of an object in a Bundle with
// these errors, each error worded as text does.
func (p *problems) checks(id diag.ResourceID, text func(diag.List) string) (accepted, resolved fleet.Condition) {
	refusal, refused := fleet.SpecReason(typeAccepted, p.by[id])
	missing, lacking := fleet.SpecReason(typeResolvedRefs, p.by[id])
	switch {
	case refusal != "":
		accepted = failing(typeAccepted, refusal, text(refused))
	case len(p.ended) > 0:
		accepted = unchecked(typeAccepted, text(p.ended))
	default:
		accepted = holding(typeAccepted, acceptedText)
	}
	switch {
	case missing != "":
		resolved = failing(typeResolvedRefs, missing, text(lacking))
	case accepted.Status == fleet.ConditionFalse:
		resolved = unchecked(typeResolvedRefs, notAcceptedText)
	case len(p.ended) > 0:
		resolved = unchecked(typeResolvedRefs, text(p.ended))
	default:
		resolved = holding(typeResolvedRefs, resolvedText)
	}
	return accepted, resolved
}

// The messages that name nothing.
const (
	acceptedText    = "Schema and semantic checks pass"
	resolvedText    = "Every reference resolves"
	programmedText  = "In force in every Cluster"
	definedText     = "In force"
	notAcceptedText = "Not known while the object is not accepted"
)

// wording returns the first of a list of errors and how many follow. named
// names the resource it is about.
func wording(l diag.List, named bool) string {
	d := l[0]
	var b strings.Builder
	if named && d.Resource != nil {
		b.WriteString(d.Resource.Kind + "/" + d.Resource.Name + ": ")
	}
	b.WriteString(d.Code)
	if len(d.Path) > 0 {
		b.WriteString(" at " + d.Path.String())
	}
	b.WriteString(": " + d.Message)
	if d.Hint != "" {
		b.WriteString(" (" + d.Hint + ")")
	}
	if n := len(l) - 1; n > 0 {
		_, _ = fmt.Fprintf(&b, ", and %d more", n)
	}
	return b.String()
}

// target is what is committed of a taken set in one Environment.
type target struct {
	name string
	// defined is false for an Environment nobody defined yet, and from is
	// the Environment a change completes first.
	defined bool
	from    string
	// build is the newest build when it is one of the set, nil before.
	build     *fleet.Build
	problems  problems
	promotion *fleet.Promotion
	clusters  []clusterRollouts
}

// clusterRollouts are the Rollouts of a Cluster that say where the objects
// of a set are.
type clusterRollouts struct {
	name string
	// complete is the last complete one, and current the newest one of the
	// Revision the set was built to; nil for none.
	complete, current *fleet.Rollout
	// source is the change complete delivered when it is one of the
	// namespace, and set its number among the sets this leader took, zero
	// for an earlier one.
	source *fleet.Source
	set    int
	// refusal is the code with which a connected Node refuses the current
	// Revision while its Rollout runs, empty for none.
	refusal string
}

// judge derives the conditions of the objects of t: from the builds of the
// set, one per bound Environment, and from the promotions and Rollouts of
// their Revisions.
func (b *namespaceBuild) judge(_ context.Context, t taken) (judgment, error) {
	targets := make([]target, len(b.environments))
	if err := viewErr(b.w.o.Store, func(v controlstore.View) error {
		for i, name := range b.environments {
			var err error
			if targets[i], err = b.target(v, name, t); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return judgment{}, err
	}
	var j judgment
	built := true
	for i := range targets {
		tg := &targets[i]
		built = built && (!tg.defined || tg.build != nil)
		j.nacks = b.nacks(tg) || j.nacks
	}
	if !built && !t.failed {
		// Soon there is a build of the set, or a failure to get one.
		return j, nil
	}
	j.of = func(e *entry) []fleet.Condition {
		var accepted, resolved, programmed fleet.Condition
		for i := range targets {
			tg := &targets[i]
			a, r := tg.checks(e.id)
			accepted, resolved = fleet.Worse(accepted, a), fleet.Worse(resolved, r)
			programmed = fleet.Worse(programmed, tg.programmed(e))
		}
		if !built {
			return []fleet.Condition{programmed}
		}
		return []fleet.Condition{accepted, resolved, programmed}
	}
	return j, nil
}

// target reads what is committed of t in an Environment.
func (b *namespaceBuild) target(v controlstore.View, name string, t taken) (target, error) {
	tg := target{name: name}
	env, _, ok, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
	if err != nil || !ok {
		return tg, err
	}
	tg.defined, tg.from = true, env.From()
	last, ok, err := newestBuild(v, name)
	if err != nil {
		return tg, err
	}
	if ok && b.of(last.Build, t) {
		tg.build = &last.Build
		if !last.Succeeded() {
			tg.problems = problemsOf(t.snapshot, last.Build)
		}
	}
	current := tg.build != nil && tg.build.Succeeded()
	clusters, err := fleet.ClustersOf(v, name)
	if err != nil {
		return tg, err
	}
	for _, c := range clusters {
		all, err := fleet.Rollouts(v, c.Name)
		if err != nil {
			return tg, err
		}
		cr := clusterRollouts{name: c.Name}
		if i := slices.IndexFunc(all, func(r fleet.Rollout) bool { return r.State == fleet.RolloutComplete }); i >= 0 {
			cr.complete = &all[i]
			if src := &all[i].Source; src.Kind == fleet.SourceCRD && src.Name == b.namespace {
				cr.source, cr.set = src, t.taken(src.Ref)
			}
		}
		if i := slices.IndexFunc(all, func(r fleet.Rollout) bool { return current && r.Digest == tg.build.Digest }); i >= 0 {
			cr.current = &all[i]
		}
		tg.clusters = append(tg.clusters, cr)
	}
	// Only a Cluster without a Rollout of the Revision asks what became of
	// its promotion.
	if current && slices.ContainsFunc(tg.clusters, func(c clusterRollouts) bool { return c.current == nil }) {
		all, err := fleet.Promotions(v, func(p fleet.Promotion) bool {
			return p.Kind == fleet.PromotionRevision && p.Environment == name && p.Digest == tg.build.Digest
		})
		if err != nil {
			return tg, err
		}
		if len(all) > 0 {
			tg.promotion = &all[len(all)-1]
		}
	}
	return tg, nil
}

// nacks notes the Clusters a Node of which refuses the current Revision,
// and reports whether a Rollout of it runs.
func (b *namespaceBuild) nacks(tg *target) bool {
	runs := false
	for i := range tg.clusters {
		c := &tg.clusters[i]
		if c.current == nil || c.current.State.Terminal() {
			continue
		}
		runs = true
		c.refusal = fleet.Refusal(b.w.o.Live, c.name, c.current.Digest)
	}
	return runs
}

// checks returns Accepted and ResolvedRefs of an object in the Environment.
func (tg *target) checks(id diag.ResourceID) (accepted, resolved fleet.Condition) {
	switch {
	case !tg.defined:
		text := "Environment " + tg.name + " is not defined"
		return unchecked(typeAccepted, text), unchecked(typeResolvedRefs, text)
	case tg.build == nil || tg.build.Succeeded():
		return holding(typeAccepted, acceptedText), holding(typeResolvedRefs, resolvedText)
	default:
		return tg.problems.checks(id, func(l diag.List) string { return "Environment " + tg.name + ": " + wording(l, false) })
	}
}

// programmed returns Programmed of an object in the Environment: it holds
// once every Cluster's last complete Rollout delivered a Revision with the
// object as it is, whatever became of later ones.
func (tg *target) programmed(e *entry) fleet.Condition {
	if !tg.defined {
		return failing(typeProgrammed, fleet.ReasonRolloutPending, "Environment "+tg.name+" is not defined")
	}
	if len(tg.clusters) == 0 {
		return failing(typeProgrammed, fleet.ReasonRolloutPending, "Environment "+tg.name+" has no Cluster")
	}
	found := holding(typeProgrammed, programmedText)
	for i := range tg.clusters {
		if c := &tg.clusters[i]; !c.holds(e) {
			found = fleet.Worse(found, tg.lacking(c))
		}
	}
	return found
}

// holds reports whether the Cluster serves the object as it is: its last
// complete Rollout delivered the current Revision, or one built from a set
// that held the object as it is. A set this leader took says so itself; for
// an earlier one the API server's times do, which are whole seconds.
func (c *clusterRollouts) holds(e *entry) bool {
	switch {
	case c.complete == nil:
		return false
	case c.current != nil && c.complete.Digest == c.current.Digest:
		return true
	case c.source == nil:
		return false
	case c.set > 0:
		return c.set > e.after
	default:
		return !c.source.Time.Before(e.changed())
	}
}

// lacking says why a Cluster does not serve an object.
func (tg *target) lacking(c *clusterRollouts) fleet.Condition {
	pending := func(text string) fleet.Condition { return failing(typeProgrammed, fleet.ReasonRolloutPending, text) }
	switch {
	case tg.build == nil:
		return pending("The Revision for Environment " + tg.name + " could not be built yet, Ruralz Control tries again")
	case !tg.build.Succeeded():
		return pending("Environment " + tg.name + " keeps its Revision, the objects have errors: " + wording(tg.problems.first, true))
	case c.current != nil:
		id := fleet.DisplayID(tg.build.Digest)
		if c.current.State == fleet.RolloutComplete {
			return failing(typeProgrammed, fleet.ReasonRolledBack, "Cluster "+c.name+" went from "+id+" to "+fleet.DisplayID(c.complete.Digest))
		}
		rollout := "The Rollout of " + id + " to Cluster " + c.name
		switch reason := c.current.ProgrammedReason(c.refusal); reason {
		case fleet.ReasonNodeNack:
			return failing(typeProgrammed, reason, "A Node of Cluster "+c.name+" refused "+id+": "+cmp.Or(c.refusal, c.current.Refused()))
		case fleet.ReasonRolloutFailed:
			return failing(typeProgrammed, reason, rollout+" failed")
		case fleet.ReasonRolledBack:
			return failing(typeProgrammed, reason, rollout+" was rolled back")
		case fleet.ReasonRolloutPaused:
			return failing(typeProgrammed, reason, rollout+" is paused")
		}
	case tg.promotion == nil && tg.from != "":
		return pending("The change waits until Environment " + tg.from + " completes it")
	case tg.promotion != nil:
		promotion := "The promotion to Environment " + tg.name
		switch tg.promotion.State {
		case fleet.PromotionAwaitingApproval:
			return pending(promotion + " awaits approval")
		case fleet.PromotionQueued:
			return pending(promotion + " waits for the one before it")
		case fleet.PromotionRejected:
			return pending(promotion + " was rejected")
		case fleet.PromotionReplaced:
			return pending(promotion + " gave way to a newer change")
		case fleet.PromotionStopped:
			return pending(promotion + " stopped before Cluster " + c.name)
		case fleet.PromotionRunning, fleet.PromotionComplete:
		}
	}
	return pending("The Rollouts to Environment " + tg.name + " are not complete")
}
