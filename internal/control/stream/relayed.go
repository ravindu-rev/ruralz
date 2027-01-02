// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/satoken"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// This file is what the leader takes from a regional relay
// (docs/architecture/04-control-plane-and-gitops.md "What the leader takes from a
// relay"). A relay runs the same service as a replica, on a host outside of the home
// Region. So the leader holds each of its requests to the Clusters of the relay's
// record, in the view that it acts on, and what the relay words to the form in which
// a replica keeps the messages of a Node.

// Bounds of what the leader takes from a regional relay (targets).
const (
	// maxSourceText and maxPodText bound who a relay says sent an Enroll request.
	maxSourceText = 128
	maxPodText    = 253
	// maxRefusedTold bounds the Enroll requests that one report says the relay
	// refused.
	maxRefusedTold = 100_000
	// maxAhead is how far a relay's clock may be ahead of the leader's. What a
	// relay reports of a later time does not count, as the leader records the time.
	maxAhead = time.Hour
	// dropInterval spaces the log records of what the leader drops of one relay.
	dropInterval = time.Minute
)

// Why the leader drops what a regional relay sent, as its log says it.
const (
	whyNoRecord = "the relay is not on record"
	whyCluster  = "it is of a Node in no Cluster that the relay may serve"
	whyAccount  = "enrollment.serviceAccounts of the leader does not admit the service account"
	whyForm     = "it does not have the form in which a relay sends it"
	whyAhead    = "its time is more than an hour ahead of the leader's clock"
	whyProof    = "the Node did not sign it, or its signature does not verify"
	whyAgain    = "the Node was certified for it, or for a later one, before"
)

// word is who sent the leader a request, and for which Clusters the leader takes
// their word.
type word struct {
	from  controlstore.PeerIdentity
	scope controlstore.Scope
	// record is the modify index of a regional relay's record, 0 for none.
	record uint64
}

// relayed reports whether a peer is a regional relay.
func relayed(from controlstore.PeerIdentity) bool { return from.Role == controlstore.RoleRelay }

// wordOf reads for which Clusters the leader takes the word of a peer.
func wordOf(v controlstore.View, from controlstore.PeerIdentity) word {
	w := word{from: from, scope: v.ScopeOf(from)}
	if relayed(from) {
		w.record = modified(v, controlstore.BucketRelays, string(from.ServerID))
	}
	return w
}

// relayError refuses a request of a regional relay for what the relay is, or for
// what it says.
type relayError struct {
	// why is for the leader's log.
	why string
	// err is the coded error that the relay is answered.
	err error
}

// Error returns the text of the answer.
func (e *relayError) Error() string { return e.err.Error() }

// Unwrap returns the coded error.
func (e *relayError) Unwrap() error { return e.err }

// known returns why the leader takes no word of the peer, nil for a replica and for
// a relay that is on record.
func (w word) known() error {
	if relayed(w.from) && w.record == 0 {
		return &relayError{why: whyNoRecord, err: errcode.Errorf(controlstream.CodeNoLeader, "regional relay %s is not on record", w.from.ServerID)}
	}
	return nil
}

// speaks returns why the leader does not take the peer's word for a Node of a
// Cluster, nil when it does. The Node that reads the error keeps its token and its
// identity and asks again, at another address too. The text does not name the
// Cluster, which the relay may not know.
func (w word) speaks(cluster string) error {
	if err := w.known(); err != nil || w.scope.Has(cluster) {
		return err
	}
	return &relayError{why: whyCluster, err: errcode.Errorf(controlstream.CodeNoLeader, "regional relay %s does not serve the Cluster of the Node", w.from.ServerID)}
}

// holds returns the preconditions of an entry that rests on the word: the record of
// a relay is as it was read, so nothing of the relay commits after the entry that
// removed it.
func (w word) holds() []controlstore.Op {
	if !relayed(w.from) {
		return nil
	}
	return []controlstore.Op{controlstore.Require{Bucket: controlstore.BucketRelays, Key: string(w.from.ServerID), Cond: fleet.Unchanged(w.record)}}
}

// source names in the audit log where a request came from: the address, and the
// regional relay that passed it on.
func (w word) source(address string) string {
	switch by := "regional relay " + string(w.from.ServerID); {
	case !relayed(w.from):
		return address
	case address == "":
		return by
	default:
		return address + " through " + by
	}
}

// relays is what a term keeps of each regional relay.
type relays struct {
	mu sync.Mutex
	of map[controlstore.ServerID]*relaySource
}

// relaySource is what a term keeps of one regional relay.
type relaySource struct {
	// enrolls limits the Enroll requests that the relay passes on, apart from
	// those of the replicas: the relay alone says where they came from.
	enrolls *enrollLimits
	// checks is held while the signatures of one of the relay's reports are
	// verified, so a relay keeps no more than one processor of the leader busy with
	// them.
	checks *sync.Mutex
	// dropped counts what the leader dropped since it last logged that, which was
	// at logged.
	dropped map[string]int
	logged  time.Time
}

// relay returns what the term keeps of a relay; t.relays.mu is held.
func (t *term) relay(id controlstore.ServerID) *relaySource {
	r := t.relays.of[id]
	if r == nil {
		r = &relaySource{enrolls: newEnrollLimits(t.s.clk), checks: &sync.Mutex{}, dropped: map[string]int{}}
		t.relays.of[id] = r
	}
	return r
}

// limits returns the limits of the Enroll requests that a peer passes on.
func (t *term) limits(from controlstore.PeerIdentity) *enrollLimits {
	if !relayed(from) {
		return t.sources
	}
	t.relays.mu.Lock()
	defer t.relays.mu.Unlock()
	return t.relay(from.ServerID).enrolls
}

// checks returns what the verification of a relay's reports holds.
func (t *term) checks(from controlstore.PeerIdentity) *sync.Mutex {
	t.relays.mu.Lock()
	defer t.relays.mu.Unlock()
	return t.relay(from.ServerID).checks
}

// drop counts a thing of a kind that the leader does not take from a regional
// relay, for one of the reasons above.
func (t *term) drop(from controlstore.PeerIdentity, kind, why string) {
	t.s.met.dropOfRelay(kind)
	t.relays.mu.Lock()
	defer t.relays.mu.Unlock()
	t.relay(from.ServerID).dropped[kind+": "+why]++
}

// dropRefused counts a request that the leader refused for the relay that passed it
// on, and no other.
func (t *term) dropRefused(from controlstore.PeerIdentity, kind string, err error) {
	if e, ok := errors.AsType[*relayError](err); ok {
		t.drop(from, kind, e.why)
	}
}

// logDropped logs what the leader dropped of each relay, every dropInterval at most.
func (t *term) logDropped(ctx context.Context, now time.Time) {
	t.relays.mu.Lock()
	defer t.relays.mu.Unlock()
	for id, r := range t.relays.of {
		if len(r.dropped) == 0 || !r.logged.IsZero() && now.Sub(r.logged) < dropInterval {
			continue
		}
		for _, what := range slices.Sorted(maps.Keys(r.dropped)) {
			t.s.log.WarnContext(ctx, "the leader dropped what a regional relay sent", slog.String(catalog.KeyServerID, string(id)),
				slog.String(catalog.KeyReason, what), slog.Int(catalog.KeyCount, r.dropped[what]))
		}
		clear(r.dropped)
		r.logged = now
	}
}

// keepRelays forgets the relays that are not on record, once the log has what the
// leader dropped of them.
func (t *term) keepRelays(onRecord []controlstore.ServerID) {
	t.relays.mu.Lock()
	defer t.relays.mu.Unlock()
	maps.DeleteFunc(t.relays.of, func(id controlstore.ServerID, r *relaySource) bool {
		return len(r.dropped) == 0 && !slices.Contains(onRecord, id)
	})
}

// fromRelay holds an Enroll request that a regional relay passed on to the form in
// which a replica forwards one.
func (r *enrollRequest) fromRelay() error {
	if _, err := ulid.Parse(r.NodeID); err != nil || (r.Token == nil) == (r.Account == nil) {
		return &relayError{why: whyForm, err: errcode.Errorf(controlstream.CodeToken, tokenRefused)}
	}
	r.Source = clean(r.Source, maxSourceText)
	if r.Account != nil {
		r.Account.Pod = clean(r.Account.Pod, maxPodText)
	}
	return nil
}

// takes returns why the leader does not admit a Node into a Cluster on the word of
// the peer that passed its Enroll request on, nil when it does. An Enrollment token
// proves itself. That the token of a service account was good is the word of the
// peer alone: for a relay's the leader's own entries have to admit the account too,
// so that no setting of a relay opens a Cluster to anybody.
func (t *term) takes(w word, req enrollRequest, cluster string) error {
	if err := w.speaks(cluster); err != nil || !relayed(w.from) || req.Account == nil {
		return err
	}
	claim := satoken.Admission{Cluster: cluster, Issuer: req.Account.Issuer, ServiceAccount: req.Account.Account}
	if a := t.s.o.Accounts; a != nil && a.Admits(claim) {
		return nil
	}
	return &relayError{why: whyAccount, err: errcode.Errorf(controlstream.CodeToken, tokenRefused)}
}

// takesRenewal returns why the leader does not renew the certificate of a Node on
// the word of the peer that passed its request on, nil when it does: the Cluster of
// the certificate and that of the Node's record both have to be the peer's.
func (w word) takesRenewal(v controlstore.View, p controlstream.Peer) error {
	if err := w.speaks(p.Cluster); err != nil || !relayed(w.from) {
		return err
	}
	n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, p.NodeID)
	if err != nil || !ok {
		return err
	}
	return w.speaks(n.Cluster)
}

// names reports whether the peer may name a Node: one with a record of a Cluster
// for which the leader takes its word.
func (w word) names(v controlstore.View, node string) bool {
	if !relayed(w.from) {
		return node != ""
	}
	n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, node)
	return ok && err == nil && w.scope.Has(n.Cluster)
}

// takeReport leaves of a regional relay's report what the leader takes of it: what it
// says of the Nodes whose records have one of the relay's Clusters, in the form in
// which a replica reports it. The Cluster of each comes from the record, whatever
// the report says, so nothing in it touches a Node of another Cluster. Which
// revocations a Node acknowledged counts only as far as the Node signed that.
func (t *term) takeReport(from controlstore.PeerIdentity, r *told) error {
	checks := t.checks(from)
	checks.Lock()
	defer checks.Unlock()
	signers := t.signers(r.nodes)
	clusters := map[string]string{} // by Node
	for i := range r.nodes {
		clusters[r.nodes[i].Status.NodeID] = ""
	}
	for i := range r.beats {
		clusters[r.beats[i].NodeID] = ""
	}
	for i := range r.Events {
		clusters[r.Events[i].NodeID] = ""
	}
	var w word
	if err := t.s.o.Store.View(func(v controlstore.View) {
		w = wordOf(v, from)
		for id := range clusters {
			// A record that does not read says nothing of its Node.
			if n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, id); ok && err == nil && w.scope.Has(n.Cluster) {
				clusters[id] = n.Cluster
			}
		}
		keepAdmitted(v, signers)
	}); err != nil {
		return err
	}
	if err := w.known(); err != nil {
		return err
	}
	if _, err := ulid.Parse(r.Instance); err != nil {
		return &relayError{why: whyForm, err: errcode.Errorf(controlstream.CodeNoLeader, "the report does not name the relay's start")}
	}
	r.clusters, _ = w.scope.Clusters()
	limit := t.s.clk.Now().Add(maxAhead)
	for i := range r.nodes {
		if n := &r.nodes[i]; clusters[n.Status.NodeID] != "" {
			who, known := signers[i]
			t.acknowledges(from, n, who, known)
		}
	}
	r.nodes = keep(t, from, r.nodes, func(n *nodeReport) string {
		if n.Status.Cluster = clusters[n.Status.NodeID]; n.Status.Cluster == "" {
			return whyCluster
		}
		if n.cutAhead(limit) {
			t.drop(from, catalog.FeedDropReport, whyAhead)
		}
		return n.hold()
	})
	r.beats = keep(t, from, r.beats, func(b *beatReport) string {
		if clusters[b.NodeID] == "" {
			return whyCluster
		}
		return b.hold()
	})
	r.Events = keep(t, from, r.Events, func(e *event) string {
		if e.Cluster = clusters[e.NodeID]; e.Cluster == "" {
			return whyCluster
		}
		return e.hold()
	})
	return nil
}

// keep returns the items of a relay's report that the leader takes, and drops the
// others. hold writes an item in the form that the leader takes, or returns why it
// takes none of it.
func keep[T any](t *term, from controlstore.PeerIdentity, items []T, hold func(*T) string) []T {
	out := items[:0]
	for i := range items {
		if why := hold(&items[i]); why != "" {
			t.drop(from, catalog.FeedDropReport, why)
			continue
		}
		out = append(out, items[i])
	}
	return out
}

// intervalOf holds the heartbeat interval that a relay says it told a Node, in
// milliseconds, to what one tells: the leader judges the Node's silence by it.
func intervalOf(told int64) int64 { return min(max(told, 1), milli(maxInterval)) }

// cutAhead takes the times after limit out of a status, and reports whether there
// was one. The leader records when a re-hash failed and orders a re-delivery after
// the last one that a Node acknowledged: with a time of the far future it would act
// on no later failure, and the relay would be gone long before.
func (n *nodeReport) cutAhead(limit time.Time) bool {
	st, cut := &n.Status, false
	if st.RehashFailedAt.After(limit) {
		st.RehashFailedAt, st.RehashFailures, cut = time.Time{}, 0, true
	}
	if st.RedeliveredAt.After(limit) {
		st.RedeliveredAt, cut = time.Time{}, true
	}
	return cut
}

// hold holds a Node's status to what a replica keeps of the Node's messages.
func (n *nodeReport) hold() string {
	n.Interval = intervalOf(n.Interval)
	st := &n.Status
	st.BinaryVersion = versionOf(st.BinaryVersion)
	st.RehashFailures = min(st.RehashFailures, math.MaxInt32)
	_, levels := levelsOf(st.SchemaLevels)
	_, active := keyIDOf("activeSigningKeyId", st.ActiveSigningKeyID)
	_, lkg := keyIDOf("lkgSigningKeyId", st.LKGSigningKeyID)
	served, cut, keys := servedOf(st.RevokedKeysServed)
	if errors.Join(levels, active, lkg, keys, checkCounters(st.Counters)) != nil || st.RehashFailures < 0 {
		return whyForm
	}
	st.RevokedKeysServed, st.RevokedKeysCut = served, st.RevokedKeysCut || cut
	switch st.Delivery {
	case fleet.DeliverySettled, fleet.DeliveryPending, fleet.DeliverySent, fleet.DeliveryLagging:
	default:
		return whyForm
	}
	if st.Nack != nil {
		if !errcode.Valid(st.Nack.Code) || st.Nack.Count < 0 {
			return whyForm
		}
		st.Nack.Detail = nodeText(st.Nack.Detail)
	}
	return ""
}

// hold holds a heartbeat to what a replica keeps of the Node's messages.
func (b *beatReport) hold() string {
	b.Interval = intervalOf(b.Interval)
	if checkCounters(b.Counters) != nil {
		return whyForm
	}
	return ""
}

// hold holds an event to what a replica keeps of the Node's messages.
func (e *event) hold() string {
	known := e.Kind == eventNack || e.Kind == eventRehash || e.Kind == eventAck
	if !known || !errcode.Valid(e.Code) || e.Digest != "" && !signed.IsDigest(e.Digest) {
		return whyForm
	}
	e.Detail = clean(e.Detail, maxEventDetail)
	return ""
}
