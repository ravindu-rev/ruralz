// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// votersStore is the Control Store of a leader, of whose voters a write needs
// quorum.
type votersStore struct {
	leaderStore
	quorum func(voters int) int
}

func (votersStore) Leader() (controlstore.ServerID, string) { return "r1", "r1:8092" }
func (votersStore) LiveReports() []controlstore.LiveReport  { return nil }
func (s votersStore) WriteQuorum(voters int) int            { return s.quorum(voters) }

// driverRig is a Server whose Control Store a driver of the test's choice
// keeps, and the bootstrap credential.
type driverRig struct {
	*Server
	cred string
}

// newDriverRig returns the Server of o, which gets the rest of its options.
func newDriverRig(t *testing.T, mem *controlstoretest.Store, clk *clocktest.Fake, o Options) *driverRig {
	t.Helper()
	kek, err := keys.NewKEK(bytes.Repeat([]byte{7}, keys.KEKSize))
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := keys.New(keys.Options{Store: mem, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	meter, err := aggregate.New(aggregate.Options{Clock: clk, Families: catalog.ControlFamilies()})
	if err != nil {
		t.Fatal(err)
	}
	o.Access, o.Meter, o.Clock = access.New(access.Options{Store: mem, Sealer: sealer, Clock: clk, Iterations: 1000}), meter, clk
	r := &driverRig{}
	if r.cred, err = access.NewBootstrapCredential(bytes.NewReader(bytes.Repeat([]byte{9}, 64))); err != nil {
		t.Fatal(err)
	}
	if err := o.Access.CreateBootstrap(t.Context(), r.cred, access.Who{Actor: audit.Actor{Kind: audit.ActorReplica, Name: "r1"}}); err != nil {
		t.Fatal(err)
	}
	if r.Server, err = New(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

// ask sends a request with a bearer credential and returns the answer's status
// and body.
func (r *driverRig) ask(t *testing.T, method, path, bearer string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// problemOf decodes a problem document.
func problemOf(t *testing.T, body string) problemDoc {
	t.Helper()
	var doc problemDoc
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("no problem document: %v: %s", err, body)
	}
	return doc
}

// TestJoinTokenWithoutJoin: a deployment that no replica joins mints no join
// token, and the refusal says how a replica comes to it.
func TestJoinTokenWithoutJoin(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
	mem := controlstoretest.New(clk)
	r := newDriverRig(t, mem, clk, Options{
		Store: leaderStore{mem: mem}, Joiner: join.New(mem, nil, nil, clk, join.WithoutReplicas()), Advertise: "r1.example.com:8092",
	})
	status, body := r.ask(t, http.MethodPost, "/api/v1/replicas", r.cred)
	doc := problemOf(t, body)
	if status != http.StatusForbidden || doc.Code != join.CodeRefused || doc.StepUp {
		t.Errorf("a join token = %d %s, want 403 %s without a step-up", status, body, join.CodeRefused)
	}
	for _, want := range []string{"PostgreSQL", "ruralz control serve", "key-encryption key"} {
		if !strings.Contains(doc.Detail, want) {
			t.Errorf("the refusal %q does not name %q", doc.Detail, want)
		}
	}
	// It is no answer for somebody that may not ask.
	if status, body := r.ask(t, http.MethodPost, "/api/v1/replicas", ""); status != http.StatusUnauthorized {
		t.Errorf("a join token without a credential = %d %s, want 401", status, body)
	}
}

// TestHealthCountsWhatAWriteNeeds: the health of the replicas names how many
// voters a write needs by the Control Store that they have: a majority of them
// over Raft, the leader alone where a database holds it.
func TestHealthCountsWhatAWriteNeeds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		quorum func(int) int
		want   int
	}{
		{"a majority", func(n int) int { return n/2 + 1 }, 2},
		{"the leader", func(int) int { return 1 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
			mem := controlstoretest.New(clk)
			mem.SetMembers([]controlstore.Member{{ServerID: "r1", Address: "r1:8092", Voter: true}, {ServerID: "r2", Address: "r2:8092", Voter: true}, {ServerID: "r3", Address: "r3:8092", Voter: true}})
			r := newDriverRig(t, mem, clk, Options{Store: votersStore{leaderStore: leaderStore{mem: mem}, quorum: tc.quorum}})
			rec := httptest.NewRecorder()
			if err := r.replicaHealth(rec, &request{r: httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/replicas/health", http.NoBody)}); err != nil {
				t.Fatal(err)
			}
			var got healthView
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Voters != 3 || got.Majority != tc.want {
				t.Errorf("health = %d voters, of which a write needs %d, want 3 and %d", got.Voters, got.Majority, tc.want)
			}
		})
	}
}

// TestNotLoaded: before the replica loaded its Control Store every operation
// answers RZ-CP-004, whoever asks, those that need no credential and those
// that the leader would serve included, and asks neither the Control Store nor
// another replica; what is no operation stays unknown.
func TestNotLoaded(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
	mem := controlstoretest.New(clk)
	var loaded atomic.Bool
	r := newDriverRig(t, mem, clk, Options{Store: unloadedStore{Store: leaderStore{mem: mem}, t: t, loaded: &loaded}, Loaded: loaded.Load})
	for _, op := range Operations() {
		path := strings.NewReplacer("{", "", "}", "", "...", "").Replace(op.Path)
		status, body := r.ask(t, op.Method, path, r.cred)
		if doc := problemOf(t, body); status != http.StatusServiceUnavailable || doc.Code != controlstore.CodeNoLeader || !strings.Contains(doc.Detail, "not loaded") {
			t.Errorf("%s before the Control Store loaded = %d %s, want 503 %s", op.Name, status, body, controlstore.CodeNoLeader)
		}
	}
	if status, body := r.ask(t, http.MethodGet, "/api/v1/nowhere", r.cred); status != http.StatusNotFound {
		t.Errorf("no operation = %d %s, want 404", status, body)
	}
	loaded.Store(true)
	if status, body := r.ask(t, http.MethodGet, "/api/v1/replicas", ""); status != http.StatusUnauthorized {
		t.Errorf("an operation once the Control Store loaded = %d %s, want the 401 of a request without a credential", status, body)
	}
}

// unloadedStore fails the test when it is asked before it loaded.
type unloadedStore struct {
	Store
	t      *testing.T
	loaded *atomic.Bool
}

func (s unloadedStore) asked(what string) {
	if !s.loaded.Load() {
		s.t.Errorf("%s was asked before the Control Store loaded", what)
	}
}

func (s unloadedStore) LeaderInfo() int64 {
	s.asked("who leads")
	return s.Store.LeaderInfo()
}

func (s unloadedStore) View(fn func(controlstore.View)) error {
	s.asked("the committed state")
	return s.Store.View(fn)
}

func (s unloadedStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	s.asked("a write")
	return s.Store.Propose(ctx, p)
}
