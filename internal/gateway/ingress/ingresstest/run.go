// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingresstest

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Bench is one kind of consumer with a broker of its own that runs.
type Bench struct {
	// Kind is the protocol.
	Kind Kind
	// Hand says that the consumer has no broker and gets its messages by hand (RunByHand).
	// The fields from Taking on are nil then, and the partition 1 of a Kafka may be that of
	// another topic.
	Hand bool
	// Open is the consumer's.
	Open ingress.Open
	// Subscription reaches the broker and reads Topic from the earliest message,
	// for a group that has no position. Run sets OnState and Work, and for the
	// protocols that have it MaxInFlight.
	Subscription ingress.Subscription
	// Clock is the clock of Subscription, in a bubble of testing/synctest. It is nil
	// outside of one, as with a broker that runs elsewhere, which a Reader can have but
	// not Run: the time of day passes by itself, and a fake clock the test moves.
	Clock *clocktest.Fake
	// Still says that the test moves the Clock itself, until it ends. Else the
	// time goes on while a Reader waits.
	Still bool
	// Topic is one topic that Subscription reads, of a Kafka with two partitions.
	Topic string
	// ContentType says that a message has one beside its headers.
	ContentType bool
	// Loses says that an MQTT gives nobody else what it has for a consumer that is
	// gone, as Mosquitto does.
	Loses bool

	// Publish stores a message at the broker, as another program does that
	// publishes it: for a Kafka in the partition, 0 or 1. It sets no header of its
	// own.
	Publish func(partition int, m *ingress.Message)
	// Unconfirmed returns how many messages the group has not confirmed yet, as
	// the broker sees it. Those that a broker dropped are not among them.
	Unconfirmed func() int
	// Taking reports whether the broker has a subscription of the group now, so
	// that a message that is published now goes to one. Only for an MQTT, which
	// keeps none for later.
	Taking func() bool
	// Stop ends the connections and refuses new ones until Start. The broker keeps
	// what it has stored.
	Stop, Start func()
	// RefuseSignIn makes the broker refuse every sign-in, or none any more.
	RefuseSignIn func(refuse bool)
	// Hide takes the topic or the stream away before a consumer opens, or creates
	// it again; Hidden is the reason that the consumer has then. Hide is nil for a
	// broker that knows every topic.
	Hide   func(hidden bool)
	Hidden messaging.Reason
}

// Run runs the tests that every consumer passes, each with a bench of its own. Each is in a
// bubble of testing/synctest, where time passes only once nobody has anything left to do,
// so how fast the machine is decides nothing. The broker of a bench is in the process, too,
// and reached in memory.
func Run(t *testing.T, bench func(t *testing.T) *Bench) {
	t.Helper()
	each(t, bench, append(ofEvery(), ofBroker()...))
}

// RunByHand is Run for the consumers that have no broker and get their messages by hand, as
// those of internal/gateway/testmessage do. It sets Hand of the Bench.
func RunByHand(t *testing.T, bench func(t *testing.T) *Bench) {
	t.Helper()
	each(t, func(t *testing.T) *Bench {
		b := bench(t)
		b.Hand = true
		return b
	}, ofEvery())
}

// test is one test of Run.
type test struct {
	name string
	run  func(t *testing.T, b *Bench)
}

func each(t *testing.T, bench func(t *testing.T) *Bench, tests []test) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.run(t, bench(t)) })
		})
	}
}

// ofEvery returns the tests for every consumer.
func ofEvery() []test {
	return []test{
		{"a message arrives whole", arrivesWhole},
		{"a value of no bytes is not a missing one", arrivesEmpty},
		{"a message with more headers than a request may have comes with the first ones", arrivesWithHeaders},
		{"a message too large for a request arrives", arrivesLarge},
		{"messages too large for a request come one at a time", arrivesLargeAlone},
		{"a message that no consumer reads is dropped", drops},
		{"a message is confirmed once Work is done with it", confirms},
		{"Work has as many messages as it asked for", limits},
		{"the records of a partition come one after the other", keepsOrder},
		{"a message that is given back comes again", givesBack},
		{"a message that is given back ends the connection", givesBackAll},
		{"consumers of a group share the messages", shares},
		{"a closing consumer waits for its messages", closes},
		{"a closing consumer works off what its broker has for it", worksOff},
		{"a closing consumer and another one do each message once", handsOver},
		{"a closing consumer confirms the message that it is paused at", closesPaused},
		{"a closing consumer that is paused gives the rest back", closesShort(func(_ *testing.T, e *ending) { e.poison.Pause(true) }, nil)},
		{"a closing consumer that pauses gives the rest back", closesShort(nil, func(_ *testing.T, e *ending) { e.poison.Pause(true) })},
		{"a closing consumer gives the rest back after a message that Work gives back", closesShort(nil, func(_ *testing.T, e *ending) { e.poison.end(false) })},
		{"a closing consumer gives the rest back at the end of its context", closesShort(nil, runsOut)},
		{"a closing consumer does not come back after its connection", closesAlone},
		{"a closing consumer gives up at the end of its context", givesUp},
		{"a closed consumer leaves its place to the others", leaves},
	}
}

// ofBroker returns those for the consumers that have a broker.
func ofBroker() []test {
	return []test{
		{"a paused message stops the source", pauses},
		{"two paused messages stop the source until the last one goes on", pausesAtTwo},
		{"a source goes on after a pause at a large message", pausesAtLarge},
		{"a group begins at the latest message", beginsAtLatest},
		{"a consumer opens while the broker is away", opensWithoutBroker},
		{"a consumer comes back after the broker", comesBack},
		{"a consumer says once what its state is", saysOnce},
		{"a refused sign-in is no broker that is away", refusesSignIn},
		{"a consumer waits for a topic that is not there", waitsForTopic},
		{"a consumer knows how many messages wait", countsWaiting},
		{"consumers of a group know how many messages wait for them together", countsTogether},
		{"nobody knows how many messages wait at a broker that is away", countsAnew},
		{"nobody knows how many messages wait in a topic that is not there", countsNothingHidden},
		{"a consumer says how far it is in each partition", tellsPartitions},
	}
}

// patience is how long a test waits for something that has to happen; it ends
// only tests that fail.
const patience = 30 * time.Second

// quiet is how long a test looks out for something that must not happen. One
// that looked for too short a time passes.
const quiet = 30 * time.Millisecond

// reader is an open consumer whose Work does what the test says.
type reader struct {
	ingress.Consumer
	b *Bench

	mu sync.Mutex
	// told is closed at the next state or message.
	told   chan struct{}
	states []messaging.State
	// items are the messages that no test has looked at yet, and all those that
	// Work ever got.
	items, all []*item
}

// item is a message that Work has until the test calls end.
type item struct {
	*ingress.Delivery
	ctx context.Context
	out chan bool
}

// end makes Work return.
func (i *item) end(done bool) { i.out <- done }

func (i *item) stopped() bool {
	select {
	case <-i.Stop:
		return true
	default:
		return false
	}
}

func open(t *testing.T, b *Bench) *reader {
	t.Helper()
	r := &reader{b: b, told: make(chan struct{})}
	s := b.Subscription
	s.OnState = func(st messaging.State) { r.tell(func() { r.states = append(r.states, st) }) }
	s.Work = func(ctx context.Context, d *ingress.Delivery) bool {
		i := &item{Delivery: d, ctx: ctx, out: make(chan bool, 1)}
		r.tell(func() { r.items, r.all = append(r.items, i), append(r.all, i) })
		return <-i.out
	}
	c, err := b.Open(s)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	r.Consumer = c
	t.Cleanup(func() {
		r.b.Still = false
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		closed := r.closing(ctx)
		r.pass(t, "closed", func() bool {
			// A test may have left Work with a message, which goes back once the
			// consumer wants it.
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, i := range r.all {
				if !i.stopped() {
					continue
				}
				select {
				case i.out <- false:
				default:
				}
			}
			return isClosed(closed)
		})
	})
	return r
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (r *reader) tell(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
	close(r.told)
	r.told = make(chan struct{})
}

// pass waits until ok. The clock goes on meanwhile, slowly enough for a broker to
// answer, so that the pauses between two tries pass and a Kafka confirms.
func (r *reader) pass(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for over := time.After(patience); ; {
		r.mu.Lock()
		told := r.told
		r.mu.Unlock()
		if ok() {
			return
		}
		select {
		case <-told:
		case <-time.After(5 * time.Millisecond):
			if r.b.Clock != nil && !r.b.Still {
				r.b.Clock.Pass(250 * time.Millisecond)
			}
		case <-over:
			t.Fatalf("the consumer never was %s", what)
		}
	}
}

// state waits for a state for which ok holds, and returns it.
func (r *reader) state(t *testing.T, what string, ok func(s messaging.State) bool) (s messaging.State) {
	t.Helper()
	r.pass(t, what, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.states) == 0 {
			return false
		}
		s = r.states[len(r.states)-1]
		return ok(s)
	})
	return s
}

func (r *reader) connected(t *testing.T) {
	t.Helper()
	r.state(t, "connected", func(s messaging.State) bool { return s.Connected })
	if r.b.Taking != nil {
		r.pass(t, "taking messages", r.b.Taking)
	}
}

// next returns the next message that Work gets.
func (r *reader) next(t *testing.T) *item {
	t.Helper()
	return r.some(t, 1)[0]
}

// some returns the next n messages that Work gets.
func (r *reader) some(t *testing.T, n int) (got []*item) {
	t.Helper()
	r.pass(t, fmt.Sprintf("given %d messages", n), func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.items) < n {
			return false
		}
		got, r.items = slices.Clone(r.items[:n]), r.items[n:]
		return true
	})
	return got
}

// none fails the test if Work gets another message.
func (r *reader) none(t *testing.T, when string) {
	t.Helper()
	time.Sleep(quiet)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items) > 0 {
		t.Fatalf("Work got %.40q %s", r.items[0].Value, when)
	}
}

// work makes Work return the messages that it has and no test has looked at.
func (r *reader) work() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, i := range r.items {
		i.end(true)
	}
	r.items = nil
}

// rest fails the test unless Work gets the messages with the values want, in any
// order, and no other one. They were those of a consumer that is gone, so nobody
// gets them where the broker Loses them.
func (r *reader) rest(t *testing.T, want ...string) {
	t.Helper()
	if r.b.Loses {
		want = nil
	}
	var got []*item
	for range want {
		i := r.next(t)
		got = append(got, i)
		i.end(true)
	}
	if values := values(got); !slices.Equal(values, want) {
		t.Errorf("the other consumer got %q, want %q", values, want)
	}
	r.none(t, "that the group has confirmed, or that is lost")
	r.finished(t)
}

// finished waits until the group has confirmed every message.
func (r *reader) finished(t *testing.T) {
	t.Helper()
	r.pass(t, "through with all messages", func() bool { return r.b.Unconfirmed() == 0 })
}

func (r *reader) closing(ctx context.Context) <-chan struct{} {
	closed := make(chan struct{})
	go func() { defer close(closed); r.Close(ctx) }()
	return closed
}

func wait(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(patience):
		t.Fatal(what)
	}
}

// partitioned reports whether the broker has partitions.
func (b *Bench) partitioned() bool { return b.Kind == Kafka }

// keeps reports whether the broker keeps messages for a group without a
// consumer.
func (b *Bench) keeps() bool { return b.Kind != MQTT || b.Hand }

// places reports whether the broker says when it got a message and where it has it.
func (b *Bench) places() bool { return b.Kind != MQTT }

// atATime makes Work take n messages at a time, of which a Kafka does one for
// each partition.
func (b *Bench) atATime(n int) {
	if !b.partitioned() {
		b.Subscription.MaxInFlight = n
	}
}

// publish stores one message for each value, in partition 0.
func (b *Bench) publish(values ...string) {
	for _, v := range values {
		b.Publish(0, &ingress.Message{Topic: b.Topic, Value: []byte(v)})
	}
}

func values(items []*item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = string(it.Value)
	}
	slices.Sort(out)
	return out
}

// inOrder returns items in the order of their values: Work gets those that it has
// beside each other in any order.
func inOrder(items []*item) []*item {
	slices.SortFunc(items, func(a, b *item) int { return bytes.Compare(a.Value, b.Value) })
	return items
}

// large returns a value that begins with begin and is larger than a request of b takes.
func (b *Bench) large(begin string) string {
	b.Subscription.MaxValueBytes, b.Subscription.MaxHeaderBytes = 1<<10, 1<<10
	return begin + strings.Repeat(".", 2<<10+beside)
}

func sorted(hs []messaging.Header) []messaging.Header {
	return slices.SortedFunc(slices.Values(hs), func(a, b messaging.Header) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Value, b.Value))
	})
}

func arrivesWhole(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	m := &ingress.Message{
		Topic: b.Topic, Value: []byte("{\"order\":7}\x00\xff"),
		Headers: []messaging.Header{{Name: "Partner", Value: "Zoë, a=b"}, {Name: "ruralz-message-id", Value: "order-7"}, {Name: "x-empty", Value: ""}},
	}
	if b.partitioned() {
		m.Key = []byte("order\x007")
	}
	if b.ContentType {
		m.ContentType = "application/json"
	}
	b.Publish(0, m)
	i := r.next(t)
	if i.Topic != m.Topic || i.ID() != "order-7" || i.ContentType != m.ContentType || !bytes.Equal(i.Value, m.Value) || !bytes.Equal(i.Key, m.Key) {
		t.Errorf("arrived %+v, want %+v", *i.Message, *m)
	}
	if got, want := sorted(i.Headers), sorted(m.Headers); !slices.Equal(got, want) {
		t.Errorf("headers %q, want %q", got, want)
	}
	if b.places() == i.Time.IsZero() || b.places() == (i.Position == "") {
		t.Errorf("time %v and position %q, which only a broker has that keeps messages", i.Time, i.Position)
	}
	i.end(true)
	r.finished(t)
}

// headers returns n headers in the order of their names. They are short, since a stream of
// NATS takes 64 KiB of them with a message.
func headers(n int) []messaging.Header {
	const letters, each = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", 200
	all := make([]messaging.Header, n)
	for i := range all {
		name, value := i/each, i%len(letters)
		all[i] = messaging.Header{Name: letters[name : name+1], Value: letters[value : value+1]}
	}
	return all
}

func arrivesWithHeaders(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	for _, n := range []int{ingress.MaxHeaders - 1, ingress.MaxHeaders, 10_000} {
		m := &ingress.Message{Topic: b.Topic, Value: fmt.Append(nil, n), Headers: headers(n)}
		if b.Kind != JetStream {
			slices.Reverse(m.Headers) // The others have the order in which the headers came.
		}
		if b.ContentType {
			m.ContentType = "application/json"
		}
		b.Publish(0, m)
		i := r.next(t)
		if !bytes.Equal(i.Value, m.Value) || i.ContentType != m.ContentType {
			t.Errorf("arrived %q of the type %q, want %q of %q", i.Value, i.ContentType, m.Value, m.ContentType)
		}
		if want := m.Headers[:min(n, ingress.MaxHeaders)]; !slices.Equal(i.Headers, want) {
			t.Errorf("of %d headers %d arrived, want the first %d of them", n, len(i.Headers), len(want))
		}
		i.end(true)
	}
	r.finished(t)
}

func arrivesEmpty(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.Publish(0, &ingress.Message{Topic: b.Topic, Value: []byte{}})
	i := r.next(t)
	if i.Value == nil || len(i.Value) != 0 || i.Key != nil || len(i.Headers) != 0 {
		t.Errorf("arrived %+v, want a value of no bytes and nothing else", *i.Message)
	}
	i.end(true)
	if b.partitioned() {
		b.Publish(0, &ingress.Message{Topic: b.Topic, Key: []byte("order-7")})
		i = r.next(t)
		if i.Value != nil || string(i.Key) != "order-7" {
			t.Errorf("arrived %+v, want a record with a key and without a value", *i.Message)
		}
		i.end(true)
	}
	r.finished(t)
}

func arrivesLarge(t *testing.T, b *Bench) {
	b.atATime(1)
	large := b.large("large")
	r := open(t, b)
	r.connected(t)
	b.publish("before", large, "after")
	for _, want := range []string{"before", large, "after"} {
		i := r.next(t)
		if string(i.Value) != want {
			t.Errorf("arrived a value of %d bytes, want %d", len(i.Value), len(want))
		}
		i.end(true)
	}
	r.finished(t)
}

func arrivesLargeAlone(t *testing.T, b *Bench) {
	if b.partitioned() {
		t.Skip("a Kafka has one message of each partition at a time")
	}
	b.atATime(4)
	first, second := b.large("2"), b.large("3")
	r := open(t, b)
	r.connected(t)
	b.publish("1", first, second, "4")
	working := inOrder(r.some(t, 2))
	if got := values(working); !slices.Equal(got, []string{"1", first}) {
		t.Fatalf("Work has messages of %d and %d bytes, want the small one and the first large one", len(got[0]), len(got[1]))
	}
	r.none(t, "beside a message that is too large for a request")
	working[1].end(true)
	after := inOrder(r.some(t, 2))
	if got := values(after); !slices.Equal(got, []string{second, "4"}) {
		t.Errorf("Work got messages of %d and %d bytes once the first large one was done", len(got[0]), len(got[1]))
	}
	for _, i := range append(after, working[0]) {
		i.end(true)
	}
	r.finished(t)
}

func drops(t *testing.T, b *Bench) {
	if b.keeps() {
		t.Skip("the broker takes no message that is so large")
	}
	type drop struct {
		topic string
		size  int64
	}
	dropped := make(chan drop, 8)
	b.Subscription.Dropped = func(topic string, size int64) { dropped <- drop{topic, size} }
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("before")
	b.Publish(0, &ingress.Message{Topic: b.Topic, Value: make([]byte, ingress.MaxMessageBytes)})
	b.publish("after")
	for _, want := range []string{"before", "after"} {
		i := r.next(t)
		if string(i.Value) != want {
			t.Errorf("arrived a value of %d bytes, want %q", len(i.Value), want)
		}
		i.end(true)
	}
	r.finished(t)
	if len(dropped) != 1 {
		t.Fatalf("the consumer dropped %d messages, want one", len(dropped))
	}
	if d := <-dropped; d.topic != b.Topic || d.size <= ingress.MaxMessageBytes || d.size > ingress.MaxMessageBytes+beside {
		t.Errorf("the consumer dropped %+v, want the topic and the size of the packet", d)
	}
}

func confirms(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("1")
	i := r.next(t)
	b.Clock.Pass(2 * time.Second)
	time.Sleep(quiet)
	if n := b.Unconfirmed(); n != 1 {
		t.Errorf("%d messages are left to confirm while Work has one", n)
	}
	if i.stopped() || i.ctx.Err() != nil {
		t.Error("the consumer wants a message back that nobody else needs")
	}
	i.end(true)
	r.finished(t)
}

func limits(t *testing.T, b *Bench) {
	if b.partitioned() {
		t.Skip("a Kafka has one message of each partition at a time")
	}
	b.atATime(3)
	r := open(t, b)
	r.connected(t)
	b.publish("1", "2", "3", "4", "5", "6", "7", "8")
	// A broker of MQTT gives no message for one that is done before an older one.
	working := inOrder(r.some(t, 3))
	var seen []string
	for len(working) > 0 {
		r.none(t, "beyond those that it asked for")
		i := working[0]
		working = working[1:]
		seen = append(seen, string(i.Value))
		i.end(true)
		if len(seen)+len(working) < 8 {
			working = append(working, r.next(t))
		}
	}
	slices.Sort(seen)
	if want := []string{"1", "2", "3", "4", "5", "6", "7", "8"}; !slices.Equal(seen, want) {
		t.Errorf("Work got %q, want %q", seen, want)
	}
	r.finished(t)
}

func keepsOrder(t *testing.T, b *Bench) {
	if !b.partitioned() {
		t.Skip("the broker has no partitions")
	}
	r := open(t, b)
	r.connected(t)
	for n := range 3 {
		for p := range 2 {
			b.Publish(p, &ingress.Message{Topic: b.Topic, Value: fmt.Appendf(nil, "%d of %d", n, p)})
		}
	}
	for n := range 3 {
		both := r.some(t, 2)
		if got, want := values(both), []string{fmt.Sprintf("%d of 0", n), fmt.Sprintf("%d of 1", n)}; !slices.Equal(got, want) {
			t.Fatalf("Work has %q, want %q", got, want)
		}
		r.none(t, "before it was done with the one before")
		for _, i := range both {
			i.end(true)
		}
	}
	r.finished(t)
}

func givesBack(t *testing.T, b *Bench) {
	if b.Kind != JetStream {
		t.Skip("the broker takes no message back alone")
	}
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("1")
	first := r.next(t)
	first.end(false)
	again := r.next(t)
	if again.Position != first.Position || string(again.Value) != "1" {
		t.Errorf("%q came again at %q, want the message at %q", again.Value, again.Position, first.Position)
	}
	again.end(true)
	r.finished(t)
}

func givesBackAll(t *testing.T, b *Bench) {
	if b.keeps() {
		t.Skip("the connection has nothing to do with the messages")
	}
	b.atATime(2)
	r := open(t, b)
	r.connected(t)
	b.publish("back", "beside", "waits")
	working := inOrder(r.some(t, 2))
	other := open(t, b)
	other.connected(t)
	working[0].end(false)
	wait(t, working[1].Stop, "the consumer never wanted the message back that came on the same connection")
	r.none(t, "of a connection that ends")
	if got := r.States(); len(got) != 1 {
		t.Errorf("the consumer told %v before Work was done with the other message", got)
	}
	working[1].end(true)
	r.pass(t, "connected again", func() bool { return len(r.States()) >= 3 })
	if got := r.States(); len(got) != 3 || got[1].Connected || got[1].Err.Kind != resilience.KindReset || !got[2].Connected {
		t.Errorf("the consumer told %v, want a connection that ended, and then another one", got)
	}
	other.rest(t, "back", "waits")
	b.publish("1", "2")
	both := append(r.some(t, 1), other.next(t))
	if got := values(both); !slices.Equal(got, []string{"1", "2"}) {
		t.Errorf("the consumers got %q afterwards, want one message each", got)
	}
	for _, i := range both {
		i.end(true)
	}
	r.finished(t)
}

func pauses(t *testing.T, b *Bench) {
	b.atATime(2)
	r := open(t, b)
	r.connected(t)
	b.publish("poison")
	poison := r.next(t)
	b.Publish(1, &ingress.Message{Topic: b.Topic, Value: []byte("beside")})
	beside := r.next(t)
	poison.Pause(true)
	if b.Taking != nil {
		r.pass(t, "without a subscription", func() bool { return !b.Taking() })
	}
	beside.end(true)
	if b.partitioned() {
		// The other partition goes on.
		b.Publish(1, &ingress.Message{Topic: b.Topic, Value: []byte("other")})
		other := r.next(t)
		if string(other.Value) != "other" {
			t.Errorf("Work got %q, want the next message of the other partition", other.Value)
		}
		other.end(true)
	}
	if b.keeps() {
		b.publish("waits")
	}
	r.none(t, "while the source is paused")
	if poison.stopped() {
		t.Error("the consumer wants a paused message back")
	}
	poison.Pause(false)
	poison.end(true)
	if !b.keeps() {
		r.connected(t)
		b.publish("waits")
	}
	i := r.next(t)
	if string(i.Value) != "waits" {
		t.Errorf("Work got %q once the source goes on", i.Value)
	}
	i.end(true)
	r.finished(t)
}

func pausesAtTwo(t *testing.T, b *Bench) {
	b.atATime(3)
	r := open(t, b)
	r.connected(t)
	publish := func(partition int, value string) {
		b.Publish(partition, &ingress.Message{Topic: b.Topic, Value: []byte(value)})
	}
	publish(0, "first")
	first := r.next(t)
	publish(1, "second")
	second := r.next(t)
	first.Pause(true)
	second.Pause(true)
	if b.Taking != nil {
		r.pass(t, "without a subscription", func() bool { return !b.Taking() })
	}
	want := []string{"a", "b"}
	if b.keeps() {
		publish(0, "a")
		publish(1, "b")
	}
	r.none(t, "while the source is paused at two messages")
	first.Pause(false)
	first.end(true)
	if b.partitioned() {
		// Each partition goes on by itself.
		i := r.next(t)
		if string(i.Value) != "a" {
			t.Errorf("Work got %q, want the next message of the partition that goes on", i.Value)
		}
		i.end(true)
		want = want[1:]
	}
	r.none(t, "while the source is paused at the second message")
	second.Pause(false)
	second.end(true)
	if !b.keeps() {
		r.connected(t)
		publish(0, "a")
		publish(1, "b")
	}
	items := r.some(t, len(want))
	if got := values(items); !slices.Equal(got, want) {
		t.Errorf("Work got %q once the source goes on, want %q", got, want)
	}
	for _, i := range items {
		i.end(true)
	}
	r.finished(t)
	if got := r.States(); len(got) != 1 {
		t.Errorf("the consumer told %v, want nothing of a pause", got)
	}
}

func pausesAtLarge(t *testing.T, b *Bench) {
	if b.partitioned() {
		t.Skip("a Kafka has one message of each partition at a time")
	}
	b.atATime(2)
	first, second := b.large("1"), b.large("2")
	r := open(t, b)
	r.connected(t)
	b.publish(first, second, "3")
	poison := r.next(t)
	poison.Pause(true)
	if b.Taking != nil {
		r.pass(t, "without a subscription", func() bool { return !b.Taking() })
	}
	r.none(t, "while the source is paused")
	poison.Pause(false)
	poison.end(true)
	rest := inOrder(r.some(t, 2))
	if got := values(rest); !slices.Equal(got, []string{second, "3"}) {
		t.Errorf("Work got messages of %d and %d bytes once the source goes on", len(got[0]), len(got[1]))
	}
	for _, i := range rest {
		i.end(true)
	}
	r.finished(t)
	r.connected(t)
	b.publish("4")
	r.next(t).end(true)
	r.finished(t)
	if got := r.States(); len(got) != 1 {
		t.Errorf("the consumer told %v, want nothing of a pause", got)
	}
}

func beginsAtLatest(t *testing.T, b *Bench) {
	if !b.keeps() {
		t.Skip("the broker keeps nothing to begin at")
	}
	b.atATime(2)
	b.Subscription.Start = v1alpha1.EventStartLatest
	b.publish("old")
	r := open(t, b)
	r.connected(t)
	b.publish("new")
	i := r.next(t)
	if string(i.Value) != "new" {
		t.Errorf("Work got %q, want the first message after the group began", i.Value)
	}
	i.end(true)
	r.finished(t)
}

// one waits until each reader has one message that it may keep, and gives back
// those that go to the other reader.
func one(t *testing.T, readers ...*reader) []*item {
	t.Helper()
	working := make([][]*item, len(readers))
	for over := time.After(patience); ; {
		fine := true
		for n, r := range readers {
			r.mu.Lock()
			working[n], r.items = append(working[n], r.items...), nil
			r.mu.Unlock()
			working[n] = slices.DeleteFunc(working[n], func(i *item) bool {
				moves := i.stopped()
				if moves {
					i.end(false)
				}
				return moves
			})
			fine = fine && len(working[n]) == 1
		}
		if fine {
			return slices.Concat(working...)
		}
		select {
		case <-time.After(5 * time.Millisecond):
			readers[0].b.Clock.Pass(250 * time.Millisecond)
		case <-over:
			t.Fatalf("the consumers have %d and %d messages, want one each", len(working[0]), len(working[1]))
		}
	}
}

func shares(t *testing.T, b *Bench) {
	if b.Hand && b.partitioned() {
		t.Skip("one consumer may have the partitions of all topics")
	}
	b.atATime(1)
	r1, r2 := open(t, b), open(t, b)
	r1.connected(t)
	r2.connected(t)
	for p := range 2 {
		b.Publish(p, &ingress.Message{Topic: b.Topic, Value: fmt.Append(nil, p)})
	}
	both := one(t, r1, r2)
	if got := values(both); !slices.Equal(got, []string{"0", "1"}) {
		t.Errorf("the consumers have %q, want one message each", got)
	}
	for _, i := range both {
		i.end(true)
	}
	r1.finished(t)
	r1.none(t, "that the group has confirmed")
	r2.none(t, "that the group has confirmed")
}

func closes(t *testing.T, b *Bench) {
	if !b.keeps() {
		t.Skip("the broker may give nobody else what it has for the consumer")
	}
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("first", "second")
	i := r.next(t)
	closed := r.closing(t.Context())
	wait(t, i.Stop, "a closing consumer never said so")
	time.Sleep(quiet)
	if isClosed(closed) || i.ctx.Err() != nil {
		t.Error("Close does not wait for the message that Work has")
	}
	i.end(true)
	r.pass(t, "closed", func() bool { return isClosed(closed) })
	r.none(t, "after Close")
	// Before Close returns, the broker knows what is done.
	if n := b.Unconfirmed(); n != 1 {
		t.Errorf("%d messages are left to confirm after Close, want the second one", n)
	}
}

func worksOff(t *testing.T, b *Bench) {
	if b.keeps() {
		t.Skip("the broker gives the others what the consumer leaves")
	}
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("1", "2", "3")
	i := r.next(t)
	closed := r.closing(t.Context())
	r.pass(t, "without a subscription", func() bool { return !b.Taking() })
	for _, want := range []string{"1", "2", "3"} {
		if want != "1" {
			i = r.next(t)
		}
		if string(i.Value) != want {
			t.Errorf("Work got %q, want %q", i.Value, want)
		}
		time.Sleep(quiet)
		if i.stopped() || i.ctx.Err() != nil {
			t.Errorf("a closing consumer wants %q back, which nobody else gets", want)
		}
		if isClosed(closed) {
			t.Errorf("Close does not wait for %q", want)
		}
		i.end(true)
	}
	r.pass(t, "closed", func() bool { return isClosed(closed) })
	r.none(t, "after Close")
	if n := b.Unconfirmed(); n != 0 {
		t.Errorf("%d messages are left to confirm after Close", n)
	}
}

func handsOver(t *testing.T, b *Bench) {
	if b.keeps() {
		t.Skip("the broker gives the others what the consumer leaves")
	}
	b.atATime(1)
	r1, r2 := open(t, b), open(t, b)
	r1.connected(t)
	r2.connected(t)
	b.publish("1", "2", "3", "4", "5", "6")
	first := r1.next(t)
	closed := r1.closing(t.Context())
	b.publish("7", "8")
	first.end(true)
	r1.pass(t, "closed", func() bool {
		r1.work()
		r2.work()
		return isClosed(closed) && b.Unconfirmed() == 0
	})
	if len(r1.all) < 2 {
		t.Errorf("the closing consumer did %q alone", values(r1.all))
	}
	all := values(slices.Concat(r1.all, r2.all))
	if want := []string{"1", "2", "3", "4", "5", "6", "7", "8"}; !slices.Equal(all, want) {
		t.Errorf("the consumers did %q, want each message once", all)
	}
}

// ending is a consumer that closes while Work has two messages, poison and beside,
// and the broker has a third one for it.
type ending struct {
	poison, beside *item
	// cancel ends the context of Close.
	cancel context.CancelFunc
}

// closesShort returns a test in which something keeps a closing consumer from
// working off what its broker has for it. It happens before Close, or after it.
func closesShort(before, after func(t *testing.T, e *ending)) func(t *testing.T, b *Bench) {
	return func(t *testing.T, b *Bench) {
		if b.keeps() {
			t.Skip("a closing consumer gives back what it has in any case")
		}
		b.atATime(2)
		r := open(t, b)
		r.connected(t)
		b.publish("poison", "beside", "waits")
		working := inOrder(r.some(t, 2))
		other := open(t, b)
		other.connected(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := &ending{beside: working[0], poison: working[1], cancel: cancel}
		if before != nil {
			before(t, e)
		}
		closed := r.closing(ctx)
		if after != nil {
			time.Sleep(quiet)
			if e.poison.stopped() || e.beside.stopped() {
				t.Error("the consumer wants a message back that it has time for")
			}
			after(t, e)
		}
		wait(t, e.beside.Stop, "the closing consumer never wanted its messages back")
		if !isClosed(ctx.Done()) && e.beside.ctx.Err() != nil {
			t.Error("Work is cut off though there is time")
		}
		e.beside.end(true)
		e.poison.end(false)
		r.pass(t, "closed", func() bool { return isClosed(closed) })
		r.none(t, "after it was to give it back")
		// The broker knows of what was done.
		other.rest(t, "poison", "waits")
	}
}

// runsOut is what happens to e when Close has no time left.
func runsOut(t *testing.T, e *ending) {
	e.cancel()
	wait(t, e.poison.Stop, "a closing consumer never said that its time is over")
	wait(t, e.poison.ctx.Done(), "Work is not cut off though Close has no time left")
}

func closesAlone(t *testing.T, b *Bench) {
	if b.keeps() {
		t.Skip("the consumer has to confirm what is done on another connection")
	}
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("under way", "waits")
	i := r.next(t)
	closed := r.closing(t.Context())
	r.pass(t, "without a subscription", func() bool { return !b.Taking() })
	b.Stop()
	wait(t, i.Stop, "the consumer does not want a message back that it cannot confirm")
	b.Start()
	time.Sleep(quiet)
	if isClosed(closed) || i.ctx.Err() != nil {
		t.Error("Close does not wait for the message that Work has")
	}
	i.end(true)
	r.pass(t, "closed", func() bool { return isClosed(closed) })
	r.none(t, "after its connection")
	if got := r.States(); len(got) != 2 || got[1].Err == nil {
		t.Errorf("the consumer told %v, want that its connection ended, and no other one", got)
	}
}

func closesPaused(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("poison")
	i := r.next(t)
	i.Pause(true)
	closed := r.closing(t.Context())
	wait(t, i.Stop, "a closing consumer never said so")
	// Work has done it at the last moment.
	i.end(true)
	r.pass(t, "closed", func() bool { return isClosed(closed) })
	if n := b.Unconfirmed(); n != 0 {
		t.Errorf("%d messages are left to confirm after Close", n)
	}
}

func givesUp(t *testing.T, b *Bench) {
	if !b.keeps() {
		t.Skip("the broker has the message no more once the consumer is gone")
	}
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("cut")
	i := r.next(t)
	ctx, cancel := context.WithCancel(t.Context())
	closed := r.closing(ctx)
	wait(t, i.Stop, "a closing consumer never said so")
	if i.ctx.Err() != nil {
		t.Error("Work is cut off though there is time")
	}
	cancel()
	wait(t, i.ctx.Done(), "Work is not cut off though Close has no time left")
	i.end(false)
	r.pass(t, "closed", func() bool { return isClosed(closed) })
	next := open(t, b)
	again := next.next(t)
	if again.Position != i.Position || string(again.Value) != "cut" {
		t.Errorf("the next consumer got %q at %q, want the message at %q", again.Value, again.Position, i.Position)
	}
	again.end(true)
	next.finished(t)
}

func leaves(t *testing.T, b *Bench) {
	b.atATime(2)
	r1, r2 := open(t, b), open(t, b)
	r1.connected(t)
	r2.connected(t)
	closed := r1.closing(t.Context())
	r2.pass(t, "alone", func() bool { return isClosed(closed) })
	for p := range 2 {
		b.Publish(p, &ingress.Message{Topic: b.Topic, Value: fmt.Append(nil, p)})
	}
	both := r2.some(t, 2)
	if got := values(both); !slices.Equal(got, []string{"0", "1"}) {
		t.Errorf("the consumer that is left has %q, want both messages", got)
	}
	for _, i := range both {
		i.end(true)
	}
	r2.finished(t)
}

func opensWithoutBroker(t *testing.T, b *Bench) {
	b.atATime(1)
	b.Stop()
	r := open(t, b)
	s := r.state(t, "away", func(s messaging.State) bool { return s.Err != nil })
	if s.Err.Kind != resilience.KindConnect || s.Connected {
		t.Errorf("state = %+v, want no connection and a connect error", s)
	}
	b.Start()
	r.connected(t)
	b.publish("late")
	r.next(t).end(true)
	r.finished(t)
}

func comesBack(t *testing.T, b *Bench) {
	b.atATime(1)
	r := open(t, b)
	r.connected(t)
	b.publish("under way")
	i := r.next(t)
	b.Stop()
	r.state(t, "away", func(s messaging.State) bool { return s.Err != nil })
	if !b.keeps() {
		wait(t, i.Stop, "the consumer does not want a message back that it cannot confirm")
	}
	i.end(true)
	b.Start()
	r.connected(t)
	b.publish("next")
	// The first message may come again, since the broker could not hear that it is
	// done.
	for seen := ""; seen != "next"; {
		i := r.next(t)
		seen = string(i.Value)
		i.end(true)
	}
	r.finished(t)
}

func saysOnce(t *testing.T, b *Bench) {
	b.atATime(1)
	b.Stop()
	r := open(t, b)
	r.state(t, "away", func(s messaging.State) bool { return s.Err != nil })
	// Several tries end for the same reason.
	for range 20 {
		time.Sleep(time.Millisecond)
		b.Clock.Pass(250 * time.Millisecond)
	}
	b.Start()
	r.connected(t)
	b.publish("1", "2")
	for range 2 {
		r.next(t).end(true)
	}
	r.finished(t)
	if got := r.States(); len(got) != 2 || got[0].Connected || !got[1].Connected {
		t.Errorf("the consumer told %v, want once that it is away and once that it is there", got)
	}
}

func refusesSignIn(t *testing.T, b *Bench) {
	b.atATime(1)
	b.RefuseSignIn(true)
	r := open(t, b)
	s := r.state(t, "refused", func(s messaging.State) bool { return s.Err != nil })
	if s.Err.Kind != resilience.KindRefused || s.Err.Reason != messaging.ReasonSignIn {
		t.Errorf("state = %v, want a refused sign-in", s.Err)
	}
	b.RefuseSignIn(false)
	r.connected(t)
}

func waitsForTopic(t *testing.T, b *Bench) {
	if b.Hide == nil {
		t.Skip("the broker knows every topic")
	}
	b.atATime(1)
	b.Hide(true)
	r := open(t, b)
	s := r.state(t, "refused", func(s messaging.State) bool { return s.Err != nil })
	if s.Err.Kind != resilience.KindRefused || s.Err.Reason != b.Hidden {
		t.Errorf("state = %v, want %v", s.Err, b.Hidden)
	}
	b.Hide(false)
	r.connected(t)
	b.publish("1")
	r.next(t).end(true)
	r.finished(t)
}
