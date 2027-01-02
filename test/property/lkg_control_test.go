// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/readiness"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/session"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// controlOps is how many steps FuzzLastKnownGoodControlMode has; an op byte
// names one and, past it, a variant.
const controlOps = 12

// FuzzLastKnownGoodControlMode is the "Last-Known-Good, Control mode" row
// of the Required properties: a candidate is promoted exactly when the
// active digest equals the Cluster's promoted digest, also after a
// reconnect, an Enrollment or a scale-out, and never after a failed canary
// (foundation pack section 8.2, docs/architecture/03-data-plane.md
// "Last-Known-Good files", docs/architecture/04-control-plane-and-gitops.md
// "The Node's side").
//
// A scripted Ruralz Control on loopback TLS (internal/testkit/mockcontrol)
// assigns Revisions to a Node and promotes them, in deliveries and in
// HeartbeatReplies, in the orders a Rollout, a rollback, a lost stream and
// a replica that fell behind produce. The Node's processes share one data
// directory and its lock, and each runs the real session
// (internal/gateway/session) and identity store
// (internal/gateway/enrollment), activation loader (internal/gateway/reload)
// with the real snapshot compiler, and Last-Known-Good store
// (internal/gateway/lkg). Each op byte is one step: a batch that activates
// a Revision the Cluster has not promoted; the promotion of the active
// Revision; a promotion that arrives before its Revision does; a canary
// that fails its gate, so the former assignment returns; a Revision the
// Node refuses; a lost stream with a promotion meanwhile; a restart during
// an outage, and one without; a handover; a Node that joins the Cluster; a
// re-enrollment under a new node.id; and an older promotion repeated.
//
// After every step lkg.json names the Revision the Node served when it last
// served the promoted one, and candidate.json the active one; a Node that
// starts during an outage serves exactly what lkg.json names, not ready
// without one.
func FuzzLastKnownGoodControlMode(f *testing.F) {
	for _, seed := range [][]byte{
		{1, 0, 1, 0, 6},           // promoted, a batch, promoted, a batch, an outage: the promoted one boots
		{3, 6, 1, 3, 6},           // a failed canary without a promotion, then with one
		{2, 14, 6, 7},             // a promotion ahead of its Revision
		{1, 4, 16, 6},             // a refused Revision, then a promoted one the Node refuses
		{0, 5, 17, 29, 6},         // promotions while the stream is lost
		{1, 0, 8, 1, 20, 6},       // handovers around a promotion
		{1, 9, 6, 0, 21, 6, 1},    // Nodes that join on the promoted Revision and during a canary
		{0, 10, 1, 10, 6},         // re-enrollments around a promotion
		{1, 0, 1, 11, 0, 23, 6},   // a replica that repeats an older promotion
		{0, 12, 13, 15, 18, 19},   // Deltas, re-sent assignments and crashes
		{6, 0, 6, 7, 1, 8, 6, 10}, // an outage before any promotion
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 8 {
			ops = ops[:8]
		}
		e := newControlEnv(t)
		for _, op := range ops {
			e.step(op)
			e.check()
		}
	})
}

// controlEnv is a Cluster of one Node at a time and the oracle's state: what
// Ruralz Control assigned and promoted, what the Node serves, and what its
// Last-Known-Good has to be.
type controlEnv struct {
	t   *testing.T
	tc  *toolchain
	clk *clocktest.Fake
	srv *mockcontrol.Server
	// node is the running Node and st its open stream.
	node *controlNode
	st   *mockcontrol.Stream
	// renders and rollouts count the Revisions and Rollouts so far.
	renders, rollouts int
	// assigned is the Revision the Node is assigned, serving the one it
	// activated last.
	assigned, serving revision.Revision
	// promoted is the digest the Cluster promoted last and promotion its
	// signed form, older the one before; nil before the first.
	promoted         revision.Digest
	promotion, older *signed.Envelope
	// booting: the Node may have dialed before its boot ended.
	booting bool
	// good is the Revision Last-Known-Good has to be: the one the Node
	// served when it last served the promoted one, zero for none.
	good revision.Digest
}

// controlNode is one Node: its data directory, its Enrollment token file
// and its running process.
type controlNode struct {
	dir   *nodedir.Dir
	lock  *nodedir.Lock
	files *lkg.Store // reads lkg/ as an outside observer
	token string
	root  string
	p     *controlProcess
}

// controlProcess is one simulated ruralzd process in Control mode.
type controlProcess struct {
	l     *reload.Loader
	s     *session.Session
	ids   *enrollment.Store
	ready *readiness.Tracker
	// held: the process holds the data-directory lock.
	held atomic.Bool
	// replies counts the HeartbeatReplies the session took.
	replies atomic.Int64
	cancel  context.CancelFunc
	done    sync.WaitGroup
	once    sync.Once
}

// newControlEnv returns a Cluster whose first Node serves its first
// Revision, which is not promoted yet.
func newControlEnv(t *testing.T) *controlEnv {
	t.Helper()
	clk := clocktest.New(epoch())
	e := &controlEnv{t: t, tc: tools(t), clk: clk, srv: mockcontrol.Serve(t, mockcontrol.NewAuthority(t, clk, "prod-eu-west", "prod"))}
	e.assigned = e.render(srcValid)
	e.join()
	return e
}

// render returns a new Revision of kind.
func (e *controlEnv) render(kind lkgKind) revision.Revision {
	e.t.Helper()
	e.renders++
	res := e.tc.run(e.t, memBundle{}.withFiles(lkgBundle(e.renders, kind, "")), noEnv, nil, false)
	if res.Validated == nil || res.HasErrors() {
		e.t.Fatalf("Revision %d does not build:\n%s", e.renders, texts(res.Diagnostics))
	}
	return res.Validated.Revision
}

// join starts a Node with an empty data directory, which enrolls and
// receives what the Cluster assigns it.
func (e *controlEnv) join() {
	t := e.t
	t.Helper()
	if e.node != nil {
		e.node.p.stop()
	}
	n := &controlNode{token: e.srv.TokenFile(t), root: t.TempDir()}
	var err error
	if n.dir, err = nodedir.Open(filepath.Join(t.TempDir(), "data")); err != nil {
		t.Fatal(err)
	}
	n.lock, err = n.dir.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("no file lock on this platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.lock.Release() })
	if n.files, err = lkg.New(lkg.Config{Dir: n.dir}); err != nil {
		t.Fatal(err)
	}
	e.node, e.serving, e.good = n, revision.Revision{}, revision.Digest{}
	n.p = e.start(reload.BootHolder, true)
	e.connect()
	e.deliver(e.assigned, false)
	e.booted(n.p)
}

// start runs a process of the Node with boot order boot, holding the lock
// or not. A lock holder dials at once, a successor once it took the lock.
func (e *controlEnv) start(boot reload.Boot, held bool) *controlProcess {
	t, n := e.t, e.node
	t.Helper()
	p := &controlProcess{ready: readiness.New()}
	p.held.Store(held)
	lock := func() *nodedir.Lock {
		if p.held.Load() {
			return n.lock
		}
		return nil
	}
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	p.ids, err = enrollment.NewStore(enrollment.Config{Dir: n.dir, Lock: lock, Clock: e.clk, Logger: log})
	check(err)
	levels := map[string]uint32{"ruralz/v1alpha1": 1}
	enroller, err := enrollment.NewEnroller(enrollment.EnrollerConfig{
		Store: p.ids, Credentials: enrollment.TokenFile{Path: n.token}, Version: "0.2.0", SchemaLevels: levels, Clock: e.clk, Logger: log,
		Dial: func(cred enrollment.Credential) (enrollment.Caller, error) {
			return controlstream.NewClient(controlstream.ClientOptions{
				Address: e.srv.Address, ServerCAs: func() []string { return []string{cred.ServerCA} }, Cluster: func() string { return cred.Cluster }, Clock: e.clk,
			})
		},
	})
	check(err)
	client, err := controlstream.NewClient(controlstream.ClientOptions{Address: e.srv.Address, ServerCAs: p.ids.ServerCAs, Certificate: p.ids.Certificate, Cluster: p.ids.Cluster, Clock: e.clk})
	check(err)
	addresses, err := session.NewAddresses(session.AddressesConfig{
		List: []session.Address{{HostPort: e.srv.Address, Client: client}}, Enrolled: func() bool { return p.ids.Current() != nil }, Clock: e.clk, Logger: log,
	})
	check(err)
	rollouts := rollout.New(1)
	p.s, err = session.New(session.Config{
		Addresses: addresses, Store: p.ids, Enroller: enroller, Ready: p.ready.Ready, Rollouts: rollouts, Count: func(uint32) { p.replies.Add(1) },
		Version: "0.2.0", SchemaLevels: levels, MaxContent: e.tc.pipe.Limits().MaxSourceBytes, Clock: e.clk, Rand: func() float64 { return 0.5 }, Logger: log,
	})
	check(err)
	files, err := lkg.New(lkg.Config{Dir: n.dir, Version: "0.2.0", Clock: e.clk})
	check(err)
	node := newNodeCompiler(t, e.clk, nodeParts{Filters: filter.NewRegistry(nil), Root: n.root})
	holder := retire.New(retire.Config{Clock: e.clk, Stripes: 1})
	p.l, err = reload.New(reload.Config{
		Boot: boot, Source: p.s, Pipeline: e.tc.pipe, Compiler: reload.CompilerOf(node.comp), Holder: holder, Readiness: p.ready, LKG: files, Lock: lock,
		Control: &reload.Control{Verify: p.ids.VerifyStored, Rollouts: rollouts, Mismatch: p.s.Mismatch},
		Parts:   []reload.Part{&faultPart{}}, RequestID: func(*http.Request) string { return "0af7651916cd43dd8448eb211c80319c" },
		Clock: e.clk, Rand: fixedSource{}, Logger: log, FileLimit: func() (uint64, bool) { return 1 << 20, true },
	})
	check(err)
	p.s.Attach(p.l)
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done.Go(func() { _ = holder.Run(ctx) })
	p.done.Go(func() { _ = p.s.Serve(ctx) })
	p.done.Go(func() { _ = p.l.Run(ctx) })
	if held {
		p.s.Start()
	}
	t.Cleanup(p.stop)
	return p
}

// stop ends the process as a Drain does.
func (p *controlProcess) stop() {
	p.once.Do(func() {
		p.l.Stop()
		p.cancel()
		p.done.Wait()
	})
}

// crash ends the process without a Drain: its session says no goodbye.
func (p *controlProcess) crash() {
	p.once.Do(func() {
		p.cancel()
		p.done.Wait()
	})
}

// booted waits for p's first boot attempt to end.
func (e *controlEnv) booted(p *controlProcess) {
	e.t.Helper()
	waitFor(e.t, "the boot to end", func() bool {
		select {
		case <-p.l.Booted():
			return true
		default:
			return false
		}
	})
}

// connect waits for the Node's next stream, which it opens at once after a
// SIGHUP, and checks that its Hello names the active and the
// Last-Known-Good Revision, by which Ruralz Control decides what to send. A
// Node writes its Hello before it dials, so one of a process that boots
// during the outage may name no active Revision yet.
func (e *controlEnv) connect() {
	e.t.Helper()
	waitFor(e.t, "the Node to open a stream", func() bool {
		if e.st = e.srv.Poll(); e.st == nil {
			e.node.p.s.Reload()
		}
		return e.st != nil
	})
	if got, want := e.st.Hello.GetActiveDigest(), text(e.serving.Digest); got != want && (got != "" || !e.booting) {
		e.t.Fatalf("Hello names the active Revision %q, want %q", got, want)
	}
	e.booting = false
	if got, want := e.st.Hello.GetLkgDigest(), text(e.good); got != want {
		e.t.Fatalf("Hello names the Last-Known-Good Revision %q, want %q", got, want)
	}
}

// text returns the wire form of d, empty for none.
func text(d revision.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}

// reply sends a HeartbeatReply with the promotion p and waits until the
// Node took it.
func (e *controlEnv) reply(p *signed.Envelope) {
	e.t.Helper()
	before := e.node.p.replies.Load()
	e.st.Reply(e.t, p, 3, 0)
	waitFor(e.t, "the Node to take a HeartbeatReply", func() bool { return e.node.p.replies.Load() > before })
	e.served()
}

// deliver assigns r with the Cluster's promotion, as a Delta to the active
// content when delta is set and there is one, and takes the Node's answer:
// it returns whether the Node serves r since.
func (e *controlEnv) deliver(r revision.Revision, delta bool) bool {
	e.t.Helper()
	e.rollouts++
	d := e.srv.Deliver(e.t, r.Digest, "rollout-"+strconv.Itoa(e.rollouts), e.promotion)
	if delta && len(e.serving.Content) > 0 {
		e.st.Delta(e.t, mockcontrol.NewDelta(e.t, e.serving.Content, r.Content, d))
	} else {
		e.st.Snapshot(e.t, r.Content, d)
	}
	ok := e.st.Answer(e.t).GetAck() != nil
	if ok {
		e.serving = r
	}
	e.served()
	return ok
}

// activate assigns r, which the Node must activate.
func (e *controlEnv) activate(r revision.Revision, delta bool) {
	e.t.Helper()
	e.assigned = r
	if !e.deliver(r, delta) {
		e.t.Fatalf("the Node refused %s", r.Digest.Short())
	}
}

// promote makes d the Cluster's promoted digest.
func (e *controlEnv) promote(d revision.Digest) {
	e.t.Helper()
	env := e.srv.Promote(e.t, d)
	e.older, e.promotion, e.promoted = e.promotion, &env, d
}

// served applies the property to the model: the Revision the Node serves is
// Last-Known-Good from the moment it is the promoted one too.
func (e *controlEnv) served() {
	if !e.promoted.IsZero() && e.promoted == e.serving.Digest {
		e.good = e.promoted
	}
}

// step applies op.
func (e *controlEnv) step(op byte) {
	t := e.t
	t.Helper()
	variant := int(op) / controlOps
	odd := variant%2 == 1
	switch int(op) % controlOps {
	case 0: // a batch: the Cluster has not promoted its Revision yet
		e.activate(e.render(srcValid), odd)
	case 1: // the Rollout ends: the active Revision is promoted, in a reply or beside the assignment sent again
		e.promote(e.serving.Digest)
		if odd {
			e.activate(e.serving, false)
		} else {
			e.reply(e.promotion)
		}
	case 2: // the Cluster promoted a Revision this Node has not received
		next := e.render(srcValid)
		e.promote(next.Digest)
		e.reply(e.promotion)
		e.check()
		e.activate(next, odd)
	case 3: // a canary activates and fails its gate: the former assignment returns
		former := e.assigned
		e.activate(e.render(srcValid), odd)
		e.reply(e.promotion)
		e.check()
		e.activate(former, odd)
	case 4: // the Node refuses a Revision, which the Cluster may promote all the same
		refused := e.render(srcUnserved)
		if odd {
			e.promote(refused.Digest)
		}
		if e.deliver(refused, false) {
			t.Fatal("the Node activated a Revision with a feature it does not serve")
		}
		e.reply(e.promotion)
	case 5: // the stream is lost; meanwhile the Cluster promotes the active Revision, another one, or none
		e.st.End(nil)
		switch variant % 3 {
		case 0:
			e.promote(e.serving.Digest)
		case 1:
			e.promote(e.render(srcValid).Digest)
		default:
		}
		e.connect()
		e.reply(e.promotion)
	case 6: // the process restarts during an outage and boots Last-Known-Good alone
		e.srv.Down()
		e.restart(odd)
		e.expire()
		e.booted(e.node.p)
		e.serving = revision.Revision{}
		if !e.good.IsZero() {
			entry, err := e.node.files.Revision(e.good)
			if err != nil {
				t.Fatal(err)
			}
			e.serving = revision.Revision{Digest: entry.Digest, Content: entry.Content}
		}
		if got, ready := e.node.p.l.Active(), e.node.p.ready.Ready(); got != e.good || ready == e.good.IsZero() {
			t.Fatalf("a Node that started during an outage serves %s, ready %v; want Last-Known-Good %s", got.Short(), ready, e.good.Short())
		}
		e.srv.Up()
		e.booting = true
		e.connect()
		e.activate(e.assigned, false)
	case 7: // the process restarts, and Ruralz Control assigns it its Revision again
		e.restart(odd)
		e.serving = revision.Revision{}
		e.connect()
		e.activate(e.assigned, false)
		e.booted(e.node.p)
	case 8: // a Zero-Downtime Upgrade, before or after the active Revision is promoted
		e.handover()
		if odd {
			e.promote(e.serving.Digest)
		}
		e.connect()
		e.reply(e.promotion)
	case 9: // another Node joins the Cluster, whose Rollout may go on
		if odd {
			e.assigned = e.render(srcValid)
		}
		e.join()
	case 10: // Ruralz Control no longer knows the Node, which enrolls again
		was := e.node.p.ids.Current().NodeID
		mockcontrol.WriteToken(t, e.node.token, e.srv.Token(t))
		e.st.End(errcode.Errorf(controlstream.CodeIdentity, "the certificate is revoked"))
		waitFor(t, "the Node to enroll again", func() bool { return e.node.p.ids.Current().NodeID != was })
		e.connect()
		if odd {
			e.promote(e.serving.Digest)
		}
		e.reply(e.promotion)
	case 11: // a replica that fell behind repeats the promotion before the newest
		if odd {
			e.promote(e.serving.Digest)
			e.reply(e.promotion)
		}
		if e.older != nil {
			e.reply(e.older)
		}
	}
}

// restart ends the Node's process, by a crash or a Drain, and starts
// another.
func (e *controlEnv) restart(crash bool) {
	e.t.Helper()
	if crash {
		e.node.p.crash()
	} else {
		e.node.p.stop()
	}
	e.node.p = e.start(reload.BootHolder, true)
}

// expire lets the boot wait of a process that just started pass.
func (e *controlEnv) expire() {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), bound)
	defer cancel()
	if err := e.clk.BlockUntilDue(ctx, e.clk.Now().Add(session.BootWait)); err != nil {
		e.t.Fatalf("the Node does not wait for a first delivery: %v", err)
	}
	e.clk.Advance(session.BootWait)
}

// handover starts a successor, which boots the holder's candidate, and lets
// it take the lock once the holder drained.
func (e *controlEnv) handover() {
	t := e.t
	t.Helper()
	s := e.start(reload.BootSuccessor, false)
	e.booted(s)
	if got := s.l.Active(); got != e.serving.Digest {
		t.Fatalf("the successor booted %s, want the holder's %s", got.Short(), e.serving.Digest.Short())
	}
	e.node.p.stop()
	if err := s.l.Bound().Listen(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.held.Store(true)
	s.l.TookLock()
	e.node.p = s
}

// check fails the test unless lkg/ names the active Revision and, as
// Last-Known-Good, exactly what the property allows, once the loader wrote
// what it owes and is idle.
func (e *controlEnv) check() {
	e.t.Helper()
	names := func() [2]revision.Digest {
		c, l, _ := e.node.files.Pointers()
		return [2]revision.Digest{c, l}
	}
	want := [2]revision.Digest{e.serving.Digest, e.good}
	if !pollFor(bound, func() bool { return names() == want }) {
		got := names()
		e.t.Fatalf("lkg/ names the candidate %s and Last-Known-Good %s; want %s and %s", got[0].Short(), got[1].Short(), want[0].Short(), want[1].Short())
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), bound)
	defer cancel()
	if _, err := e.node.p.l.Hold(ctx); err != nil {
		e.t.Fatalf("the loader did not become idle: %v", err)
	}
	defer e.node.p.l.Release()
	if got := names(); got != want {
		e.t.Fatalf("lkg/ names the candidate %s and Last-Known-Good %s after all; want %s and %s", got[0].Short(), got[1].Short(), want[0].Short(), want[1].Short())
	}
	if got := e.node.p.l.Active(); got != e.serving.Digest {
		e.t.Fatalf("the Node serves %s, want %s", got.Short(), e.serving.Digest.Short())
	}
}
