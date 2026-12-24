// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// CodeUnsigned is RZ-CP-014: no online key signs, so nothing is assigned.
const CodeUnsigned = "RZ-CP-014"

// change collects what one proposal commits: records, signed assignments
// and promotions, and the audit entry of every change of state, so none is
// ever seen without it. The first error stops it and commit returns it.
type change struct {
	t       *Term
	who     access.Who
	content []controlstore.Object
	ops     []controlstore.Op
	entries [][]byte
	// said are the audit entries' texts, for the process log, moves the
	// Rollouts it changes, and endorsed the keys of the Revision records it
	// signs.
	said     []string
	moves    []move
	endorsed []string
	err      error
}

// move is a Rollout before and after a change.
type move struct{ before, after fleet.Rollout }

// change returns an empty change of Ruralz Control itself.
func (t *Term) change() *change {
	return &change{t: t, who: access.Who{Actor: audit.Actor{Kind: audit.ActorSystem, Name: t.e.o.Replica}}}
}

// changeBy returns an empty change of an operator's.
func (t *Term) changeBy(who access.Who) *change { return &change{t: t, who: who} }

// fail keeps the first error.
func (c *change) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

// put writes a record that is still as it was read at index, zero for an
// absent one, naming the content it references.
func (c *change) put(bucket, key string, rec any, index uint64, refs ...controlstore.Digest) {
	named := make([]controlstore.Digest, 0, len(refs))
	for _, d := range refs {
		if !d.IsZero() {
			named = append(named, d)
		}
	}
	op, err := fleet.Put(bucket, key, rec, fleet.Unchanged(index), named...)
	if err != nil {
		c.fail(err)
		return
	}
	c.ops = append(c.ops, op)
}

// rollout writes a Rollout that is still as it was read. Its metrics and
// the span of a batch that ended with the change follow once it committed.
func (c *change) rollout(h *held[fleet.Rollout], r fleet.Rollout) {
	c.moves = append(c.moves, move{h.rec, r})
	c.put(fleet.BucketRollouts, h.key, r, h.index, r.Plan)
}

// remove deletes a record that is still as it was read at index.
func (c *change) remove(bucket, key string, index uint64) {
	c.ops = append(c.ops, controlstore.Delete{Bucket: bucket, Key: key, Cond: controlstore.Cond{Index: index}})
}

// audit adds the audit entry of a change of state.
func (c *change) audit(action, target string, digests ...controlstore.Digest) {
	c.entry(action, target, audit.ResultSuccess, digests...)
	c.said = append(c.said, target)
}

// entry adds an audit entry.
func (c *change) entry(action, target, result string, digests ...controlstore.Digest) {
	e := audit.Entry{
		Time: c.t.now, Actor: c.who.Actor, Role: c.who.Role, Action: action, Target: target, Source: c.who.Source, Result: result,
	}
	for _, d := range digests {
		if !d.IsZero() {
			e.Digests = append(e.Digests, d.String())
		}
	}
	b, err := e.Encode()
	if err != nil {
		c.fail(err)
		return
	}
	c.entries = append(c.entries, b)
}

// assign accepts a Revision for a Cluster at the assignmentSeq seq, signed
// by the online key: an assignment's Signed is its envelope's JSON form, as
// an anchor set's is. The Revision's own record is signed by that key too,
// so no Node is assigned a Revision whose signature it refuses.
func (c *change) assign(ctx context.Context, cluster, environment string, d controlstore.Digest, rollout string, seq uint64) {
	c.endorse(ctx, environment, d)
	if c.err != nil {
		return
	}
	t := c.t
	b, err := t.sign(ctx, signed.Assignment{
		Cluster: cluster, Environment: environment, Digest: d.String(), RolloutID: rollout,
		StoreEpoch: signed.TimeOf(t.st.epoch), AssignmentSeq: seq,
	})
	if err != nil {
		c.fail(err)
		return
	}
	c.ops = append(c.ops, controlstore.Assign{Assignment: controlstore.Assignment{
		Cluster: cluster, Environment: environment, Digest: d, RolloutID: rollout,
		Fence: controlstore.Fence{Epoch: t.st.epoch, Seq: seq}, Signed: b,
	}})
}

// promote accepts a Cluster's promoted digest at its next promotionSeq,
// signed by the online key, its Signed as an assignment's.
func (c *change) promote(ctx context.Context, cluster string, d controlstore.Digest) {
	if c.err != nil {
		return
	}
	t := c.t
	seq := t.st.stream(cluster).nextPromotion
	b, err := t.sign(ctx, signed.Promotion{
		Cluster: cluster, PromotedDigest: d.String(), StoreEpoch: signed.TimeOf(t.st.epoch), PromotionSeq: seq,
	})
	if err != nil {
		c.fail(err)
		return
	}
	c.ops = append(c.ops, controlstore.Promote{Promotion: controlstore.Promotion{
		Cluster: cluster, PromotedDigest: d, Fence: controlstore.Fence{Epoch: t.st.epoch, Seq: seq}, Signed: b,
	}})
}

// deliver writes what a Cluster's Nodes are served and forgets the
// assignments no Node is served anymore.
func (c *change) deliver(d fleet.Delivery) {
	t := c.t
	d.Epoch = t.st.epoch
	index := uint64(0)
	if h := t.st.deliveries.get(d.Cluster); h != nil {
		index = h.index
	}
	c.put(fleet.BucketDeliveries, d.Cluster, d, index, d.Plan)
	below := d.Target
	if d.Base != 0 {
		below = min(below, d.Base)
	}
	for seq := range t.st.stream(d.Cluster).assignments {
		if seq < below {
			c.ops = append(c.ops, controlstore.DropAssignments{Cluster: d.Cluster, Below: below})
			return
		}
	}
}

// commit proposes the change and brings the term's copy of committed state
// up to date with it; an empty change commits nothing.
func (c *change) commit(ctx context.Context) error {
	if c.err != nil {
		return c.err
	}
	if len(c.ops) == 0 && len(c.entries) == 0 {
		return nil
	}
	ops := c.ops
	if len(c.entries) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: c.entries})
	}
	t := c.t
	if _, err := t.e.o.Store.Propose(ctx, controlstore.Proposal{Content: c.content, Ops: ops}); err != nil {
		// Whether an entry whose answer was lost committed is known only
		// from committed state.
		t.st.index = 0
		return err
	}
	for _, s := range c.said {
		t.e.log.InfoContext(ctx, "rollout changed", slog.String(catalog.KeyReason, s))
	}
	for _, m := range c.moves {
		t.e.met.moved(m.before, m.after)
		t.trace(ctx, m.before, m.after)
	}
	var failed error
	if err := t.e.o.Store.View(func(v controlstore.View) { failed = t.st.reread(v, c.ops) }); err != nil {
		return err
	}
	return failed
}

// envelope returns content signed by the online key.
func (t *Term) envelope(ctx context.Context, content any) (signed.Envelope, error) {
	if t.unsigned != nil {
		return signed.Envelope{}, t.unsigned
	}
	env, err := signed.Sign(ctx, t.signer, content)
	if err != nil {
		return signed.Envelope{}, errcode.Wrap(CodeUnsigned, err)
	}
	return env, nil
}

// sign returns the JSON form of content signed by the online key.
func (t *Term) sign(ctx context.Context, content any) ([]byte, error) {
	env, err := t.envelope(ctx, content)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encode a signed object: %w", err)
	}
	return b, nil
}

// id returns a new ULID that sorts after newest, the last one of its kind:
// a leader whose clock is behind the one before it still names what it
// makes in order.
func (t *Term) id(newest string) (string, error) {
	at := t.now
	if u, err := ulid.Parse(newest); err == nil && !at.Truncate(time.Millisecond).After(u.Time()) {
		at = u.Time().Add(time.Millisecond)
	}
	u, err := ulid.New(at, t.e.o.Entropy)
	if err != nil {
		return "", fmt.Errorf("make an ID: %w", err)
	}
	return u.String(), nil
}

// isUnsigned reports an error that only a usable online key ends.
func isUnsigned(err error) bool {
	code, ok := errcode.CodeOf(err)
	return ok && code == CodeUnsigned && !errors.Is(err, context.Canceled)
}
