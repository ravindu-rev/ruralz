// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// The address and the Clusters of the relays of these tests.
const relayAddress = "control.eu.example.com:8091"

func relayClusters() []string { return []string{"prod-eu", "staging-eu"} }

// withRelays is a rig whose leader takes relays in.
func withRelays(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.joiner = New(r.store, r.lead, r.ca, r.clk, WithRelays(r.toLeader))
	return r
}

// toLeader is how a follower of the rig asks its leader.
func (r *rig) toLeader(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	if kind != StatusRelayJoin {
		return nil, fmt.Errorf("the leader was asked %q", kind)
	}
	return r.joiner.PassedOn(ctx, controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "01JFOLLOWER"}, payload)
}

// mintRelay mints the token of a relay for clusters.
func (r *rig) mintRelay(peer string, clusters ...string) Token {
	r.t.Helper()
	tok, err := r.joiner.Mint(r.t.Context(), MintOptions{Peer: peer, Role: controlstore.RoleRelay, Clusters: clusters})
	if err != nil {
		r.t.Fatal(err)
	}
	return tok
}

// previews is the client of a build that serves relays.
func (r *rig) previews() Client {
	serving := milestone.Preview()
	return Client{Clock: r.clk, Serving: &serving}
}

// relays returns the relays on record.
func (r *rig) relays() []controlstore.Relay {
	r.t.Helper()
	var out []controlstore.Relay
	if err := r.store.View(func(v controlstore.View) { out = v.Relays() }); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// records fills the deployment up to n relays.
func (r *rig) records(n int) {
	r.t.Helper()
	for i := range n {
		put, err := controlstore.Relay{ServerID: controlstore.ServerID(fmt.Sprintf("01JRELAY%02d", i)), Address: relayAddress, Clusters: relayClusters()}.Record()
		if err != nil {
			r.t.Fatal(err)
		}
		if _, err := r.store.Propose(r.t.Context(), controlstore.Proposal{Ops: []controlstore.Op{put}}); err != nil {
			r.t.Fatal(err)
		}
	}
}

// TestRelayToken: the token of a relay names its role and its Clusters, sorted,
// and so does its record, by which the leader goes. That of a replica names
// neither, so that every release reads it.
func TestRelayToken(t *testing.T) {
	r := withRelays(t)
	tok := r.mintRelay("10.0.0.1:8092", "staging-eu", "prod-eu")
	got, err := ParseToken(tok.String())
	if err != nil {
		t.Fatal(err)
	}
	if got.Joins() != controlstore.RoleRelay || !slices.Equal(got.Clusters, relayClusters()) {
		t.Errorf("the token is for role %s and Clusters %v, want a relay and %v", got.Joins(), got.Clusters, relayClusters())
	}
	var rec tokenRecord
	_ = r.store.View(func(v controlstore.View) {
		if raw, ok := v.Record(bucketTokens, tok.ID); !ok || json.Unmarshal(raw.Value, &rec) != nil {
			t.Error("the token has no record")
		}
	})
	if rec.Role != controlstore.RoleRelay || !slices.Equal(rec.Clusters, relayClusters()) || rec.Hash != hash(tok.Secret) {
		t.Errorf("the token's record is %+v", rec)
	}
	replica := r.mint("10.0.0.1:8092")
	b, err := json.Marshal(replica) //nolint:gosec // G117: the test reads the form of a token.
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(b, &members); err != nil {
		t.Fatal(err)
	}
	if len(members) != 5 || replica.Joins() != controlstore.RoleReplica {
		t.Errorf("the token of a replica is %s, for role %s; want the five members that every release reads", b, replica.Joins())
	}
}

// TestRelayTokenThatLies: a token is not read that names another role, a replica
// with Clusters, or a relay without Clusters, with too many, with one twice, or
// with one that no Cluster can be named.
func TestRelayTokenThatLies(t *testing.T) {
	r := withRelays(t)
	many := make([]string, controlstore.MaxRelayClusters+1)
	for i := range many {
		many[i] = fmt.Sprintf("cluster-%d", i)
	}
	for name, change := range map[string]func(*Token){
		"another role":            func(t *Token) { t.Role = "witness" },
		"the role replica":        func(t *Token) { t.Role = controlstore.RoleReplica },
		"a replica with Clusters": func(t *Token) { t.Role = "" },
		"no Cluster":              func(t *Token) { t.Clusters = nil },
		"101 Clusters":            func(t *Token) { t.Clusters = many },
		"a Cluster twice":         func(t *Token) { t.Clusters = []string{"prod-eu", "prod-eu"} },
		"no Cluster name":         func(t *Token) { t.Clusters = []string{"Prod/EU"} },
	} {
		tok := r.mintRelay("10.0.0.1:8092", relayClusters()...)
		change(&tok)
		if _, err := ParseToken(tok.String()); err == nil {
			t.Errorf("%s: ParseToken passed", name)
		}
	}
	all := r.mintRelay("10.0.0.1:8092", many[:controlstore.MaxRelayClusters]...)
	if _, err := ParseToken(all.String()); err != nil {
		t.Errorf("a token with %d Clusters: %v", controlstore.MaxRelayClusters, err)
	}
}

// TestMintRelayRefuses a token that no relay could redeem: with faulty Clusters,
// in a build that serves no relay, at a Control Store version before the first
// release that has them, and in a deployment with as many relays as it may have.
// Nothing is stored then.
func TestMintRelayRefuses(t *testing.T) {
	r := withRelays(t)
	full := withRelays(t)
	full.records(controlstore.MaxRelays)
	before := withRelays(t)
	before.store = controlstoretest.NewAt(before.clk, controlstore.Version{Major: 0, Minor: 6})
	before.joiner = New(before.store, before.lead, before.ca, before.clk, WithRelays(before.toLeader))
	unserved := newRig(t)
	relay := func(clusters ...string) MintOptions {
		return MintOptions{Peer: "10.0.0.1:8092", Role: controlstore.RoleRelay, Clusters: clusters}
	}
	undefined := errors.New("no Cluster prod-us")
	defined := relay("prod-eu", "prod-us")
	defined.Defined = func(_ controlstore.View, cluster string) error {
		if cluster == "prod-us" {
			return undefined
		}
		return nil
	}
	if _, err := r.joiner.Mint(t.Context(), defined); !errors.Is(err, undefined) {
		t.Errorf("Mint for a Cluster that is not defined = %v, want %v", err, undefined)
	}
	for _, tc := range []struct {
		name string
		rig  *rig
		opts MintOptions
		want string
	}{
		{"no Cluster", r, relay(), "1 to 100 Clusters, not 0"},
		{"a Cluster twice", r, relay("prod-eu", "prod-eu"), "named twice"},
		{"no Cluster name", r, relay("prod_eu"), `"prod_eu" is not a Cluster name`},
		{"a replica with Clusters", r, MintOptions{Peer: "10.0.0.1:8092", Clusters: relayClusters()}, "clusters go with role relay alone"},
		{"another role", r, MintOptions{Peer: "10.0.0.1:8092", Role: "witness"}, `role "witness" is not replica or relay`},
		{"a build without relays", unserved, relay("prod-eu"), "role relay is Planned (M4: Multi-region)"},
		{"an upgrade that is not finalized", before, relay("prod-eu"), "needs Control Store version 0.7, and this deployment has 0.6"},
	} {
		proposals := tc.rig.store.Proposals
		if _, err := tc.rig.joiner.Mint(t.Context(), tc.opts); codeOf(err) != codeInvalid || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Mint = %v, want %s naming %q", tc.name, err, codeInvalid, tc.want)
		}
		if tc.rig.store.Proposals != proposals {
			t.Errorf("%s: the refused token was stored", tc.name)
		}
	}
	if _, err := full.joiner.Mint(t.Context(), relay("prod-eu")); !errors.Is(err, ErrFull) {
		t.Errorf("Mint for relay %d = %v, want ErrFull", controlstore.MaxRelays+1, err)
	}
	if _, err := full.joiner.Mint(t.Context(), MintOptions{Peer: "10.0.0.1:8092"}); err != nil {
		t.Errorf("Mint for a replica beside %d relays = %v", controlstore.MaxRelays, err)
	}
}

// TestJoinRelay redeems the token of a relay once: the leader puts the relay on
// record with its address and its Clusters, consumes the token and audits, in one
// entry. The relay is neither a member nor pending, and its certificate has the
// one name of its role, for a client alone.
func TestJoinRelay(t *testing.T) {
	r := withRelays(t)
	addr := r.serve(r.joiner, false)
	tok := r.mintRelay(addr, relayClusters()...)
	before := r.store.Proposals
	res, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress)
	if err != nil {
		t.Fatal(err)
	}
	if r.store.Proposals != before+1 {
		t.Errorf("the join took %d entries, want one", r.store.Proposals-before)
	}
	if res.Role != controlstore.RoleRelay || !slices.Equal(res.Clusters, relayClusters()) || res.Peer != addr {
		t.Errorf("Join = role %s, Clusters %v at %s; want a relay, %v, at %s", res.Role, res.Clusters, res.Peer, relayClusters(), addr)
	}
	leaf, err := x509.ParseCertificate(res.CertificateChain[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != "urn:ruralz:relay:"+res.ServerID || len(leaf.DNSNames)+len(leaf.IPAddresses) != 0 ||
		!slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
		t.Errorf("the peer certificate names %v %v %v for %v", leaf.URIs, leaf.DNSNames, leaf.IPAddresses, leaf.ExtKeyUsage)
	}
	want := controlstore.Relay{ServerID: controlstore.ServerID(res.ServerID), Address: relayAddress, Clusters: relayClusters(), JoinedAt: r.clk.Now().UTC()}
	got := r.relays()
	if len(got) != 1 || got[0].ServerID != want.ServerID || got[0].Address != want.Address || !slices.Equal(got[0].Clusters, want.Clusters) || !got[0].JoinedAt.Equal(want.JoinedAt) {
		t.Errorf("relays on record = %+v, want %+v", got, want)
	}
	_ = r.store.View(func(v controlstore.View) {
		if len(v.Pending()) != 0 || len(v.Members()) != 0 {
			t.Errorf("the relay is a member: %v %v", v.Members(), v.Pending())
		}
		if _, ok := v.Record(bucketTokens, tok.ID); ok {
			t.Error("the token was not consumed")
		}
		es := v.AuditEntries()
		last := string(es[len(es)-1].Data)
		for _, s := range []string{
			`"action":"control.replica.joined"`, `"kind":"join-token"`, `"source":"127.0.0.1:`,
			`"target":"relay ` + res.ServerID + ` at ` + relayAddress + ` for Clusters prod-eu, staging-eu"`,
		} {
			if !strings.Contains(last, s) {
				t.Errorf("audit entry = %s, want it to hold %s", last, s)
			}
		}
	})
	if _, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress); codeOf(err) != CodeRefused {
		t.Errorf("a second redemption = %v, want %s", err, CodeRefused)
	}
	// Relays behind one load balancer advertise the same address.
	if _, err := r.previews().Join(t.Context(), r.mintRelay(addr, "prod-eu").String(), "", csr(t), relayAddress); err != nil {
		t.Errorf("a second relay at the same address = %v", err)
	}
	if n := len(r.relays()); n != 2 {
		t.Errorf("%d relays on record, want 2", n)
	}
}

// TestJoinRelayThroughAFollower: a relay may reach the deployment at one address
// alone, where any replica answers. One that does not lead has the leader redeem
// the token, and its answer names no address of a replica, whatever becomes of
// it.
func TestJoinRelayThroughAFollower(t *testing.T) {
	r := withRelays(t)
	lost := errors.New("the leader was silent for 10s")
	reachable := true
	ask := func(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
		if !reachable {
			return nil, lost
		}
		return r.toLeader(ctx, kind, payload)
	}
	follower := New(r.store, &lead{leader: "cp-1.peers.home.internal:8092"}, r.ca, r.clk, WithRelays(ask))
	addr := r.serve(follower, false)
	tok := r.mintRelay(addr, relayClusters()...)

	reachable = false
	a := follower.answer(t.Context(), request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, "192.0.2.1:5000")
	if a.Code != CodeNoLeader || a.Leader != "" || !strings.Contains(a.Detail, lost.Error()) {
		t.Errorf("the answer without a leader = %+v, want %s saying why and no address", a, CodeNoLeader)
	}
	if _, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress); codeOf(err) != CodeNoLeader {
		t.Errorf("Join without a leader = %v, want %s", err, CodeNoLeader)
	}
	if n := len(r.relays()); n != 0 {
		t.Fatalf("%d relays on record without a leader", n)
	}

	reachable = true
	res, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress)
	if err != nil {
		t.Fatalf("Join through a follower = %v", err)
	}
	if res.Peer != addr {
		t.Errorf("the peer that the relay keeps is %s, want the address that it dialed, %s", res.Peer, addr)
	}
	if got := r.relays(); len(got) != 1 || string(got[0].ServerID) != res.ServerID {
		t.Errorf("relays on record = %+v, want %s", got, res.ServerID)
	}
	_ = r.store.View(func(v controlstore.View) {
		es := v.AuditEntries()
		if last := string(es[len(es)-1].Data); !strings.Contains(last, `"source":"127.0.0.1:`) {
			t.Errorf("audit entry = %s, want the address that the follower saw", last)
		}
	})
	// The leader's refusal arrives as it is.
	if _, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress); codeOf(err) != CodeRefused || !strings.Contains(err.Error(), tokenRefused) {
		t.Errorf("a used token through a follower = %v, want %s", err, CodeRefused)
	}
}

// TestPassedOn: the leader takes the join of a relay alone, and from a replica
// alone.
func TestPassedOn(t *testing.T) {
	r := withRelays(t)
	payload := func(tok Token) json.RawMessage {
		b, err := json.Marshal(passedOn{Request: request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, Source: "192.0.2.1:5000"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	replica := controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "01JFOLLOWER"}
	relay := controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "01JRELAY"}
	if _, err := r.joiner.PassedOn(t.Context(), relay, payload(r.mintRelay("10.0.0.1:8092", "prod-eu"))); codeOf(err) != CodeRefused {
		t.Errorf("a join that a relay passed on = %v, want %s", err, CodeRefused)
	}
	if _, err := r.joiner.PassedOn(t.Context(), replica, json.RawMessage(`{"request":7}`)); codeOf(err) != CodeRefused {
		t.Errorf("a malformed join = %v, want %s", err, CodeRefused)
	}
	out, err := r.joiner.PassedOn(t.Context(), replica, payload(r.mint("10.0.0.1:8092")))
	if err != nil || !strings.Contains(string(out), tokenRefused) {
		t.Errorf("the token of a replica that was passed on = %s, %v; want %q", out, err, tokenRefused)
	}
	_ = r.store.View(func(v controlstore.View) {
		if len(v.Pending()) != 0 || len(v.Relays()) != 0 {
			t.Errorf("a refused join took %v %v in", v.Pending(), v.Relays())
		}
	})
}

// TestRelayGoesByTheRecord: what a token says of its role and its Clusters counts
// for nothing beside its record: a token of a replica that says relay redeems for
// neither, and a relay gets the Clusters that the record names.
func TestRelayGoesByTheRecord(t *testing.T) {
	r := withRelays(t)
	join := func(tok Token) answer {
		return r.joiner.answer(t.Context(), request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, "192.0.2.1:5000")
	}
	asRelay := r.mint("10.0.0.1:8092")
	asRelay.Role, asRelay.Clusters = controlstore.RoleRelay, relayClusters()
	asReplica := r.mintRelay("10.0.0.1:8092", "prod-eu")
	asReplica.Role, asReplica.Clusters = "", nil
	for name, tok := range map[string]Token{"a replica's as a relay's": asRelay, "a relay's as a replica's": asReplica} {
		if a := join(tok); a.Code != CodeRefused || a.Detail != tokenRefused {
			t.Errorf("%s = %+v, want %q", name, a, tokenRefused)
		}
	}
	more := r.mintRelay("10.0.0.1:8092", "prod-eu")
	more.Clusters = []string{"prod-eu", "prod-us"}
	if a := join(more); a.Code != "" {
		t.Fatalf("the join = %+v", a)
	}
	if got := r.relays(); len(got) != 1 || !slices.Equal(got[0].Clusters, []string{"prod-eu"}) {
		t.Errorf("relays on record = %+v, want one for prod-eu alone", got)
	}
}

// slowIssuer holds every relay that asks it for a certificate until release is
// closed.
type slowIssuer struct {
	*pki.Authority
	mu      sync.Mutex
	asked   int
	release chan struct{}
}

func (s *slowIssuer) IssueRelay(csrDER []byte, serverID string) ([]byte, error) {
	s.mu.Lock()
	s.asked++
	s.mu.Unlock()
	<-s.release
	return s.Authority.IssueRelay(csrDER, serverID)
}

// TestMostRelays: a deployment has 64 relays at most, also when two join at once
// for the last place. The token of the one that is refused redeems once another
// relay is removed.
func TestMostRelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := withRelays(t)
		issuer := &slowIssuer{Authority: r.ca, release: make(chan struct{})}
		r.joiner = New(r.store, r.lead, issuer, r.clk, WithRelays(r.toLeader))
		r.records(controlstore.MaxRelays - 1)
		tokens := []Token{r.mintRelay("10.0.0.1:8092", "prod-eu"), r.mintRelay("10.0.0.1:8092", "prod-eu")}
		answers := make([]answer, len(tokens))
		var wg sync.WaitGroup
		for i, tok := range tokens {
			wg.Go(func() {
				answers[i] = r.joiner.answer(t.Context(), request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, "")
			})
		}
		synctest.Wait()
		issuer.mu.Lock()
		if issuer.asked != 1 {
			t.Errorf("%d relays get a certificate for the last place at once, want 1", issuer.asked)
		}
		issuer.mu.Unlock()
		close(issuer.release)
		wg.Wait()
		out := slices.IndexFunc(answers, func(a answer) bool { return a.Code != "" })
		if out < 0 || answers[1-out].Code != "" || answers[out].Code != CodeRefused || answers[out].Detail != ErrFull.Error() {
			t.Fatalf("the answers for the last place are %+v, want one certificate and one refusal", answers)
		}
		if n := len(r.relays()); n != controlstore.MaxRelays {
			t.Errorf("%d relays on record, want %d", n, controlstore.MaxRelays)
		}
		gone := controlstore.Delete{Bucket: controlstore.BucketRelays, Key: "01JRELAY00"}
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{gone}}); err != nil {
			t.Fatal(err)
		}
		if a := r.joiner.answer(t.Context(), request{Token: tokens[out].String(), CSR: csr(t), Advertise: relayAddress}, ""); a.Code != "" {
			t.Errorf("the refused token after a removal = %+v", a)
		}
	})
}

// TestWithoutReplicas: where a database keeps the Control Store, only a relay
// joins. No token is minted for a replica, and a replica that brings one reads,
// from every replica alike, how it gets there.
func TestWithoutReplicas(t *testing.T) {
	r := newRig(t)
	foreign := r.mint("10.0.0.1:8092")
	r.joiner = New(r.store, r.lead, r.ca, r.clk, WithoutReplicas(), WithRelays(r.toLeader))
	if _, err := r.joiner.Mint(t.Context(), MintOptions{Peer: "10.0.0.1:8092"}); !errors.Is(err, ErrPostgres) {
		t.Errorf("Mint for a replica = %v, want ErrPostgres", err)
	}
	for _, leads := range []bool{true, false} {
		r.lead.leads = leads
		a := r.joiner.answer(t.Context(), request{Token: foreign.String(), CSR: csr(t), Advertise: "10.0.0.9:8092"}, "")
		if a.Code != CodeRefused || !strings.Contains(a.Detail, "PostgreSQL") || a.Leader != "" {
			t.Errorf("a replica's join at a replica that leads %v = %+v, want %s naming PostgreSQL", leads, a, CodeRefused)
		}
	}
	r.lead.leads = true
	if a := r.joiner.answer(t.Context(), request{Token: r.mintRelay("10.0.0.1:8092", "prod-eu").String(), CSR: csr(t), Advertise: relayAddress}, ""); a.Code != "" {
		t.Errorf("the join of a relay = %+v", a)
	}
}

// TestRelayWhereNoneIsServed: a replica of a build without relays refuses their
// tokens, and so does the client of one, which names the release plan and dials
// nobody.
func TestRelayWhereNoneIsServed(t *testing.T) {
	r := withRelays(t)
	tok := r.mintRelay("10.0.0.1:8092", "prod-eu")
	without := New(r.store, r.lead, r.ca, r.clk)
	if a := without.answer(t.Context(), request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, ""); a.Code != CodeRefused || a.Detail != tokenRefused {
		t.Errorf("the join at a replica without relays = %+v, want %q", a, tokenRefused)
	}
	dialed := false
	released := milestone.Serving{Release: 3}
	c := Client{Clock: r.clk, Serving: &released, Dial: func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("dialed")
	}}
	dir := replicadir.Dir{Root: t.TempDir()}
	if _, err := c.JoinDir(t.Context(), dir, tok.String(), "", relayAddress); err == nil || !strings.Contains(err.Error(), "Planned (M4: Multi-region)") {
		t.Errorf("JoinDir in a build without relays = %v, want the tag", err)
	}
	if dialed || len(r.relays()) != 0 {
		t.Error("the client dialed for a relay that its build does not serve")
	}
	if _, err := c.JoinDir(t.Context(), dir, r.mint("10.0.0.1:8092").String(), "", "10.0.0.9:8092"); err == nil || !dialed {
		t.Errorf("JoinDir of a replica in the same build = %v, want the dial", err)
	}
}

// TestJoinDirOfARelay: the data directory of a relay says so, and names the
// address that answered. Neither role joins into the directory of the other.
func TestJoinDirOfARelay(t *testing.T) {
	r := withRelays(t)
	addr := r.serve(r.joiner, false)
	relay, replica := replicadir.Dir{Root: t.TempDir()}, replicadir.Dir{Root: t.TempDir()}
	res, err := r.previews().JoinDir(t.Context(), relay, r.mintRelay(addr, relayClusters()...).String(), "", relayAddress)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.previews().JoinDir(t.Context(), replica, r.mint(addr).String(), "", "10.0.0.9:8092"); err != nil {
		t.Fatal(err)
	}
	if role, err := relay.Role(); err != nil || role != controlstore.RoleRelay {
		t.Errorf("the role of the relay's directory = %q, %v", role, err)
	}
	if role, err := replica.Role(); err != nil || role != controlstore.RoleReplica {
		t.Errorf("the role of the replica's directory = %q, %v", role, err)
	}
	id, _, _ := relay.ServerID()
	peer, _, _ := relay.JoinPeer()
	advertise, _, _ := relay.Advertise()
	if id != res.ServerID || peer != addr || advertise != relayAddress {
		t.Errorf("the relay's directory holds %q, %q and %q", id, peer, advertise)
	}
	for _, tc := range []struct {
		name string
		dir  replicadir.Dir
		tok  Token
		want string
	}{
		{"a replica into that of a relay", relay, r.mint(addr), "already holds a server ID, that of a relay"},
		{"a relay into that of a replica", replica, r.mintRelay(addr, "prod-eu"), "already holds a server ID, that of a replica"},
	} {
		if _, err := r.previews().JoinDir(t.Context(), tc.dir, tc.tok.String(), "", relayAddress); err == nil || codeOf(err) != "" || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: JoinDir = %v, want a local refusal naming %q", tc.name, err, tc.want)
		}
	}
}

// relaysAsReplicas issues relays the certificate of a replica.
type relaysAsReplicas struct{ *pki.Authority }

func (i relaysAsReplicas) IssueRelay(csrDER []byte, serverID string) ([]byte, error) {
	return i.IssuePeer(csrDER, serverID, relayAddress)
}

// TestAnswerForAnotherRole: a client takes no certificate that is not for the
// role of its token, and keeps nothing of such a join.
func TestAnswerForAnotherRole(t *testing.T) {
	r := withRelays(t)
	r.joiner = New(r.store, r.lead, relaysAsReplicas{r.ca}, r.clk, WithRelays(r.toLeader))
	addr := r.serve(r.joiner, false)
	dir := replicadir.Dir{Root: t.TempDir()}
	if _, err := r.previews().JoinDir(t.Context(), dir, r.mintRelay(addr, "prod-eu").String(), "", relayAddress); err == nil || !strings.Contains(err.Error(), "is not that of the relay") {
		t.Errorf("JoinDir with a replica's certificate = %v, want a refusal", err)
	}
	if _, ok, _ := dir.ServerID(); ok {
		t.Error("the directory took the server ID")
	}
	if _, err := dir.Chain(replicadir.Peer); !errors.Is(err, replicadir.ErrNoCertificate) {
		t.Errorf("the directory took the certificate: %v", err)
	}
}

// TestLargestJoin: a relay with 100 Clusters of the longest name joins within the
// bound of a message, directly and through a follower.
func TestLargestJoin(t *testing.T) {
	r := withRelays(t)
	clusters := make([]string, controlstore.MaxRelayClusters)
	for i := range clusters {
		clusters[i] = fmt.Sprintf("%0*d", 63, i)
	}
	follower := New(r.store, &lead{}, r.ca, r.clk, WithRelays(r.toLeader))
	for name, j := range map[string]*Joiner{"the leader": r.joiner, "a follower": follower} {
		addr := r.serve(j, false)
		tok := r.mintRelay(addr, clusters...)
		if b, err := json.Marshal(request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}); err != nil || len(b) > MaxMessage {
			t.Errorf("the request has %d bytes: %v", len(b), err)
		}
		if _, err := r.previews().Join(t.Context(), tok.String(), "", csr(t), relayAddress); err != nil {
			t.Errorf("Join with %d Clusters at %s = %v", len(clusters), name, err)
		}
	}
}

// TestJoinNamesTheHost: the client tells the server which host it dialed, by
// which a load balancer may choose where the connection goes, and trusts the
// certificate for its CA alone.
func TestJoinNamesTheHost(t *testing.T) {
	r := withRelays(t)
	addr := r.serve(r.joiner, false)
	var asked string
	r.mu.Lock()
	r.hello = func(h *tls.ClientHelloInfo) { asked = h.ServerName }
	r.mu.Unlock()
	c := r.previews()
	c.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	const name = "control.home.example.com"
	if _, err := c.Join(t.Context(), r.mintRelay(name+":8092", "prod-eu").String(), "", csr(t), relayAddress); err != nil {
		t.Fatalf("Join at a name that no certificate holds = %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if asked != name {
		t.Errorf("the client asked for %q, want %q", asked, name)
	}
}

// TestRelayWaitsForItsTurn: a relay whose request ends while another one is taken
// in gets an answer that a retry may better, and keeps its token.
func TestRelayWaitsForItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := withRelays(t)
		r.joiner.slot <- struct{}{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		tok := r.mintRelay("10.0.0.1:8092", "prod-eu")
		if a := r.joiner.answer(ctx, request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, ""); a.Code != CodeNoLeader {
			t.Errorf("the answer = %+v, want %s", a, CodeNoLeader)
		}
		<-r.joiner.slot
		if a := r.joiner.answer(t.Context(), request{Token: tok.String(), CSR: csr(t), Advertise: relayAddress}, ""); a.Code != "" || !bytes.Equal(a.CertificateChain[1], a.PeerCA) {
			t.Errorf("the same token after that = %+v", a)
		}
	})
}
