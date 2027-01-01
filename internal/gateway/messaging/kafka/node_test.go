// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// node is a Node of a test: its consumer, what that says, and the records that its
// Work got.
type node struct {
	r   *rig
	net *network
	// set is what open opens the consumer with.
	set ingress.Subscription
	c   *consumer
	// panics are those of the consumer.
	panics *messagingtest.Panics

	mu     sync.Mutex
	states []told
	jobs   []*job
	lines  []line2
	// hold says for which records Work waits until the test ends them; nil is for
	// none.
	hold func(j *job) bool
}

// job is a record that Work has or had.
type job struct {
	*ingress.Delivery
	ctx context.Context
	// at is when it came, since the rig began, and over when Work returned it.
	at, over time.Duration
	out      chan bool
	ended    bool
}

// line2 is a line of the log of a Node.
type line2 struct {
	level slog.Level
	text  string
	attrs map[string]string
}

// the group of the tests.
const group = "billing"

// node returns a Node that reads the topic "orders" from its first record.
func (r *rig) node(change ...func(s *ingress.Subscription)) *node {
	n := &node{r: r, net: r.net.another()}
	n.set = ingress.Subscription{
		Connection:    r.set.Connection,
		Topics:        []string{"orders"},
		Group:         group,
		Start:         v1alpha1.EventStartEarliest,
		MaxFetchBytes: 1 << 20,
		Work:          n.work,
		Logger:        slog.New(journal{n: n}),
	}
	n.set.Dial = n.net.dial
	n.panics = r.hears(&n.set.Connection)
	r.nodes++
	n.set.Rand = rand.NewPCG(1, r.nodes)
	n.set.OnState = func(s messaging.State) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.states = append(n.states, told{at: time.Since(r.begun), State: s})
	}
	for _, f := range change {
		f(&n.set)
	}
	return n
}

// latest has a group begin behind the records that there are.
func latest(s *ingress.Subscription) { s.Start = v1alpha1.EventStartLatest }

// older are the options of a cluster from before topics had IDs.
func older() []kfake.Opt { return []kfake.Opt{kfake.MaxVersions(kversion.V2_7_0())} }

// join opens a Node.
func (r *rig) join(change ...func(s *ingress.Subscription)) *node {
	r.t.Helper()
	n := r.node(change...)
	n.open()
	return n
}

// open opens the consumer, which the end of the test closes.
func (n *node) open() {
	n.r.t.Helper()
	c, err := OpenConsumer(n.set)
	if err != nil {
		n.r.t.Fatalf("OpenConsumer = %v", err)
	}
	n.c = c.(*consumer)
	n.r.t.Cleanup(func() { n.close(0) })
}

// close closes the consumer, which waits that long for Work.
func (n *node) close(wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.c.Close(ctx)
	}()
	for {
		n.mu.Lock()
		for _, j := range n.jobs {
			// What a test has left goes back once the consumer wants it.
			if j.ctx.Err() != nil && !j.ended {
				j.end(false)
			}
		}
		n.mu.Unlock()
		select {
		case <-done:
			return
		case <-time.After(time.Millisecond):
		}
	}
}

// work is the Work of the Node.
func (n *node) work(ctx context.Context, d *ingress.Delivery) bool {
	j := &job{Delivery: d, ctx: ctx, at: time.Since(n.r.begun), out: make(chan bool, 1)}
	n.mu.Lock()
	n.jobs = append(n.jobs, j)
	hold := n.hold != nil && n.hold(j)
	n.mu.Unlock()
	done := true
	if hold {
		done = <-j.out
	}
	n.mu.Lock()
	j.over = time.Since(n.r.begun)
	n.mu.Unlock()
	return done
}

// end has Work return j.
func (j *job) end(done bool) {
	j.ended = true
	j.out <- done
}

func (j *job) wanted() bool { return !isClosed(j.Stop) }

// all holds every record.
func all(*job) bool { return true }

// holds sets which records Work holds from now on.
func (n *node) holds(f func(j *job) bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hold = f
}

// frees has Work be done with every record that it holds, and hold none from now on.
func (n *node) frees() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hold = nil
	for _, j := range n.jobs {
		if !j.ended {
			j.end(true)
		}
	}
}

// got returns the records that Work got so far.
func (n *node) got() []*job {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.jobs)
}

// of returns those of them that are of one partition.
func (n *node) of(topic string, part int) []*job {
	return slices.DeleteFunc(n.got(), func(j *job) bool {
		return !strings.HasPrefix(j.Position, topic+"/"+strconv.Itoa(part)+"/")
	})
}

// texts returns the values of records.
func texts(jobs []*job) []string {
	all := make([]string, len(jobs))
	for i, j := range jobs {
		all[i] = string(j.Value)
	}
	return all
}

// places returns the positions of records.
func places(jobs []*job) []string {
	all := make([]string, len(jobs))
	for i, j := range jobs {
		all[i] = j.Position
	}
	return all
}

// has waits until Work has got so many records, and returns them.
func (n *node) has(count int) []*job {
	n.r.t.Helper()
	n.r.until("given "+strconv.Itoa(count)+" records", func() bool { return len(n.got()) >= count })
	return n.got()
}

// told returns the states so far, and state the last one.
func (n *node) told() []told {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.states)
}

func (n *node) state() messaging.State {
	all := n.told()
	if len(all) == 0 {
		return messaging.State{}
	}
	return all[len(all)-1].State
}

// fallen waits until the consumer has told of a panic.
func (n *node) fallen() {
	n.r.t.Helper()
	n.r.until("fallen", func() bool { return n.panics.Count() > 0 })
}

// connected waits until the consumer says that it is connected.
func (n *node) connected() {
	n.r.t.Helper()
	n.r.until("connected", func() bool { return n.state().Connected })
}

// down waits until the consumer says that it is not connected for that reason.
func (n *node) down(kind resilience.Kind, reason messaging.Reason) {
	n.r.t.Helper()
	n.r.until("without a connection for "+kind.String()+" "+reason.String(), func() bool {
		s := n.state()
		return s.Err != nil && s.Err.Kind == kind && s.Err.Reason == reason
	})
}

// has returns the partitions that the consumer has now.
func (n *node) parts() []string {
	n.c.mu.Lock()
	defer n.c.mu.Unlock()
	var all []string
	for _, l := range n.c.sorted() {
		if !l.leaving {
			all = append(all, l.topic+"/"+strconv.Itoa(int(l.part)))
		}
	}
	return all
}

// journal is the slog.Handler that keeps what a Node logs, each line with attrs too.
type journal struct {
	n     *node
	attrs []slog.Attr
}

func (journal) Enabled(context.Context, slog.Level) bool { return true }

func (j journal) Handle(_ context.Context, r slog.Record) error {
	l := line2{level: r.Level, text: r.Message, attrs: map[string]string{}}
	for _, a := range j.attrs {
		l.attrs[a.Key] = a.Value.String()
	}
	r.Attrs(func(a slog.Attr) bool {
		l.attrs[a.Key] = a.Value.String()
		return true
	})
	j.n.mu.Lock()
	defer j.n.mu.Unlock()
	j.n.lines = append(j.n.lines, l)
	return nil
}

func (j journal) WithAttrs(attrs []slog.Attr) slog.Handler {
	return journal{n: j.n, attrs: slices.Concat(j.attrs, attrs)}
}

func (j journal) WithGroup(string) slog.Handler { return j }

// logged returns the lines of the log so far.
func (n *node) logged() []line2 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.lines)
}

// put stores one record for each value in that partition, each in a batch of its own.
func (r *rig) put(topic string, part int32, values ...string) {
	r.t.Helper()
	cl := r.writer()
	for _, v := range values {
		if err := cl.ProduceSync(r.t.Context(), &kgo.Record{Topic: topic, Partition: part, Value: []byte(v)}).FirstErr(); err != nil {
			r.t.Fatalf("store %q in %s/%d: %v", v, topic, part, err)
		}
	}
}

// writer returns a client that stores records, past whatever is cut. The end of the
// test closes it.
func (r *rig) writer(opts ...kgo.Opt) *kgo.Client {
	r.t.Helper()
	if len(opts) == 0 && r.write != nil {
		return r.write
	}
	cl, err := kgo.NewClient(append([]kgo.Opt{
		kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics(),
		kgo.RecordPartitioner(kgo.ManualPartitioner()), kgo.ProducerBatchCompression(kgo.NoCompression()),
		kgo.ProducerLinger(0),
	}, opts...)...)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(cl.Close)
	if len(opts) == 0 {
		r.write = cl
	}
	return cl
}

// committed returns the position of the group in a partition of the topic "orders"; -1 is
// none.
func (r *rig) committed(part int32) int64 {
	if info := r.cluster.GroupInfo(group); info != nil {
		if at, ok := info.Commits["orders"][part]; ok {
			return at.Offset
		}
	}
	return -1
}

// commits returns all positions of the group.
func (r *rig) commits() map[string]int64 {
	all := map[string]int64{}
	if info := r.cluster.GroupInfo(group); info != nil {
		for topic, parts := range info.Commits {
			for part, at := range parts {
				all[topic+"/"+strconv.Itoa(int(part))] = at.Offset
			}
		}
	}
	return all
}

// through waits until the group has confirmed every record of its topics.
func (r *rig) through(topics ...string) {
	r.t.Helper()
	r.until("through with "+strings.Join(topics, ", "), func() bool {
		at := r.commits()
		for _, topic := range topics {
			for _, p := range r.cluster.PartitionInfos(topic) {
				if p.HighWatermark > 0 && at[topic+"/"+strconv.Itoa(int(p.Partition))] != p.HighWatermark {
					return false
				}
			}
		}
		return true
	})
}

// same compares two lists without their order.
func same(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// TestConsumeWithoutASource checks that OpenConsumer fails for what no broker could take.
func TestConsumeWithoutASource(t *testing.T) {
	for name, change := range map[string]func(s *ingress.Subscription){
		"no topics":                 func(s *ingress.Subscription) { s.Topics = nil },
		"no group":                  func(s *ingress.Subscription) { s.Group = "" },
		"no room":                   func(s *ingress.Subscription) { s.MaxFetchBytes = 0 },
		"an unknown mechanism":      func(s *ingress.Subscription) { s.SignIn.Basic = basicSignIn("gssapi", "the password") },
		"no broker to begin with":   func(s *ingress.Subscription) { s.Addresses = nil },
		"less than nothing of room": func(s *ingress.Subscription) { s.MaxFetchBytes = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			set := ingress.Subscription{
				Connection: messaging.Connection{Addresses: []string{brokerAt(0)}, Clock: clock.Real(), Rand: rand.NewPCG(1, 2)},
				Topics:     []string{"orders"}, Group: group, MaxFetchBytes: 1,
			}
			change(&set)
			if c, err := OpenConsumer(set); err == nil {
				c.Close(t.Context())
				t.Error("OpenConsumer = nil, want an error")
			}
		})
	}
}

// TestConsume checks that the records of a topic arrive in the order of their
// partition, and that the group has each of them once Work is done with it.
func TestConsume(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "a", "b", "c")
		r.put("orders", 1, "1", "2")
		n := r.join()
		n.connected()
		n.has(5)
		if got := texts(n.of("orders", 0)); !slices.Equal(got, []string{"a", "b", "c"}) {
			t.Errorf("partition 0: %q", got)
		}
		if got := texts(n.of("orders", 1)); !slices.Equal(got, []string{"1", "2"}) {
			t.Errorf("partition 1: %q", got)
		}
		r.through("orders")
		r.put("orders", 1, "3")
		n.has(6)
		r.through("orders")
		if states := n.told(); len(states) != 1 || !states[0].Connected {
			t.Errorf("the states are %+v, want that the Node is connected, once", states)
		}
		if got, want := r.commits(), map[string]int64{"orders/0": 3, "orders/1": 3}; !maps.Equal(got, want) {
			t.Errorf("the group is at %v, want %v", got, want)
		}
	})
}
