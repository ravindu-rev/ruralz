// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// network is the network between a client and the brokers of a cluster, in
// memory, which a test can cut for one broker or for all.
type network struct {
	mu sync.Mutex
	// of is the network that has the listeners, where this one is that of another
	// client of the same cluster.
	of *network
	// changed is closed at each change of what mu guards.
	changed   chan struct{}
	listeners map[string]*listener
	// ends are the client's ends of the connections that it has not closed.
	ends map[*end]struct{}
	// dials has the time of each dial of the client.
	dials map[string][]time.Time
	// away are the brokers that refuse connections and silent those that do not
	// answer a dial at all; the address "" stands for every broker.
	away, silent map[string]bool
	// mute holds back what the brokers answer to produce requests.
	mute bool
	// sniff gets each request of the client and where it goes.
	sniff func(address string, request []byte)
}

// dialTimeout is the connectTimeout of the tests.
const dialTimeout = 5 * time.Second

func newNetwork() *network {
	return &network{
		changed: make(chan struct{}), listeners: map[string]*listener{}, ends: map[*end]struct{}{},
		dials: map[string][]time.Time{}, away: map[string]bool{}, silent: map[string]bool{},
	}
}

// another returns the network of one more client to the brokers on n.
func (n *network) another() *network {
	o := newNetwork()
	o.of = n
	return o
}

// change runs f and wakes whoever waits for a change.
func (n *network) change(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
	close(n.changed)
	n.changed = make(chan struct{})
}

// cut ends the connections to address, or to every broker for "", and refuses
// new ones until it is called with false.
func (n *network) cut(address string, away bool) {
	n.change(func() { n.away[address] = away })
	if away {
		n.drop(address)
	}
}

// drop ends the connections to address, or to every broker for "".
func (n *network) drop(address string) {
	for _, e := range n.open(address) {
		_ = e.peer.Close()
	}
}

// hush holds back what the brokers answer to produce requests, until it is called
// with false.
func (n *network) hush(mute bool) { n.change(func() { n.mute = mute }) }

// open returns the connections to address that the client has not closed yet.
func (n *network) open(address string) []*end {
	n.mu.Lock()
	defer n.mu.Unlock()
	var all []*end
	for e := range n.ends {
		if address == "" || e.address == address {
			all = append(all, e)
		}
	}
	return all
}

// dialed returns when the client dialed address.
func (n *network) dialed(address string) []time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.dials[address])
}

// listen is the listener of a broker, for kfake.ListenFn.
func (n *network) listen(_, address string) (net.Listener, error) {
	l := &listener{address: address, incoming: make(chan net.Conn), closed: make(chan struct{})}
	n.change(func() { n.listeners[address] = l })
	return l, nil
}

// reach connects to a broker whatever is cut.
func (n *network) reach(ctx context.Context, _, address string) (net.Conn, error) {
	return n.connect(ctx, address)
}

// dial is a messaging.Connection.Dial, which waits dialTimeout for a broker.
func (n *network) dial(ctx context.Context, _, address string) (net.Conn, error) {
	late := time.NewTimer(dialTimeout)
	defer late.Stop()
	n.mu.Lock()
	n.dials[address] = append(n.dials[address], time.Now())
	for n.silent[address] || n.silent[""] {
		changed := n.changed
		n.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-late.C:
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}
		case <-changed:
		}
		n.mu.Lock()
	}
	away := n.away[address] || n.away[""]
	n.mu.Unlock()
	if away {
		return nil, refusedDial()
	}
	e, err := n.connect(ctx, address)
	if err != nil {
		return nil, err
	}
	n.change(func() {
		e.client = true
		n.ends[e] = struct{}{}
	})
	return e, nil
}

func refusedDial() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
}

func (n *network) at(address string) *listener {
	if n.of != nil {
		return n.of.at(address)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.listeners[address]
}

func (n *network) connect(ctx context.Context, address string) (*end, error) {
	l := n.at(address)
	if l == nil {
		return nil, refusedDial()
	}
	near, far := &end{n: n, address: address}, &end{n: n, address: address}
	near.peer, far.peer = far, near
	select {
	case l.incoming <- far:
		return near, nil
	case <-l.closed:
		return nil, refusedDial()
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// listener gives a broker its connections.
type listener struct {
	address  string
	incoming chan net.Conn
	once     sync.Once
	closed   chan struct{}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *listener) Addr() net.Addr { return address(l.address) }

type address string

func (address) Network() string  { return "tcp" }
func (a address) String() string { return string(a) }

// end is one end of a connection. As with TCP, a write waits for nobody to read
// it, and the first one after the peer has closed still succeeds. The mutex of
// the network guards it.
type end struct {
	n       *network
	address string
	peer    *end
	// client says that it is the end of the client under test, and produce that a
	// produce request went out over it.
	client, produce bool
	// arrived is what the peer wrote and nobody has read yet.
	arrived []byte
	closed  bool
	// reset says that the peer, which has closed, has answered a write.
	reset    bool
	deadline time.Time
}

func (e *end) Write(p []byte) (int, error) {
	n := e.n
	n.mu.Lock()
	sniff := n.sniff
	if e.closed || e.reset {
		n.mu.Unlock()
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken pipe")}
	}
	e.reset = e.peer.closed
	e.peer.arrived = append(e.peer.arrived, p...)
	request := e.client && len(p) >= 6
	e.produce = e.produce || request && binary.BigEndian.Uint16(p[4:]) == 0
	close(n.changed)
	n.changed = make(chan struct{})
	n.mu.Unlock()
	if request && sniff != nil {
		sniff(e.address, p)
	}
	return len(p), nil
}

func (e *end) Read(p []byte) (int, error) {
	n := e.n
	for {
		n.mu.Lock()
		changed, deadline := n.changed, e.deadline
		held := n.mute && e.client && e.produce
		switch {
		case e.closed:
			n.mu.Unlock()
			return 0, net.ErrClosed
		case !deadline.IsZero() && !deadline.After(time.Now()):
			n.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		case len(e.arrived) > 0 && !held:
			k := copy(p, e.arrived)
			e.arrived = e.arrived[k:]
			n.mu.Unlock()
			return k, nil
		case e.peer.closed:
			n.mu.Unlock()
			return 0, io.EOF
		}
		n.mu.Unlock()
		if deadline.IsZero() {
			<-changed
			continue
		}
		late := time.NewTimer(time.Until(deadline))
		select {
		case <-changed:
		case <-late.C:
		}
		late.Stop()
	}
}

func (e *end) Close() error {
	e.n.change(func() {
		e.closed = true
		delete(e.n.ends, e)
	})
	return nil
}

func (e *end) SetDeadline(t time.Time) error { return e.SetReadDeadline(t) }

func (e *end) SetReadDeadline(t time.Time) error {
	e.n.change(func() { e.deadline = t })
	return nil
}

func (*end) SetWriteDeadline(time.Time) error { return nil }

func (e *end) LocalAddr() net.Addr  { return address(e.address) }
func (e *end) RemoteAddr() net.Addr { return address(e.address) }

// brokerAt returns the address of the broker with that number, from 0.
func brokerAt(i int) string { return fmt.Sprintf("127.0.0.1:%d", 9092+i) }

// newCluster starts a cluster of n brokers on net.
func newCluster(t *testing.T, net *network, n int, opts ...kfake.Opt) *kfake.Cluster {
	t.Helper()
	ports := make([]int, n)
	for i := range ports {
		ports[i] = 9092 + i
	}
	c, err := kfake.NewCluster(append([]kfake.Opt{kfake.ListenFn(net.listen), kfake.Ports(ports...)}, opts...)...)
	if err != nil {
		t.Fatalf("start the cluster: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

// reader collects the records of some topics.
type reader struct {
	cl *kgo.Client

	mu  sync.Mutex
	got []*kgo.Record
}

// newReader reads topics from the cluster on net until the test ends.
func newReader(t *testing.T, net *network, topics []string, opts ...kgo.Opt) *reader {
	t.Helper()
	cl, err := kgo.NewClient(append([]kgo.Opt{
		kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(net.reach), kgo.ConsumeTopics(topics...),
		kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()), kgo.FetchMaxWait(50 * time.Millisecond),
		kgo.DisableClientMetrics(),
	}, opts...)...)
	if err != nil {
		t.Fatalf("read the topics: %v", err)
	}
	r := &reader{cl: cl}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			fetches := cl.PollFetches(ctx)
			r.mu.Lock()
			fetches.EachRecord(func(x *kgo.Record) { r.got = append(r.got, x) })
			r.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		cl.Close()
	})
	return r
}

// records returns what arrived so far, each partition in order.
func (r *reader) records() []*kgo.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*kgo.Record(nil), r.got...)
}

// messageOf returns x as the message that it was.
func messageOf(x *kgo.Record) messaging.Message {
	m := messaging.Message{Topic: x.Topic, Key: x.Key, Value: x.Value, Null: x.Value == nil}
	for _, h := range x.Headers {
		if h.Key == "ruralz-message-id" {
			m.ID = string(h.Value)
			continue
		}
		m.Headers = append(m.Headers, messaging.Header{Name: h.Key, Value: string(h.Value)})
	}
	return m
}
