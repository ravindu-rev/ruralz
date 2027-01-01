// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/kafka"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// source returns what an event source reads topics with as group, from their first
// records on and without a sign-in.
func (c *cluster) source(group string, topics ...string) ingress.Subscription {
	return ingress.Subscription{
		Connection: c.settings(openPort, messaging.SignIn{}).Connection,
		Topics:     topics, Group: group, Start: v1alpha1.EventStartEarliest,
		MaxFetchBytes: 16 << 20, MaxValueBytes: 1 << 20, MaxHeaderBytes: 64 << 10,
	}
}

// job is a record that the Work of a Node has or had.
type job struct {
	*ingress.Delivery
	ctx context.Context
	// node is the Node, and part and offset are where the record is in its topic.
	node   string
	part   int32
	offset int64
	// over ends the record where Work holds it.
	over chan struct{}
}

// isClosed reports whether the consumer wants the record back.
func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// book has the records that the Nodes of a group got, in the order in which they
// came.
type book struct {
	mu   sync.Mutex
	jobs []*job
	// under counts the records of each partition that are at Work, and twice how
	// often one came while Work had another one of the same partition.
	under map[string]int
	twice int
}

func (b *book) enter(j *job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.under == nil {
		b.under = map[string]int{}
	}
	b.jobs = append(b.jobs, j)
	of := j.Topic + "/" + strconv.Itoa(int(j.part))
	if b.under[of]++; b.under[of] > 1 {
		b.twice++
	}
}

func (b *book) leave(j *job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.under[j.Topic+"/"+strconv.Itoa(int(j.part))]--
}

// got returns the records so far.
func (b *book) got() []*job {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.jobs)
}

// by returns those of one Node.
func (b *book) by(node string) []*job {
	return slices.DeleteFunc(b.got(), func(j *job) bool { return j.node != node })
}

// has waits until there are so many records, and returns them.
func (b *book) has(t *testing.T, count int) []*job {
	t.Helper()
	until(t, strconv.Itoa(count)+" records at Work", func() bool { return len(b.got()) >= count })
	return b.got()
}

// more waits until a Node has got so many more records.
func (b *book) more(t *testing.T, node string, count int) {
	t.Helper()
	from := len(b.by(node))
	until(t, strconv.Itoa(count)+" more records for "+node, func() bool { return len(b.by(node)) >= from+count })
}

// complete checks that each partition of a topic that feed has written brought all of
// its records, the first time in their order, and returns how many came again.
func (b *book) complete(t *testing.T, partitions int32, rounds int64) int {
	t.Helper()
	again, next := 0, map[int32]int64{}
	for _, j := range b.got() {
		if string(j.Value) != strconv.FormatInt(j.offset, 10) {
			t.Errorf("%s has the value %q", j.Position, j.Value)
		}
		switch want := next[j.part]; {
		case j.offset < want:
			again++
			continue
		case j.offset > want:
			t.Errorf("%s came before offset %d", j.Position, want)
		}
		next[j.part] = j.offset + 1
	}
	for part := range partitions {
		if next[part] != rounds {
			t.Errorf("%d records of partition %d came, want %d", next[part], part, rounds)
		}
	}
	return again
}

// values returns the values of records.
func values(jobs []*job) []string {
	all := make([]string, len(jobs))
	for i, j := range jobs {
		all[i] = string(j.Value)
	}
	return all
}

// reader is an event source of a Node.
type reader struct {
	ingress.Consumer
	name string
	book *book
	// holds says which records Work has until the test ends them, or until the end of
	// their context, which a deaf Work does not heed. Nil is for none.
	holds func(j *job) bool
	deaf  bool
	// ended counts the connections of the source that have ended.
	ended atomic.Int64

	mu     sync.Mutex
	states []messaging.State
	lines  []map[string]any
}

// read opens the source, which the end of t closes.
func (r *reader) read(t *testing.T, set ingress.Subscription) *reader {
	t.Helper()
	dial := set.Dial
	set.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &counted{Conn: conn, end: sync.OnceFunc(func() { r.ended.Add(1) })}, nil
	}
	set.OnState = func(s messaging.State) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.states = append(r.states, s)
	}
	set.Node, set.Work, set.Logger = r.name, r.work, slog.New(slog.NewJSONHandler(r, nil))
	consumer, err := kafka.OpenConsumer(set)
	if err != nil {
		t.Fatalf("OpenConsumer = %v", err)
	}
	r.Consumer = consumer
	t.Cleanup(func() {
		// Work gives back what it has.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.Close(ctx)
	})
	return r
}

// counted is a connection whose end somebody counts.
type counted struct {
	net.Conn
	end func()
}

func (c *counted) Close() error {
	c.end()
	return c.Conn.Close()
}

// leave closes the source in order, so that Work first ends what it has.
func (r *reader) leave(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	r.Close(ctx)
	if ctx.Err() != nil {
		t.Errorf("%s did not close within %v", r.name, patience)
	}
}

// work is the Work of the source.
func (r *reader) work(ctx context.Context, d *ingress.Delivery) bool {
	j := &job{Delivery: d, ctx: ctx, node: r.name, part: -1, offset: -1, over: make(chan struct{})}
	if at := strings.Split(d.Position, "/"); len(at) == 3 && at[0] == d.Topic {
		if part, err := strconv.ParseInt(at[1], 10, 32); err == nil {
			j.part = int32(part)
		}
		if offset, err := strconv.ParseInt(at[2], 10, 64); err == nil {
			j.offset = offset
		}
	}
	r.book.enter(j)
	defer r.book.leave(j)
	if r.holds == nil || !r.holds(j) {
		return true
	}
	select {
	case <-j.over:
		return true
	case <-ctx.Done():
	}
	if r.deaf {
		<-j.over
	}
	return r.deaf
}

// told returns the states of the source so far.
func (r *reader) told() []messaging.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.states)
}

// connected waits until the source says that it is connected.
func (r *reader) connected(t *testing.T) {
	t.Helper()
	until(t, r.name+" connected", func() bool {
		all := r.told()
		return len(all) > 0 && all[len(all)-1].Connected
	})
}

// away waits until the source says that it is not connected for that reason.
func (r *reader) away(t *testing.T, kind resilience.Kind, reason messaging.Reason) {
	t.Helper()
	until(t, r.name+" not connected for "+kind.String()+" "+reason.String(), func() bool {
		all := r.told()
		if len(all) == 0 {
			return false
		}
		last := all[len(all)-1]
		return !last.Connected && last.Err.Kind == kind && last.Err.Reason == reason
	})
}

// steady checks that the source has said nothing but that it is connected.
func (r *reader) steady(t *testing.T) {
	t.Helper()
	if all := r.told(); len(all) != 1 || !all[0].Connected {
		t.Errorf("the states of %s are %v, want connected alone", r.name, all)
	}
}

// Write takes a line of the log of the Node.
func (r *reader) Write(line []byte) (int, error) {
	var all map[string]any
	if err := json.Unmarshal(line, &all); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, all)
	return len(line), nil
}

// said returns the lines of the log so far that have text.
func (r *reader) said(text string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(r.lines), func(l map[string]any) bool {
		message, ok := l[slog.MessageKey].(string)
		return !ok || !strings.Contains(message, text)
	})
}

// way is a way of a Node's own to the brokers, which a test can cut.
type way [size]*faultproxy.Proxy

// way returns a way to openPort of each broker. It lasts until one of them starts
// again.
func (c *cluster) way(t *testing.T) *way {
	t.Helper()
	w := &way{}
	for i := range w {
		at, err := c.at(t.Context(), i+1, strconv.Itoa(openPort))
		if err != nil {
			t.Fatal(err)
		}
		p, err := faultproxy.Start(context.WithoutCancel(t.Context()), faultproxy.Config{Upstream: at})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		w[i] = p
	}
	return w
}

func (w *way) dial(ctx context.Context, network, address string) (net.Conn, error) {
	id, _, err := brokerOf(address)
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, network, w[id-1].Addr())
}

// cut lets nothing through any more, and mend everything again.
func (w *way) cut(t *testing.T)  { w.mode(t, faultproxy.Blackhole{}) }
func (w *way) mend(t *testing.T) { w.mode(t, faultproxy.Pass{}) }

func (w *way) mode(t *testing.T, m faultproxy.Mode) {
	t.Helper()
	for _, p := range w {
		if err := p.SetMode(m); err != nil {
			t.Error(err)
		}
	}
}
