// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// CodeTampered is what a Node's re-hash of its own configuration fails
// with.
const CodeTampered = "RZ-CFG-027"

// Times of Drift, both targets
// (docs/architecture/04-control-plane-and-gitops.md "Drift detection").
const (
	// divergedLong is how long a Cluster may run another change than its
	// source's before the divergence turns critical.
	divergedLong = time.Hour
	// tamperedAgain is how soon after a mismatch another one counts as its
	// repeat, which a Snapshot did not mend.
	tamperedAgain = 24 * time.Hour
)

// DriftKind says how what a Cluster runs differs from what its Environment's
// primary source says, or names a condition shown beside Drift.
type DriftKind string

// Kinds of Drift, then the related conditions.
const (
	// DriftLaggard: a Node runs another Revision than the assigned one.
	DriftLaggard DriftKind = "laggard"
	// DriftLKG: a Node runs the promoted Revision and keeps another as its
	// Last-Known-Good.
	DriftLKG DriftKind = "lkg"
	// DriftTampering: a Node's configuration failed its re-hash.
	DriftTampering DriftKind = "tampering"
	// DriftGit: the promoted Revision is not of the change promoted last, or
	// was pushed.
	DriftGit DriftKind = "git-divergence"
	// DriftBuild: the newest build of an Environment failed.
	DriftBuild DriftKind = "failed-build"
	// DriftSchema: a Node serves a lower schema level than its Cluster's
	// Revision needs.
	DriftSchema DriftKind = "schema-skew"
	// DriftBinary: a Node's binary version is outside the version skew
	// policy.
	DriftBinary DriftKind = "version-skew"
	// DriftConfig: a replica of Ruralz Control applies another process
	// configuration than the leader.
	DriftConfig DriftKind = "process-configuration"
)

// Severity is how urgent an operator's look at a difference is.
type Severity string

// Severities.
const (
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// Drift is one difference the Drift screen shows.
type Drift struct {
	Kind        DriftKind `json:"kind"`
	Severity    Severity  `json:"severity"`
	Cluster     string    `json:"cluster,omitempty"`
	Environment string    `json:"environment,omitempty"`
	NodeID      string    `json:"nodeId,omitempty"`
	// ServerID is the replica a DriftConfig is about.
	ServerID string `json:"serverId,omitempty"`
	// Since is when it began, as far as the leader knows: a new leader
	// starts over for what only Nodes report.
	Since time.Time `json:"since,omitzero"`
	// Digest is what runs and Expected what should, each a Revision or a
	// process configuration file.
	Digest   string `json:"digest,omitempty"`
	Expected string `json:"expected,omitempty"`
	Code     string `json:"code,omitempty"`
	Detail   string `json:"detail"`
	// Quarantined reports a Node that receives no assignment for it.
	Quarantined bool `json:"quarantined,omitempty"`
}

// tampering is the last failed re-hash of a Node the engine acted on, so a
// new leader never acts on it again.
type tampering struct {
	NodeID  string `json:"nodeId"`
	Cluster string `json:"cluster"`
	// At is when the re-hash failed, as the Node's status says.
	At time.Time `json:"at"`
}

// owed is what a Node is served now: the assignmentSeq and what it
// delivers, zero for none.
type owed struct {
	seq uint64
	assigned
}

// owes returns what each Node of a Cluster is served now.
func (t *Term) owes(ctx context.Context, cluster string) (func(node string) owed, error) {
	d := t.st.delivery(cluster)
	if d == nil {
		return func(string) owed { return owed{} }, nil
	}
	var ix *fleet.PlanIndex
	if !d.Plan.IsZero() {
		p, err := t.plan(ctx, d.Plan)
		if err != nil {
			return nil, err
		}
		ix = p.Index()
	}
	st := t.st.stream(cluster)
	return func(node string) owed {
		seq := d.Served(ix, node)
		return owed{seq: seq, assigned: st.assignments[seq]}
	}, nil
}

// rolling reports whether the Rollout under way judges a Node that is
// served o: one it delivers its Revision to, or one that has to return from
// it. Drift looks at the others.
func rolling(a *held[fleet.Rollout], n *Node, o owed) bool {
	switch {
	case a == nil || a.rec.Dispatched == 0:
		return false
	case a.rec.Revert != nil:
		return n.ActiveDigest == a.rec.Digest
	default:
		return o.seq == a.rec.Seq
	}
}

// drift looks for Nodes of a Cluster that run or keep something else than
// they are served, and brings each back: it orders the assignment again as
// a Snapshot, and quarantines the Node when that did not help. Nothing here
// changes what a Cluster is served.
func (t *Term) drift(ctx context.Context, cluster string) error {
	owes, err := t.owes(ctx, cluster)
	if err != nil {
		return err
	}
	a := t.st.active(cluster)
	promoted := t.st.stream(cluster).promoted.digest
	nodes := t.nodesOf(cluster)
	c := t.change()
	for i := range nodes {
		n := &nodes[i]
		tr := t.tracked[n.NodeID]
		if t.gone(cluster, n.NodeID) {
			tr.laggingAt, tr.behindAt = time.Time{}, time.Time{}
			continue
		}
		o := owes(n.NodeID)
		if ref := (fleet.AssignmentRef{Epoch: t.st.epoch, Seq: o.seq, Digest: o.digest}); tr.served != ref {
			tr.served, tr.servedAt = ref, t.now
		}
		if n.Connected || n.Asked != tr.served {
			// A Node that left without answering goes on lagging.
			off := n.Connected && !n.Unsent() && !o.digest.IsZero() && n.ActiveDigest != o.digest && !rolling(a, n, o)
			since(&tr.laggingAt, off, t.now)
		}
		since(&tr.behindAt, n.Connected && !promoted.IsZero() && n.ActiveDigest == promoted && n.LKGDigest != promoted, t.now)
		if t.st.recovery.Hold == nil && o.seq != 0 && len(c.entries) < maxQuarantines {
			t.correct(c, n, tr, o)
		}
	}
	t.release(c, cluster, nodes, owes)
	return c.commit(ctx)
}

// gone reports a Node that never connects again under its node.id: one
// whose identity is refused, or one that is neither enrolled nor reports.
func (t *Term) gone(cluster, id string) bool {
	if h := t.st.nodes.get(id); h != nil {
		return t.st.refused(&h.rec)
	}
	n := t.tracked[id]
	return n == nil || n.cluster != cluster
}

// isHeld reports whether a quarantine keeps what a Node is served from it.
func (t *Term) isHeld(cluster, node string, o owed) bool {
	q := t.st.quarantines.get(fleet.Key(cluster, node))
	return q != nil && q.rec.Holds(t.st.epoch, o.seq)
}

// correct acts on the Drift of one Node. Its time to come back starts over
// with every re-delivery and with what it is served, so an operator's
// re-delivery and the Cluster's next assignment give a quarantined Node
// another chance.
func (t *Term) correct(c *change, n *Node, tr *tracked, o owed) {
	key := fleet.Key(n.Cluster, n.NodeID)
	old := t.st.tampered.get(key)
	if n.RehashFailures > 0 && (old == nil || n.RehashFailedAt.After(old.rec.At)) {
		index, again := uint64(0), false
		if old != nil {
			index, again = old.index, n.RehashFailedAt.Before(old.rec.At.Add(tamperedAgain))
		}
		c.put(fleet.BucketTampering, key, tampering{NodeID: n.NodeID, Cluster: n.Cluster, At: n.RehashFailedAt}, index)
		switch {
		case t.isHeld(n.Cluster, n.NodeID, o):
		case again:
			t.hold(c, n, o, fleet.QuarantineTampering, "its configuration failed the re-hash again after a Snapshot, "+CodeTampered)
		default:
			t.redeliver(c, n, "its configuration failed the re-hash, "+CodeTampered)
		}
		return
	}
	ordered := t.st.redeliveries.get(key)
	evades, _ := n.unanswered(t.now)
	evades = evades && n.Asked == tr.served && (n.Connected || n.Returns >= controlstream.AckRetries)
	switch {
	case t.isHeld(n.Cluster, n.NodeID, o):
		return
	case tr.laggingAt.IsZero():
		if ordered != nil && n.ActiveDigest == o.digest && (evades || n.Connected && n.Delivery == fleet.DeliveryLagging) {
			t.refuse(c, n, o)
		}
		return
	}
	// A laggard has one re-delivery. One that acknowledged it, which ends
	// the order, and is seen on another Revision no later than the longest a
	// delivery takes had it as well.
	again := ordered != nil || (!n.RedeliveredAt.Before(tr.servedAt) && tr.laggingAt.Before(n.RedeliveredAt.Add(2*lostAfter)))
	from := later(tr.laggingAt, tr.servedAt)
	if ordered != nil {
		from = later(from, ordered.rec.At)
	}
	age := t.now.Sub(from)
	// An assignment the Node acknowledged, or refused for good, is not sent
	// again without an order.
	final := n.Delivery == fleet.DeliverySettled || (n.Refused() && n.Nack.Deterministic)
	var stubborn bool
	switch {
	case n.Delivery == fleet.DeliveryLagging:
		stubborn = age >= controlstream.AckTimeout
	case final:
		stubborn = age >= lostAfter
	default:
		stubborn = age >= 2*lostAfter
	}
	why := "it runs " + running(n.ActiveDigest) + " instead of the assigned " + o.digest.String()
	if n.Refused() {
		why += ", which it answered with " + describe(n.Nack)
	}
	switch {
	case n.Connected && stubborn, evades:
		t.hold(c, n, o, fleet.QuarantineLaggard, why)
	case n.Connected && age >= controlstream.AckTimeout && final && !again:
		t.redeliver(c, n, why)
	}
}

// refuse quarantines a Node that runs what it is served and does not take
// it again, as a re-delivery ordered: each new stream would send it the
// Snapshot anew.
func (t *Term) refuse(c *change, n *Node, o owed) {
	reason, detail := fleet.QuarantineLagging, "it lost its stream each time it was sent the Snapshot that was ordered"
	switch {
	case n.Connected && n.Refused():
		detail = "it answered the Snapshot that was ordered with " + describe(n.Nack)
	case n.Connected && n.Delivery == fleet.DeliveryLagging:
		detail = "it acknowledged neither the Snapshot that was ordered nor its retries"
	}
	if _, damaged := t.tamperedAt(n.Cluster, n, o); damaged {
		reason, detail = fleet.QuarantineTampering, "its configuration failed the re-hash, "+CodeTampered+", and "+detail
	}
	t.hold(c, n, o, reason, detail)
}

// running names what a Node runs.
func running(d controlstore.Digest) string {
	if d.IsZero() {
		return "no Revision"
	}
	return d.String()
}

// hold quarantines a Node for Drift, ending a re-delivery under way.
func (t *Term) hold(c *change, n *Node, o owed, reason fleet.QuarantineReason, detail string) {
	key := fleet.Key(n.Cluster, n.NodeID)
	if r := t.st.redeliveries.get(key); r != nil {
		c.remove(fleet.BucketRedeliveries, key, r.index)
	}
	t.quarantine(c, fleet.Quarantine{
		NodeID: n.NodeID, Cluster: n.Cluster, Epoch: t.st.epoch, Seq: o.seq, Reason: reason, Detail: detail, At: t.now,
	}, o.digest)
}

// redeliver orders a Node's assignment again for Drift, audited.
func (t *Term) redeliver(c *change, n *Node, why string) {
	c.redeliver(fleet.Redelivery{NodeID: n.NodeID, Cluster: n.Cluster, At: t.now})
	c.audit(audit.ActionNodeRedelivered, "Node "+n.NodeID+" of Cluster "+n.Cluster+": "+why)
}

// release deletes the records of a Cluster's Nodes that did their part: a
// re-delivery whose Snapshot the Node acknowledged, a quarantine that a
// later assignment released, and what is kept about a Node whose identity
// is refused.
func (t *Term) release(c *change, cluster string, nodes []Node, owes func(string) owed) {
	byID := make(map[string]*Node, len(nodes))
	for i := range nodes {
		byID[nodes[i].NodeID] = &nodes[i]
	}
	touched := map[string]bool{}
	for _, op := range c.ops {
		switch o := op.(type) {
		case controlstore.Put:
			touched[o.Bucket+" "+o.Key] = true
		case controlstore.Delete:
			touched[o.Bucket+" "+o.Key] = true
		}
	}
	drop := func(bucket, key string, index uint64) {
		if !touched[bucket+" "+key] && len(c.ops) < maxRecords {
			c.remove(bucket, key, index)
		}
	}
	for _, h := range t.st.redeliveries.under(cluster) {
		if n := byID[h.rec.NodeID]; n != nil && !n.RedeliveredAt.Before(h.rec.At) || t.gone(cluster, h.rec.NodeID) {
			drop(fleet.BucketRedeliveries, h.key, h.index)
		}
	}
	for _, h := range t.st.quarantines.under(cluster) {
		seq := owes(h.rec.NodeID).seq
		if h.rec.Epoch != t.st.epoch || seq > h.rec.Seq || t.gone(cluster, h.rec.NodeID) {
			drop(fleet.BucketQuarantine, h.key, h.index)
		}
	}
	for _, h := range t.st.tampered.under(cluster) {
		// A mismatch the Node still reports is one the record explains.
		n := byID[h.rec.NodeID]
		past := n != nil && n.Connected && !n.RehashFailedAt.Equal(h.rec.At) && !t.now.Before(h.rec.At.Add(tamperedAgain))
		if past || t.gone(cluster, h.rec.NodeID) {
			drop(fleet.BucketTampering, h.key, h.index)
		}
	}
}

// nodeDrift returns the Drift of a Cluster's Nodes, which are served what
// owes says, once it lasted beyond one ACK timeout.
func (t *Term) nodeDrift(cluster string, owes func(string) owed) []Drift {
	env := t.environmentOf(cluster)
	promoted := t.st.stream(cluster).promoted.digest
	lasted := func(at time.Time) bool { return !at.IsZero() && !t.now.Before(at.Add(controlstream.AckTimeout)) }
	var out []Drift
	nodes := t.nodesOf(cluster)
	for i := range nodes {
		n := &nodes[i]
		if t.gone(cluster, n.NodeID) {
			continue
		}
		tr := t.tracked[n.NodeID]
		o := owes(n.NodeID)
		d := Drift{Severity: SeverityWarning, Cluster: cluster, Environment: env, NodeID: n.NodeID, Quarantined: t.isHeld(cluster, n.NodeID, o)}
		if lasted(tr.laggingAt) {
			l := d
			l.Kind, l.Since, l.Digest, l.Expected = DriftLaggard, tr.laggingAt, digestText(n.ActiveDigest), digestText(o.digest)
			l.Detail = "the Node runs another Revision than the assigned one"
			if n.Refused() {
				l.Code, l.Detail = n.Nack.Code, l.Detail+", which it refused: "+describe(n.Nack)
			}
			out = append(out, l)
		}
		if lasted(tr.behindAt) {
			l := d
			l.Kind, l.Since, l.Digest, l.Expected = DriftLKG, tr.behindAt, digestText(n.LKGDigest), digestText(promoted)
			l.Detail = "the Node keeps another Last-Known-Good than the promoted Revision it runs"
			out = append(out, l)
		}
		if at, is := t.tamperedAt(cluster, n, o); is {
			l := d
			l.Kind, l.Severity, l.Since, l.Digest, l.Code = DriftTampering, SeverityCritical, at, digestText(n.ActiveDigest), CodeTampered
			l.Detail = "the Node's configuration failed its re-hash"
			out = append(out, l)
		}
	}
	return out
}

// digestText returns a digest for a Drift, empty for none.
func digestText(d controlstore.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}

// tamperedAt reports whether a Node's configuration failed a re-hash and is
// not mended yet, and when: until the Node acknowledged the Snapshot that
// answered, and while a quarantine, for a repeat or older than the failure,
// keeps that Snapshot from it.
func (t *Term) tamperedAt(cluster string, n *Node, o owed) (time.Time, bool) {
	key := fleet.Key(cluster, n.NodeID)
	h := t.st.tampered.get(key)
	if h == nil {
		return n.RehashFailedAt, n.RehashFailures > 0
	}
	if t.isHeld(cluster, n.NodeID, o) {
		q := t.st.quarantines.get(key).rec
		return h.rec.At, q.Reason == fleet.QuarantineTampering || !q.At.After(h.rec.At)
	}
	r := t.st.redeliveries.get(key)
	return h.rec.At, r != nil && !r.rec.At.Before(h.rec.At) && n.RedeliveredAt.Before(h.rec.At)
}

// environmentOf returns the Environment a Cluster belongs to: its
// definition's, or that of its last Rollout.
func (t *Term) environmentOf(cluster string) string {
	if h := t.st.clusters.get(cluster); h != nil {
		return h.rec.Spec.Environment
	}
	for _, h := range t.st.rolloutsOf(cluster) {
		return h.rec.Environment
	}
	return ""
}

// origin is the change a Cluster's primary source promoted last, with the
// Revision it delivered; none before the first promotion.
type origin struct {
	known  bool
	source fleet.Source
	digest controlstore.Digest
}

// originOf returns the change promoted last to a Cluster of an Environment:
// that of the Cluster's last complete Rollout of a promotion, or, when it
// is newer, of the Environment's last complete promotion, in which a
// Cluster that served the Revision already took no Rollout. A pushed Bundle
// is of no source, so its promotion is none here.
func (t *Term) originOf(cluster, env string) origin {
	var o origin
	newest := ""
	for _, h := range t.st.rolloutsOf(cluster) {
		if r := &h.rec; r.State == fleet.RolloutComplete && r.Promotion != "" && r.Environment == env && r.Source.Kind != fleet.SourcePush {
			o, newest = origin{known: true, source: r.Source, digest: r.Digest}, r.Promotion
			break
		}
	}
	for _, h := range slices.Backward(t.st.promotions.under(env)) {
		p := &h.rec
		if p.Kind != fleet.PromotionRevision || p.State != fleet.PromotionComplete || p.Source.Kind == fleet.SourcePush {
			continue
		}
		if p.ID > newest {
			o = origin{known: true, source: p.Source, digest: p.Digest}
		}
		break
	}
	return o
}

// departs reports whether a complete Rollout delivered another change than
// the one promoted last: a push, or a revert.
func (o origin) departs(r *fleet.Rollout) bool {
	return r.Source.Kind == fleet.SourcePush || (o.known && r.Digest != o.digest && r.Source.Change() != o.source.Change())
}

// departure says how a Rollout that completes departs from the change its
// Cluster's source promoted last, for its audit entry; empty when it does
// not, as when it is of a promotion of the source, which is the last one
// from now on.
func (t *Term) departure(r *fleet.Rollout) string {
	o := t.originOf(r.Cluster, r.Environment)
	switch {
	case r.Promotion != "" && r.Source.Kind != fleet.SourcePush, !o.departs(r):
		return ""
	case !o.known:
		return "diverging from Git: it was pushed"
	default:
		return "diverging from " + naming(o.source) + ", which was promoted last"
	}
}

// divergence is a Cluster whose promoted Revision is not of the change its
// source promoted last: the Rollout that delivered it, and since when the
// Cluster diverges.
type divergence struct {
	since time.Time
	runs  *fleet.Rollout
	from  origin
}

// diverged returns how a Cluster diverges from its primary source
// (docs/architecture/04-control-plane-and-gitops.md "Drift detection"), nil
// when it does not. It diverges since the first of the unbroken run of
// Rollouts that departed from the change promoted last.
func (t *Term) diverged(cluster string) *divergence {
	last := t.st.lastComplete(cluster)
	if last == nil {
		return nil
	}
	d := &divergence{runs: last, from: t.originOf(cluster, last.Environment)}
	for _, h := range t.st.rolloutsOf(cluster) {
		r := &h.rec
		if r.State != fleet.RolloutComplete || r.Environment != last.Environment {
			continue
		}
		if !d.from.departs(r) {
			break
		}
		d.since = r.UpdatedAt
	}
	if d.since.IsZero() {
		return nil
	}
	return d
}

// drifts returns the divergence as the Drift screen shows it.
func (d *divergence) drifts(now time.Time) Drift {
	out := Drift{
		Kind: DriftGit, Severity: SeverityWarning, Cluster: d.runs.Cluster, Environment: d.runs.Environment, Since: d.since,
		Digest: d.runs.Digest.String(), Expected: digestText(d.from.digest),
		Detail: "rollout " + d.runs.ID + " delivered " + naming(d.runs.Source),
	}
	if d.from.known {
		out.Detail += ", and " + naming(d.from.source) + " was promoted last"
	}
	if !now.Before(d.since.Add(divergedLong)) {
		out.Severity = SeverityCritical
	}
	return out
}

// sought returns the Revisions a Cluster's Nodes have to serve: the one
// they are served, that of the Rollout under way and that of the promotion
// that waits for them.
func (t *Term) sought(cluster string) map[controlstore.Digest]string {
	out := map[controlstore.Digest]string{}
	if d := t.st.delivery(cluster); d != nil {
		if a, ok := t.st.stream(cluster).assignments[d.Target]; ok {
			out[a.digest] = a.environment
		}
	}
	if a := t.st.active(cluster); a != nil {
		out[a.rec.Digest] = a.rec.Environment
	}
	if def := t.st.clusters.get(cluster); def != nil {
		for _, h := range t.st.promotions.under(def.rec.Spec.Environment) {
			if h.rec.State == fleet.PromotionRunning {
				out[h.rec.Digest] = h.rec.Environment
			}
		}
	}
	return out
}

// skewed returns the connected Nodes of a Cluster that serve a lower schema
// level than a Revision sought of them needs (RZ-CFG-024).
func (t *Term) skewed(cluster string) ([]Drift, error) {
	needs := map[string]uint32{}
	var want controlstore.Digest
	for d, env := range t.sought(cluster) {
		m, ok, err := t.meta(env, d)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for v, level := range m.Levels {
			if level > needs[v] {
				needs[v], want = level, d
			}
		}
	}
	var out []Drift
	env := t.environmentOf(cluster)
	nodes := t.nodesOf(cluster)
	for i := range nodes {
		n := &nodes[i]
		if !n.Connected {
			continue
		}
		if v := behind(needs, n.SchemaLevels); v != "" {
			out = append(out, Drift{
				Kind: DriftSchema, Severity: SeverityWarning, Cluster: cluster, Environment: env, NodeID: n.NodeID,
				Digest: digestText(n.ActiveDigest), Expected: digestText(want), Code: CodeSkew,
				Detail: fmt.Sprintf("the Node serves schema level %d of %s and its Cluster's Revision needs %d", n.SchemaLevels[v], v, needs[v]),
			})
		}
	}
	return out, nil
}

// outdatedBinaries returns the connected Nodes of a Cluster whose binary
// version is outside the version skew policy
// (docs/engineering/04-release-versioning-and-compatibility.md "Control
// plane and data plane version skew"). Their streams stay accepted.
func (t *Term) outdatedBinaries(cluster string) []Drift {
	var out []Drift
	env := t.environmentOf(cluster)
	newest := t.st.version
	if t.e.o.Newest != nil {
		if v := t.e.o.Newest(); versionLess(newest, v) {
			newest = v
		}
	}
	nodes := t.nodesOf(cluster)
	for i := range nodes {
		n := &nodes[i]
		if why := outOfPolicy(n.BinaryVersion, t.st.version, newest); n.Connected && why != "" {
			out = append(out, Drift{
				Kind: DriftBinary, Severity: SeverityWarning, Cluster: cluster, Environment: env, NodeID: n.NodeID, Detail: why,
			})
		}
	}
	return out
}

// outOfPolicy says why a Node's binary version is outside the version skew
// policy, empty for one in it: a Node runs the minor of the newest Ruralz
// Control binary or the one before, and none newer than the Control Store
// version. A Node that reports no valid version counts as the first release
// that speaks ruralz.control.v1.
func outOfPolicy(version string, store, newest controlstore.Version) string {
	v, err := controlstore.ParseVersion(version)
	if err != nil {
		v = controlstore.Version{Major: 0, Minor: 2}
	}
	switch {
	case store.IsZero():
		return ""
	case versionLess(store, v):
		return fmt.Sprintf("the Node's binary %s is newer than the Control Store version %s", v, store)
	case v.Major == newest.Major && v.Minor+1 < newest.Minor,
		v.Major+1 == newest.Major && newest.Minor > 0,
		v.Major+1 < newest.Major:
		return fmt.Sprintf("the Node's binary %s is more than one minor version older than Ruralz Control's %s", v, newest)
	default:
		return ""
	}
}

// versionLess orders versions.
func versionLess(a, b controlstore.Version) bool {
	return a.Major < b.Major || (a.Major == b.Major && a.Minor < b.Minor)
}

// failedBuilds returns the Environments whose newest build failed.
func (t *Term) failedBuilds() []Drift {
	var out []Drift
	for _, env := range t.st.builds.parents() {
		all := t.st.builds.under(env)
		if b := &all[len(all)-1].rec; !b.Succeeded() {
			out = append(out, Drift{
				Kind: DriftBuild, Severity: SeverityWarning, Environment: env, Since: b.At, Code: b.Code,
				Detail: "building " + naming(b.Source) + " failed",
			})
		}
	}
	return out
}

// Drift returns every difference between what the Clusters run and what
// their Environments' sources say, and the conditions shown beside, on the
// leader (docs/architecture/04-control-plane-and-gitops.md "Drift
// detection"): by Cluster, then by Node.
func (e *Engine) Drift(ctx context.Context) ([]Drift, error) {
	var out []Drift
	err := e.look(ctx, func(ctx context.Context, t *Term) error {
		out = t.failedBuilds()
		for _, cluster := range t.st.known() {
			if d := t.diverged(cluster); d != nil {
				out = append(out, d.drifts(t.now))
			}
			owes, err := t.owes(ctx, cluster)
			if err != nil {
				return err
			}
			skewed, err := t.skewed(cluster)
			if err != nil {
				return err
			}
			out = slices.Concat(out, t.nodeDrift(cluster, owes), skewed, t.outdatedBinaries(cluster))
		}
		return nil
	})
	return out, err
}
