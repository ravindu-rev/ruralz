// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// The addresses of a Node whose attempts a test plays.
const (
	relayAddress = "relay.test:8091"
	homeAddress  = "home.test:8091"
)

// played is the Addresses of a Node whose attempts a test plays.
type played struct {
	*Addresses
	t   *testing.T
	clk *clocktest.Fake
	log *logBuffer
	// jitter is what every wait draws, and enrolled whether the Node holds an
	// identity.
	jitter   float64
	enrolled bool
}

// play returns the addresses of a Node that reached none of hostPorts yet.
func play(t *testing.T, hostPorts ...string) *played {
	t.Helper()
	p := &played{t: t, clk: clocktest.New(start()), log: &logBuffer{}, jitter: 0.5, enrolled: true}
	list := make([]Address, len(hostPorts))
	for i, a := range hostPorts {
		list[i] = Address{HostPort: a, Client: dialFunc(nil)}
	}
	var err error
	p.Addresses, err = NewAddresses(AddressesConfig{
		List: list, Enrolled: func() bool { return p.enrolled }, Clock: p.clk, Rand: func() float64 { return p.jitter },
		Logger: slog.New(slog.NewTextHandler(p.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// tries plays one attempt that ends with o and checks where it goes.
func (p *played) tries(when string, at int, o outcome) {
	p.t.Helper()
	if got := p.next(p.t.Context()); got != at || p.Address() != p.list[at].HostPort {
		p.t.Fatalf("%s the Node goes to address %d, %s; want %d", when, got, p.Address(), at)
	}
	p.ended(o)
}

// turn has the first address fail the Node until it goes to the second, where
// the attempt ends with o.
func (p *played) turn(o outcome) {
	p.t.Helper()
	p.tries("at first", first, failed)
	p.clk.Advance(turnAfter + turnSpread)
	p.tries("after 7 minutes", second, o)
}

// TestTurnToTheSecondAddress: a Node that its first address serves no Control
// Stream tries that alone until it has failed for 5 minutes and up to 2 more by
// chance, and then the second, which the log says once. The wait before that
// attempt ends on time.
func TestTurnToTheSecondAddress(t *testing.T) {
	for _, tc := range []struct {
		jitter float64
		after  time.Duration
	}{{0, 5 * time.Minute}, {0.5, 6 * time.Minute}, {0.875, 405 * time.Second}} {
		p := play(t, relayAddress, homeAddress)
		p.jitter = tc.jitter
		p.tries("at first", first, failed)
		for passed := time.Duration(0); passed < tc.after; {
			if passed > 0 {
				p.tries("after "+passed.String(), first, failed)
			}
			d := p.wait(time.Minute)
			if want := min(time.Minute, tc.after-passed); d != want {
				t.Fatalf("after %s the Node waits %s, want %s", passed, d, want)
			}
			p.clk.Advance(d)
			passed += d
		}
		if p.log.count("WARN", "") != 0 {
			t.Errorf("the Node says something before it turns:\n%s", p.log)
		}
		p.tries("after "+tc.after.String(), second, failed)
		if d := p.wait(time.Minute); d != time.Minute {
			t.Errorf("after the second failed too the Node waits %s, want the minute of its backoff", d)
		}
		p.tries("then", first, failed)
		p.tries("then", second, failed)
		if p.log.count("WARN", "turns to the second address") != 1 || p.log.count("WARN", "address="+homeAddress+" absent="+tc.after.String()) != 1 {
			t.Errorf("the log does not say once that the Node turned, and after how long:\n%s", p.log)
		}
	}
}

// TestShortFailuresDoNotTurn: each time the first address serves the Node, its
// absence is over, and the next one counts from its own first failure.
func TestShortFailuresDoNotTurn(t *testing.T) {
	p := play(t, relayAddress, homeAddress)
	for range 10 {
		p.tries("while the first comes back", first, failed)
		p.clk.Advance(4 * time.Minute)
		p.tries("while the first comes back", first, served)
		p.clk.Advance(4 * time.Minute)
	}
	// A stream that the Node itself ends early ends no absence, and the next
	// one goes where it was.
	p.tries("then", first, failed)
	p.clk.Advance(4 * time.Minute)
	p.tries("then", first, left)
	p.clk.Advance(2 * time.Minute)
	p.tries("6 minutes after the first failure", first, failed)
	p.tries("then", second, served)
}

// TestTheAddressThatServesStays: past the absence of the first address the Node
// goes back to the one that served it last, and while neither does, to the two
// in turn.
func TestTheAddressThatServesStays(t *testing.T) {
	p := play(t, relayAddress, homeAddress)
	p.turn(failed)
	p.tries("while neither serves", first, failed)
	p.tries("while neither serves", second, failed)
	p.tries("while neither serves", first, failed)
	p.tries("while neither serves", second, served)
	for range 3 {
		if d := p.wait(time.Second); d != time.Second {
			t.Errorf("the Node waits %s before it dials the second again, want its backoff", d)
		}
		p.clk.Advance(time.Hour)
		p.tries("while the second serves", second, served)
	}
	p.tries("after a stream the Node ended itself", second, left)
	p.tries("after it", second, failed)
	p.tries("once the second failed", first, served)
	p.tries("once the first serves", first, failed)
	p.tries("in the next absence", first, failed)
}

// TestReturnToTheFirstAddress: a Node at the second address asks the first
// every 1 to 2 minutes, by chance, and goes there once it says that it serves;
// a stream that then lasts ends the absence.
func TestReturnToTheFirstAddress(t *testing.T) {
	for _, tc := range []struct {
		jitter float64
		every  time.Duration
	}{{0, time.Minute}, {0.5, 90 * time.Second}, {0.75, 105 * time.Second}} {
		p := play(t, relayAddress, homeAddress)
		p.jitter = tc.jitter
		p.turn(served)
		for range 3 {
			p.clk.Advance(time.Hour)
			p.answered(false)
			if got := p.question().Sub(p.clk.Now()); got != tc.every {
				t.Errorf("the next question is due in %s, want %s", got, tc.every)
			}
			p.tries("while the first does not serve", second, served)
		}
		p.answered(true)
		p.tries("once the first serves", first, served)
		if _, absent := p.Absence(); absent {
			t.Error("the first address is absent after it served the Node")
		}
		p.tries("in the next absence", first, failed)
		p.clk.Advance(turnAfter - time.Second)
		p.tries("in the next absence", first, failed)
	}
}

// TestReturnsThatFail: a Node that finds no Control Stream at a first address
// that says it serves goes back to the second at once and waits twice as long
// before it asks again, at most 15 to 30 minutes. A SIGHUP, and a return that
// succeeds, start that over.
func TestReturnsThatFail(t *testing.T) {
	p := play(t, relayAddress, homeAddress)
	p.turn(served)
	fail := func(every time.Duration) {
		t.Helper()
		p.tries("once the first says that it serves", first, failed)
		if d := p.wait(time.Minute); d != 0 {
			t.Errorf("after a failed return the Node waits %s, want nothing", d)
		}
		if got, want := p.question().Sub(p.clk.Now()), every*3/4; got != want {
			t.Errorf("the next question is due in %s, want %s", got, want)
		}
		p.tries("after a failed return", second, served)
		if d := p.wait(time.Second); d != time.Second {
			t.Errorf("at the second address again the Node waits %s, want its backoff", d)
		}
		p.clk.Advance(time.Hour)
	}
	for _, every := range []time.Duration{4, 8, 16, 30, 30} {
		p.answered(true)
		fail(every * time.Minute)
		p.answered(false)
		if got, want := p.question().Sub(p.clk.Now()), every*time.Minute*3/4; got != want {
			t.Errorf("after an answer that it does not serve the next question is due in %s, want %s", got, want)
		}
	}
	p.repaired()
	fail(4 * time.Minute)
	p.answered(true)
	fail(8 * time.Minute)
	p.answered(true)
	p.tries("once the first serves for good", first, served)
	p.turn(served)
	p.answered(true)
	fail(4 * time.Minute)
}

// TestRepairedAddress: after a SIGHUP the next attempt of a Node goes to the
// first address, whenever that does not serve it; the absence goes on when it
// fails.
func TestRepairedAddress(t *testing.T) {
	p := play(t, relayAddress, homeAddress)
	p.repaired()
	p.tries("without an absence", first, failed)
	p.repaired()
	p.tries("before the Node turned", first, failed)
	if d := p.wait(time.Minute); d != time.Minute {
		t.Errorf("before the Node turned it waits %s, want its backoff", d)
	}
	p.clk.Advance(turnAfter + turnSpread)
	p.tries("after 7 minutes", second, failed)
	p.tries("then", first, failed)
	p.repaired()
	p.tries("after a SIGHUP", first, failed)
	p.tries("after it", second, served)
	p.repaired()
	p.answered(false)
	p.tries("after a SIGHUP that changed nothing", second, served)
}

// TestAddressOutcomes says what each end of a stream means for its address.
func TestAddressOutcomes(t *testing.T) {
	reconnect := func(reason controlv1.ReconnectReason) *controlv1.Reconnect {
		return &controlv1.Reconnect{Reason: reason}
	}
	coded := func(code string) ending { return ending{err: errcode.Errorf(code, "refused")} }
	const short = controlstream.HeartbeatInterval - time.Millisecond
	for name, tc := range map[string]struct {
		e    ending
		want outcome
	}{
		"a connection that fails":                {ending{err: errors.New("connection refused")}, failed},
		"a stream that lasted":                   {ending{established: true, lasted: controlstream.HeartbeatInterval, err: errSilent}, served},
		"a stream that broke early":              {ending{established: true, lasted: short, err: errSilent}, failed},
		"a stream shed at once":                  {ending{established: true, reconnect: reconnect(controlv1.ReconnectReason_RECONNECT_REASON_SHED)}, failed},
		"a stream of a replica that drains":      {ending{established: true, lasted: short, reconnect: reconnect(controlv1.ReconnectReason_RECONNECT_REASON_DRAIN)}, failed},
		"a stream of a replica without a leader": {ending{established: true, lasted: short, reconnect: reconnect(controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE)}, failed},
		"a drain after a while":                  {ending{established: true, lasted: time.Hour, reconnect: reconnect(controlv1.ReconnectReason_RECONNECT_REASON_DRAIN)}, served},
		"a stream the Node ended early":          {ending{established: true, lasted: short, left: true}, left},
		"a dial the Node ended":                  {ending{left: true, err: context.Canceled}, left},
		"a stream the Node ended later":          {ending{established: true, lasted: time.Hour, left: true}, served},
		"a refused credential":                   {coded(controlstream.CodeToken), served},
		"a node.id in use":                       {coded(controlstream.CodeNodeTaken), served},
		"a refused identity":                     {coded(controlstream.CodeIdentity), served},
		"a refused identity after a moment":      {ending{established: true, lasted: short, err: errcode.Errorf(controlstream.CodeIdentity, "revoked")}, served},
		"a replica without a leader":             {coded(controlstream.CodeNoLeader), failed},
		"a replica that sheds":                   {coded(controlstream.CodeShed), failed},
	} {
		if got := tc.e.outcome(); got != tc.want {
			t.Errorf("%s: outcome %d, want %d", name, got, tc.want)
		}
	}
}

// TestOneAddress: with one address nothing about it changes, however long it
// fails.
func TestOneAddress(t *testing.T) {
	p := play(t, homeAddress)
	p.Adopt(Absence{Address: homeAddress, For: time.Hour, Second: true})
	for range 30 {
		p.tries("with one address", first, failed)
		if d := p.wait(time.Minute); d != time.Minute {
			t.Errorf("the Node waits %s, want its backoff", d)
		}
		p.repaired()
		p.clk.Advance(time.Minute)
	}
	if x, absent := p.Absence(); absent || p.log.String() != "" {
		t.Errorf("the address is absent as %+v, and the log says:\n%s", x, p.log)
	}
}

// TestSuccessorGoesOn: a process that takes the Node over goes on with the
// absence of the first address where the one before it was: it waits out what
// is left of the time, or uses the second address at once. It does so only for
// the same first address.
func TestSuccessorGoesOn(t *testing.T) {
	handed := func(p *played) (*played, bool) {
		t.Helper()
		x, absent := p.Absence()
		next := play(t, relayAddress, homeAddress)
		if absent {
			next.Adopt(x)
		}
		return next, absent
	}
	p := play(t, relayAddress, homeAddress)
	if _, absent := handed(p); absent {
		t.Error("a Node that did not dial yet hands over an absence")
	}
	p.tries("at first", first, failed)
	p.clk.Advance(2 * time.Minute)
	if x, _ := p.Absence(); x != (Absence{Address: relayAddress, For: 2 * time.Minute}) {
		t.Errorf("Absence() = %+v, want 2 minutes of %s", x, relayAddress)
	}
	next, _ := handed(p)
	next.tries("after the handover", first, failed)
	if d := next.wait(time.Hour); d != 4*time.Minute {
		t.Errorf("the successor turns in %s, want the 4 minutes that were left", d)
	}
	next.clk.Advance(4 * time.Minute)
	next.tries("6 minutes after the first failure", second, served)

	p.clk.Advance(8 * time.Minute)
	p.tries("after 10 minutes", second, served)
	if x, _ := p.Absence(); x != (Absence{Address: relayAddress, For: 10 * time.Minute, Second: true}) {
		t.Errorf("Absence() = %+v, want 10 minutes of %s and the second address in use", x, relayAddress)
	}
	next, _ = handed(p)
	if got := next.question().Sub(next.clk.Now()); got != 90*time.Second {
		t.Errorf("the successor asks the first address in %s, want 90s", got)
	}
	if next.Address() != homeAddress {
		t.Errorf("before it dials the successor uses %s, want %s", next.Address(), homeAddress)
	}
	next.tries("after the handover", second, served)
	if n := next.log.count("WARN", "absent=10m0s"); n != 1 {
		t.Errorf("the successor says %d times that it uses the second address, want once:\n%s", n, next.log)
	}

	// A stream at the first address ends the absence once it lasts.
	p.answered(true)
	if at := p.next(t.Context()); at != first {
		t.Fatalf("the Node goes to address %d, want the first", at)
	}
	p.established()
	p.clk.Advance(controlstream.HeartbeatInterval - time.Millisecond)
	if _, absent := p.Absence(); !absent {
		t.Error("the absence ended before the stream lasted a heartbeat interval")
	}
	p.clk.Advance(time.Millisecond)
	if x, absent := p.Absence(); absent {
		t.Errorf("Absence() = %+v, want none of an address that serves the Node", x)
	}

	other := play(t, "other.test:8091", homeAddress)
	other.Adopt(Absence{Address: relayAddress, For: time.Hour, Second: true})
	other.tries("with another first address", first, failed)
}

// callers records where a Node enrolls, and answers it.
type callers struct {
	at  []string
	err error
}

func (c *callers) dial(address string) (enrollment.Caller, error) {
	c.at = append(c.at, address)
	return c, nil
}

func (c *callers) Enroll(context.Context, *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	return nil, c.err
}

// TestEnrollGoesToTheAddressInUse: the calls of a Node without an identity,
// which opens no stream, find the address that serves it, while those of any
// other Node go to the address of its stream and say nothing about it.
func TestEnrollGoesToTheAddressInUse(t *testing.T) {
	p := play(t, relayAddress, homeAddress)
	p.enrolled = false
	c := &callers{}
	enroll := func(when string, err error, want string) {
		t.Helper()
		c.at, c.err = nil, err
		if _, got := p.Caller(c.dial).Enroll(t.Context(), nil); !errors.Is(got, err) || !slices.Equal(c.at, []string{want}) {
			t.Errorf("%s the Node enrolls at %q with %v, want %s and %v", when, c.at, got, want, err)
		}
	}
	away := errors.New("connection refused")
	// A refused credential would be refused everywhere.
	for range 3 {
		enroll("with a refused token", errcode.Errorf(controlstream.CodeToken, "expired"), relayAddress)
		p.clk.Advance(5 * time.Minute)
	}
	enroll("while the first is away", away, relayAddress)
	p.clk.Advance(6 * time.Minute)
	enroll("after 6 minutes", away, homeAddress)
	enroll("while neither answers", errcode.Errorf(controlstream.CodeNoLeader, "no leader"), relayAddress)
	enroll("at last", nil, homeAddress)
	p.enrolled = true
	p.tries("with its new identity", second, served)
	enroll("for a new identity", away, homeAddress)
	p.tries("after an Enrollment that failed", second, served)
	p.answered(true)
	p.tries("once the first serves", first, served)
	enroll("for a new identity", away, relayAddress)
	if _, absent := p.Absence(); absent {
		t.Error("an Enrollment of a Node with an identity made the first address absent")
	}

	broken := errors.New("no client")
	if _, err := p.Caller(func(string) (enrollment.Caller, error) { return nil, broken }).Enroll(t.Context(), nil); !errors.Is(err, broken) {
		t.Errorf("Enroll() without a client = %v, want %v", err, broken)
	}
}

// TestNewAddressesChecksItsConfig: it takes one address or two, each with its
// client.
func TestNewAddressesChecksItsConfig(t *testing.T) {
	yes := func() bool { return true }
	one := Address{HostPort: homeAddress, Client: dialFunc(nil)}
	for name, cfg := range map[string]AddressesConfig{
		"no address":      {Enrolled: yes},
		"three addresses": {List: []Address{one, one, one}, Enrolled: yes},
		"no HostPort":     {List: []Address{{Client: one.Client}}, Enrolled: yes},
		"no Client":       {List: []Address{one, {HostPort: relayAddress}}, Enrolled: yes},
		"no Enrolled":     {List: []Address{one}},
	} {
		if _, err := NewAddresses(cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: %v, want ErrConfig", name, err)
		}
	}
	a, err := NewAddresses(AddressesConfig{List: []Address{one}, Enrolled: yes})
	if err != nil || a.Address() != homeAddress {
		t.Errorf("NewAddresses() without the optional parts = %v, %v", a, err)
	}
}

// homed returns a Node whose RURALZ_CONFIG names r.srv, a regional relay, and
// then home, and a channel with the Node count of every answer it took.
func homed(t *testing.T) (r *rig, home *mockcontrol.Server, counts chan uint32) {
	t.Helper()
	r = newRig(t)
	home = mockcontrol.Serve(t, r.srv.Authority)
	counts = make(chan uint32, 1)
	r.cfg.Count = func(n uint32) { counts <- n }
	r.dialsTo(r.srv, home)
	return r, home, counts
}

// redial is how long the Node waits after a stream that ended, or after the
// first attempt that failed.
const redial = controlstream.RedialBase / 2

// turned lets the 6 minutes pass in which every attempt of the Node at the
// first address fails: the first of them failed just now, and the next follows
// after wait. It returns the Node's stream at home, on which nothing is due for
// 5 minutes but the questions to the first address, and when the first of them
// is due, 90 s after the last attempt that failed.
func (r *rig) turned(home *mockcontrol.Server, counts <-chan uint32, wait time.Duration) (st *mockcontrol.Stream, question time.Duration) {
	r.t.Helper()
	for left := turnAfter + turnSpread/2; left > 0; wait = min(2*wait, controlstream.RedialCap/2) {
		home.NoStream(r.t)
		wait = min(wait, left)
		r.pass(wait)
		left -= wait
		question = 90*time.Second - wait
	}
	st = r.attachTo(home)
	r.calm(st, counts)
	return st, question
}

// lost is turned for a Node whose stream at the first address just ended.
func (r *rig) lost(home *mockcontrol.Server, counts <-chan uint32) (st *mockcontrol.Stream, question time.Duration) {
	r.t.Helper()
	r.pass(redial)
	return r.turned(home, counts, 2*redial)
}

// calm makes the heartbeat interval of a stream the longest one, so the clock
// may move for 5 minutes without a word on it.
func (r *rig) calm(st *mockcontrol.Stream, counts <-chan uint32) {
	r.t.Helper()
	st.Reply(r.t, nil, 1, 5*time.Minute)
	get(r, "the answer to a Heartbeat", counts)
	// The Node heard of it before its next Heartbeat, whose timer moved.
	r.eventually("the longer heartbeat interval", func() bool { r.s.mu.Lock(); defer r.s.mu.Unlock(); return len(r.s.stream.paced) == 0 })
}

// unserved waits until the Node had its n-th answer that the first address
// does not serve.
func (r *rig) unserved(n int) {
	r.t.Helper()
	r.eventually("the answer of the first address", func() bool { return r.log.count("DEBUG", "does not serve the Node again yet") == n })
}

// TestSecondAddress: a Node whose first address is lost turns to the second
// after 6 minutes, and from there asks the first every 90 s, whose silence and
// whose word that it keeps no stream leave the Node where it is. Once the first
// serves, the Node goes back at once. The next absence starts from nothing, and
// a Node at its first address asks nobody.
func TestSecondAddress(t *testing.T) {
	r, home, counts := homed(t)
	r.start()
	st := r.attach()
	r.calm(st, counts)
	r.clk.Advance(4 * time.Minute)
	r.srv.Down()
	st.Gone(t)
	if asked := slices.Concat(r.srv.Asked(), home.Asked()); len(asked) != 0 {
		t.Errorf("the Node asked %d times while its first address served it", len(asked))
	}

	st, question := r.lost(home, counts)
	if r.status.detached() {
		t.Error("the Node reports itself detached with a stream at the second address")
	}
	if n := r.log.count("WARN", "turns to the second address"); n != 1 {
		t.Errorf("the log says %d times that the Node turned, want once:\n%s", n, r.log)
	}
	r.pass(question)
	r.unserved(1)
	r.srv.SetServing(false)
	r.srv.Up()
	r.pass(90 * time.Second)
	r.unserved(2)
	if asked := r.srv.Asked(); !slices.Equal(asked, []string{st.Peer.NodeID}) {
		t.Errorf("%q asked the first address, want the Node once", asked)
	}
	r.srv.NoStream(t)
	r.srv.SetServing(true)
	r.pass(90 * time.Second)
	back := r.attach()
	st.Gone(t)
	if n := r.log.count("INFO", "serves again; the Node goes back to it"); n != 1 {
		t.Errorf("the log says %d times that the Node goes back, want once:\n%s", n, r.log)
	}
	if n := r.log.count("INFO", "attached to Ruralz Control\" address="+home.Address); n != 1 {
		t.Errorf("the log names the second address in %d records of an attached Node, want one:\n%s", n, r.log)
	}

	r.clk.Advance(controlstream.HeartbeatInterval)
	r.srv.Down()
	back.Gone(t)
	r.lost(home, counts)
}

// TestReturnThatFails: a Node that goes back to a first address that then keeps
// no stream is at the second again at once, and asks again after 3 minutes.
func TestReturnThatFails(t *testing.T) {
	r, home, counts := homed(t)
	r.enroll()
	r.srv.Down()
	r.start()
	st, question := r.turned(home, counts, redial)
	r.srv.Refuse(errcode.Errorf(controlstream.CodeNoLeader, "no leader"))
	r.srv.Up()
	r.pass(question)
	st.Gone(t)
	st = r.attachTo(home)
	r.calm(st, counts)
	r.due(3 * time.Minute)
	r.clk.Advance(3*time.Minute - time.Millisecond)
	if n := len(r.srv.Asked()); n != 1 {
		t.Errorf("the Node asked %d times within 3 minutes of its failed return, want once before that", n)
	}
	r.srv.Refuse(nil)
	r.clk.Advance(time.Millisecond)
	r.attach()
	st.Gone(t)
}

// TestReloadAsksTheFirstAddress: a SIGHUP makes a Node at the second address
// ask the first at once, and a detached one dial it at once.
func TestReloadAsksTheFirstAddress(t *testing.T) {
	r, home, counts := homed(t)
	r.enroll()
	r.srv.Down()
	r.start()
	st, _ := r.turned(home, counts, redial)
	r.srv.SetServing(false)
	r.srv.Up()
	r.s.Reload()
	r.unserved(1)
	home.NoStream(t)
	r.srv.SetServing(true)
	r.s.Reload()
	back := r.attach()
	st.Gone(t)

	r.clk.Advance(controlstream.HeartbeatInterval)
	r.srv.Down()
	back.Gone(t)
	st, _ = r.lost(home, counts)
	home.Down()
	st.Gone(t)
	r.due(controlstream.RedialCap / 2) // until it dials the second again
	r.srv.Up()
	r.s.Reload()
	r.attach()
}

// TestShedNodeTurns: a first address that sends the Node away again each time
// does not serve it, so an overloaded one loses the Nodes it cannot keep, and
// does not get them back while it says so.
func TestShedNodeTurns(t *testing.T) {
	r, home, _ := homed(t)
	r.srv.SetServing(false)
	r.start()
	for range 4 {
		st := r.srv.Accept(t)
		st.Reconnect(t, time.Minute, controlv1.ReconnectReason_RECONNECT_REASON_SHED)
		st.Gone(t)
		home.NoStream(t)
		r.pass(90 * time.Second)
	}
	r.attachTo(home)
	r.unserved(1)
}

// TestEnrollmentAtTheSecondAddress: a new Node whose first address is away
// enrolls at the second, after as long as any other Node turns to it, and opens
// its stream there. An identity refused there is replaced there.
func TestEnrollmentAtTheSecondAddress(t *testing.T) {
	r, home, counts := homed(t)
	r.srv.Down()
	r.serve()
	r.run()
	st, _ := r.turned(home, counts, redial)
	id := r.store.Current()
	if len(home.Enrollments()) != 1 || len(r.srv.Enrollments()) != 0 || id == nil || st.Peer.NodeID != id.NodeID.String() {
		t.Fatalf("the stream is of %s after %d Enrollments at the second address and %d at the first", st.Peer.NodeID, len(home.Enrollments()), len(r.srv.Enrollments()))
	}
	r.newToken()
	home.RefuseNode(st.Peer.NodeID, errcode.Errorf(controlstream.CodeIdentity, "revoked"))
	st.End(errcode.Errorf(controlstream.CodeIdentity, "revoked"))
	if st = home.Accept(t); st.Peer.NodeID == id.NodeID.String() || len(home.Enrollments()) != 2 {
		t.Errorf("the next stream is of %s after %d Enrollments, want a new node.id after the second", st.Peer.NodeID, len(home.Enrollments()))
	}
}

// TestRelayOfOtherClusters: a regional relay whose certificate does not name the
// Node's Cluster is an address that does not serve the Node. The Node sends it no
// Enroll, no stream and no question, is at the second address after 6 minutes, and
// goes back once the relay serves its Cluster too.
func TestRelayOfOtherClusters(t *testing.T) {
	r, home, counts := homed(t)
	r.srv.AsRelay("prod-us")
	r.serve()
	r.run()
	st, question := r.turned(home, counts, redial)
	if at, there := len(r.srv.Enrollments()), len(home.Enrollments()); at != 0 || there != 1 {
		t.Errorf("%d Enrollments at a relay of other Clusters and %d at the second address, want 0 and 1", at, there)
	}
	r.pass(question)
	r.unserved(1)
	if asked := r.srv.Asked(); len(asked) != 0 {
		t.Errorf("%q asked a relay of other Clusters, want nobody", asked)
	}
	if !strings.Contains(r.log.String(), "does not serve this Cluster") {
		t.Errorf("the log does not say why the relay does not serve the Node:\n%s", r.log)
	}
	r.srv.NoStream(t)
	r.srv.AsRelay("prod-us", testCluster)
	r.pass(90 * time.Second)
	r.attach()
	st.Gone(t)
}

// unanswering is a Ruralz Control that opens no stream and answers no question.
type unanswering struct{ asked chan struct{} }

func (unanswering) Open(context.Context, *controlv1.Hello) (controlstream.ClientStream, error) {
	return nil, errors.New("connection refused")
}

func (u unanswering) Serves(ctx context.Context) error {
	u.asked <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// TestQuestionTimesOut: a question that nobody answers ends after 20 s, the
// next one follows by the usual wait, and the stream goes on meanwhile. A
// question on its way ends with the stream.
func TestQuestionTimesOut(t *testing.T) {
	r, home, counts := homed(t)
	r.enroll()
	relay := unanswering{asked: make(chan struct{}, 1)}
	r.reaches(Address{HostPort: relayAddress, Client: relay}, r.cfg.Addresses.list[second])
	r.start()
	st, question := r.turned(home, counts, redial)
	r.pass(question)
	get(r, "the question", relay.asked)
	r.pass(askTimeout)
	r.unserved(1)
	if !strings.Contains(r.log.String(), errNoAnswer.Error()) {
		t.Errorf("the log does not say why the question failed:\n%s", r.log)
	}
	r.pass(90 * time.Second)
	get(r, "the next question", relay.asked)
	home.NoStream(t)
	st.End(nil)
	r.pass(redial)
	r.attachTo(home)
	if r.log.count("DEBUG", "does not serve the Node again yet") != 1 {
		t.Errorf("a question that ended with its stream counts as an answer:\n%s", r.log)
	}
}
