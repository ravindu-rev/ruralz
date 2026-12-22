// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
)

// pipe is a Node's stream in memory: the test is the Node. A Send blocks
// until the test takes the message, as with a full window.
type pipe struct {
	in  chan *controlv1.StreamRequest
	out chan *controlv1.StreamResponse
	// begun counts the Sends that started, the blocked one included.
	begun atomic.Int64
	stop  func()
	// stopped ends Receive, and gone the whole stream, as Abort does.
	stopped, gone chan struct{}
	abort         func()
}

// errGone is the end of an aborted pipe.
var errGone = errors.New("the stream was reset")

func newPipe() *pipe {
	p := &pipe{in: make(chan *controlv1.StreamRequest, 8), out: make(chan *controlv1.StreamResponse), stopped: make(chan struct{}), gone: make(chan struct{})}
	p.stop = sync.OnceFunc(func() { close(p.stopped) })
	p.abort = sync.OnceFunc(func() { close(p.gone) })
	return p
}

// Send gives a message to the test.
func (p *pipe) Send(m *controlv1.StreamResponse) error {
	p.begun.Add(1)
	select {
	case p.out <- m:
		return nil
	case <-p.gone:
		return errGone
	}
}

// Receive returns the test's next message, io.EOF once it closed in.
func (p *pipe) Receive() (*controlv1.StreamRequest, error) {
	select {
	case m, ok := <-p.in:
		if !ok {
			return nil, io.EOF
		}
		return m, nil
	case <-p.stopped:
	case <-p.gone:
	}
	return nil, errGone
}

// StopReceiving ends Receive.
func (p *pipe) StopReceiving() { p.stop() }

// Abort resets the stream.
func (p *pipe) Abort() { p.abort() }

// script is the Node of a fuzzed stream: it returns what the Node answers to
// a message, nil for nothing, and whether the Node ends its side after it.
type script func(sent *controlv1.StreamResponse) (answer *controlv1.StreamRequest, last bool)

// play runs a stream of a Node: the first messages, then what the script
// answers.
func (r *replica) play(ctx context.Context, n *scripted, answer script, first ...*controlv1.StreamRequest) error {
	p := newPipe()
	for _, m := range first {
		p.in <- m
	}
	done := make(chan error, 1)
	go func() { done <- r.s.Stream(ctx, n.peer(), p) }()
	last := false
	for {
		select {
		case m := <-p.out:
			if last {
				continue
			}
			var a *controlv1.StreamRequest
			if a, last = answer(m); a != nil {
				p.in <- a
			}
			if last {
				close(p.in)
			}
		case err := <-done:
			return err
		}
	}
}

// fuzzed is the deployment a fuzz target plays streams against: a Node is
// owed a Snapshot, and has the revocation window open.
type fuzzed struct {
	r   *replica
	ref fleet.AssignmentRef
	n   *scripted
}

func newFuzzed(f *testing.F) *fuzzed {
	d := deploy(f, options{})
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	d.promote(prod, ref.Digest)
	return &fuzzed{r: d.replicas[0], ref: ref, n: d.node(prod)}
}

// check runs a stream and checks what holds whatever a Node sends: the
// stream ends in one of the ways the protocol knows, and what the replica
// keeps of the Node fits a report. It returns the Node's status.
func (z *fuzzed) check(t *testing.T, answer script, first ...*controlv1.StreamRequest) (fleet.NodeStatus, error) {
	t.Helper()
	// The replica paces new streams by its clock.
	z.r.d.clk.Advance(10 * time.Millisecond)
	err := z.r.play(t.Context(), z.n, answer, first...)
	if err != nil && code(err) == "" && !errors.Is(err, controlstream.ErrMalformed) {
		t.Fatalf("the stream ended with %v, which a Node reads as an internal error", err)
	}
	z.r.s.local.mu.Lock()
	defer z.r.s.local.mu.Unlock()
	h := z.r.s.local.nodes[z.n.id.NodeID]
	if h == nil {
		// The leader confirmed that the stream ended, and knows the status.
		st, _ := z.r.s.Node(z.n.id.NodeID)
		return st, err
	}
	raw, encodeErr := encodeStatus(h, z.r.d.clk.Now())
	if encodeErr != nil || len(raw) > maxStatusBytes {
		t.Fatalf("the status takes %d bytes, %v", len(raw), encodeErr)
	}
	return h.st, err
}

// encoded returns a message's wire form.
func encoded(f *testing.F, m proto.Message) []byte {
	f.Helper()
	return must(proto.Marshal(m))(f)
}

// FuzzHello: whatever a Hello holds, the stream ends in a way the protocol
// knows, and only a Hello that names the accepted assignment counts as its
// Ack.
func FuzzHello(f *testing.F) {
	z := newFuzzed(f)
	epoch := controlstream.Timestamp(z.ref.Epoch)
	f.Add(encoded(f, &controlv1.Hello{}))
	f.Add(encoded(f, z.n.hello()))
	f.Add(encoded(f, &controlv1.Hello{ActiveDigest: z.ref.Digest.String(), StoreEpoch: epoch, AssignmentSeq: z.ref.Seq, BinaryVersion: "0.2.0", LastNonce: nonce()}))
	f.Add(encoded(f, &controlv1.Hello{ActiveDigest: digestText, StoreEpoch: epoch, AssignmentSeq: 9, AnchorSetVersion: epoch, RevocationSeq: 1 << 60}))
	f.Add(encoded(f, &controlv1.Hello{RetirementRecords: []*controlv1.Signed{wireSigned()}}))
	f.Add([]byte{0x32, 0x02, 0x08, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		h := new(controlv1.Hello)
		if proto.Unmarshal(b, h) != nil {
			return
		}
		// A Node owed nothing is sent nothing, so it asks twice, and takes
		// what comes between the two answers.
		replies := 0
		beat := request(&controlv1.Heartbeat{ActiveDigest: h.GetActiveDigest()})
		st, err := z.check(t, func(sent *controlv1.StreamResponse) (*controlv1.StreamRequest, bool) {
			if sent.GetHeartbeatReply() == nil {
				return nil, false
			}
			replies++
			if replies == 2 {
				return nil, true
			}
			return beat, false
		}, request(h), beat)
		if errors.Is(err, controlstream.ErrMalformed) {
			return
		}
		names := h.GetActiveDigest() == z.ref.Digest.String() && h.GetAssignmentSeq() == z.ref.Seq && h.GetStoreEpoch().AsTime().Equal(epoch.AsTime())
		if (st.Acked == z.ref) != names {
			t.Errorf("a Hello that names the assignment %v left it acknowledged as %+v", names, st.Acked)
		}
	})
}

// fuzzAnswer fuzzes one kind of message after the Hello, with the nonce of
// the configuration message sent or its own.
func fuzzAnswer(f *testing.F, z *fuzzed, seeds []proto.Message, check func(t *testing.T, m proto.Message, current bool, st fleet.NodeStatus, err error)) {
	f.Helper()
	for _, s := range seeds {
		f.Add(encoded(f, s), true)
		f.Add(encoded(f, s), false)
	}
	kind := seeds[0]
	hello := request(z.n.hello())
	f.Fuzz(func(t *testing.T, b []byte, current bool) {
		m := kind.ProtoReflect().New().Interface()
		if proto.Unmarshal(b, m) != nil {
			return
		}
		st, err := z.check(t, func(sent *controlv1.StreamResponse) (*controlv1.StreamRequest, bool) {
			nonce := sent.GetSnapshot().GetNonce()
			if nonce == nil {
				return nil, false
			}
			switch m := m.(type) {
			case *controlv1.Ack:
				if current {
					m.Nonce = nonce
				}
			case *controlv1.Nack:
				if current {
					m.Nonce = nonce
				}
			}
			return request(m), true
		}, hello)
		check(t, m, current, st, err)
	})
}

// FuzzAck: only an Ack with the message's nonce and assignment settles it.
func FuzzAck(f *testing.F) {
	z := newFuzzed(f)
	right := ackOf(nonce(), z.ref).GetAck()
	fuzzAnswer(f, z, []proto.Message{
		right, &controlv1.Ack{}, &controlv1.Ack{Nonce: nonce(), Digest: digestText},
		&controlv1.Ack{Nonce: nonce(), Digest: z.ref.Digest.String(), StoreEpoch: &timestamppb.Timestamp{Seconds: 1 << 60}},
		&controlv1.Ack{Nonce: nonce(), Signature: wireSigned()},
	}, func(t *testing.T, m proto.Message, current bool, st fleet.NodeStatus, err error) {
		a := m.(*controlv1.Ack)
		settles := current && err == nil
		if settles && (a.GetDigest() != z.ref.Digest.String() || a.GetAssignmentSeq() != z.ref.Seq) {
			t.Errorf("Ack %v settled assignment %+v", a, z.ref)
		}
		if (st.Acked == z.ref) != settles {
			t.Errorf("Ack %v with the nonce %v left %+v acknowledged, %v", a, current, st.Acked, err)
		}
	})
}

// FuzzNack: a Nack never settles an assignment, and only one with the
// message's nonce counts against it.
func FuzzNack(f *testing.F) {
	z := newFuzzed(f)
	fuzzAnswer(f, z, []proto.Message{
		&controlv1.Nack{Nonce: nonce(), Code: codeSignature, Class: controlv1.NackClass_NACK_CLASS_DETERMINISTIC, Detail: "x"},
		&controlv1.Nack{Code: codeDigest, Digest: digestText}, &controlv1.Nack{Nonce: nonce(), Code: codeDigest, Class: 77, Detail: "\x00\u0085"}, &controlv1.Nack{},
	}, func(t *testing.T, m proto.Message, current bool, st fleet.NodeStatus, err error) {
		if st.Acked != (fleet.AssignmentRef{}) {
			t.Errorf("Nack %v acknowledged %+v", m, st.Acked)
		}
		if (st.Nack != nil) != (current && err == nil) {
			t.Errorf("Nack %v with the nonce %v left %+v, %v", m, current, st.Nack, err)
		}
	})
}

// FuzzHeartbeat: whatever a Heartbeat says, the Node's status stays within
// its bounds and no assignment settles by it.
func FuzzHeartbeat(f *testing.F) {
	z := newFuzzed(f)
	served := &controlv1.Heartbeat{}
	for range 40 {
		served.RevokedKeysServed = append(served.RevokedKeysServed, &controlv1.ServedKey{Issuer: string(make([]byte, 1000)), Kid: "\"\\"})
	}
	fuzzAnswer(f, z, []proto.Message{
		z.n.heartbeat(), served, &controlv1.Heartbeat{SchemaLevels: levels(maxLevels), RevocationSeq: 1 << 63},
		&controlv1.Heartbeat{ActiveDigest: digestText, RolloutCounters: map[string]*controlv1.RolloutCounters{"r": {Requests: 1 << 63}, "s": nil}},
	}, func(t *testing.T, m proto.Message, _ bool, st fleet.NodeStatus, _ error) {
		if st.Acked != (fleet.AssignmentRef{}) || len(st.SchemaLevels) > maxLevels || len(st.Counters) > maxCounted {
			t.Errorf("Heartbeat %v left %+v", m, st)
		}
	})
}

// FuzzRenewRequest: a certificate is renewed only for a CSR that signs an
// ECDSA P-256 key, and any other ends the stream as malformed.
func FuzzRenewRequest(f *testing.F) {
	z := newFuzzed(f)
	fuzzAnswer(f, z, []proto.Message{
		&controlv1.RenewRequest{Csr: must(nodecert.Request(newKey(f)))(f)}, &controlv1.RenewRequest{}, &controlv1.RenewRequest{Csr: []byte{0x30, 0x80}},
	}, func(t *testing.T, m proto.Message, _ bool, _ fleet.NodeStatus, err error) {
		_, bad := nodecert.CheckRequest(m.(*controlv1.RenewRequest).GetCsr())
		if (bad != nil) != errors.Is(err, controlstream.ErrMalformed) {
			t.Errorf("a CSR whose check says %v ended the stream with %v", bad, err)
		}
	})
}

// FuzzEnrollRequest: no EnrollRequest but one with a minted token enrolls a
// Node, and every refusal has a code.
func FuzzEnrollRequest(f *testing.F) {
	d := deploy(f, options{})
	r := d.replicas[0]
	csr := must(nodecert.Request(newKey(f)))(f)
	text, _, err := r.s.Mint(f.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(encoded(f, &controlv1.EnrollRequest{}))
	f.Add(encoded(f, &controlv1.EnrollRequest{Token: text[:len(text)-2], NodeId: newNodeID(f), Csr: csr, Version: "0.2.0", SchemaLevels: levels(3)}))
	f.Add(encoded(f, &controlv1.EnrollRequest{Token: "rznode1.e30", NodeId: "x", Csr: []byte{1}})) //nolint:gosec // G101: a made-up token.
	f.Fuzz(func(t *testing.T, b []byte) {
		m := new(controlv1.EnrollRequest)
		if proto.Unmarshal(b, m) != nil || m.GetToken() == text {
			return
		}
		d.clk.Advance(50 * time.Millisecond)
		resp, err := r.s.Enroll(t.Context(), "192.0.2.1:1000", m)
		if err == nil || resp != nil || code(err) == "" {
			t.Errorf("Enroll(%v) = %v, %v", m, resp, err)
		}
	})
}
