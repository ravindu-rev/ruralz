// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messagingtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Bench is one client with a broker of its own that runs.
type Bench struct {
	// Open is the client's.
	Open messaging.Open
	// Producer reaches the broker, with acks all. Run sets OnState and OnFault.
	Producer messaging.Producer
	// Clock is the clock of Producer.
	Clock *clocktest.Fake
	// Topic is a topic or subject that the broker takes.
	Topic string
	// Keys says that a message of the protocol has a key, and that it may have no
	// value.
	Keys bool
	// Repeats says that the client sends a message again by itself, so that a
	// connection that breaks does not end it.
	Repeats bool

	// Received returns the messages that arrived so far, in order.
	Received func() []messaging.Message
	// Stop ends the connections and refuses new ones until Start.
	Stop, Start func()
	// Mute makes the broker take messages and confirm none, until it is called
	// with false.
	Mute func(mute bool)
	// RefuseSignIn makes the broker refuse every sign-in, or none any more.
	RefuseSignIn func(refuse bool)
}

// Run runs the tests that every client passes, each with a bench of its own. Each is in a
// bubble of testing/synctest, where time passes only once nobody has anything left to do,
// so how fast the machine is decides nothing. The broker of a bench is in the process, too,
// and reached in memory.
func Run(t *testing.T, bench func(t *testing.T) *Bench) {
	t.Helper()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, b *Bench)
	}{
		{"a message arrives whole", arrivesWhole},
		{"a value of no bytes arrives", arrivesEmpty},
		{"many messages at a time arrive once each", arrivesOnce},
		{"a client opens while the broker is away", opensWithoutBroker},
		{"a message goes out on the connection that it waited for", waitsForConnection},
		{"a message that nobody waits for any more never goes out", givesUpWaiting},
		{"a broken connection ends the messages under way", breaks},
		{"the end of its context ends a publish", ends},
		{"a refused sign-in is no broker that is away", refusesSignIn},
		{"a closing client waits for the messages under way", closes},
		{"a closing client gives up at the end of its context", givesUp},
		{"acks none waits for no confirmation", waitsForNobody},
		{"a client goes on after a panic at a message", goesOnAfterAPanic},
		{"a client tells of a panic after which it connects no more", tellsOfAPanic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.run(t, bench(t)) })
		})
	}
}

// patience is how long a test waits for something that has to happen; it ends
// only tests that fail.
const patience = 30 * time.Second

// client is an open client with the states that it told.
type client struct {
	messaging.Publisher
	b *Bench

	mu     sync.Mutex
	states []messaging.State
	told   chan struct{}
}

func open(t *testing.T, b *Bench) *client {
	t.Helper()
	return openWith(t, b, func(messaging.State) {})
}

// openWith opens a client whose OnState ends with then.
func openWith(t *testing.T, b *Bench, then func(s messaging.State)) *client {
	t.Helper()
	c := &client{b: b, told: make(chan struct{})}
	p := b.Producer
	p.OnState = func(s messaging.State) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.states = append(c.states, s)
		close(c.told)
		c.told = make(chan struct{})
		then(s)
	}
	pub, err := b.Open(p)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	c.Publisher = pub
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pub.Close(ctx)
	})
	return c
}

// await returns the first state for which ok holds, from the newest one on. The
// clock goes on meanwhile, so that the pauses between two tries pass.
func (c *client) await(t *testing.T, what string, ok func(s messaging.State) bool) messaging.State {
	t.Helper()
	deadline := time.After(patience)
	for {
		c.mu.Lock()
		told := c.told
		if n := len(c.states); n > 0 && ok(c.states[n-1]) {
			s := c.states[n-1]
			c.mu.Unlock()
			return s
		}
		c.mu.Unlock()
		select {
		case <-told:
		case <-time.After(5 * time.Millisecond):
			c.b.Clock.Pass(time.Second)
		case <-deadline:
			t.Fatalf("the client never said that it is %s", what)
		}
	}
}

func (c *client) connected(t *testing.T) {
	t.Helper()
	c.await(t, "connected", func(s messaging.State) bool { return s.Connected })
}

// publish is a message under way.
type publish struct {
	receipt  messaging.Receipt
	err      error
	ended    chan struct{}
	released atomic.Int32
	// free is closed by the first release.
	free chan struct{}
}

func (c *client) publish(ctx context.Context, m *messaging.Message) *publish {
	p := &publish{ended: make(chan struct{}), free: make(chan struct{})}
	go func() {
		defer close(p.ended)
		p.receipt, p.err = c.Publish(ctx, m, func() {
			if p.released.Add(1) == 1 {
				close(p.free)
			}
		})
	}()
	return p
}

// end returns the error of the publish, which released its message once.
func (p *publish) end(t *testing.T) error {
	t.Helper()
	wait(t, p.ended, "the publish never ended")
	wait(t, p.free, "the message was never released")
	if n := p.released.Load(); n != 1 {
		t.Errorf("the message was released %d times", n)
	}
	return p.err
}

func wait(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(patience):
		t.Fatal(what)
	}
}

// arrived waits until n messages have arrived and returns them.
func (b *Bench) arrived(t *testing.T, n int) []messaging.Message {
	t.Helper()
	for deadline := time.Now().Add(patience); ; {
		got := b.Received()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d messages arrived, want %d", len(got), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (b *Bench) message(value string) *messaging.Message {
	return &messaging.Message{Topic: b.Topic, Value: []byte(value), ID: "id-" + value}
}

func kindOf(err error) (resilience.Kind, messaging.Reason) {
	var e *messaging.Error
	if !errors.As(err, &e) {
		return resilience.KindNone, messaging.ReasonNone
	}
	return e.Kind, e.Reason
}

func arrivesWhole(t *testing.T, b *Bench) {
	c := open(t, b)
	m := b.message("{\"order\":7}\x00\xff")
	m.ID = "4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7"
	m.Headers = []messaging.Header{{Name: "content-type", Value: "application/json"}, {Name: "Partner", Value: "Zoë, a=b"}, {Name: "x-empty", Value: ""}}
	if b.Keys {
		m.Key = []byte("order\x007")
	}
	if err := c.publish(t.Context(), m).end(t); err != nil {
		t.Fatalf("Publish = %v", err)
	}
	got := b.arrived(t, 1)
	if len(got) != 1 {
		t.Fatalf("%d messages arrived, want 1", len(got))
	}
	if g := got[0]; g.Topic != m.Topic || g.ID != m.ID || !bytes.Equal(g.Value, m.Value) || !bytes.Equal(g.Key, m.Key) || !slices.Equal(g.Headers, m.Headers) {
		t.Errorf("arrived %+v, want %+v", g, *m)
	}
}

// arrivesEmpty checks a message without bytes, and one without a value, which is another
// one for Kafka alone.
func arrivesEmpty(t *testing.T, b *Bench) {
	c := open(t, b)
	for i, null := range []bool{false, true} {
		m := b.message("")
		m.Value, m.Null = nil, null
		if err := c.publish(t.Context(), m).end(t); err != nil {
			t.Fatalf("Publish = %v", err)
		}
		if got := b.arrived(t, i+1)[i]; len(got.Value) != 0 || got.ID != m.ID || got.Null != (null && b.Keys) {
			t.Errorf("arrived %+v, want %+v", got, *m)
		}
	}
}

func arrivesOnce(t *testing.T, b *Bench) {
	c := open(t, b)
	c.connected(t)
	const n = 64
	all := make([]*publish, n)
	for i := range all {
		all[i] = c.publish(t.Context(), b.message(fmt.Sprint(i)))
	}
	for i, p := range all {
		if err := p.end(t); err != nil {
			t.Errorf("message %d: %v", i, err)
		}
	}
	seen := map[string]int{}
	for _, m := range b.arrived(t, n) {
		seen[string(m.Value)]++
	}
	for i := range n {
		if got := seen[fmt.Sprint(i)]; got != 1 {
			t.Errorf("message %d arrived %d times", i, got)
		}
	}
}

func opensWithoutBroker(t *testing.T, b *Bench) {
	b.Stop()
	c := open(t, b)
	s := c.await(t, "away", func(s messaging.State) bool { return s.Err != nil })
	if s.Err.Kind != resilience.KindConnect || s.Connected {
		t.Errorf("state = %+v, want no connection and a connect error", s)
	}
	at := b.Clock.Now().Add(b.Producer.ConnectTimeout)
	p := c.publish(t.Context(), b.message("early"))
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := b.Clock.BlockUntilDue(ctx, at); err != nil {
		t.Fatal("the message does not wait for a connection")
	}
	b.Clock.Pass(b.Producer.ConnectTimeout)
	if k, _ := kindOf(p.end(t)); k != resilience.KindConnect {
		t.Errorf("Publish = %v, want a connect error", p.err)
	}
	b.Start()
	c.connected(t)
	if err := c.publish(t.Context(), b.message("late")).end(t); err != nil {
		t.Fatalf("Publish once the broker is back = %v", err)
	}
	if got := b.arrived(t, 1); len(got) != 1 || string(got[0].Value) != "late" {
		t.Errorf("arrived %+v, want only the message that was not told to have failed", got)
	}
}

func waitsForConnection(t *testing.T, b *Bench) {
	b.Stop()
	b.Producer.ConnectTimeout = time.Hour
	c := open(t, b)
	c.await(t, "away", func(s messaging.State) bool { return s.Err != nil })
	at := b.Clock.Now().Add(time.Hour)
	p := c.publish(t.Context(), b.message("patient"))
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := b.Clock.BlockUntilDue(ctx, at); err != nil {
		t.Fatal("the message does not wait for a connection")
	}
	b.Start()
	c.connected(t)
	if err := p.end(t); err != nil {
		t.Errorf("Publish = %v", err)
	}
}

// givesUpWaiting holds a client to what the error says of a message whose context ended
// while it waited for a connection: no broker has it, and none gets it later.
func givesUpWaiting(t *testing.T, b *Bench) {
	b.Stop()
	b.Producer.ConnectTimeout = time.Hour
	c := open(t, b)
	c.await(t, "away", func(s messaging.State) bool { return s.Err != nil })
	at := b.Clock.Now().Add(time.Hour)
	gone := errors.New("the client of the Node went away")
	ctx, leave := context.WithCancelCause(t.Context())
	p := c.publish(ctx, b.message("left"))
	most, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := b.Clock.BlockUntilDue(most, at); err != nil {
		t.Fatal("the message does not wait for a connection")
	}
	leave(gone)
	if err := p.end(t); !errors.Is(err, gone) || messaging.Reached(err) {
		t.Errorf("Publish = %v, want the cause of its context for a message that is unsent", err)
	}
	b.Start()
	c.connected(t)
	if err := c.publish(t.Context(), b.message("next")).end(t); err != nil {
		t.Fatalf("Publish once the broker is back = %v", err)
	}
	if got := b.arrived(t, 1); len(got) != 1 || string(got[0].Value) != "next" {
		t.Errorf("arrived %+v, want only the message that somebody waited for", got)
	}
}

func breaks(t *testing.T, b *Bench) {
	c := open(t, b)
	c.connected(t)
	b.Mute(true)
	p := c.publish(t.Context(), b.message("cut"))
	b.arrived(t, 1)
	b.Stop()
	if b.Repeats {
		b.Mute(false)
		b.Start()
		if err := p.end(t); err != nil {
			t.Errorf("Publish over a broken connection = %v", err)
		}
		return
	}
	if k, _ := kindOf(p.end(t)); k != resilience.KindReset {
		t.Errorf("Publish over a broken connection = %v, want a reset", p.err)
	}
	c.await(t, "away", func(s messaging.State) bool { return !s.Connected })
	b.Mute(false)
	b.Start()
	c.connected(t)
	if err := c.publish(t.Context(), b.message("next")).end(t); err != nil {
		t.Errorf("Publish over the next connection = %v", err)
	}
}

func ends(t *testing.T, b *Bench) {
	c := open(t, b)
	c.connected(t)
	b.Mute(true)
	gone := errors.New("the client of the Node went away")
	ctx, cancel := context.WithCancelCause(t.Context())
	p := c.publish(ctx, b.message("left"))
	b.arrived(t, 1)
	cancel(gone)
	wait(t, p.ended, "the publish outlives its context")
	if !errors.Is(p.err, gone) || !messaging.Reached(p.err) {
		t.Errorf("Publish = %v, want the cause of its context for a message that the broker has", p.err)
	}
	b.Mute(false)
	c.Close(t.Context())
	_ = p.end(t)
}

func refusesSignIn(t *testing.T, b *Bench) {
	b.RefuseSignIn(true)
	c := open(t, b)
	s := c.await(t, "refused", func(s messaging.State) bool { return s.Err != nil })
	if s.Err.Kind != resilience.KindRefused || s.Err.Reason != messaging.ReasonSignIn {
		t.Errorf("state = %v, want a refused sign-in", s.Err)
	}
	at := b.Clock.Now().Add(b.Producer.ConnectTimeout)
	p := c.publish(t.Context(), b.message("early"))
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := b.Clock.BlockUntilDue(ctx, at); err != nil {
		t.Fatal("the message does not wait for a connection")
	}
	b.Clock.Pass(b.Producer.ConnectTimeout)
	if k, r := kindOf(p.end(t)); k != resilience.KindRefused || r != messaging.ReasonSignIn {
		t.Errorf("Publish = %v, want a refused sign-in", p.err)
	}
	b.RefuseSignIn(false)
	c.connected(t)
}

func closes(t *testing.T, b *Bench) {
	c := open(t, b)
	c.connected(t)
	b.Mute(true)
	p := c.publish(t.Context(), b.message("last"))
	b.arrived(t, 1)
	closed := make(chan struct{})
	go func() { defer close(closed); c.Close(t.Context()) }()
	for deadline := time.Now().Add(patience); ; {
		late := c.publish(t.Context(), b.message("late"))
		if b.refusesLate(t, late) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a closing client still takes messages")
		}
	}
	select {
	case <-closed:
		t.Error("Close waits for no message under way")
	case <-p.ended:
		t.Errorf("Publish = %v before the broker confirmed", p.err)
	default:
	}
	b.Mute(false)
	if err := p.end(t); err != nil {
		t.Errorf("Publish = %v", err)
	}
	wait(t, closed, "Close never returned")
}

// refusesLate reports whether a message that came to a closing client failed
// with ErrClosed. One that was still taken stays under way.
func (b *Bench) refusesLate(t *testing.T, late *publish) bool {
	t.Helper()
	select {
	case <-late.ended:
	case <-time.After(20 * time.Millisecond):
		return false
	}
	if !errors.Is(late.end(t), messaging.ErrClosed) {
		t.Fatalf("Publish on a closing client = %v, want ErrClosed", late.err)
	}
	return true
}

func givesUp(t *testing.T, b *Bench) {
	c := open(t, b)
	c.connected(t)
	b.Mute(true)
	p := c.publish(t.Context(), b.message("stuck"))
	b.arrived(t, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Close(ctx)
	if p.released.Load() != 1 {
		t.Error("Close returned before the message was released")
	}
	if p.end(t) == nil {
		t.Error("Publish succeeded without a confirmation")
	}
}

// goesOnAfterAPanic has the connection panic as the client writes a message, with a value
// that stands for a part of it. That costs the client the connection and what is under
// way on it, as any other loss does. It tells of the panic once, and nobody gets the value.
func goesOnAfterAPanic(t *testing.T, b *Bench) {
	if b.Producer.Dial == nil {
		return // The broker in memory has no connection.
	}
	panics := Hear(&b.Producer.Connection)
	Spoil(&b.Producer.Connection)
	c := open(t, b)
	c.connected(t)
	p := c.publish(t.Context(), b.message(goroutinetest.Value))
	if b.Repeats {
		b.Start() // Its time goes on for the next connection.
		if err := p.end(t); err != nil {
			t.Errorf("Publish = %v, want that the message arrives over the next connection", err)
		}
	} else {
		if k, _ := kindOf(p.end(t)); k != resilience.KindReset {
			t.Errorf("Publish = %v, want a reset", p.err)
		}
		c.await(t, "away", func(s messaging.State) bool { return !s.Connected })
		c.connected(t)
	}
	if err := c.publish(t.Context(), b.message("next")).end(t); err != nil {
		t.Errorf("Publish over the next connection = %v", err)
	}
	c.Close(t.Context())
	c.mu.Lock()
	defer c.mu.Unlock()
	panics.Once(t, p.err, c.states)
}

// tellsOfAPanic has the goroutine that connects panic as it tells that the broker is
// away. OnFault hears of it, and a message that comes after that finds no connection,
// though the broker is back.
func tellsOfAPanic(t *testing.T, b *Bench) {
	b.Stop()
	faults := make(chan goroutine.Fault, 2)
	b.Producer.OnFault = func(f goroutine.Fault) { faults <- f }
	c := openWith(t, b, func(messaging.State) { goroutinetest.Panic() })
	c.await(t, "away", func(s messaging.State) bool { return s.Err != nil })
	select {
	case f := <-faults:
		goroutinetest.Check(t, &f)
	case <-time.After(patience):
		t.Fatal("OnFault never heard of the panic")
	}
	b.Start()
	p := c.publish(t.Context(), b.message("late"))
	for deadline, over := time.After(patience), false; !over; {
		select {
		case <-p.ended:
			over = true
		case <-time.After(5 * time.Millisecond):
			b.Clock.Pass(b.Producer.ConnectTimeout)
		case <-deadline:
			t.Fatal("the publish never ended")
		}
	}
	if k, _ := kindOf(p.end(t)); k != resilience.KindConnect {
		t.Errorf("Publish = %v, want a connect error", p.err)
	}
	goroutinetest.Within(t, "Close", func() { c.Close(t.Context()) })
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(faults) != 0 || len(c.states) != 1 {
		t.Errorf("the client told of %d panics more and of the states %+v, want nothing after the first", len(faults), c.states)
	}
}

func waitsForNobody(t *testing.T, b *Bench) {
	b.Producer.Acks = v1alpha1.MessagingAcksNone
	b.Mute(true)
	c := open(t, b)
	c.connected(t)
	p := c.publish(t.Context(), b.message("sent"))
	if err := p.end(t); err != nil || p.receipt.Stored {
		t.Errorf("Publish = %+v, %v; want no receipt and no error", p.receipt, err)
	}
	b.arrived(t, 1)
}
