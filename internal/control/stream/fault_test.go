// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
)

// breakingPipe is a Node's stream in memory that panics at a message: nil of the
// Node, or a part of a Snapshot for it.
type breakingPipe struct {
	*pipe
	atSnapshot bool
}

func (p *breakingPipe) Receive() (*controlv1.StreamRequest, error) {
	m, err := p.pipe.Receive()
	if err == nil && m == nil {
		goroutinetest.Panic()
	}
	return m, err
}

func (p *breakingPipe) Send(m *controlv1.StreamResponse) error {
	if p.atSnapshot && m.GetSnapshot() != nil {
		goroutinetest.Panic()
	}
	return p.pipe.Send(m)
}

// TestStreamFault has one Node's stream panic on each of its goroutines, at a replica
// and at a regional relay: it ends that stream alone, which gives back all that it
// held, and the Node opens another one.
func TestStreamFault(t *testing.T) {
	t.Run("at a replica", func(t *testing.T) { testStreamFault(t, nil) })
	t.Run("at a regional relay", func(t *testing.T) { testStreamFault(t, [][]string{{prod}}) })
}

func testStreamFault(t *testing.T, relays [][]string) {
	for _, tt := range []struct {
		name string
		// at has the stream panic once the Node was sent its Snapshot, and
		// atSnapshot while it is.
		at         func(r *replica, n *scripted, p *pipe)
		atSnapshot bool
	}{
		{name: "the one that receives", at: func(_ *replica, _ *scripted, p *pipe) { p.in <- nil }},
		{name: "the one of a renewal", at: func(r *replica, n *scripted, p *pipe) {
			breaks := goroutinetest.PanicIn("(*Service).renew(")
			r.store.before.Store(&breaks)
			csr := must(nodecert.Request(newKey(r.d.t)))(r.d.t)
			p.in <- request(&controlv1.RenewRequest{Csr: csr, Proof: controlstream.Signed(*provenBy(r.d.t, n.key, csr, r.d.clk.Now()))})
		}},
		{name: "the RPC's own", atSnapshot: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &spans{}
			d := deploy(t, options{tracer: rec, relays: relays})
			r := d.replicas[len(d.replicas)-1]
			revision := d.revision(upstream("orders", "v1", 10))
			ref := d.deliver(prod, revision)
			_, beside := d.running(r, ref)
			n := d.node(prod)
			p := &breakingPipe{pipe: newPipe(), atSnapshot: tt.atSnapshot}
			p.in <- request(n.hello())
			ended := goroutinetest.Run(t, "the stream", func() { _ = traced{s: r.s, t: rec}.Stream(t.Context(), n.peer(), p) })
			if tt.at != nil {
				if m := d.taken(p.pipe); m.GetSnapshot() == nil {
					t.Fatalf("got %T, want a Snapshot", m.GetMessage())
				}
				r.sent(n, ref)
				tt.at(r, n, p.pipe)
			}
			goroutinetest.Check(t, ended())
			if st := r.status(n); st.Connected || len(r.s.all()) != 1 || r.s.local.streams() != 1 {
				t.Errorf("after the panic the status is %+v, with %d streams of which %d are open, want the one beside it", st, len(r.s.all()), r.s.local.streams())
			}
			r.s.snapshots.mu.Lock()
			if r.s.snapshots.n != 0 || r.s.snapshots.used != 0 || len(r.s.snapshots.queue) != 0 {
				t.Errorf("%d Snapshots of %d bytes stay admitted and %d wait", r.s.snapshots.n, r.s.snapshots.used, len(r.s.snapshots.queue))
			}
			r.s.snapshots.mu.Unlock()
			r.s.contents.mu.Lock()
			if e := r.s.contents.revisions[revision]; e == nil || e.refs != 0 {
				t.Errorf("the Revision's content stays held: %+v", e)
			}
			r.s.contents.mu.Unlock()
			if _, end := rec.ended(t, 0); end != (tracing.RPCEnd{Status: "INTERNAL", Cluster: prod, Node: n.id.NodeID}) {
				t.Errorf("the span ended with %+v, want an internal error", end)
			}
			beside.sync()
			again := n.open(r)
			again.ack(again.take())
			r.settled(n, ref)
		})
	}
}

// TestContentFault has the worker panic that reads content for Nodes: whoever waits
// for the content is told that there is none, the workers go on, and the content is
// read again after the time that a failed read takes.
func TestContentFault(t *testing.T) {
	l := newLoaded(t)
	logger, log := goroutinetest.NewLog()
	l.log = logger
	d := l.shelf.put(revisionOf(upstream("orders", "v1", 10)))
	beside := l.shelf.put(revisionOf(upstream("orders", "v2", 10)))
	l.store = &breakingShelf{contentStore: l.shelf, breaks: goroutinetest.PanicIn("(*contents).read(")}
	_, err := l.held(d)
	fault, ok := errors.AsType[goroutine.Fault](err)
	if !ok {
		t.Fatalf("the content is %v, want the fault of its read", err)
	}
	goroutinetest.Check(t, &fault)
	log.Fault(t, "content panic recovered")
	if data, err := l.held(beside); err != nil || len(data) == 0 {
		t.Errorf("the next content is %d bytes, %v", len(data), err)
	}
	l.clk.Advance(contentRetry)
	if data, err := l.held(d); err != nil || len(data) == 0 {
		t.Errorf("read again it is %d bytes, %v", len(data), err)
	}
}

// breakingShelf is a content store whose reads panic.
type breakingShelf struct {
	contentStore
	breaks func()
}

func (s *breakingShelf) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.breaks()
	return s.contentStore.Content(ctx, d)
}

// breakingStore is a Control Store that panics the first time that one of its
// methods is called.
type breakingStore struct {
	Store
	method string
	broken atomic.Bool
}

func (s *breakingStore) use(method string) {
	if method == s.method && s.broken.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
}

func (s *breakingStore) Changed() <-chan struct{} {
	s.use("Changed")
	return s.Store.Changed()
}

func (s *breakingStore) Freshness() (controlstore.Freshness, time.Duration) {
	s.use("Freshness")
	return s.Store.Freshness()
}

func (s *breakingStore) SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	s.use("SendStatus")
	return s.Store.SendStatus(ctx, kind, payload)
}

// TestRunFault has each loop of the service panic in turn: the others end, and the
// panic goes on in Run.
func TestRunFault(t *testing.T) {
	for loop, method := range map[string]string{"the watcher": "Changed", "the pulse": "Freshness", "the reports": "SendStatus"} {
		t.Run(loop, func(t *testing.T) {
			d := deploy(t, options{})
			o := d.replicas[0].s.o
			o.Store = &breakingStore{Store: o.Store, method: method}
			var codes []string
			for _, c := range errcode.All() {
				codes = append(codes, c.ID)
			}
			o.Meter = must(aggregate.New(aggregate.Options{
				Clock: d.clk, Stripes: 1, Codes: codes, Families: catalog.ControlFamilies(), LeaderOnly: catalog.ControlLeaderFamilies(),
			}))(t)
			s := must(New(o))(t)
			// A change to report at once.
			s.local.record(event{Kind: eventRehash, Cluster: prod})
			goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { s.Run(t.Context()) })())
		})
	}
}

// TestRetireFault has the keeping of a presented retirement record panic: the stream
// that presented it ends, and the replica retires as it does with the record kept.
func TestRetireFault(t *testing.T) {
	d := deploy(t, options{onRetired: func(signed.Envelope) { goroutinetest.Panic() }})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	_, holder := d.running(r, ref)
	p, n := newPipe(), d.node(prod)
	h := n.hello()
	h.RetirementRecords = controlstream.SignedList([]signed.Envelope{d.own()})
	p.in <- request(h)
	goroutinetest.Check(t, goroutinetest.Run(t, "the stream", func() { _ = r.s.Stream(t.Context(), n.peer(), p) })())
	holder.refused(controlstream.CodeNoLeader)
	goroutinetest.Within(t, "another presentation of the record", func() { r.s.retire(nil) })
	r.stopped()
	if st := r.status(n); st.Connected {
		t.Errorf("the Node that presented it has the status %+v", st)
	}
}
