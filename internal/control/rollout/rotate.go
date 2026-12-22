// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// maxResigned bounds how many Revision records one pass signs again, as an
// external signer answers each over the network.
const maxResigned = 20

// rotate moves an online key rotation on
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"), one step after the other, each derived from committed
// state and what Nodes report: the pending key signs once every connected
// Node accepted the anchor set that lists it; then every retained Revision
// record is signed again, beside the assignments and promotions align signs
// again; and an old key retires once nothing committed carries its
// signature and no connected Node runs or keeps a Revision it signed. After
// an emergency removal the key left signs already, so only the signing is
// left to do.
func (t *Term) rotate(ctx context.Context) error {
	if t.st.recovery.Hold != nil {
		return nil
	}
	if err := t.activate(ctx); err != nil {
		return err
	}
	if t.unsigned != nil {
		return nil //nolint:nilerr // no key signs, which the Rollouts that wait say.
	}
	more, err := t.resignRevisions(ctx)
	if err != nil || more {
		return err
	}
	return t.retire(ctx)
}

// activate makes the pending key sign once every connected Node verifies
// its signatures.
func (t *Term) activate(ctx context.Context) error {
	next, err := t.e.o.Keys.Pending()
	if err != nil || next == "" || !t.heard() {
		return err
	}
	if t.anyNode(func(n *Node) bool { return n.AnchorSetVersion < t.st.anchor }) {
		return nil
	}
	entry, err := t.trusted("online key " + next + ": active, every connected Node accepted its anchor set")
	if err != nil {
		return err
	}
	if err := t.e.o.Keys.Activate(ctx, next, entry); err != nil {
		return err
	}
	t.open()
	return nil
}

// trusted returns the audit entry of a change of the online keys.
func (t *Term) trusted(what string) ([]byte, error) {
	return audit.Entry{
		Time: t.now, Actor: audit.Actor{Kind: audit.ActorSystem, Name: t.e.o.Replica}, Action: audit.ActionTrustPolicyChanged,
		Target: what, Result: audit.ResultSuccess,
	}.Encode()
}

// heard reports whether every enrolled Node is connected, or the reconnect
// grace passed, so what the connected Nodes report stands for all.
func (t *Term) heard() bool {
	end := t.steady().Add(ReconnectGrace)
	if !t.now.Before(end) {
		return true
	}
	for _, c := range t.st.nodes.parents() {
		if t.missing(c, t.nodesOf(c)) > 0 {
			t.at(end)
			return false
		}
	}
	return true
}

// anyNode reports whether a connected Node of any Cluster meets fn.
func (t *Term) anyNode(fn func(*Node) bool) bool {
	for _, c := range t.st.nodes.parents() {
		nodes := t.nodesOf(c)
		for i := range nodes {
			if nodes[i].Connected && fn(&nodes[i]) {
				return true
			}
		}
	}
	return false
}

// resignRevisions signs Revision records of another key again, a bounded
// number of them, and reports whether others are left. The signature of a
// Revision that is not recorded anymore is deleted instead.
func (t *Term) resignRevisions(ctx context.Context) (more bool, err error) {
	c := t.change()
	for _, h := range t.st.signatures.all() {
		if h.rec.KeyID == t.key {
			continue
		}
		if len(c.ops) == maxResigned {
			t.at(t.now.Add(passEvery))
			more = true
			break
		}
		env, digest, err := split(h.key)
		if err != nil {
			return false, err
		}
		_, recorded, err := t.meta(env, digest)
		if err != nil {
			return false, err
		}
		if recorded {
			c.endorse(ctx, env, digest)
		} else {
			c.remove(fleet.BucketRevisionSignatures, h.key, h.index)
		}
	}
	if n := len(c.endorsed); n > 0 {
		c.audit(audit.ActionTrustPolicyChanged, fmt.Sprintf("%d Revision records signed again by online key %s", n, t.key))
	}
	return more, c.commit(ctx)
}

// split returns the Environment and the Revision of a key of a record per
// recorded Revision.
func split(key string) (string, controlstore.Digest, error) {
	for i := range key {
		if key[i] == '/' {
			d, err := controlstore.ParseDigest(key[i+1:])
			return key[:i], d, err
		}
	}
	return "", controlstore.Digest{}, fmt.Errorf("rollout: %q names no Revision of an Environment", key)
}

// endorse signs a Revision's record unless the online key did.
func (c *change) endorse(ctx context.Context, environment string, d controlstore.Digest) {
	t := c.t
	key := fleet.Key(environment, d.String())
	if c.err != nil || slices.Contains(c.endorsed, key) {
		return
	}
	index := uint64(0)
	if h := t.st.signatures.get(key); h != nil {
		if h.rec.KeyID == t.key {
			return
		}
		index = h.index
	}
	env, err := t.envelope(ctx, signed.Revision{
		Digest: d.String(), Environment: environment, KeyID: t.key, Time: signed.TimeOf(uint64(t.now.UnixNano())),
	})
	if err != nil {
		c.fail(err)
		return
	}
	c.endorsed = append(c.endorsed, key)
	c.put(fleet.BucketRevisionSignatures, key, env, index)
}

// retire deletes the keys a rotation left behind once nothing needs them.
func (t *Term) retire(ctx context.Context) error {
	old, err := t.e.o.Keys.Retired()
	if err != nil || len(old) == 0 || !t.heard() {
		return err
	}
	for _, id := range old {
		reported := t.anyNode(func(n *Node) bool { return n.ActiveSigningKeyID == id || n.LKGSigningKeyID == id })
		if reported || t.signs(id) {
			continue
		}
		entry, err := t.trusted("online key " + id + ": retired, no signature and no connected Node names it")
		if err != nil {
			return err
		}
		if err := t.e.o.Keys.Retire(ctx, id, entry); err != nil {
			return err
		}
	}
	return nil
}

// signs reports whether a committed signature names a key: a Revision
// record's, that of an assignment or a promotion a Cluster is served, or
// one of another part's, such as a revocation entry's.
func (t *Term) signs(keyID string) bool {
	if slices.ContainsFunc(t.st.signatures.all(), func(h *held[signature]) bool { return h.rec.KeyID == keyID }) {
		return true
	}
	for cluster, st := range t.st.streams {
		if !st.promoted.digest.IsZero() && st.promoted.key == keyID {
			return true
		}
		if d := t.st.delivery(cluster); d != nil {
			for _, seq := range []uint64{d.Target, d.Base} {
				if a, ok := st.assignments[seq]; ok && a.key == keyID {
					return true
				}
			}
		}
	}
	return t.e.o.Signs != nil && t.e.o.Signs(keyID)
}
