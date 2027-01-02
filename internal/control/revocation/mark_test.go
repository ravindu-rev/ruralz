// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// currentMark returns the mark a replica sends with the entries of a
// Cluster.
func currentMark(t *testing.T, s *Service, cluster string) signed.HighWaterMark {
	t.Helper()
	_, env, ok := s.Since(cluster, 0)
	if !ok {
		t.Fatalf("no mark of %s", cluster)
	}
	m, err := readMark(env)
	if err != nil {
		t.Fatal(err)
	}
	return m.HighWaterMark
}

func TestMarksOfALeader(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.work()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	proposals := c.store.Proposals
	wg.Go(func() { c.markLoop(ctx) })
	for i := range 4 {
		if err := c.clk.BlockUntil(ctx, 1); err != nil {
			t.Fatal(err)
		}
		at := t0().Add(time.Duration(i) * MarkInterval)
		for _, cluster := range []string{prod, "prod-us"} {
			m := currentMark(t, c.Service, cluster)
			if m.IssueTime.Before(at) || m.IssueTime.After(at.Add(time.Second)) || m.Sequence != base() {
				t.Errorf("after %d intervals the mark of %s is %+v, want one of %v", i, cluster, m, at)
			}
		}
		c.clk.Advance(MarkInterval)
	}
	if c.store.Proposals != proposals {
		t.Error("the periodic marks entered the Raft log")
	}
}

func TestMarkLoopSurvivesASealedKey(t *testing.T) {
	c := newControl(t)
	c.work()
	c.seal(errSealed())
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { c.markLoop(ctx) })
	for range 3 {
		if err := c.clk.BlockUntil(ctx, 1); err != nil {
			t.Fatal(err)
		}
		c.clk.Advance(MarkInterval)
	}
	if err := c.clk.BlockUntil(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if n := c.log.count("cannot be signed", "RZ-CP-014"); n != 1 {
		t.Errorf("the failure was logged %d times, want once", n)
	}
	c.seal(nil)
	c.clk.Advance(MarkInterval)
	if err := c.clk.BlockUntil(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if n := c.log.count("signed again"); n != 1 {
		t.Errorf("the recovery was logged %d times, want once", n)
	}
	if m := currentMark(t, c.Service, prod); !m.IssueTime.Equal(t0().Add(4 * MarkInterval)) {
		t.Errorf("mark = %+v", m)
	}
}

func TestMarksNeverGoBack(t *testing.T) {
	c := newControl(t)
	c.clk.Advance(time.Minute)
	c.work()
	c.revoke(prod, user("alice"))
	first := currentMark(t, c.Service, prod)
	// The next leader's clock is behind.
	behind := newControl(t)
	next, err := New(Options{Store: c.store, ServerID: "control-2", Signer: c.signerOf, NodeCA: nil, Clock: behind.clk})
	if err != nil {
		t.Fatal(err)
	}
	if err := next.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := currentMark(t, next, prod)
	if !second.IssueTime.After(first.IssueTime.Time) || second.IssueTime.Sub(first.IssueTime.Time) > time.Second {
		t.Errorf("a leader with a clock behind issued a mark of %v after one of %v", second.IssueTime, first.IssueTime)
	}
	if err := next.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if third := currentMark(t, next, prod); !third.IssueTime.After(second.IssueTime.Time) {
		t.Errorf("the next mark of %v is not later than the one of %v", third.IssueTime, second.IssueTime)
	}
}

func TestFollowerFetchesMarks(t *testing.T) {
	c := newControl(t)
	c.work()
	c.revoke(prod, user("alice"))
	// lag is a Control Store that applies nothing new while it is held.
	lag := &laggingStore{Store: c.store}
	follower := c.replica(lag)
	var asked []string
	follower.o.SendStatus = func(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
		asked = append(asked, kind)
		return c.Marks(ctx, anotherReplica(), payload)
	}
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := currentMark(t, follower, prod); got != currentMark(t, c.Service, prod) {
		t.Fatalf("the follower's mark is %+v before the leader signed one of its term", got)
	}
	c.clk.Advance(MarkInterval)
	if err := c.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	changed := follower.Changed()
	if err := follower.fetchMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := currentMark(t, follower, prod), currentMark(t, c.Service, prod); got != want || !got.IssueTime.Equal(t0().Add(MarkInterval)) {
		t.Errorf("the follower's mark is %+v, want the leader's %+v", got, want)
	}
	if !slices.Equal(asked, []string{StatusMarks}) {
		t.Errorf("the follower sent %q", asked)
	}
	select {
	case <-changed:
	default:
		t.Error("a fetched mark did not close Changed")
	}

	// A mark that names a sequence the follower has not applied waits for
	// it: a Node would report a gap.
	lag.hold()
	c.revoke(prod, user("bob"))
	if err := follower.fetchMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := currentMark(t, follower, prod); got.Sequence != base()+1 {
		t.Errorf("the lagging follower's mark names sequence %d, want 1", rel(got.Sequence))
	}
	lag.release()
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := currentMark(t, follower, prod), currentMark(t, c.Service, prod); got != want {
		t.Errorf("the follower's mark is %+v once it caught up, want %+v", got, want)
	}
	// An older answer changes nothing.
	old, err := c.Marks(t.Context(), anotherReplica(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	c.clk.Advance(MarkInterval)
	if err := c.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := follower.fetchMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := currentMark(t, follower, prod)
	follower.o.SendStatus = func(context.Context, string, json.RawMessage) (json.RawMessage, error) { return old, nil }
	if err := follower.fetchMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := currentMark(t, follower, prod); got != want {
		t.Errorf("an older answer changed the mark to %+v", got)
	}
}

// laggingStore is a Control Store whose replica applies nothing while it is
// held.
type laggingStore struct {
	Store
	held func(fn func(controlstore.View)) error
}

// hold freezes what the replica has applied.
func (l *laggingStore) hold() {
	l.held = func(func(controlstore.View)) error { return nil }
}

// release lets the replica catch up.
func (l *laggingStore) release() { l.held = nil }

// View shows nothing new while the store is held.
func (l *laggingStore) View(fn func(controlstore.View)) error {
	if l.held != nil {
		return l.held(fn)
	}
	return l.Store.View(fn)
}

func TestFetchLoopFollowsLeadership(t *testing.T) {
	c := newControl(t)
	c.work()
	var mu sync.Mutex
	fetched, failing := 0, true
	c.o.SendStatus = func(ctx context.Context, _ string, payload json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		if fetched++; failing {
			return nil, errors.New("no leader")
		}
		return c.Marks(ctx, anotherReplica(), payload)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { c.fetchLoop(ctx) })
	step := func() int {
		t.Helper()
		if err := c.clk.BlockUntil(ctx, 1); err != nil {
			t.Fatal(err)
		}
		c.clk.Advance(FetchInterval)
		if err := c.clk.BlockUntil(ctx, 1); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return fetched
	}
	if n := step(); n != 1 {
		t.Errorf("fetched %d times after one interval, want 1", n)
	}
	mu.Lock()
	failing = false
	mu.Unlock()
	if n := step(); n != 2 {
		t.Errorf("fetched %d times after a failure, want 2", n)
	}
	c.leading.Store(true)
	if n := step(); n != 2 {
		t.Errorf("the leader fetched its own marks")
	}
	c.leading.Store(false)
	if n := step(); n != 3 {
		t.Errorf("fetched %d times after the term, want 3", n)
	}
}

func TestMarksArePaged(t *testing.T) {
	c := newControl(t)
	want := []string{prod}
	for i := range 130 {
		name := fmt.Sprintf("cluster-%03d.with-a-long-name.that-makes-the-answer-larger.example", i)
		c.addCluster(name, env)
		want = append(want, name)
	}
	slices.Sort(want)
	c.work()
	var got []string
	answers := 0
	follower := c.replica(c.store)
	follower.o.SendStatus = func(ctx context.Context, _ string, payload json.RawMessage) (json.RawMessage, error) {
		b, err := c.Marks(ctx, anotherReplica(), payload)
		if len(b) > 60<<10 {
			t.Errorf("an answer holds %d bytes", len(b))
		}
		var a marksAnswer
		if err := json.Unmarshal(b, &a); err != nil {
			t.Fatal(err)
		}
		for _, env := range a.Marks {
			m, err := readMark(env)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, m.Cluster)
		}
		answers++
		return b, err
	}
	if err := follower.fetchMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) || answers < 2 {
		t.Errorf("%d answers held the marks of %d Clusters, want %d in several", answers, len(got), len(want))
	}
}

// anotherReplica is the identity of a follower.
func anotherReplica() controlstore.PeerIdentity {
	return controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "control-2"}
}

// marksOf returns the Clusters whose marks the leader gives from, in order, and how
// many answers they took.
func (c *control) marksOf(from controlstore.PeerIdentity) (clusters []string, answers int) {
	c.t.Helper()
	asker := c.replica(c.store)
	asker.o.SendStatus = func(ctx context.Context, _ string, payload json.RawMessage) (json.RawMessage, error) {
		b, err := c.Marks(ctx, from, payload)
		if err != nil {
			return nil, err
		}
		var a marksAnswer
		if err := json.Unmarshal(b, &a); err != nil {
			return nil, err
		}
		for _, env := range a.Marks {
			m, err := readMark(env)
			if err != nil {
				return nil, err
			}
			clusters = append(clusters, m.Cluster)
		}
		answers++
		return b, nil
	}
	if err := asker.fetchMarks(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	return clusters, answers
}

// setRelay puts the record of a regional relay, or takes it away without Clusters.
func (c *control) setRelay(id controlstore.ServerID, clusters ...string) {
	c.t.Helper()
	if len(clusters) == 0 {
		c.commit(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(id)})
		return
	}
	c.put(controlstore.BucketRelays, string(id), controlstore.Relay{ServerID: id, Address: "relay.eu.example:8091", Clusters: clusters, JoinedAt: t0()})
}

// TestMarksOfARegionalRelay: the leader gives a relay the marks of the Clusters of
// its record, as the record is when it asks, and no name of another one.
func TestMarksOfARegionalRelay(t *testing.T) {
	c := newControl(t)
	for i := range 130 {
		c.addCluster(fmt.Sprintf("cluster-%03d.with-a-long-name.that-makes-the-answer-larger.example", i), env)
	}
	c.addCluster("prod-us", env)
	c.work()
	relay := controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "relay-1"}
	holds := func(what string, want ...string) {
		t.Helper()
		// The Clusters of others take no room either: everything comes at once.
		if got, answers := c.marksOf(relay); !slices.Equal(got, want) || answers != 1 {
			t.Errorf("%s: %d answers held the marks of %q, want those of %q in one", what, answers, got, want)
		}
	}
	holds("a relay without a record")
	c.setRelay(relay.ServerID, prod, "prod-us")
	holds("a relay of two Clusters", prod, "prod-us")
	c.setRelay(relay.ServerID, "prod-us")
	holds("a relay whose record changed", "prod-us")
	c.setRelay("relay-2", prod)
	holds("a relay beside another one", "prod-us")
	c.setRelay(relay.ServerID)
	holds("a relay that was removed")
	if got, _ := c.marksOf(controlstore.PeerIdentity{ServerID: "relay-2"}); len(got) != 0 {
		t.Errorf("a peer without a role was given the marks of %q", got)
	}
}

func TestMarksRequestAndAnswer(t *testing.T) {
	c := newControl(t)
	c.work()
	if _, err := c.Marks(t.Context(), anotherReplica(), json.RawMessage(`[]`)); err == nil {
		t.Error("a malformed request was answered")
	}
	for name, answer := range map[string]string{
		"no JSON":          `{`,
		"no mark":          `{"marks":[{"payload":"e30=","keyId":"k","signature":""}]}`,
		"a mark of no use": `{"marks":[{"payload":"W10=","keyId":"k","signature":""}]}`,
	} {
		c.o.SendStatus = func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(answer), nil
		}
		if err := c.fetchMarks(t.Context()); err == nil {
			t.Errorf("an answer with %s was taken", name)
		}
	}
}

func TestSignAll(t *testing.T) {
	c := newControl(t)
	var contents []signed.HighWaterMark
	for i := range uint64(40) {
		contents = append(contents, signed.HighWaterMark{Sequence: i + 1, Cluster: prod, StoreEpoch: signed.Time{Time: t0()}, IssueTime: signed.Time{Time: t0()}})
	}
	envs, err := signAll(t.Context(), signed.KeySigner{Key: c.active.key}, contents)
	if err != nil {
		t.Fatal(err)
	}
	for i, env := range envs {
		var m signed.HighWaterMark
		if err := signed.Open(env, public(c.active), &m); err != nil || m != contents[i] {
			t.Errorf("signature %d is of %+v, %v", i, m, err)
		}
	}
	failing := &failingSigner{Signer: signed.KeySigner{Key: c.active.key}, after: 5}
	if _, err := signAll(t.Context(), failing, contents); code(err) != "RZ-CP-014" {
		t.Errorf("signAll with a failing signer = %v, want RZ-CP-014", err)
	}
	if n := failing.calls(); n > 5+signWorkers {
		t.Errorf("%d signatures were asked for after the failure", n)
	}
	if envs, err := signAll(t.Context(), failing, []signed.HighWaterMark(nil)); len(envs) != 0 || err != nil {
		t.Errorf("signAll of nothing = %v, %v", envs, err)
	}
}

// failingSigner fails after some signatures.
type failingSigner struct {
	signed.Signer
	mu    sync.Mutex
	after int
	n     int
}

// SignDigest signs, or fails.
func (f *failingSigner) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	f.mu.Lock()
	f.n++
	fail := f.n > f.after
	f.mu.Unlock()
	if fail {
		return nil, errors.New("connection refused")
	}
	return f.Signer.SignDigest(ctx, digest)
}

// calls returns how many signatures were asked for.
func (f *failingSigner) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func TestMarkOrder(t *testing.T) {
	at := func(epoch, seq, issued int) mark {
		return mark{HighWaterMark: signed.HighWaterMark{
			Sequence: uint64(seq), StoreEpoch: signed.Time{Time: t0().Add(time.Duration(epoch) * time.Hour)}, IssueTime: signed.Time{Time: t0().Add(time.Duration(issued) * time.Second)}, //nolint:gosec // G115: a small number.
		}}
	}
	tests := []struct {
		name string
		a, b mark
		want bool
	}{
		{"a later time", at(0, 5, 2), at(0, 5, 1), true},
		{"the same mark", at(0, 5, 1), at(0, 5, 1), false},
		{"an earlier time", at(0, 5, 1), at(0, 5, 2), false},
		{"a later sequence", at(0, 6, 1), at(0, 5, 2), true},
		{"an earlier sequence", at(0, 4, 9), at(0, 5, 2), false},
		{"a later store epoch", at(1, 1, 1), at(0, 5, 2), true},
		{"an earlier store epoch", at(0, 9, 9), at(1, 5, 2), false},
	}
	for _, tt := range tests {
		if got := tt.a.newer(tt.b); got != tt.want {
			t.Errorf("%s: newer = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// deleteCluster removes a Cluster's definition.
func (c *control) deleteCluster(name string) {
	c.t.Helper()
	c.commit(controlstore.Delete{Bucket: fleet.BucketClusters, Key: name})
}
