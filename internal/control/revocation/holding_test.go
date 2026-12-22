// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

func TestConsumersOf(t *testing.T) {
	a, b := "sha256:"+strings.Repeat("ab", 32), "sha256:"+strings.Repeat("cd", 32)
	key := func(hash string) revocation.Item { return revocation.Item{Type: revocation.TypeAPIKey, Hash: hash} }
	consumer := func(credentials string) string {
		return `{"kind":"Consumer","metadata":{"name":"c"},"spec":{"credentials":` + credentials + `}}`
	}
	content := func(resources ...string) string {
		return `{"format":"ruralz.canonical.v1","resources":[` + strings.Join(resources, ",") + `]}`
	}
	tests := []struct {
		name    string
		content string
		want    []revocation.Item
		absent  []revocation.Item
		wantErr bool
	}{
		{name: "no resources", content: content(), absent: []revocation.Item{key(a), user("alice")}},
		{
			name: "several Consumers and other kinds",
			content: content(
				`{"kind":"Gateway","metadata":{"name":"g"},"spec":{"credentials":{"basic":[{"username":"gateway"}]}}}`,
				consumer(`{"apiKeys":[{"name":"x","hash":"`+a+`"}],"jwt":[{"issuer":"i","subject":"s"}]}`),
				consumer(`{"basic":[{"username":"alice","passwordHash":"$argon2id$"}]}`),
				`{"kind":"Route","metadata":{"name":"r"},"spec":{}}`,
			),
			want: []revocation.Item{key(a), user("alice")}, absent: []revocation.Item{key(b), user("gateway"), user("bob")},
		},
		{
			name:    "a digest in upper case",
			content: content(consumer(`{"apiKeys":[{"name":"x","hash":"` + strings.ToUpper(a[:7]) + strings.ToUpper(a[7:]) + `"}]}`)),
			want:    []revocation.Item{key(a)},
		},
		{
			name:    "one key of two Consumers",
			content: content(consumer(`{"apiKeys":[{"name":"x","hash":"`+a+`"}]}`), consumer(`{"apiKeys":[{"name":"x","hash":"`+a+`"}]}`)),
			want:    []revocation.Item{key(a)},
		},
		{
			name:    "members around the resources",
			content: `{"a":{"resources":[1]},"resources":[` + consumer(`{"basic":[{"username":"alice"}]}`) + `],"z":[{"kind":"Consumer"}]}`,
			want:    []revocation.Item{user("alice")},
		},
		{name: "a Consumer without credentials", content: content(`{"kind":"Consumer","metadata":{"name":"c"},"spec":{}}`), absent: []revocation.Item{user("")}},
		{name: "no content", content: "", wantErr: true},
		{name: "no object", content: `[]`, wantErr: true},
		{name: "resources that are no list", content: `{"resources":{}}`, wantErr: true},
		{name: "a truncated content", content: `{"resources":[` + consumer(`{}`), wantErr: true},
		{name: "a resource that is none", content: `{"resources":[7]}`, wantErr: true},
		{name: "a member of another type", content: content(consumer(`{"apiKeys":7}`)), wantErr: true},
		{name: "a truncated other member", content: `{"format":"ruralz`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := consumersOf([]byte(tt.content))
			if (err != nil) != tt.wantErr {
				t.Fatalf("consumersOf = %v, want an error: %v", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Errorf("%d credentials, want %d", len(got), len(tt.want))
			}
			for _, i := range tt.want {
				if !got.has(credentialOf(i)) {
					t.Errorf("%s is missing", nameOf(i))
				}
			}
			for _, i := range tt.absent {
				if got.has(credentialOf(i)) {
					t.Errorf("%s is held", nameOf(i))
				}
			}
		})
	}
}

// TestConsumersOfARevision reads the Revision the pipeline makes of the
// golden corpus's Bundle, so a change of the canonical form shows here.
func TestConsumersOfARevision(t *testing.T) {
	content, err := os.ReadFile("../../../test/conformance/config/golden/shop-rest-bundle/level-0/canonical/prod.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := consumersOf(content)
	if err != nil {
		t.Fatal(err)
	}
	want := revocation.Item{Type: revocation.TypeAPIKey, Hash: "sha256:d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6"}
	if !got.has(credentialOf(want)) {
		t.Errorf("%d credentials without that of Consumer partner-acme", len(got))
	}
}

func TestCovering(t *testing.T) {
	c := newControl(t)
	c.work()
	none := c.revision(env, "none", nil, nil)
	stolen := c.revision(env, "stolen", []string{"stolen", "good"}, nil)
	both := c.revision(env, "both", []string{"stolen"}, []string{"alice"})
	unread := c.revision(env, "unread", nil, nil)
	covering := func(d controlstore.Digest) int64 {
		seq := c.Covering(prod, d)
		if seq == 0 {
			return 0
		}
		return rel(seq)
	}
	if got := covering(stolen); got != 0 {
		t.Errorf("Covering in a feed without credentials = %d, want 0", got)
	}
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, kid("k"))
	if got := covering(stolen); got != 0 {
		t.Errorf("Covering in a feed that revokes no credential of a Consumer = %d, want 0", got)
	}
	c.revoke(prod, apiKey("stolen")) // 3
	if got := covering(stolen); got != 3 {
		t.Errorf("Covering of a Revision that is not read = %d, want the last sequence 3", got)
	}
	c.readRevisions()
	c.revoke(prod, apiKey("other"))   // 4
	c.revoke(prod, user("alice"))     // 5
	c.revoke(prod, jwt("b", 2*c.h())) // 6
	c.holdings.mu.Lock()
	delete(c.holdings.sets, unread)
	c.holdings.mu.Unlock()
	for _, tt := range []struct {
		name string
		d    controlstore.Digest
		want int64
	}{
		{"a Revision without a revoked credential", none, 0},
		{"a Revision with a revoked API key", stolen, 3},
		{"a Revision with a revoked API key and user", both, 5},
		{"a Revision that is not read", unread, 6},
		{"an unknown Revision", controlstore.Digest{7}, 6},
	} {
		for range 2 { // the second answer is remembered
			if got := covering(tt.d); got != tt.want {
				t.Errorf("Covering of %s = %d, want %d", tt.name, got, tt.want)
			}
		}
	}
	if got := c.Covering("nowhere", stolen); got != 0 {
		t.Errorf("Covering in an unknown Cluster = %d, want 0", got)
	}
	// The user revoked anew moves the sequence on.
	if err := c.update(t.Context(), prod, func(ctx context.Context, d *draft) error {
		at, _ := d.f.find(base() + 5)
		return d.end(ctx, d.s.self(), at, "collected")
	}); err != nil {
		t.Fatal(err)
	}
	if got := covering(both); got != 3 {
		t.Errorf("Covering once the user's entry is collected = %d, want 3", got)
	}
	c.revoke(prod, user("alice")) // 8
	if got := covering(both); got != 8 {
		t.Errorf("Covering once the user is revoked again = %d, want 8", got)
	}
}

// h is an hour, for items that must outlive one another.
func (*control) h() time.Duration { return time.Hour }

func TestHoldingsFollowTheRecords(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.addCluster("lab", "lab")
	c.work()
	first := c.revision(env, "r1", []string{"stolen"}, nil)
	same := c.revision(env, "r2", []string{"stolen"}, nil)
	lab := c.revision("lab", "r1", []string{"stolen"}, []string{"alice"})
	known := func() []controlstore.Digest {
		c.readRevisions()
		var out []controlstore.Digest
		for _, d := range []controlstore.Digest{first, same, lab} {
			if _, ok := c.holdings.of(d); ok {
				out = append(out, d)
			}
		}
		return out
	}
	if got := known(); len(got) != 0 {
		t.Errorf("%d Revisions are read while no credential is revoked", len(got))
	}
	c.revoke(prod, jwt("a", time.Hour))
	if got := known(); len(got) != 0 {
		t.Errorf("%d Revisions are read for a token's entry", len(got))
	}
	e := c.revoke("prod-us", apiKey("stolen"))
	changed := c.Changed()
	if got := known(); !slices.Equal(got, []controlstore.Digest{first, same}) {
		t.Errorf("%d Revisions are read, want the Environment's two", len(got))
	}
	select {
	case <-changed:
	default:
		t.Error("what was read did not close Changed")
	}
	a, _ := c.holdings.of(first)
	b, _ := c.holdings.of(same)
	if len(a) != 1 || &a[0] != &b[0] {
		t.Error("two Revisions with the same credentials do not share them")
	}
	// Nothing new to read tells nobody.
	changed = c.Changed()
	c.readRevisions()
	select {
	case <-changed:
		t.Error("Changed is closed though nothing was read")
	default:
	}
	c.revoke("lab", user("alice"))
	if got := known(); len(got) != 3 {
		t.Errorf("%d Revisions are read, want those of both Environments", len(got))
	}
	if err := c.update(t.Context(), "prod-us", func(ctx context.Context, d *draft) error {
		at, _ := d.f.find(e.Sequence)
		return d.end(ctx, d.s.self(), at, "collected")
	}); err != nil {
		t.Fatal(err)
	}
	if got := known(); !slices.Equal(got, []controlstore.Digest{lab}) {
		t.Errorf("%d Revisions are held once their Environment revokes no credential", len(got))
	}
	c.deleteCluster("lab")
	if got := known(); len(got) != 0 {
		t.Errorf("%d Revisions are held for a deleted Cluster", len(got))
	}
}

// contentStore is a Control Store whose contents may fail to be read.
type contentStore struct {
	Store
	mu   sync.Mutex
	fail error
}

// Content returns a content, or the failure set.
func (s *contentStore) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return controlstore.Object{}, s.fail
	}
	return s.Store.Content(ctx, d)
}

// set sets the failure.
func (s *contentStore) set(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

func TestUnreadableRevision(t *testing.T) {
	c := newControl(t)
	c.work()
	d := c.revision(env, "r1", []string{"stolen"}, nil)
	c.revoke(prod, apiKey("stolen"))
	c.revoke(prod, jwt("a", time.Hour))
	store := &contentStore{Store: c.store, fail: errors.New("no replica has it")}
	s := c.replica(store)
	if err := s.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.readHoldings(t.Context())
	}
	if n := c.log.count("credentials cannot be read", d.String(), "no replica has it"); n != 1 {
		t.Errorf("the failure was logged %d times, want once", n)
	}
	if got := s.Covering(prod, d); got != base()+2 {
		t.Errorf("Covering = %d, want the last sequence", rel(got))
	}
	store.set(nil)
	s.readHoldings(t.Context())
	if got := s.Covering(prod, d); got != base()+1 {
		t.Errorf("Covering once it is read = %d, want 1", rel(got))
	}
}

// TestRunReadsRevisions lets a replica's own loops learn of an entry and a
// Revision, and try a content again that could not be read.
func TestRunReadsRevisions(t *testing.T) {
	c := newControl(t)
	c.work()
	store := &contentStore{Store: c.store, fail: errors.New("no replica has it")}
	s := c.replica(store)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	c.revoke(prod, apiKey("stolen"))
	eventually(t, "the entry", func() bool { entries, _, _ := s.Since(prod, base()); return len(entries) == 1 })
	d := c.revision(env, "r1", nil, nil)
	if got := s.Covering(prod, d); got != base()+1 {
		t.Errorf("Covering before the Revision is read = %d, want 1", rel(got))
	}
	eventually(t, "the failed read", func() bool { c.clk.Advance(time.Second); return c.log.count("credentials cannot be read") == 1 })
	store.set(nil)
	eventually(t, "the Revision's credentials", func() bool { c.clk.Advance(time.Second); return s.Covering(prod, d) == 0 })
}

// TestNodeIsServedARevisionOnceItRefusesItsKey is the rule Covering serves:
// a Node that holds the sequence Covering names refuses the credential.
func TestNodeIsServedARevisionOnceItRefusesItsKey(t *testing.T) {
	c := newControl(t)
	c.work()
	d := c.revision(env, "r1", []string{"stolen"}, []string{"alice"})
	n := c.newNode(prod)
	n.pull()
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, apiKey("stolen"))
	c.revoke(prod, user("alice"))
	c.revoke(prod, jwt("b", time.Hour))
	c.readRevisions()
	if n.Sequence() >= c.Covering(prod, d) {
		t.Error("a Node without the entries covers the Revision")
	}
	n.pull()
	if n.Sequence() < c.Covering(prod, d) || !n.refuses(apiKey("stolen")) || !n.refuses(user("alice")) {
		t.Errorf("a Node at sequence %d, covering %d", rel(n.Sequence()), rel(c.Covering(prod, d)))
	}
	if got := c.rolloutCovering(d); got != c.Covering(prod, d) {
		t.Errorf("through the interface Covering = %d", got)
	}
}

// rolloutCovering asks as the Rollout Controller does.
func (c *control) rolloutCovering(d controlstore.Digest) uint64 {
	var r fleet.Revocations = c.Service
	return r.Covering(prod, d)
}
