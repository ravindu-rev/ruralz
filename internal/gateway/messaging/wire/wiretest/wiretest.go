// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wiretest is what the tests of the clients of NATS and MQTT have in
// common: brokers that a test plays itself, what a client tells of its
// connection, and the messages that it sends.
package wiretest

import (
	"bytes"
	"context"
	"errors"
	"net"
	"regexp"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// Node is the node.id of the clients.
	Node = "01JGFJJZ00ABCDEFGHJKMNPQRS"
	// Patience is how long a test waits for something that has to happen; it ends
	// only tests that fail.
	Patience = 30 * time.Second
)

// Epoch is when the clock of a test starts.
func Epoch() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// Producer returns the settings of a client that goes to address through dial,
// with acks all.
func Producer(clk clock.Clock, dial func(ctx context.Context, network, address string) (net.Conn, error), address ...string) messaging.Producer {
	return messaging.Producer{
		Connection: messaging.Connection{
			Addresses: address, Dial: dial, Node: Node, Clock: clk,
			ConnectTimeout: 5 * time.Second, HandshakeTimeout: 5 * time.Second,
		},
		Acks: v1alpha1.MessagingAcksAll,
	}
}

// Names is how a client finds brokers whose address is another one each time
// that they start: by name, which is their address up to the first dot.
type Names struct {
	// Where returns the address of the broker with a name.
	Where func(ctx context.Context, name string) (string, error)

	mu   sync.Mutex
	last string
}

// Dial is the Dial of a messaging.Connection.
func (n *Names) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	name, _, _ := strings.Cut(address, ".")
	n.mu.Lock()
	n.last = name
	n.mu.Unlock()
	to, err := n.Where(ctx, name)
	if err != nil {
		return nil, err
	}
	return new(net.Dialer).DialContext(ctx, network, to)
}

// Last returns the name of the broker to which the client went last.
func (n *Names) Last() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.last
}

// States keeps what a client tells of its connection.
type States struct {
	// clk goes on while a test waits; nil for a client on the time of day.
	clk *clocktest.Fake
	// steady is held while clk moves, and by an attempt that begins, which so never
	// begins in the middle of that.
	steady sync.Mutex

	mu   sync.Mutex
	all  []messaging.State
	told chan struct{}
	// attempts are the connections that the client has opened since, and has not closed:
	// it is on its way to a broker, which takes as long as the machine needs.
	attempts map[*attempt]struct{}
}

func (s *States) tell(st messaging.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, st)
	clear(s.attempts)
	close(s.told)
	s.told = make(chan struct{})
}

// attempt is a connection that the client has opened, or is opening.
type attempt struct {
	net.Conn
	s *States
}

// dial returns dial for the client, whose attempts s then knows.
func (s *States) dial(dial func(ctx context.Context, network, address string) (net.Conn, error)) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		a := &attempt{s: s}
		s.steady.Lock()
		s.mu.Lock()
		s.attempts[a] = struct{}{}
		s.mu.Unlock()
		s.steady.Unlock()
		conn, err := dial(ctx, network, address)
		if err != nil {
			a.over()
			return nil, err
		}
		a.Conn = conn
		return a, nil
	}
}

func (a *attempt) over() {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	delete(a.s.attempts, a)
}

// Close implements net.Conn.
func (a *attempt) Close() error {
	a.over()
	return a.Conn.Close()
}

// All returns what the client told so far.
func (s *States) All() []messaging.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.all)
}

// Await waits for a state for which ok holds, from the newest one on, and lets
// the clock go on meanwhile, but for the time of a connection attempt: how long that
// takes is up to the machine, and a limit on it must not end it here. what says in
// words what the client should be.
func (s *States) Await(t *testing.T, what string, ok func(messaging.State) bool) messaging.State {
	t.Helper()
	for deadline := time.After(Patience); ; {
		s.mu.Lock()
		told := s.told
		if n := len(s.all); n > 0 && ok(s.all[n-1]) {
			st := s.all[n-1]
			s.mu.Unlock()
			return st
		}
		s.mu.Unlock()
		select {
		case <-told:
		case <-time.After(5 * time.Millisecond):
			s.pass(told)
		case <-deadline:
			t.Fatalf("the client never said that it is %s; it said %v", what, s.All())
		}
	}
}

// pass lets a second pass, unless the client is in an attempt or has told a state since
// it made told: what it has begun in that state counts from the time as it is.
func (s *States) pass(told chan struct{}) {
	if s.clk == nil {
		return
	}
	s.steady.Lock()
	defer s.steady.Unlock()
	s.mu.Lock()
	still := len(s.attempts) > 0 || s.told != told
	s.mu.Unlock()
	if !still {
		s.clk.Advance(time.Second)
	}
}

// Connected waits until the client is connected.
func (s *States) Connected(t *testing.T) {
	t.Helper()
	s.Await(t, "connected", func(st messaging.State) bool { return st.Connected })
}

// Away waits until the client is not connected and returns why.
func (s *States) Away(t *testing.T) *messaging.Error {
	t.Helper()
	return s.Await(t, "not connected", func(st messaging.State) bool { return st.Err != nil }).Err
}

// Open opens a client with p that is closed at the end of the test.
func Open(t *testing.T, open messaging.Open, p messaging.Producer) (messaging.Publisher, *States) {
	t.Helper()
	s := &States{told: make(chan struct{}), attempts: map[*attempt]struct{}{}}
	s.clk, _ = p.Clock.(*clocktest.Fake)
	p.OnState, p.Dial = s.tell, s.dial(p.Dial)
	c, err := open(p)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	t.Cleanup(func() { c.Close(Canceled()) })
	return c, s
}

// Canceled returns a context that has ended.
func Canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// Publish sends one message and returns how that ended, once the message is
// released.
func Publish(t *testing.T, c messaging.Publisher, m *messaging.Message) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), Patience)
	defer cancel()
	released := make(chan struct{})
	_, err := c.Publish(ctx, m, func() { close(released) })
	select {
	case <-released:
	case <-time.After(Patience):
		t.Error("the message was never released")
	}
	return err
}

// Published sends a message beside the test, which gets its error.
func Published(t *testing.T, c messaging.Publisher, m *messaging.Message) <-chan error {
	t.Helper()
	got := make(chan error, 1)
	go func() {
		_, err := c.Publish(t.Context(), m, func() {})
		got <- err
	}()
	return got
}

// Armed waits until the client has a timer that fires d from now.
func Armed(t *testing.T, clk *clocktest.Fake, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), Patience)
	defer cancel()
	if err := clk.BlockUntilDue(ctx, clk.Now().Add(d)); err != nil {
		t.Fatalf("nothing is due in %v", d)
	}
}

// Due is Armed, and then lets d pass, in a bubble of testing/synctest.
func Due(t *testing.T, clk *clocktest.Fake, d time.Duration) {
	t.Helper()
	Armed(t, clk, d)
	clk.Pass(d)
}

// Soon returns what comes from c. what says in words what it is.
func Soon[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(Patience):
		t.Fatalf("there was never %s", what)
		panic("unreachable")
	}
}

// Of reports whether err is an error of the given kind.
func Of(err error, kind resilience.Kind) bool {
	var e *messaging.Error
	return errors.As(err, &e) && e.Kind == kind
}

// Refused reports whether err says that the broker refuses for reason.
func Refused(err error, reason messaging.Reason) bool {
	var e *messaging.Error
	return errors.As(err, &e) && e.Kind == resilience.KindRefused && e.Reason == reason
}

// Fixed is a rand.Source that always draws the same.
type Fixed uint64

// Uint64 implements rand.Source.
func (f Fixed) Uint64() uint64 { return uint64(f) }

// Basic returns a user name and a password.
func Basic(user, password string) *messaging.Basic {
	return &messaging.Basic{Username: user, Password: secret.NewValue([]byte(password))}
}

// label marks the goroutines of a client.
const label = "client"

// Labeled runs open, and every goroutine that begins in it, under the name of
// the test.
func Labeled(t *testing.T, open func()) {
	t.Helper()
	pprof.Do(t.Context(), pprof.Labels(label, t.Name()), func(context.Context) { open() })
}

// Unlabeled ends that for the goroutine which calls it.
func Unlabeled() { pprof.SetGoroutineLabels(context.Background()) }

// Goroutines waits until want goroutines run that began in Labeled.
func Goroutines(t *testing.T, want int) {
	t.Helper()
	n := 0
	for deadline := time.Now().Add(Patience); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if n = labeled(t); n == want {
			return
		}
	}
	t.Errorf("the client has %d goroutines, want %d", n, want)
}

func labeled(t *testing.T) int {
	t.Helper()
	var b bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&b, 1); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range regexp.MustCompile(`(?m)^(\d+) @.*\n# labels: \{"`+label+`":"`+regexp.QuoteMeta(t.Name())+`"\}`).FindAllSubmatch(b.Bytes(), -1) {
		i, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		n += i
	}
	return n
}
