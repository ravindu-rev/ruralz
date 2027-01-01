// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// scripted is a Node a test plays: an identity, and what it runs.
type scripted struct {
	d    *deployment
	id   nodecert.Identity
	key  *ecdsa.PrivateKey
	cert *tls.Certificate

	// ref is the assignment the Node runs, content its Revision and fence
	// the highest assignment it accepted.
	ref     fleet.AssignmentRef
	content []byte
	fence   controlstore.Fence
	// anchor is the version of its anchor set and revocation the sequence
	// it holds.
	anchor, revocation uint64
}

// node returns an enrolled Node that trusts the deployment and runs
// nothing.
func (d *deployment) node(cluster string) *scripted {
	d.t.Helper()
	n := d.stranger(cluster)
	d.enroll(n)
	d.view(func(v controlstore.View) {
		if set, ok := v.AnchorSet(); ok {
			n.anchor = set.Version
		}
	})
	return n
}

// stranger returns a Node with a certificate that no record names.
func (d *deployment) stranger(cluster string) *scripted {
	d.t.Helper()
	n := &scripted{d: d, id: nodecert.Identity{Cluster: cluster, NodeID: newNodeID(d.t)}, key: newKey(d.t)}
	n.cert = n.issue(n.key)
	return n
}

// issue returns a certificate of the Node for a key.
func (n *scripted) issue(key *ecdsa.PrivateKey) *tls.Certificate {
	n.d.t.Helper()
	leaf := must(n.d.replicas[0].ca.IssueNode(must(nodecert.Request(key))(n.d.t), n.id))(n.d.t)
	return &tls.Certificate{Certificate: [][]byte{leaf.Raw}, Leaf: leaf, PrivateKey: key}
}

// enroll commits the Node's record as an enrollment does.
func (d *deployment) enroll(n *scripted) {
	d.t.Helper()
	d.put(fleet.BucketNodes, n.id.NodeID, n.recordFor(n.cert))
}

// recordFor returns the Node's record with one certificate.
func (n *scripted) recordFor(cert *tls.Certificate) fleet.Node {
	return fleet.Node{
		ID: n.id.NodeID, Cluster: n.id.Cluster, Environment: live, Admission: "test", EnrolledAt: n.d.clk.Now(),
		Serials: []string{cert.Leaf.SerialNumber.Text(16)}, NotAfter: cert.Leaf.NotAfter,
	}
}

// hello returns the Hello of the Node as it is.
func (n *scripted) hello() *controlv1.Hello {
	h := &controlv1.Hello{
		BinaryVersion: "0.2.0", SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 2},
		StoreEpoch: controlstream.Timestamp(n.fence.Epoch), AssignmentSeq: n.fence.Seq,
		AnchorSetVersion: controlstream.Timestamp(n.anchor), RevocationSeq: n.revocation,
	}
	if !n.ref.Digest.IsZero() {
		h.ActiveDigest, h.LkgDigest = n.ref.Digest.String(), n.ref.Digest.String()
	}
	return h
}

// link is one stream of a Node.
type link struct {
	n *scripted
	// cert is the certificate that the stream presented.
	cert *tls.Certificate
	conn controlstream.ClientStream
	in   chan received
}

// received is what a stream gave.
type received struct {
	m   *controlv1.StreamResponse
	err error
}

// open opens a stream to a replica and closes it with the test.
func (n *scripted) open(r *replica) *link { return n.openWith(r, n.hello()) }

// openWith opens a stream with a Hello of the test's own.
func (n *scripted) openWith(r *replica, h *controlv1.Hello) *link {
	n.d.t.Helper()
	l, err := n.dial(r, h)
	if err != nil {
		n.d.t.Fatalf("open: %v", err)
	}
	return l
}

// dial opens a stream. Unlike the other helpers it may run on a goroutine of
// the test's own.
func (n *scripted) dial(r *replica, h *controlv1.Hello) (*link, error) {
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := r.client(n.cert).Open(ctx, h)
	if err != nil {
		cancel()
		return nil, err
	}
	l := &link{n: n, cert: n.cert, conn: conn, in: make(chan received)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			m, err := conn.Receive()
			select {
			case l.in <- received{m: m, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	n.d.t.Cleanup(func() {
		conn.Close()
		cancel()
		<-done
	})
	return l, nil
}

// next returns the stream's next message.
func (l *link) next() *controlv1.StreamResponse {
	t := l.n.d.t
	t.Helper()
	r := l.wait()
	if r.err != nil {
		t.Fatalf("the stream ended: %v", r.err)
	}
	return r.m
}

// wait returns what the stream gives next.
func (l *link) wait() received {
	t := l.n.d.t
	t.Helper()
	bound := time.NewTimer(waitBound)
	defer bound.Stop()
	select {
	case r := <-l.in:
		return r
	case <-bound.C:
		t.Fatal("timed out waiting for a message")
		return received{}
	}
}

// end skips the messages under way and returns why the stream ends, nil
// when it ends without an error.
func (l *link) end() error {
	l.n.d.t.Helper()
	for {
		if r := l.wait(); r.err != nil {
			if errors.Is(r.err, io.EOF) {
				return nil
			}
			return r.err
		}
	}
}

// refused checks that the stream ends with an RZ code.
func (l *link) refused(want string) {
	l.n.d.t.Helper()
	if err := l.end(); code(err) != want {
		l.n.d.t.Fatalf("the stream ended with %v, want %s", err, want)
	}
}

// want returns the stream's next message, which must be of one type.
func want[T comparable](l *link, what string, get func(*controlv1.StreamResponse) T) T {
	l.n.d.t.Helper()
	m := l.next()
	v := get(m)
	var zero T
	if v == zero {
		l.n.d.t.Fatalf("got %T, want a %s", m.GetMessage(), what)
	}
	return v
}

func (l *link) snapshot() *controlv1.Snapshot {
	l.n.d.t.Helper()
	return want(l, "Snapshot", (*controlv1.StreamResponse).GetSnapshot)
}

func (l *link) trust() *controlv1.TrustUpdate {
	l.n.d.t.Helper()
	return want(l, "TrustUpdate", (*controlv1.StreamResponse).GetTrustUpdate)
}

func (l *link) revocations() *controlv1.RevocationUpdate {
	l.n.d.t.Helper()
	return want(l, "RevocationUpdate", (*controlv1.StreamResponse).GetRevocationUpdate)
}

func (l *link) renewal() *controlv1.RenewResponse {
	l.n.d.t.Helper()
	return want(l, "RenewResponse", (*controlv1.StreamResponse).GetRenewResponse)
}

func (l *link) reply() *controlv1.HeartbeatReply {
	l.n.d.t.Helper()
	return want(l, "HeartbeatReply", (*controlv1.StreamResponse).GetHeartbeatReply)
}

// reconnected returns the Reconnect the stream ends with.
func (l *link) reconnected() *controlv1.Reconnect {
	t := l.n.d.t
	t.Helper()
	var last *controlv1.Reconnect
	for {
		r := l.wait()
		if r.err != nil {
			if !errors.Is(r.err, io.EOF) || last == nil {
				t.Fatalf("the stream ended with %v, want a Reconnect", r.err)
			}
			return last
		}
		last = r.m.GetReconnect()
	}
}

// send sends a message of the Node.
func (l *link) send(m *controlv1.StreamRequest) {
	l.n.d.t.Helper()
	if err := l.conn.Send(m); err != nil {
		l.n.d.t.Fatalf("send: %v", err)
	}
}

// delivery is an assignment a Node was sent.
type delivery struct {
	nonce     []byte
	delta     bool
	ops       int
	chunks    int
	ref       fleet.AssignmentRef
	promotion *signed.Promotion
	content   []byte
	// signature is the ID of the key that signed the Revision.
	signature string
}

// take receives an assignment, as a Snapshot or as a Delta to what the Node
// runs, and checks it as a Node does.
func (l *link) take() delivery {
	t := l.n.d.t
	t.Helper()
	m := l.next()
	if d := m.GetDelta(); d != nil {
		return l.patched(d)
	}
	first := m.GetSnapshot()
	if first == nil {
		t.Fatalf("got %T, want a Snapshot or a Delta", m.GetMessage())
	}
	return l.assembled(first)
}

// assembled receives the rest of a Snapshot.
func (l *link) assembled(first *controlv1.Snapshot) delivery {
	t := l.n.d.t
	t.Helper()
	out := l.opened(first.GetNonce(), first.GetAssignment(), first.GetSignature(), first.GetPromotion())
	out.content, out.chunks = bytes.Clone(first.GetChunk()), 1
	for uint64(len(out.content)) < first.GetTotalBytes() {
		s := l.snapshot()
		if !bytes.Equal(s.GetNonce(), first.GetNonce()) || s.GetOffset() != uint64(len(out.content)) || s.GetTotalBytes() != first.GetTotalBytes() {
			t.Fatalf("a chunk at %d of %d, want %d of %d", s.GetOffset(), s.GetTotalBytes(), len(out.content), first.GetTotalBytes())
		}
		if s.GetAssignment() != nil || s.GetSignature() != nil || s.GetPromotion() != nil {
			t.Fatal("a later chunk repeats the signed objects")
		}
		if len(s.GetChunk()) > controlstream.MaxChunkBytes {
			t.Fatalf("a chunk of %d bytes", len(s.GetChunk()))
		}
		out.content = append(out.content, s.GetChunk()...)
		out.chunks++
	}
	l.verify(out)
	return out
}

// patched applies a Delta.
func (l *link) patched(d *controlv1.Delta) delivery {
	t := l.n.d.t
	t.Helper()
	out := l.opened(d.GetNonce(), d.GetAssignment(), d.GetSignature(), d.GetPromotion())
	if d.GetBaseDigest() != l.n.ref.Digest.String() {
		t.Fatalf("a Delta from %s, want %s", d.GetBaseDigest(), l.n.ref.Digest)
	}
	ops := make([]delta.Op, len(d.GetOps()))
	for i, op := range d.GetOps() {
		ops[i] = delta.Op{Kind: op.GetKind(), Name: op.GetName(), Replace: op.GetReplace()}
	}
	out.delta, out.ops = true, len(ops)
	out.content = must(delta.Apply(l.n.content, ops))(t)
	l.verify(out)
	return out
}

// opened reads the signed objects of a message.
func (l *link) opened(nonce []byte, assignment, signature, promotion *controlv1.Signed) delivery {
	t := l.n.d.t
	t.Helper()
	online := l.n.d.online()
	var a signed.Assignment
	if err := signed.Open(must(controlstream.Envelope(assignment))(t), online, &a); err != nil {
		t.Fatalf("the assignment: %v", err)
	}
	var r signed.Revision
	if err := signed.Open(must(controlstream.Envelope(signature))(t), online, &r); err != nil {
		t.Fatalf("the Revision: %v", err)
	}
	if a.Cluster != l.n.id.Cluster || a.Environment != r.Environment || a.Digest != r.Digest {
		t.Fatalf("assignment %+v with Revision %+v", a, r)
	}
	out := delivery{nonce: nonce, signature: signature.GetKeyId(), ref: fleet.AssignmentRef{
		Epoch: must(a.StoreEpoch.Nanos())(t), Seq: a.AssignmentSeq, Digest: must(controlstore.ParseDigest(a.Digest))(t),
	}}
	if promotion != nil {
		out.promotion = new(signed.Promotion)
		if err := signed.Open(must(controlstream.Envelope(promotion))(t), online, out.promotion); err != nil {
			t.Fatalf("the promotion: %v", err)
		}
	}
	return out
}

// verify checks that an assignment's content hashes to its digest.
func (l *link) verify(d delivery) {
	l.n.d.t.Helper()
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: d.content}
	if o.Digest() != d.ref.Digest {
		l.n.d.t.Fatalf("the content hashes to %s, want %s", o.Digest(), d.ref.Digest)
	}
}

// online returns the online keys the anchor set lists.
func (d *deployment) online() map[string]*ecdsa.PublicKey {
	d.t.Helper()
	keys := map[string]*ecdsa.PublicKey{}
	for _, k := range must(d.anchorSet())(d.t).OnlineKeys {
		keys[k.KeyID] = must(k.Key())(d.t)
	}
	return keys
}

// anchorSet returns the accepted anchor set.
func (d *deployment) anchorSet() (signed.AnchorSet, error) {
	var set signed.AnchorSet
	var err error
	d.view(func(v controlstore.View) {
		a, _ := v.AnchorSet()
		var env signed.Envelope
		if env, err = signed.ParseEnvelope(a.Signed); err != nil {
			return
		}
		chain, _, cerr := d.replicas[0].rootChain(v)
		if cerr != nil {
			err = cerr
			return
		}
		set, err = chain.OpenAnchorSet(env)
	})
	return set, err
}

// ack acknowledges an assignment and has the Node run it.
func (l *link) ack(d delivery) {
	l.n.d.t.Helper()
	l.n.run(d)
	l.send(ackOf(d.nonce, d.ref))
}

// run makes the Node run an assignment.
func (n *scripted) run(d delivery) {
	n.ref, n.content, n.fence = d.ref, d.content, controlstore.Fence{Epoch: d.ref.Epoch, Seq: d.ref.Seq}
}

// ackOf returns the Ack of an assignment.
func ackOf(nonce []byte, ref fleet.AssignmentRef) *controlv1.StreamRequest {
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{
		Nonce: nonce, Digest: ref.Digest.String(), StoreEpoch: controlstream.Timestamp(ref.Epoch), AssignmentSeq: ref.Seq,
	}}}
}

// nackOf returns a Nack.
func nackOf(nonce []byte, digest, code string, deterministic bool, detail string) *controlv1.StreamRequest {
	class := controlv1.NackClass_NACK_CLASS_TRANSIENT
	if deterministic {
		class = controlv1.NackClass_NACK_CLASS_DETERMINISTIC
	}
	return &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Nack{Nack: &controlv1.Nack{Nonce: nonce, Digest: digest, Code: code, Class: class, Detail: detail}}}
}

// heartbeat returns the Heartbeat of the Node as it is.
func (n *scripted) heartbeat() *controlv1.Heartbeat {
	h := &controlv1.Heartbeat{SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 2}, Ready: true, RevocationSeq: n.revocation}
	if !n.ref.Digest.IsZero() {
		h.ActiveDigest, h.LkgDigest = n.ref.Digest.String(), n.ref.Digest.String()
	}
	return h
}

// beat sends the Node's Heartbeat.
func (l *link) beat() { l.beatWith(l.n.heartbeat()) }

// beatWith sends a Heartbeat of the test's own.
func (l *link) beatWith(h *controlv1.Heartbeat) {
	l.n.d.t.Helper()
	l.send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: h}})
}

// quiet checks that the stream has nothing to send: a Heartbeat's reply
// goes before configuration, so nothing came between two of them.
func (l *link) quiet() {
	l.n.d.t.Helper()
	for range 2 {
		l.sync()
	}
}

// status returns what a replica knows of a Node whose stream it holds.
func (r *replica) status(n *scripted) fleet.NodeStatus {
	st, _ := r.s.local.node(n.id.NodeID)
	return st
}

// known returns what fleet.Live says of a Node, on the leader what the
// replicas reported.
func (r *replica) known(n *scripted) fleet.NodeStatus {
	st, _ := r.s.Node(n.id.NodeID)
	return st
}

// waitStatus waits until a replica's status of a Node satisfies cond.
func (r *replica) waitStatus(n *scripted, what string, cond func(fleet.NodeStatus) bool) fleet.NodeStatus {
	r.d.t.Helper()
	var st fleet.NodeStatus
	waitFor(r.d.t, what, func() bool {
		st = r.status(n)
		return cond(st)
	})
	return st
}

// settled waits until a Node acknowledged an assignment and is owed nothing
// more.
func (r *replica) settled(n *scripted, ref fleet.AssignmentRef) fleet.NodeStatus {
	r.d.t.Helper()
	return r.waitStatus(n, "the assignment to settle", func(st fleet.NodeStatus) bool {
		return st.Acked == ref && st.Owed == ref && st.Delivery == fleet.DeliverySettled
	})
}

// sent waits until a replica started an assignment's ACK timeout.
func (r *replica) sent(n *scripted, ref fleet.AssignmentRef) {
	r.d.t.Helper()
	r.waitStatus(n, "the assignment to be sent", func(st fleet.NodeStatus) bool { return st.Owed == ref && st.Delivery == fleet.DeliverySent })
}

// unread returns how many of a Node's messages wait for its stream to
// handle them.
func (r *replica) unread(n *scripted) int {
	for _, x := range r.s.all() {
		if x.peer.NodeID == n.id.NodeID {
			x.mu.Lock()
			defer x.mu.Unlock()
			return len(x.inbox.items)
		}
	}
	return 0
}

// due waits until a goroutine waits for a time.
func (d *deployment) due(at time.Time) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBound)
	defer cancel()
	if err := d.clk.BlockUntilDue(ctx, at); err != nil {
		d.t.Fatalf("nothing waits for %s: %v", at, err)
	}
}

// serverCA returns the 8091 server CA's fingerprint.
func (d *deployment) serverCA() string {
	d.t.Helper()
	return pki.Fingerprint(must(d.replicas[0].ca.CA(pki.KindServer))(d.t))
}

// sync waits until the replica did what follows the last message it sent,
// such as starting the message's ACK timeout: the answer to a Heartbeat
// comes after it.
func (l *link) sync() {
	l.n.d.t.Helper()
	l.beat()
	l.reply()
}

// until lets the clock reach at, with a Heartbeat every ten seconds so the
// stream lives, while the replica has nothing else to say.
func (l *link) until(at time.Time) {
	l.n.d.t.Helper()
	clk := l.n.d.clk
	for left := at.Sub(clk.Now()); left > 0; left = at.Sub(clk.Now()) {
		clk.Advance(min(left, 10*time.Second))
		l.sync()
	}
}

// nack refuses a message as a Node that fails with a code does.
func (l *link) nack(d delivery, code string, deterministic bool) {
	l.n.d.t.Helper()
	l.send(nackOf(d.nonce, d.ref.Digest.String(), code, deterministic, "as the test says"))
}
