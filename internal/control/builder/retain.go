// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

const (
	// opsPerEntry bounds the deletions and signatures of one entry.
	opsPerEntry = 200
	// reconnectGrace is how long a Node may take to reconnect after a
	// replica or a regional relay was lost or a leader changed (target)
	// (docs/architecture/04-control-plane-and-gitops.md "Replica roles"):
	// until it passed, the Revisions that the Nodes of a Cluster report are not
	// all known, and no Revision of an Environment that they run is deleted.
	reconnectGrace = 5 * time.Minute
)

// Prune deletes what nothing needs any longer: the builds beyond the newest
// fleet.BuildsKept of an Environment, less what staleBuilds finds needed, and
// the unreferenced Revisions beyond the latest 50 of an Environment, by the
// Control Store's own rule, with their signatures. Referenced are the
// Revisions a Node reports, a rollback may name, an unfinished Rollout moves
// between, or a promotion delivers or may deliver.
func (b *Builder) Prune(ctx context.Context) error {
	free, err := hold(ctx, b.records)
	if err != nil {
		return err
	}
	defer free()
	var ops []controlstore.Op
	keep := map[controlstore.Digest]bool{}
	var runs map[served]bool
	if err := b.view(func(v controlstore.View) error {
		flying, err := inFlight(v, keep)
		if err != nil {
			return err
		}
		if ops, err = staleBuilds(v, flying, keep); err != nil {
			return err
		}
		if runs, err = environmentsOf(v); err != nil {
			return err
		}
		return delivered(v, keep)
	}); err != nil {
		return err
	}
	if err := b.apply(ctx, ops, ""); err != nil {
		return fmt.Errorf("builder: delete old builds: %w", err)
	}
	unheard := map[string]bool{}
	if live := b.o.Live; live != nil {
		for s := range runs {
			if b.o.Clock.Now().Before(live.Steady(s.cluster).Add(reconnectGrace)) {
				unheard[s.environment] = true
			}
		}
		for _, n := range live.Nodes("") {
			keep[n.ActiveDigest], keep[n.LKGDigest] = true, true
		}
	}
	n, err := b.o.Store.PruneRevisions(ctx, func(environment string, d controlstore.Digest) bool { return unheard[environment] || keep[d] })
	if err != nil {
		return fmt.Errorf("builder: delete old Revisions: %w", err)
	}
	if n > 0 {
		b.log.InfoContext(ctx, "old Revisions deleted", slog.Int(catalog.KeyCount, n))
	}
	// A deletion the Control Store committed leaves the signature behind,
	// also one a leader lost its term after.
	ops = nil
	if err := b.view(func(v controlstore.View) error {
		v.Records(fleet.BucketRevisionSignatures, "", func(r controlstore.Record) bool {
			environment, digest, _ := strings.Cut(r.Key, "/")
			if d, err := controlstore.ParseDigest(digest); err == nil {
				if _, ok := v.Revision(environment, d); ok {
					return true
				}
			}
			ops = append(ops, controlstore.Delete{Bucket: fleet.BucketRevisionSignatures, Key: r.Key})
			return true
		})
		return nil
	}); err != nil {
		return err
	}
	if err := b.apply(ctx, ops, ""); err != nil {
		return fmt.Errorf("builder: delete the signatures of old Revisions: %w", err)
	}
	return nil
}

// served names an Environment whose Revisions Nodes of a Cluster may run.
type served struct{ cluster, environment string }

// environmentsOf returns the Environment of each Cluster, and the one that each
// enrolled Node enrolled for: its Cluster may have moved to another one since,
// and the Node runs the Revision of the one before until it enrolls again.
func environmentsOf(v controlstore.View) (map[served]bool, error) {
	clusters, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
	if err != nil {
		return nil, err
	}
	nodes, err := fleet.List[fleet.Node](v, fleet.BucketNodes, "")
	if err != nil {
		return nil, err
	}
	out := map[served]bool{}
	for i := range clusters {
		out[served{clusters[i].Name, clusters[i].Spec.Environment}] = true
	}
	for i := range nodes {
		out[served{nodes[i].Cluster, nodes[i].Environment}] = true
	}
	return out, nil
}

// inFlight returns, by Environment, the changes an Environment that promotes
// from it takes next: those of its promotions that did not end, of a stopped
// one an operator may retry, and of the last complete one. That is at most
// one change per promotion record. It adds the Revisions of these promotions
// to keep: they are what the Environment runs, or may run.
func inFlight(v controlstore.View, keep map[controlstore.Digest]bool) (map[string][]fleet.ChangeRef, error) {
	promotions, err := fleet.Promotions(v, func(p fleet.Promotion) bool { return p.Kind == fleet.PromotionRevision })
	if err != nil {
		return nil, err
	}
	out := map[string][]fleet.ChangeRef{}
	add := func(p *fleet.Promotion) {
		keep[p.Digest] = true
		out[p.Environment] = append(out[p.Environment], p.Source.Change())
	}
	// The records are sorted by ID, the newest last. A stopped promotion may
	// be retried until a later one starts.
	complete, started := map[string]*fleet.Promotion{}, map[string]*fleet.Promotion{}
	for i := range promotions {
		p := &promotions[i]
		switch p.State {
		case fleet.PromotionAwaitingApproval, fleet.PromotionQueued:
			add(p)
		case fleet.PromotionRunning:
			add(p)
			started[p.Environment] = p
		case fleet.PromotionComplete:
			complete[p.Environment], started[p.Environment] = p, p
		case fleet.PromotionStopped:
			started[p.Environment] = p
		case fleet.PromotionRejected, fleet.PromotionReplaced:
		}
	}
	for _, p := range complete {
		add(p)
	}
	for _, p := range started {
		if p.State == fleet.PromotionStopped {
			add(p)
		}
	}
	return out, nil
}

// builtFor names what one Environment builds of a change.
type builtFor struct {
	environment string
	change      fleet.ChangeRef
}

// awaited returns what an Environment with promotion.from promotes once the
// Environments before it, all the way up, completed the changes in flight
// there: it takes a change with the build it made of it, however many newer
// builds it has by then.
func awaited(environments []fleet.Environment, flying map[string][]fleet.ChangeRef) map[builtFor]bool {
	after := map[string][]string{}
	for i := range environments {
		if from := environments[i].From(); from != "" {
			after[from] = append(after[from], environments[i].Name)
		}
	}
	out := map[builtFor]bool{}
	for from, changes := range flying {
		for _, c := range changes {
			for next := slices.Clone(after[from]); len(next) > 0; next = next[1:] {
				if b := (builtFor{next[0], c}); !out[b] {
					out[b] = true
					next = append(next, after[b.environment]...)
				}
			}
		}
	}
	return out
}

// staleBuilds returns the deletions of the builds beyond the newest
// fleet.BuildsKept of an Environment that nothing needs. Needed are the
// newest and the newest successful one of each kind of source, which say
// what the source last gave, and the newest successful one of each change in
// flight in an Environment before it, flying by Environment. It adds the
// Revisions of the successful ones to keep.
func staleBuilds(v controlstore.View, flying map[string][]fleet.ChangeRef, keep map[controlstore.Digest]bool) ([]controlstore.Op, error) {
	environments, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
	if err != nil {
		return nil, err
	}
	all, err := fleet.List[fleet.Build](v, fleet.BucketBuilds, "")
	if err != nil {
		return nil, err
	}
	// The keys end in ULIDs, so the newest build of an Environment is last.
	// What an Environment without promotion.from built last is in flight
	// too: its promotion may not be recorded yet.
	first := map[string]bool{}
	for i := range environments {
		first[environments[i].Name] = environments[i].From() == ""
	}
	for _, r := range slices.Backward(all) {
		if first[r.Environment] && r.Succeeded() {
			first[r.Environment] = false
			flying[r.Environment] = append(flying[r.Environment], r.Source.Change())
		}
	}
	waits := awaited(environments, flying)
	type kind struct {
		environment string
		of          fleet.SourceKind
		succeeded   bool
	}
	count, seen := map[string]int{}, map[kind]bool{}
	var ops []controlstore.Op
	for _, r := range slices.Backward(all) {
		newest := kind{r.Environment, r.Source.Kind, false}
		needed := !seen[newest]
		seen[newest] = true
		if r.Succeeded() {
			newest.succeeded = true
			of := builtFor{r.Environment, r.Source.Change()}
			if !seen[newest] || waits[of] {
				needed, keep[r.Digest] = true, true
			}
			seen[newest] = true
			delete(waits, of)
		}
		if count[r.Environment]++; count[r.Environment] > fleet.BuildsKept && !needed {
			ops = append(ops, controlstore.Delete{Bucket: fleet.BucketBuilds, Key: fleet.Key(r.Environment, r.ID)})
		}
	}
	return ops, nil
}

// delivered adds to keep the Revisions an unfinished Rollout moves between
// and those a rollback may name.
func delivered(v controlstore.View, keep map[controlstore.Digest]bool) error {
	rollouts, err := fleet.List[fleet.Rollout](v, fleet.BucketRollouts, "")
	if err != nil {
		return err
	}
	clusters := map[string]bool{}
	for _, r := range rollouts {
		clusters[r.Cluster] = true
		if !r.State.Terminal() {
			keep[r.Digest], keep[r.Previous] = true, true
		}
	}
	for c := range clusters {
		targets, err := fleet.RollbackTargets(v, c)
		if err != nil {
			return err
		}
		for _, d := range targets {
			keep[d] = true
		}
	}
	return nil
}

// Resign signs again every recorded Revision whose signature is missing or
// by another key than the active online key's, as after a rotation or an
// emergency removal of the online key, and returns how many it signed.
// Nodes accept a Revision by any key their anchor set lists, so the ones
// signed last go on verifying meanwhile.
func (b *Builder) Resign(ctx context.Context) (int, error) {
	free, err := hold(ctx, b.records)
	if err != nil {
		return 0, err
	}
	defer free()
	signer, keyID, err := b.signer()
	if err != nil {
		return 0, err
	}
	type stale struct {
		environment string
		d           controlstore.Digest
		index       uint64
	}
	var todo []stale
	if err := b.view(func(v controlstore.View) error {
		for _, environment := range v.Environments() {
			for _, r := range v.Revisions(environment) {
				rec, ok := v.Record(fleet.BucketRevisionSignatures, fleet.Key(environment, r.Digest.String()))
				var env signed.Envelope
				if ok && json.Unmarshal(rec.Value, &env) == nil && env.KeyID == keyID {
					continue
				}
				todo = append(todo, stale{environment, r.Digest, rec.ModifyIndex})
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if len(todo) == 0 {
		return 0, nil
	}
	ops := make([]controlstore.Op, len(todo))
	for i, s := range todo {
		if ops[i], err = sign(ctx, signer, keyID, s.environment, s.d, b.o.Clock.Now().UTC(), s.index); err != nil {
			return 0, err
		}
	}
	if err := b.apply(ctx, ops, "signed again with online key "+keyID); err != nil {
		return 0, fmt.Errorf("builder: sign the recorded Revisions with key %s: %w", keyID, err)
	}
	b.log.InfoContext(ctx, "recorded Revisions signed again", slog.Int(catalog.KeyCount, len(ops)), slog.String(catalog.KeyKeyID, keyID))
	return len(ops), nil
}

// apply commits ops, opsPerEntry an entry. With what they do, each entry
// holds a revision.recorded audit entry of Ruralz Control itself.
func (b *Builder) apply(ctx context.Context, ops []controlstore.Op, does string) error {
	for len(ops) > 0 {
		n := min(len(ops), opsPerEntry)
		batch := ops[:n:n]
		if does != "" {
			entry, err := audit.Entry{
				Time: b.o.Clock.Now(), Actor: audit.Actor{Kind: audit.ActorSystem, Name: "ruralz-control"}, Action: audit.ActionRevisionRecorded,
				Target: fmt.Sprintf("%d Revisions %s", n, does), Result: audit.ResultSuccess,
			}.Encode()
			if err != nil {
				return err
			}
			batch = append(batch, controlstore.AppendAudit{Entries: [][]byte{entry}})
		}
		if _, err := b.o.Store.Propose(ctx, controlstore.Proposal{Ops: batch}); err != nil {
			return err
		}
		ops = ops[n:]
	}
	return nil
}
