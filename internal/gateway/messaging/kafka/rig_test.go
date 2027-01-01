// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rig is a client with a cluster. Most live in a bubble of testing/synctest, in
// which the client, its library and the cluster share one clock that no test
// waits for.
type rig struct {
	t       *testing.T
	begun   time.Time
	net     *network
	cluster *kfake.Cluster
	// set is what open opens the client with.
	set messaging.Producer
	pub *publisher
	// write is what put stores records with.
	write *kgo.Client

	// nodes is how many Nodes there have been.
	nodes uint64

	// panics are those of the client, and falls says that the test wants some of it or
	// of a Node. Any other test fails with one.
	panics *messagingtest.Panics
	falls  bool

	mu     sync.Mutex
	states []told
	// share changes what the member says that shares out the partitions of a group.
	share func(all []kmsg.SyncGroupRequestGroupAssignment)
}

// told is a state with the time since the rig began.
type told struct {
	at time.Duration
	messaging.State
}

// bubble runs a test in a bubble with a cluster of n brokers.
func bubble(t *testing.T, n int, opts []kfake.Opt, test func(t *testing.T, r *rig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { test(t, newRig(t, n, opts)) })
}

func newRig(t *testing.T, n int, opts []kfake.Opt) *rig {
	t.Helper()
	r := &rig{t: t, begun: time.Now(), net: newNetwork()}
	r.cluster = newCluster(t, r.net, n, opts...)
	r.set = messaging.Producer{
		Connection: messaging.Connection{
			Dial:             r.net.dial,
			ConnectTimeout:   dialTimeout,
			HandshakeTimeout: 5 * time.Second,
			Node:             "node-1",
			OnState: func(s messaging.State) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.states = append(r.states, told{at: time.Since(r.begun), State: s})
			},
			Clock: clock.Real(),
			Rand:  rand.NewPCG(1, 2),
		},
		Acks:           v1alpha1.MessagingAcksAll,
		MaxValueBytes:  1 << 20,
		Compression:    v1alpha1.MessagingCompressionNone,
		Partitioner:    v1alpha1.MessagingPartitionerKeyHash,
		Repeats:        2,
		RequestTimeout: 10 * time.Second,
		Timeout:        30 * time.Second,
	}
	for i := range n {
		r.set.Addresses = append(r.set.Addresses, brokerAt(i))
	}
	r.panics = r.hears(&r.set.Connection)
	return r
}

// hears returns what has the panics of a client with the settings c.
func (r *rig) hears(c *messaging.Connection) *messagingtest.Panics {
	panics := messagingtest.Hear(c)
	r.t.Cleanup(func() {
		if !r.falls && panics.Count() > 0 {
			r.t.Errorf("the client panicked:\n%s", panics)
		}
	})
	return panics
}

// topics seeds topics with so many partitions each.
func topics(partitions int32, names ...string) []kfake.Opt {
	return []kfake.Opt{kfake.SeedTopics(partitions, names...)}
}

// open opens the client, which the end of the test closes.
func (r *rig) open() {
	r.t.Helper()
	pub, err := Open(r.set)
	if err != nil {
		r.t.Fatalf("Open = %v", err)
	}
	r.pub = pub.(*publisher)
	r.t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pub.Close(ctx)
	})
}

// told returns the states so far.
func (r *rig) told() []told {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.states)
}

// connected waits until the client says that it is connected.
func (r *rig) connected() {
	r.t.Helper()
	r.until("connected", func() bool {
		all := r.told()
		return len(all) > 0 && all[len(all)-1].Connected
	})
}

// until waits until ok holds, for a quarter of an hour at most.
func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for range 90_000 {
		synctest.Wait()
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("never %s", what)
}

// settled waits until the client and the cluster have nothing to do before some
// time.
func (r *rig) settled() {
	// The first pause gives those that hold something back for a moment their turn.
	time.Sleep(time.Microsecond)
	synctest.Wait()
}

// sent is a message under way, with the time until its Publish ended and until
// it was released.
type sent struct {
	receipt    messaging.Receipt
	err        error
	took, held time.Duration
	ended      chan struct{}
	released   chan struct{}
}

// publish sends m in the background.
func (r *rig) publish(ctx context.Context, m *messaging.Message) *sent {
	s := &sent{ended: make(chan struct{}), released: make(chan struct{})}
	begun := time.Now()
	go func() {
		defer close(s.ended)
		s.receipt, s.err = r.pub.Publish(ctx, m, func() {
			s.held = time.Since(begun)
			close(s.released)
		})
		s.took = time.Since(begun)
	}()
	return s
}

// end waits for the end of s and for its release, and returns the error.
func (s *sent) end() error {
	<-s.ended
	<-s.released
	return s.err
}

// send publishes one message and waits for it.
func (r *rig) send(topic, key, value string) *sent {
	s := r.publish(r.t.Context(), message(topic, key, value))
	_ = s.end()
	return s
}

// must is send for a message that has to arrive.
func (r *rig) must(topic, key, value string) *sent {
	r.t.Helper()
	s := r.send(topic, key, value)
	if s.err != nil {
		r.t.Fatalf("Publish(%s, %q, %.20q) = %v", topic, key, value, s.err)
	}
	return s
}

// message returns a message; an empty key is none.
func message(topic, key, value string) *messaging.Message {
	m := &messaging.Message{Topic: topic, Value: []byte(value), ID: "id-" + value[:min(len(value), 20)]}
	if key != "" {
		m.Key = []byte(key)
	}
	return m
}

// verdictOf returns the kind and the reason of err, and no kind for an error that
// is no *messaging.Error.
func verdictOf(err error) (resilience.Kind, messaging.Reason) {
	var e *messaging.Error
	if !errors.As(err, &e) {
		return resilience.KindNone, messaging.ReasonNone
	}
	return e.Kind, e.Reason
}

// failed reports an error that is not of that kind and reason.
func (r *rig) failed(s *sent, kind resilience.Kind, reason messaging.Reason) {
	r.t.Helper()
	if k, why := verdictOf(s.err); k != kind || why != reason {
		r.t.Errorf("Publish = %v, want %v with the reason %q", s.err, kind, reason)
	}
}

// stored returns the records of the topic "orders", each partition in order.
func (r *rig) stored() []*kgo.Record {
	r.t.Helper()
	const topic = "orders"
	want := 0
	starts := map[int32]kgo.Offset{}
	for _, p := range r.cluster.PartitionInfos(topic) {
		want += int(p.HighWatermark)
		starts[p.Partition] = kgo.NewOffset().AtStart()
	}
	if want == 0 {
		return nil
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics(),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: starts}))
	if err != nil {
		r.t.Fatalf("read %s: %v", topic, err)
	}
	defer cl.Close()
	var all []*kgo.Record
	for len(all) < want {
		ctx, cancel := context.WithTimeout(r.t.Context(), time.Minute)
		fetches := cl.PollFetches(ctx)
		cancel()
		if err := fetches.Err(); err != nil {
			r.t.Fatalf("read %s after %d of %d records: %v", topic, len(all), want, err)
		}
		all = append(all, fetches.Records()...)
	}
	return all
}

// admin sends req to the cluster, past whatever is cut.
func (r *rig) admin(req kmsg.Request) kmsg.Response {
	r.t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics())
	if err != nil {
		r.t.Fatal(err)
	}
	defer cl.Close()
	resp, err := cl.Request(r.t.Context(), req)
	if err != nil {
		r.t.Fatalf("%s: %v", kmsg.NameForKey(req.Key()), err)
	}
	return resp
}

// seed puts a record into partition 0 of topic, past the client.
func (r *rig) seed(topic string) {
	r.t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics(),
		kgo.DisableIdempotentWrite(), kgo.RequiredAcks(kgo.LeaderAck()), kgo.RecordPartitioner(kgo.ManualPartitioner()),
		kgo.ProducerBatchCompression(kgo.NoCompression()))
	if err != nil {
		r.t.Fatal(err)
	}
	defer cl.Close()
	if err := cl.ProduceSync(r.t.Context(), &kgo.Record{Topic: topic, Value: []byte("seed")}).FirstErr(); err != nil {
		r.t.Fatal(err)
	}
}

// lead makes the brokers lead the partitions of the topic "orders": the first one
// partition 0, and so on.
func (r *rig) lead(brokers ...int32) {
	r.t.Helper()
	for i, node := range brokers {
		if err := r.cluster.MoveTopicPartition("orders", int32(i), node); err != nil {
			r.t.Fatal(err)
		}
	}
}

// keyOf returns a key that has that partition of n.
func keyOf(part, n int) string {
	hash := kgo.StickyKeyPartitioner(nil).ForTopic("")
	for i := 0; ; i++ {
		key := fmt.Sprint("key-", i)
		if hash.Partition(&kgo.Record{Key: []byte(key)}, n) == part {
			return key
		}
	}
}

// values returns the values of records.
func values(all []*kgo.Record) []string {
	vs := make([]string, len(all))
	for i, x := range all {
		vs[i] = string(x.Value)
	}
	return vs
}

// with runs f while no function does that looks at the requests and holds r.mu, for what
// the test and that function both use.
func (r *rig) with(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// watchRequests has f see every request with that key before the cluster does. A
// test reads what f wrote once the request has its answer, or after settled. What f
// may write later still needs a lock, or is atomic.
func (r *rig) watchRequests(key kmsg.Key, f func(kmsg.Request)) {
	r.cluster.ControlKey(int16(key), func(req kmsg.Request) (kmsg.Response, error, bool) {
		f(req)
		return nil, nil, false
	})
}
