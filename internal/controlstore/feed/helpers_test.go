// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// begin is the start of the clock of these tests.
var begin = time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)

// The relay of these tests, which may serve the Clusters eu and us.
var relay = controlstore.Relay{ServerID: "relay-1", Address: "relay:8091", Clusters: []string{"eu", "us"}, JoinedAt: begin}

// bound is the staleness bound of the replicas of these tests.
const bound = time.Second

// The buckets of these tests: the keys of things start with a Cluster, and the
// value of a node is one.
const (
	things = "things"
	nodes  = "nodes"
)

// v07 is the release of these tests.
var v07 = controlstore.Version{Major: 0, Minor: 7}

// bubble runs fn with a clock that goes on once everything in the test waits.
func bubble(t *testing.T, fn func(t *testing.T, clk clock.Clock)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { fn(t, clock.Real()) })
}

// pass has d pass, and everything that is due by then happen.
func pass(d time.Duration) {
	<-time.NewTimer(d).C
	synctest.Wait()
}

// replica is a Source whose log is what a test applies.
type replica struct {
	t   *testing.T
	clk clock.Clock
	m   *controlstore.Machine
	// log is every entry that the replica applied.
	log [][]byte

	mu sync.Mutex
	// heard is when the replica heard from a leader last, zero while it leads.
	heard time.Time
	// leader answers how far the leader is, nil for this replica itself.
	leader func(ctx context.Context) (controlstore.Position, error)
	// gone is what View fails with.
	gone error
	// token is added to those of the Sights.
	token string
	// looks counts how often a Sight was made.
	looks int
}

// newReplica returns a leader that remembers kept changes, with the relay and
// one thing of each Cluster.
func newReplica(t *testing.T, clk clock.Clock, kept int) *replica {
	t.Helper()
	r := &replica{t: t, clk: clk, m: controlstore.NewMachine(v07, controlstore.KeepChanges(kept), controlstore.ClusterOf(func(bucket string, value []byte) string {
		if bucket != nodes {
			return ""
		}
		return string(value)
	}))}
	r.apply(controlstore.InitVersion{Version: v07})
	r.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 5, Epoch: 5, Signed: []byte("anchors")}})
	r.join(relay)
	r.put("eu/a", "1")
	r.put("us/a", "1")
	r.put("asia/a", "1")
	return r
}

// apply applies one entry of ops.
func (r *replica) apply(ops ...controlstore.Op) {
	r.t.Helper()
	version, set := controlstore.Version{}, false
	r.m.View(func(v controlstore.View) { version, set = v.Version() })
	if !set {
		version = ops[0].(controlstore.InitVersion).Version
	}
	data, err := controlstore.EncodeCommand(controlstore.Command{Version: version, At: r.clk.Now(), Ops: ops})
	if err != nil {
		r.t.Fatal(err)
	}
	r.commit(data)
}

// commit applies the next entry of the log.
func (r *replica) commit(entry []byte) {
	r.t.Helper()
	if res, err := r.m.Apply(r.m.Index()+1, entry); err != nil || res.Rejected != nil {
		r.t.Fatalf("apply: %v, %v", err, res.Rejected)
	}
	r.log = append(r.log, entry)
}

// catchUp applies what other has beyond this replica.
func (r *replica) catchUp(other *replica) {
	r.t.Helper()
	for _, entry := range other.log[len(r.log):] {
		r.commit(entry)
	}
}

// put applies an entry with one thing.
func (r *replica) put(key, value string) {
	r.t.Helper()
	r.apply(controlstore.Put{Bucket: things, Key: key, Value: []byte(value)})
}

// join puts a relay on record.
func (r *replica) join(relay controlstore.Relay) {
	r.t.Helper()
	op, err := relay.Record()
	if err != nil {
		r.t.Fatal(err)
	}
	r.apply(op)
}

// allow changes the Clusters in the record of the relay of these tests.
func (r *replica) allow(clusters ...string) {
	r.t.Helper()
	next := relay
	next.Clusters = clusters
	var index uint64
	r.m.View(func(v controlstore.View) {
		rec, _ := v.Record(controlstore.BucketRelays, string(relay.ServerID))
		index = rec.ModifyIndex
	})
	op, err := next.Change(index)
	if err != nil {
		r.t.Fatal(err)
	}
	r.apply(op)
}

// View reads the state.
func (r *replica) View(fn func(controlstore.View)) error {
	r.mu.Lock()
	gone := r.gone
	r.mu.Unlock()
	if gone != nil {
		return gone
	}
	r.m.View(fn)
	return nil
}

// Changed is that of the machine.
func (r *replica) Changed() <-chan struct{} { return r.m.Changed() }

// StaleAfter is the bound of these tests.
func (r *replica) StaleAfter() time.Duration { return bound }

// SendStatus answers how far the leader is.
func (r *replica) SendStatus(ctx context.Context, kind string, _ json.RawMessage) (json.RawMessage, error) {
	if kind != controlstore.StatusPosition {
		return nil, fmt.Errorf("a status request of kind %q", kind)
	}
	r.mu.Lock()
	leader := r.leader
	r.mu.Unlock()
	if leader == nil {
		return json.Marshal(r.position())
	}
	p, err := leader(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

// follows has the replica follow other, which tells how far it is.
func (r *replica) follows(other *replica) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leader = func(context.Context) (controlstore.Position, error) { return other.position(), nil }
}

// Freshness follows lose.
func (r *replica) Freshness() (controlstore.Freshness, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.heard.IsZero() {
		return controlstore.Fresh, 0
	}
	age := r.clk.Since(r.heard)
	return controlstore.FreshnessOf(false, age, bound), age
}

// hear has the replica follow a leader that it heard from age ago.
func (r *replica) hear(age time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heard = r.clk.Now().Add(-age)
}

// leads has the replica lead again.
func (r *replica) leads() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heard = time.Time{}
}

// fail has View fail with err.
func (r *replica) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = err
}

// see has the relay see something else from the next look on.
func (r *replica) see(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.token = token
}

// clusterSight sees the things and nodes of its Clusters, the version and the
// anchor set.
type clusterSight struct {
	token    string
	clusters []string
}

// Token names the Clusters.
func (s clusterSight) Token() string { return s.token + "[" + strings.Join(s.clusters, ",") + "]" }

// Clusters returns the Clusters.
func (s clusterSight) Clusters() []string { return s.clusters }

// Whole adds more than Pass lets through: every thing and every node.
func (s clusterSight) Whole(v controlstore.View, add func(controlstore.Item)) {
	for _, kind := range []controlstore.PartKind{controlstore.PartVersion, controlstore.PartAnchorSet} {
		if it, ok := v.Item(controlstore.Part{Kind: kind}); ok {
			add(it)
		}
	}
	for _, bucket := range []string{things, nodes} {
		v.Records(bucket, "", func(r controlstore.Record) bool {
			add(controlstore.Item{Record: &r})
			return true
		})
	}
}

// Wants takes the records of both buckets, and the anchor set.
func (s clusterSight) Wants(p controlstore.Part) bool {
	return p.Kind == controlstore.PartAnchorSet || p.Kind == controlstore.PartRecord && (p.Scope == things || p.Scope == nodes)
}

// Pass holds the records of other Clusters back.
func (s clusterSight) Pass(it controlstore.Item, before string) (controlstore.Item, bool, error) {
	clusterOf := func(key string) string {
		c, _, _ := strings.Cut(key, "/")
		return c
	}
	switch {
	case it.Record != nil && it.Record.Bucket == things:
		return it, slices.Contains(s.clusters, clusterOf(it.Record.Key)), nil
	case it.Gone != nil && it.Gone.Scope == things:
		return it, slices.Contains(s.clusters, clusterOf(it.Gone.Key)), nil
	case it.Record != nil && slices.Contains(s.clusters, string(it.Record.Value)):
		return it, true, nil
	case it.Record != nil:
		gone := controlstore.Item{Gone: &controlstore.Part{Kind: controlstore.PartRecord, Scope: nodes, Key: it.Record.Key}}
		return gone, slices.Contains(s.clusters, before), nil
	case it.Gone != nil:
		return it, slices.Contains(s.clusters, before), nil
	default:
		return it, true, nil
	}
}

// admit is ServerConfig.Admit for these replicas.
func (r *replica) admit(v controlstore.View, id controlstore.ServerID, clusters []string) error {
	rec, _ := v.Relay(id)
	for _, c := range clusters {
		if !rec.Serves(c) {
			return fmt.Errorf("relay %s may not serve the Cluster %q", id, c)
		}
	}
	return nil
}

// look is ServerConfig.Look for these replicas.
func (r *replica) look(v controlstore.View, id controlstore.ServerID, clusters []string, before Sight) (Sight, error) {
	rec, ok := v.Relay(id)
	if !ok {
		return nil, errors.New("no record")
	}
	if len(clusters) == 0 {
		clusters = rec.Clusters
	}
	clusters = slices.DeleteFunc(slices.Clone(clusters), func(c string) bool { return !rec.Serves(c) })
	r.mu.Lock()
	defer r.mu.Unlock()
	s := clusterSight{token: r.token, clusters: clusters}
	if before != nil && before.Token() == s.Token() {
		return before, nil
	}
	r.looks++
	return s, nil
}

// server returns the Server of a replica.
func (r *replica) server() *Server {
	return NewServer(ServerConfig{Source: r, Admit: r.admit, Look: r.look, Clock: r.clk, Logger: slog.New(slog.DiscardHandler)})
}

// serveOn serves a connection of a relay, and returns the relay's side of it,
// and what ends it. Nothing between the two takes what the relay does not read.
func serveOn(s *Server, id controlstore.ServerID) (relaySide net.Conn, end func()) {
	here, there := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = here.Close() }()
		s.Serve(ctx, &controlstore.PeerConn{Conn: here, Class: controlstore.ClassFeed, Peer: controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: id}})
	}()
	return there, func() {
		cancel()
		_ = there.Close()
		<-done
	}
}

// rawRelay speaks the protocol by hand.
type rawRelay struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

// rawFeed opens a feed with h.
func rawFeed(t *testing.T, s *Server, h hello) *rawRelay {
	t.Helper()
	return rawFeedOf(t, s, relay.ServerID, h)
}

// rawFeedOf opens a feed of the relay id, which sends its first alive.
func rawFeedOf(t *testing.T, s *Server, id controlstore.ServerID, h hello) *rawRelay {
	t.Helper()
	conn, end := serveOn(s, id)
	t.Cleanup(end)
	r := &rawRelay{t: t, conn: conn, br: bufio.NewReader(conn)}
	h.BinaryVersion = "0.7.0"
	if err := frame.WriteHeader(r.conn, h); err != nil {
		t.Fatal(err)
	}
	r.lives(1)
	return r
}

// lives sends the alive with a number.
func (r *rawRelay) lives(number uint64) {
	r.t.Helper()
	if err := frame.WriteHeader(r.conn, alive{Number: number}); err != nil {
		r.t.Fatal(err)
	}
}

// next returns the next message.
func (r *rawRelay) next() message {
	r.t.Helper()
	m, err := r.read()
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

// read reads the next message within WaitBound.
func (r *rawRelay) read() (message, error) {
	_ = r.conn.SetReadDeadline(time.Now().Add(peertest.WaitBound))
	return readMessage(r.br, v07)
}

// nextBatch returns the next message that is no beat.
func (r *rawRelay) nextBatch() batch {
	r.t.Helper()
	for {
		m := r.next()
		if m.Batch != nil {
			return *m.Batch
		}
		if m.Refusal != nil {
			r.t.Fatalf("the feed was refused: %+v", *m.Refusal)
		}
	}
}

// nextRefusal returns the refusal that the next messages end with.
func (r *rawRelay) nextRefusal() refusal {
	r.t.Helper()
	for {
		if m := r.next(); m.Refusal != nil {
			return *m.Refusal
		}
	}
}

// keysOf returns what the items of a batch are, in short.
func keysOf(t *testing.T, b batch) []string {
	t.Helper()
	items, err := b.items()
	if err != nil {
		t.Fatal(err)
	}
	return shorts(items)
}

// shorts returns what items are, in short.
func shorts(items []controlstore.Item) []string {
	var out []string
	for _, it := range items {
		switch {
		case it.Scope != nil:
			out = append(out, "of "+strings.Join(it.Scope, ","))
		case it.Record != nil:
			out = append(out, it.Record.Key+"="+string(it.Record.Value))
		case it.Gone != nil:
			out = append(out, "-"+it.Gone.Key)
		case it.Version != nil:
			out = append(out, "version "+it.Version.String())
		case it.AnchorSet != nil:
			out = append(out, fmt.Sprintf("anchors %d", it.AnchorSet.Version))
		default:
			out = append(out, "?")
		}
	}
	return out
}

// position returns how far a replica is.
func (r *replica) position() controlstore.Position {
	var p controlstore.Position
	r.m.View(func(v controlstore.View) { p = v.Position() })
	return p
}

// fleet is the replicas that a Follower may ask, by address.
type fleet struct {
	clk clock.Clock
	// line, when set, is between the relay and the Servers.
	line *line

	mu      sync.Mutex
	servers map[string]*Server
	// behind are the replicas that an address leads to in the place of a Server,
	// one after the other, and turns how often it did.
	behind map[string][]backend
	turns  map[string]int
	// instead is what comes of dialing an address in the place of a Server.
	instead map[string]func(ctx context.Context) (net.Conn, error)
	// dialed are the addresses in the order in which they were asked, and at
	// when.
	dialed []string
	at     []time.Time
	// ends end the connections.
	ends []func()
}

// backend is a replica behind an address that leads to several, with no Server
// while nothing answers there.
type backend struct {
	id controlstore.ServerID
	s  *Server
}

// dial connects to the Server at address. Its server ID is the address without the
// port, unless the address leads to several.
func (f *fleet) dial(ctx context.Context, address string) (net.Conn, controlstore.ServerID, error) {
	name, _, _ := strings.Cut(address, ":")
	id := controlstore.ServerID(name)
	f.mu.Lock()
	f.dialed, f.at = append(f.dialed, address), append(f.at, f.clk.Now())
	s, instead := f.servers[address], f.instead[address]
	if behind := f.behind[address]; len(behind) > 0 {
		next := behind[f.turns[address]%len(behind)]
		f.turns[address]++
		s, id = next.s, next.id
	}
	f.mu.Unlock()
	switch {
	case instead != nil:
		conn, err := instead(ctx)
		return conn, id, err
	case s == nil:
		return nil, "", fmt.Errorf("dial %s: refused", address)
	}
	conn, end := serveOn(s, relay.ServerID) //nolint:contextcheck // the connection outlives its dial.
	if f.line != nil {
		conn, end = f.line.over(conn, end) //nolint:contextcheck // the connection outlives its dial.
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ends = append(f.ends, end)
	return conn, id, nil
}

// lead has an address lead to replicas in turn, from the first one on.
func (f *fleet) lead(address string, to ...backend) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.behind == nil {
		f.behind, f.turns = map[string][]backend{}, map[string]int{}
	}
	f.behind[address], f.turns[address] = to, 0
}

// asked returns how often the relay dialed.
func (f *fleet) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dialed)
}

// set changes what answers at an address, nil for nothing.
func (f *fleet) set(address string, s *Server) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers[address] = s
	delete(f.instead, address)
}

// put has dialing an address do something else than reach a Server.
func (f *fleet) put(address string, dial func(ctx context.Context) (net.Conn, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instead == nil {
		f.instead = map[string]func(context.Context) (net.Conn, error){}
	}
	f.instead[address] = dial
}

// following is a running Follower.
type following struct {
	*Follower
	t      *testing.T
	fleet  *fleet
	mirror *controlstore.Mirror
	// result gets what Run returned.
	result chan error
	cancel context.CancelFunc
	logs   *logbook

	mu       sync.Mutex
	settings Settings
	released []controlstore.Digest
}

// logbook is the log of a relay.
type logbook struct {
	mu   sync.Mutex
	text strings.Builder
}

// Write adds a line.
func (l *logbook) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// with returns the lines that hold text.
func (l *logbook) with(text string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.Lines(l.text.String()) {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// follow runs a Follower of a binary that asks servers.
func follow(t *testing.T, clk clock.Clock, binary string, servers map[string]*Server) *following {
	t.Helper()
	return followOver(t, clk, binary, servers, nil)
}

// followOver does the same over a line.
func followOver(t *testing.T, clk clock.Clock, binary string, servers map[string]*Server, over *line) *following {
	t.Helper()
	return followFrom(t, clk, binary, servers, over, controlstore.Known{})
}

// followFrom does the same for a relay that knew something before it started.
func followFrom(t *testing.T, clk clock.Clock, binary string, servers map[string]*Server, over *line, known controlstore.Known) *following {
	t.Helper()
	return followWith(t, clk, binary, servers, over, known, func(*FollowerConfig) {})
}

// followWith does the same with what change makes of the configuration.
func followWith(t *testing.T, clk clock.Clock, binary string, servers map[string]*Server, over *line, known controlstore.Known, change func(*FollowerConfig)) *following {
	t.Helper()
	f := &following{
		t: t, fleet: &fleet{clk: clk, line: over, servers: servers}, mirror: controlstore.NewMirror(known), result: make(chan error, 1), logs: &logbook{},
	}
	for address := range servers {
		f.settings.Peers = append(f.settings.Peers, address)
	}
	slices.Sort(f.settings.Peers)
	cfg := FollowerConfig{
		Mirror: f.mirror, BinaryVersion: binary, Dial: f.fleet.dial, Clock: clk, Logger: slog.New(slog.NewTextHandler(f.logs, nil)),
		// The replicas are asked in the order of their addresses, and a wait
		// takes as long as it may.
		Random: func() float64 { return 1 - 1e-9 },
		Settings: func() Settings {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.settings
		},
		Applied: func(ds []controlstore.Digest) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.released = append(f.released, ds...)
		},
	}
	change(&cfg)
	var err error
	if f.Follower, err = NewFollower(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.result <- f.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		for _, end := range f.fleet.ends {
			end()
		}
	})
	return f
}

// line is a network that a test rules: what one side of a connection writes
// reaches the other one a while later, and nothing does while the line is held.
type line struct {
	clk   clock.Clock
	delay time.Duration

	mu sync.Mutex
	// held is closed once the line lets go on what it holds, nil while it
	// holds nothing.
	held chan struct{}
	// wrote is when the replica wrote what the relay got last.
	wrote time.Time
}

// over puts the line before a connection, and returns the near side of it.
func (l *line) over(far net.Conn, end func()) (net.Conn, func()) {
	near, mine := net.Pipe()
	var pumps sync.WaitGroup
	l.pump(&pumps, mine, far, func(time.Time) {})
	l.pump(&pumps, far, mine, func(at time.Time) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.wrote = at
	})
	return near, func() {
		_ = near.Close()
		end()
		pumps.Wait()
	}
}

// pump takes what comes of from to to, and notes when it was written.
func (l *line) pump(pumps *sync.WaitGroup, from, to net.Conn, got func(at time.Time)) {
	type piece struct {
		at   time.Time
		data []byte
	}
	queue := make(chan piece, 1<<16)
	pumps.Go(func() {
		defer close(queue)
		for buf := make([]byte, 64<<10); ; {
			n, err := from.Read(buf)
			if err != nil {
				return
			}
			queue <- piece{at: l.clk.Now(), data: slices.Clone(buf[:n])}
		}
	})
	pumps.Go(func() {
		defer func() { _ = to.Close() }()
		for p := range queue {
			_ = l.clk.Sleep(context.Background(), l.delay-l.clk.Since(p.at))
			l.pass()
			if _, err := to.Write(p.data); err != nil {
				_ = from.Close()
				continue
			}
			got(p.at)
		}
	})
}

// pass waits while the line is held.
func (l *line) pass() {
	l.mu.Lock()
	held := l.held
	l.mu.Unlock()
	if held != nil {
		<-held
	}
}

// hold has the line hold back everything until the function that it returns is
// called.
func (l *line) hold() (letGo func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	held := make(chan struct{})
	l.held = held
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.held = nil
		close(held)
	}
}

// age returns how long ago the replica wrote what the relay got last.
func (l *line) age() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.clk.Since(l.wrote)
}

// things returns the things and nodes that the mirror has, in short.
func (f *following) things() []string {
	var out []string
	f.mirror.View(func(v controlstore.View) {
		for _, bucket := range []string{things, nodes} {
			v.Records(bucket, "", func(r controlstore.Record) bool {
				out = append(out, r.Key+"="+string(r.Value))
				return true
			})
		}
	})
	return out
}

// reaches waits until the relay has the state of a replica, and returns what it
// has of it.
func (f *following) reaches(r *replica) []string {
	f.t.Helper()
	want := r.position()
	peertest.WaitFor(f.t, fmt.Sprintf("the relay to reach %+v", want), func() bool {
		p := f.mirror.Position()
		return p.Epoch == want.Epoch && p.Index == want.Index
	})
	return f.things()
}

// fed waits until a replica feeds the relay, and returns its address.
func (f *following) fed() string {
	f.t.Helper()
	peertest.WaitFor(f.t, "a feed", func() bool { return f.Status().Peer != "" })
	return f.Status().Peer
}

// beaten waits until a beat made the relay fresh, and returns the age of its
// state.
func (f *following) beaten() time.Duration {
	f.t.Helper()
	peertest.WaitFor(f.t, "a beat", func() bool {
		fresh, _ := f.Freshness()
		return fresh == controlstore.Fresh
	})
	_, age := f.Freshness()
	return age
}

// unfed waits until no replica feeds the relay.
func (f *following) unfed() {
	f.t.Helper()
	peertest.WaitFor(f.t, "the end of the feed", func() bool { return f.Status().Peer == "" })
}

// waiting waits until the relay waits before it asks the replicas again.
func (f *following) waiting(asked int) {
	f.t.Helper()
	peertest.WaitFor(f.t, fmt.Sprintf("%d replicas to be asked", asked), func() bool { return f.fleet.asked() >= asked })
}

// ends returns what Run returned.
func (f *following) ends() error {
	f.t.Helper()
	select {
	case err := <-f.result:
		return err
	case <-peertest.Context(f.t).Done():
		f.t.Fatal("the relay goes on")
		return nil
	}
}
