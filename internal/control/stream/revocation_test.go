// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// revocationFeed is a revocation feed the test writes: the Clusters share
// its entries, each with a mark of its own.
type revocationFeed struct {
	d *deployment

	mu      sync.Mutex
	entries []feedEntry
	// horizon is the sequence below which a Node is given the whole feed.
	horizon  uint64
	marks    map[string]signed.Envelope
	covering map[controlstore.Digest]uint64
	changed  chan struct{}
}

// feedEntry is an entry that stands for the sequences seq to through.
type feedEntry struct {
	seq, through uint64
	item         json.RawMessage
	env          signed.Envelope
}

func newFeed() *revocationFeed {
	return &revocationFeed{marks: map[string]signed.Envelope{}, covering: map[controlstore.Digest]uint64{}, changed: make(chan struct{})}
}

// Since implements fleet.Revocations.
func (f *revocationFeed) Since(cluster string, seq uint64) ([]signed.Envelope, signed.Envelope, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mark, ok := f.marks[cluster]
	if !ok {
		return nil, signed.Envelope{}, false
	}
	var out []signed.Envelope
	for _, e := range f.entries {
		if seq < f.horizon || e.through > seq {
			out = append(out, e.env)
		}
	}
	return out, mark, true
}

// Covering implements fleet.Revocations.
func (f *revocationFeed) Covering(_ string, d controlstore.Digest) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.covering[d]
}

// Changed implements fleet.Revocations.
func (f *revocationFeed) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}

// change announces a change made under f.mu.
func (f *revocationFeed) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
	close(f.changed)
	f.changed = make(chan struct{})
}

// sign signs an object with the active online key.
func (f *revocationFeed) sign(content any) signed.Envelope {
	t := f.d.t
	t.Helper()
	return must(signed.Sign(context.Background(), must(f.d.replicas[0].keys.Signer())(t), content))(t)
}

// entry signs the entry of a sequence, which stands for every one up to
// through when it is a collected run.
func (f *revocationFeed) entry(seq, through uint64, item map[string]any) feedEntry {
	f.d.t.Helper()
	e := feedEntry{seq: seq, through: through, item: must(json.Marshal(item))(f.d.t)}
	e.env = f.sign(map[string]any{"cluster": prod, "storeEpoch": signed.TimeOf(f.d.epoch), "sequence": seq, "item": e.item})
	return e
}

// run is the item of a collected run.
func run(through uint64) map[string]any {
	return map[string]any{"type": "collected", "through": through}
}

// end returns the feed's last sequence.
func (f *revocationFeed) end() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.entries); n > 0 {
		return f.entries[n-1].through
	}
	return 0
}

// marked signs the mark of a feed that ends at a sequence now.
func (f *revocationFeed) marked(cluster string, seq uint64) signed.Envelope {
	f.d.t.Helper()
	return f.sign(map[string]any{"cluster": cluster, "storeEpoch": signed.TimeOf(f.d.epoch), "sequence": seq, "issueTime": signed.Time{Time: f.d.clk.Now()}})
}

// mark issues a high-water mark of every entry now.
func (f *revocationFeed) mark(clusters ...string) {
	f.d.t.Helper()
	seq := f.end()
	for _, c := range clusters {
		m := f.marked(c, seq)
		f.change(func() { f.marks[c] = m })
	}
}

// put replaces the feed's entries, with their mark.
func (f *revocationFeed) put(horizon uint64, entries ...feedEntry) {
	f.d.t.Helper()
	mark := f.marked(prod, entries[len(entries)-1].through)
	f.change(func() { f.entries, f.horizon, f.marks[prod] = entries, max(f.horizon, horizon), mark })
}

// revoke appends entries padded to size bytes, with their mark.
func (f *revocationFeed) revoke(n, size int) {
	f.d.t.Helper()
	seq, entries := f.end(), slices.Clone(f.entries)
	for range n {
		seq++
		entries = append(entries, f.entry(seq, seq, map[string]any{"type": "basic", "username": strings.Repeat("a", size)}))
	}
	f.put(0, entries...)
}

// begin appends a run of sequences that were collected, up to through: a
// Node that has not seen all of them is given the whole feed.
func (f *revocationFeed) begin(through uint64) {
	f.d.t.Helper()
	f.put(through, append(slices.Clone(f.entries), f.entry(f.end()+1, through, run(through)))...)
}

// resign signs every entry anew with the active key, as the leader does when
// the key or the storeEpoch changed.
func (f *revocationFeed) resign() {
	f.d.t.Helper()
	entries := make([]feedEntry, len(f.entries), len(f.entries)+1)
	for i, e := range f.entries {
		var item map[string]any
		if err := json.Unmarshal(e.item, &item); err != nil {
			f.d.t.Fatal(err)
		}
		entries[i] = f.entry(e.seq, e.through, item)
	}
	next := f.end() + 1
	f.put(next, append(entries, f.entry(next, next, run(next)))...)
}

// cover makes a Revision need an acknowledged sequence.
func (f *revocationFeed) cover(digest controlstore.Digest, seq uint64) {
	f.change(func() { f.covering[digest] = seq })
}

// fed deploys replicas with one feed.
func fed(t *testing.T, replicas int) (*deployment, *revocationFeed) {
	t.Helper()
	f := newFeed()
	d := deploy(t, options{replicas: replicas, revocations: f})
	f.d = d
	return d, f
}

// revoked is a RevocationUpdate a Node read: the sequences of its entries,
// with the last one each stands for, and its mark.
type revoked struct {
	nonce            []byte
	entries, through []uint64
	mark             signed.HighWaterMark
}

// revocation receives a RevocationUpdate and verifies it as a Node does.
func (l *link) revocation() revoked {
	t := l.n.d.t
	t.Helper()
	return l.verified(l.revocations())
}

// verified verifies the signatures of a RevocationUpdate.
func (l *link) verified(m *controlv1.RevocationUpdate) revoked {
	t := l.n.d.t
	t.Helper()
	online := l.n.d.online()
	out := revoked{nonce: m.GetNonce()}
	for _, e := range m.GetEntries() {
		var entry signed.RevocationEntry
		if err := signed.Open(must(controlstream.Envelope(e))(t), online, &entry); err != nil {
			t.Fatalf("a revocation entry: %v", err)
		}
		var item struct {
			Through uint64 `json:"through"`
		}
		if err := json.Unmarshal(entry.Item, &item); err != nil {
			t.Fatal(err)
		}
		out.entries, out.through = append(out.entries, entry.Sequence), append(out.through, max(entry.Sequence, item.Through))
	}
	if err := signed.Open(must(controlstream.Envelope(m.GetHighWaterMark()))(t), online, &out.mark); err != nil || out.mark.Cluster != l.n.id.Cluster {
		t.Fatalf("the mark %+v: %v", out.mark, err)
	}
	return out
}

// signedAck returns the Ack of a RevocationUpdate that a key signs.
func (n *scripted) signedAck(nonce, over []byte, seq uint64, key *ecdsa.PrivateKey) *controlv1.StreamRequest {
	n.d.t.Helper()
	env := must(signed.Sign(context.Background(), signed.KeySigner{Key: key}, signed.RevocationAck{Nonce: over, Sequence: seq}))(n.d.t)
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: nonce, Signature: controlstream.Signed(env)}}}
}

// hold has the Node take an update whole and acknowledge it, as a Node does:
// no entry may leave a sequence out, and the Ack signs the sequence of the
// mark, also while more entries are to come.
func (l *link) hold(u revoked) {
	l.n.d.t.Helper()
	for i, seq := range u.entries {
		if seq > l.n.revocation+1 {
			l.n.d.t.Fatalf("entry %d after %d", seq, l.n.revocation)
		}
		l.n.revocation = max(l.n.revocation, u.through[i])
	}
	l.send(l.n.signedAck(u.nonce, u.nonce, u.mark.Sequence, l.n.key))
}

// acknowledged waits until a replica knows the sequence a Node holds.
func (r *replica) acknowledged(n *scripted, seq uint64) {
	r.d.t.Helper()
	r.waitStatus(n, fmt.Sprintf("revocation %d to be acknowledged", seq), func(st fleet.NodeStatus) bool { return st.RevocationSeq == seq })
}

// TestRevocations: a Node is sent the entries after the sequence it holds
// with the newest mark, then each new one as it is revoked, then the marks
// between them, and what it holds counts once its Ack verifies.
func TestRevocations(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	l.quiet() // The Cluster has no mark yet.
	f.revoke(3, 10)
	u := l.revocation()
	if !slices.Equal(u.entries, []uint64{1, 2, 3}) || u.mark.Sequence != 3 {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.quiet()
	if st := r.status(n); st.RevocationSeq != 0 {
		t.Errorf("the replica counts %d before the Ack", st.RevocationSeq)
	}
	l.hold(u)
	r.acknowledged(n, 3)

	f.revoke(1, 10)
	if u = l.revocation(); !slices.Equal(u.entries, []uint64{4}) || u.mark.Sequence != 4 {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	r.acknowledged(n, 4)

	d.clk.Advance(controlstream.MarkInterval)
	f.mark(prod, other)
	if u = l.revocation(); len(u.entries) != 0 || u.mark.Sequence != 4 || !u.mark.IssueTime.Equal(d.clk.Now()) {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	// Another Cluster's mark is not the Node's.
	f.mark(other)
	l.quiet()
}

// TestRestoreHoldWithholdsRevocations: while a restore waits for its
// confirmation a Node is sent neither the feed nor a mark, so it keeps the
// entries the backup lacks until an operator has added them again.
func TestRestoreHoldWithholdsRevocations(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(2, 10)
	d.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: d.clk.Now(), Reason: backup.HoldReasonRestore})
	n := d.node(prod)
	n.revocation = 3 // What the Node took before the restore.
	l := n.open(r)
	l.quiet()
	d.clk.Advance(controlstream.MarkInterval)
	f.mark(prod)
	l.quiet()

	f.revoke(1, 10)
	l.quiet()
	d.remove(backup.BucketRecovery, backup.KeyHold)
	u := l.revocation()
	if u.mark.Sequence != 3 {
		t.Fatalf("after the hold the Node gets %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	r.acknowledged(n, 3)
}

// TestRevocationsResume: a Node that comes back is sent only what it lacks,
// and the mark even when it lacks nothing, so its new replica learns what
// it holds.
func TestRevocationsResume(t *testing.T) {
	d, f := fed(t, 2)
	f.revoke(5, 10)
	n := d.node(prod)
	n.revocation = 3
	l := n.open(d.replicas[0])
	u := l.revocation()
	if !slices.Equal(u.entries, []uint64{4, 5}) {
		t.Fatalf("got %v, want 4 and 5", u.entries)
	}
	l.hold(u)
	d.replicas[0].acknowledged(n, 5)
	// A report's way counts into the age of the streams it names, so it must
	// not be under way when the clock moves.
	waitFor(t, "the leader to know the stream", func() bool { return d.leader.known(n).Replica == d.replicas[0].id })
	d.clk.Advance(time.Second)
	l = n.open(d.replicas[1])
	if u = l.revocation(); len(u.entries) != 0 || u.mark.Sequence != 5 {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	d.replicas[1].acknowledged(n, 5)
}

// TestRevocationsInBatches: entries past what a message holds follow one
// update after another, each once the one before is acknowledged.
func TestRevocationsInBatches(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(5, 300<<10)
	n := d.node(prod)
	l := n.open(r)
	var sizes []int
	for n.revocation < 5 {
		u := l.revocation()
		if len(u.entries) == 0 || u.mark.Sequence != 5 {
			t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
		}
		l.quiet()
		sizes = append(sizes, len(u.entries))
		l.hold(u)
		// The Ack signs the mark's sequence, but the Node holds no more than
		// it was sent.
		r.acknowledged(n, u.entries[len(u.entries)-1])
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) && !slices.Equal(sizes, []int{3, 2}) {
		t.Errorf("updates of %v entries", sizes)
	}
}

// TestCollectedRevocations: an entry that stands for a run of collected
// sequences takes the Node to the end of the run, so the feed that ends with
// one is not sent again, and what follows it is sent alone.
func TestCollectedRevocations(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.begin(1000)
	n := d.node(prod)
	l := n.open(r)
	u := l.revocation()
	if !slices.Equal(u.entries, []uint64{1}) || u.mark.Sequence != 1000 {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	r.acknowledged(n, 1000)
	l.quiet()
	f.revoke(1, 10)
	if u = l.revocation(); !slices.Equal(u.entries, []uint64{1001}) {
		t.Fatalf("got %v, want 1001 alone", u.entries)
	}
	l.hold(u)
	r.acknowledged(n, 1001)
	l.quiet()
}

// TestWholeFeed: a Node that may have missed what was collected gets the
// whole feed, each entry once, in updates that carry the mark the feed was
// read with. What is revoked meanwhile follows, and a Revision an entry
// covers waits for that entry.
func TestWholeFeed(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(8, 300<<10)
	// The entries 2 and 3 were collected, and an entry that removed one of
	// them at 7: a Node that ends before that one could not tell.
	f.put(7, f.entries[0], f.entry(2, 3, run(3)), f.entries[3], f.entries[4], f.entries[5], f.entry(7, 7, run(7)), f.entries[7])
	digest := d.revision(upstream("orders", "v1", 10))
	f.cover(digest, 8)
	ref := d.deliver(prod, digest)
	n := d.node(prod)
	n.revocation = 6
	l := n.open(r)
	u := l.revocation()
	read := u.mark
	d.clk.Advance(time.Second)
	f.revoke(1, 10)
	var got []uint64
	updates := 0
	for ; len(got) < 7; updates++ {
		if updates > 0 {
			u = l.revocation()
		}
		if u.mark != read {
			t.Errorf("update %d carries the mark %+v, want %+v", updates, u.mark, read)
		}
		got = append(got, u.entries...)
		l.quiet()
		l.hold(u)
	}
	if !slices.Equal(got, []uint64{1, 2, 4, 5, 6, 7, 8}) || updates < 2 {
		t.Errorf("%d updates of the entries %v", updates, got)
	}
	if u = l.revocation(); !slices.Equal(u.entries, []uint64{9}) || u.mark.Sequence != 9 {
		t.Fatalf("got %v and the mark %+v, want 9", u.entries, u.mark)
	}
	l.ack(l.take())
	l.hold(u)
	r.settled(n, ref)
	r.acknowledged(n, 9)
	l.quiet()
}

// TestRevocationsOfALaggingReplica: a Node that holds more of the feed than
// its replica is sent the replica's mark alone, whose Ack is complete, and
// what follows its own sequence once the replica caught up.
func TestRevocationsOfALaggingReplica(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(3, 10)
	n := d.node(prod)
	n.revocation = 5
	l := n.open(r)
	u := l.revocation()
	if len(u.entries) != 0 || u.mark.Sequence != 3 {
		t.Fatalf("got %v and the mark %+v", u.entries, u.mark)
	}
	l.hold(u)
	r.acknowledged(n, 3)
	d.clk.Advance(controlstream.MarkInterval)
	l.quiet()
	f.revoke(3, 10)
	if u = l.revocation(); !slices.Equal(u.entries, []uint64{6}) || u.mark.Sequence != 6 {
		t.Fatalf("got %v and the mark %+v, want 6", u.entries, u.mark)
	}
	l.hold(u)
	r.acknowledged(n, 6)
}

// TestUnreadableFeed: a feed that does not read is logged once and reaches
// no Node, whose stream goes on.
func TestUnreadableFeed(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(1, 10)
	broken := feedEntry{seq: 2, through: 2, env: f.sign(map[string]any{"sequence": 2, "item": "a"})}
	f.put(0, f.entries[0], broken)
	n := d.node(prod)
	l := n.open(r)
	l.quiet()
	f.mark(prod)
	l.quiet()
	if got := strings.Count(r.logs.text(), "the revocation feed does not read"); got != 1 {
		t.Errorf("logged %d times", got)
	}
	f.put(0, f.entries[0], f.entry(2, 2, map[string]any{"type": "basic", "username": "a"}))
	l.hold(l.revocation())
	r.acknowledged(n, 2)
}

// TestRevocationsPassTheConfiguration: an update goes out while an
// assignment waits for its Ack, and an assignment while an update does.
func TestRevocationsPassTheConfiguration(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	got := l.take()
	f.revoke(1, 10)
	u := l.revocation()
	l.ack(got)
	r.settled(n, first)
	second := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	l.ack(l.take())
	r.settled(n, second)
	l.hold(u)
	r.acknowledged(n, 1)
}

// TestRevocationsUnanswered: an update without an Ack goes out again after
// a minute, from where it started, and a late Ack of the first one changes
// nothing.
func TestRevocationsUnanswered(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	f.revoke(2, 10)
	first := l.revocation()
	l.sync()
	l.until(d.clk.Now().Add(controlstream.AckTimeout - time.Second))
	d.clk.Advance(time.Second)
	second := l.revocation()
	if !slices.Equal(second.entries, []uint64{1, 2}) || bytes.Equal(first.nonce, second.nonce) {
		t.Fatalf("got %v again, want 1 and 2 under a new nonce", second.entries)
	}
	n.revocation = 2
	l.send(n.signedAck(first.nonce, first.nonce, 2, n.key))
	l.quiet()
	if st := r.status(n); st.RevocationSeq != 0 {
		t.Errorf("a stale nonce counts: %d", st.RevocationSeq)
	}
	l.send(n.signedAck(second.nonce, second.nonce, 2, n.key))
	r.acknowledged(n, 2)
}

// TestForgedRevocationAck: an Ack counts only with the Node's signature over
// its nonce, whatever a relay or a replica makes of it; the first that does
// not verify is audited.
func TestForgedRevocationAck(t *testing.T) {
	d, f := fed(t, 2)
	r := d.replicas[1]
	n := d.node(prod)
	digest := d.revision(upstream("orders", "v1", 10))
	f.cover(digest, 2)
	ref := d.deliver(prod, digest)
	l := n.open(r)
	f.revoke(2, 10)
	u := l.revocation()
	unsigned := &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: u.nonce}}}
	for _, m := range []*controlv1.StreamRequest{unsigned, n.signedAck(u.nonce, u.nonce, 2, newKey(t)), n.signedAck(u.nonce, nonce(), 2, n.key)} {
		l.send(m)
		l.quiet()
	}
	if st := r.status(n); st.RevocationSeq != 0 || st.Delivery != fleet.DeliveryPending {
		t.Errorf("a forged Ack counts: %+v", st)
	}
	d.gathered(1)
	waitFor(t, "the audit entry", func() bool { return len(d.audits(audit.ActionSignatureFailed)) == 1 })
	if e := d.audits(audit.ActionSignatureFailed)[0]; !strings.Contains(e.Target, "1 reports") || !strings.Contains(e.Target, n.id.NodeID) || e.Result != audit.ResultFailure {
		t.Errorf("audited %+v", e)
	}
	n.revocation = 2
	l.send(n.signedAck(u.nonce, u.nonce, 2, n.key))
	l.ack(l.take())
	r.settled(n, ref)
	for kind, code := range map[string]string{nackTransient: codeSignature, nackDeterministic: codeSignature} {
		if got, ok := d.leader.series(catalog.ControlNacksTotal, prod, kind, code); ok && got != 0 {
			t.Errorf("%v NACKs were counted for an Ack", got)
		}
	}
}

// TestRevocationSequenceIsBounded: a Node holds no more than it was sent,
// whatever it signs, and is sent again after ten seconds what it says it
// lacks.
func TestRevocationSequenceIsBounded(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	f.revoke(3, 10)
	u := l.revocation()
	l.send(n.signedAck(u.nonce, u.nonce, 99, n.key))
	r.acknowledged(n, 3)

	f.revoke(2, 10)
	u = l.revocation()
	n.revocation = 4
	l.send(n.signedAck(u.nonce, u.nonce, 4, n.key))
	r.acknowledged(n, 4)
	l.quiet()
	d.clk.Advance(controlstream.MarkInterval)
	if u = l.revocation(); !slices.Equal(u.entries, []uint64{5}) {
		t.Fatalf("got %v, want 5", u.entries)
	}
	l.hold(u)
	r.acknowledged(n, 5)
}

// TestNodeLostRevocations: a Node that says it holds less than it
// acknowledged is sent the entries again.
func TestNodeLostRevocations(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	f.revoke(3, 10)
	l.hold(l.revocation())
	r.acknowledged(n, 3)
	n.revocation = 1
	l.beat()
	u := l.revocation()
	if !slices.Equal(u.entries, []uint64{2, 3}) {
		t.Fatalf("got %v, want 2 and 3", u.entries)
	}
	l.reply()
	l.hold(u)
	r.acknowledged(n, 3)
}

// TestCoveringHoldsTheAssignment: a Revision that holds a revoked API key
// reaches a Node only once it acknowledged the entry, on this stream, with
// its signature.
func TestCoveringHoldsTheAssignment(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n, m := d.node(prod), d.node(prod)
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	l := n.open(r)
	l.ack(l.take())
	r.settled(n, first)
	digest := d.revision(upstream("orders", "v2", 10))
	f.revoke(1, 10)
	f.cover(digest, 1)
	u := l.revocation()
	ref := d.deliver(prod, digest)
	r.waitStatus(n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == ref && st.Delivery == fleet.DeliveryPending })
	l.quiet()
	l.hold(u)
	l.ack(l.take())
	r.settled(n, ref)

	// What a Hello claims is not enough.
	m.revocation = 1
	l = m.open(r)
	u = l.revocation()
	l.quiet()
	l.hold(u)
	l.ack(l.take())
	r.settled(m, ref)
}

// TestRenewedKeySignsTheAck: a Node signs with the key of the certificate it
// renewed on the stream as soon as it holds it.
func TestRenewedKeySignsTheAck(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	next := newKey(t)
	l.askRenewal(next)
	l.renewed(next)
	f.revoke(1, 10)
	u := l.revocation()
	l.send(n.signedAck(u.nonce, u.nonce, 1, next))
	r.acknowledged(n, 1)
}
