// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// leaderAddress is the 8092 address of the leader the tests' tokens name.
const leaderAddress = "control-0.peers.edge.svc:8092"

// leader is a deployment that redeems join tokens on 8092: the replica's
// own join service on an in-memory Control Store.
type leader struct {
	t      *testing.T
	store  *controlstoretest.Store
	joiner *join.Joiner
	addr   string
	leads  atomic.Bool
}

func (l *leader) Leads() bool           { return l.leads.Load() }
func (l *leader) LeaderAddress() string { return "" }

// newLeader starts a leader on loopback.
func newLeader(t *testing.T, clk *clocktest.Fake) *leader {
	t.Helper()
	l := &leader{t: t, store: controlstoretest.New(clk)}
	l.leads.Store(true)
	kek, err := keys.NewKEK(make([]byte, keys.KEKSize))
	if err != nil {
		t.Fatal(err)
	}
	custodian, err := keys.New(keys.Options{Store: l.store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	ca := pki.New(l.store, custodian, clk, "01JLEADER")
	if err := ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	l.joiner = join.New(l.store, l, ca, clk)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssuePeer(csr, "01JSERVER", leaderAddress)
	if err != nil {
		t.Fatal(err)
	}
	peerCA, err := ca.CA(pki.KindPeer)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{join.ALPN},
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf, peerCA.Raw}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	l.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				l.joiner.Serve(ctx, c, c.RemoteAddr().String())
			})
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
	})
	return l
}

// mint returns a new join token.
func (l *leader) mint() string {
	l.t.Helper()
	tok, err := l.joiner.Mint(l.t.Context(), join.MintOptions{Peer: leaderAddress})
	if err != nil {
		l.t.Fatal(err)
	}
	return tok.String()
}

// pending returns the addresses of the pending members.
func (l *leader) pending() []string {
	var out []string
	_ = l.store.View(func(v controlstore.View) {
		for _, p := range v.Pending() {
			out = append(out, p.Address)
		}
	})
	return out
}

// newJoiningPod returns the pod control-1 whose volume ended with join,
// and the leader its dials of leaderAddress reach.
func newJoiningPod(t *testing.T) (*pod, *leader) {
	t.Helper()
	p := newPod(t, "control-1")
	l := newLeader(t, p.clk)
	p.write(filepath.Join(p.state, outcomeFile), outcomeJoin+"\n")
	p.dial = p.reach(l)
	return p, l
}

// reach returns a dialer that reaches l at leaderAddress alone.
func (p *pod) reach(l *leader) func(string) (net.Conn, error) {
	return func(address string) (net.Conn, error) {
		if address != leaderAddress {
			return nil, refusedDial()
		}
		return (&net.Dialer{}).DialContext(p.t.Context(), "tcp", l.addr)
	}
}

// give mounts a token for the pod, as the kubelet does with the join
// Secret's value.
func (p *pod) give(rec joinRecord) {
	p.t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		p.t.Fatal(err)
	}
	p.write(filepath.Join(p.tokens, p.env[envPodName]), string(b))
}

// joined checks that the data directory holds a replica that joined.
func (p *pod) joined() {
	p.t.Helper()
	d := replicadir.Dir{Root: p.data}
	if ok, err := d.Joined(); !ok || err != nil {
		p.t.Errorf("the data directory holds no joined replica (%v)", err)
	}
	if a, _, _ := d.Advertise(); a != p.env[envAdvertise] {
		p.t.Errorf("the replica advertises %q, want %q", a, p.env[envAdvertise])
	}
	if peer, _, _ := d.JoinPeer(); peer != leaderAddress {
		p.t.Errorf("the replica reports to %q first, want %q", peer, leaderAddress)
	}
}

// TestJoinServe: a pod whose volume ended with serve joins nothing.
func TestJoinServe(t *testing.T) {
	p := newPod(t, "control-0")
	p.write(filepath.Join(p.state, outcomeFile), outcomeServe+"\n")
	p.join().ends(ExitOK)
	if d := p.dials(); len(d) != 0 {
		t.Errorf("it dialed %q", d)
	}
	if _, err := os.Stat(p.data); err == nil {
		t.Error("it made the data directory")
	}
}

// TestJoinWithoutOutcome: join never decides itself what volume did not.
func TestJoinWithoutOutcome(t *testing.T) {
	p := newPod(t, "control-1")
	p.join().ends(ExitFailure)
	var got joinReport
	if p.report(&got); !strings.Contains(got.Error, "the outcome of volume") {
		t.Errorf("the termination message is %q", got.Error)
	}
}

// TestJoin: the container waits until the join Secret holds its pod's
// token and redeems it as ruralz control join does, the data directory
// then holding the replica. A run after that has nothing to do.
func TestJoin(t *testing.T) {
	p, l := newJoiningPod(t)
	c := p.join()
	asleep(t, p.clk, pollInterval)
	c.logs("the join Secret holds none for this pod")
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1", Expires: epoch().Add(time.Hour)})
	p.clk.Advance(pollInterval)
	c.ends(ExitOK)
	p.joined()
	if got := l.pending(); !slices.Equal(got, []string{p.env[envAdvertise]}) {
		t.Errorf("the pending members are at %q, want the pod's address", got)
	}
	dials := len(p.dials())
	p.join().ends(ExitOK)
	if len(p.dials()) != dials {
		t.Error("a run after the join dialed again")
	}
	p.joined()
}

// TestJoinWaitsForAUsableToken: a token of an earlier pod, one within a
// minute of its expiry, a refused one and a malformed value are never
// redeemed: the container waits for another.
func TestJoinWaitsForAUsableToken(t *testing.T) {
	for name, tc := range map[string]struct {
		value func(p *pod, l *leader) string
		why   string
	}{
		"a token of an earlier pod": {func(_ *pod, l *leader) string {
			b, _ := json.Marshal(joinRecord{Token: l.mint(), PodUID: "uid-before"})
			return string(b)
		}, "an earlier pod's"},
		"a token about to expire": {func(p *pod, l *leader) string {
			b, _ := json.Marshal(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
			p.clk.Advance(join.TokenLifetime - minValidity)
			return string(b)
		}, "expired or is about to"},
		"a refused token": {func(p *pod, l *leader) string {
			tok := l.mint()
			b, _ := json.Marshal(joinRecord{Token: tok, PodUID: "uid-control-1"})
			p.write(filepath.Join(p.state, refusedFile), "sha256:other\n"+fingerprint([]byte(tok))+"\n")
			return string(b)
		}, "the leader refused"},
		"a malformed token": {func(*pod, *leader) string { return `{"token":"rzjoin1.x","podUid":"uid-control-1"}` }, "token is malformed"},
		"a malformed value": {func(*pod, *leader) string { return "rzjoin1.x" }, "value for this pod is malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			p, l := newJoiningPod(t)
			p.write(filepath.Join(p.tokens, "control-1"), tc.value(p, l))
			c := p.join()
			asleep(t, p.clk, pollInterval)
			c.logs(tc.why)
			if d := p.dials(); len(d) != 0 {
				t.Fatalf("it dialed %q", d)
			}
			p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
			p.clk.Advance(pollInterval)
			c.ends(ExitOK)
			p.joined()
		})
	}
}

// TestJoinBeforeThePodExisted: any pod of the name may use a token minted
// before its pod existed.
func TestJoinBeforeThePodExisted(t *testing.T) {
	p, l := newJoiningPod(t)
	p.give(joinRecord{Token: l.mint()})
	p.join().ends(ExitOK)
	p.joined()
}

// TestJoinRetries: while the leader cannot be reached, or none leads, the
// container tries the same token again with a growing delay and never
// restarts.
func TestJoinRetries(t *testing.T) {
	p, l := newJoiningPod(t)
	p.dial = func(string) (net.Conn, error) { return nil, refusedDial() }
	l.leads.Store(false)
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
	c := p.join()
	for i, d := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		asleep(t, p.clk, d*time.Second)
		if n := len(p.dials()); n != i+1 {
			t.Fatalf("%d dials, want %d", n, i+1)
		}
		if i == 4 {
			c.logs("connection refused")
			p.set(func() { p.dial = p.reach(l) })
		}
		if i == 6 {
			c.logs(join.CodeNoLeader)
			l.leads.Store(true)
		}
		p.clk.Advance(d * time.Second)
	}
	c.ends(ExitOK)
	p.joined()
}

// TestJoinStopsBeforeExpiry: a token that nears its expiry while the
// leader cannot be reached is no longer tried.
func TestJoinStopsBeforeExpiry(t *testing.T) {
	p, l := newJoiningPod(t)
	p.dial = func(string) (net.Conn, error) { return nil, refusedDial() }
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
	c := p.join()
	asleep(t, p.clk, time.Second)
	p.clk.Jump(join.TokenLifetime - minValidity)
	asleep(t, p.clk, pollInterval)
	c.logs("expired or is about to")
	if n := len(p.dials()); n != 1 {
		t.Errorf("%d dials, want only the one while the token was valid", n)
	}
	p.set(func() { p.dial = p.reach(l) })
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
	p.clk.Advance(pollInterval)
	c.ends(ExitOK)
	p.joined()
}

// TestJoinRefused: a token the leader refuses ends the run with a failure
// whose termination message names the token by its hash alone. The run
// after the restart does not try it again and joins with the next one.
func TestJoinRefused(t *testing.T) {
	p, l := newJoiningPod(t)
	token := l.mint()
	p.clk.Advance(time.Second)
	used := newPod(t, "control-1")
	used.clk, used.dial = p.clk, p.dial
	used.write(filepath.Join(used.state, outcomeFile), outcomeJoin)
	used.env[envAdvertise] = "control-9.peers.edge.svc:8092"
	used.give(joinRecord{Token: token})
	used.join().ends(ExitOK)

	p.give(joinRecord{Token: token, PodUID: "uid-control-1"})
	c := p.join()
	c.ends(ExitFailure)
	var got joinReport
	text := p.report(&got)
	if got.Refused != fingerprint([]byte(token)) || !strings.Contains(got.Error, "not valid, expired or used") {
		t.Errorf("the termination message is %+v, want the refused token's hash and the reason", got)
	}
	if strings.Contains(text, token) || strings.Contains(c.stdout.String(), token) {
		t.Error("the termination message or the log holds the token")
	}
	dials := len(p.dials())
	c = p.join()
	asleep(t, p.clk, pollInterval)
	c.logs("the leader refused the join Secret's token")
	if len(p.dials()) != dials {
		t.Error("the refused token was tried again")
	}
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1", JoinRestarts: 1})
	p.clk.Advance(pollInterval)
	c.ends(ExitOK)
	p.joined()
}

// TestJoinRefusedAddress: the leader refuses any token while a member
// still holds the pod's address, which the message says.
func TestJoinRefusedAddress(t *testing.T) {
	p, l := newJoiningPod(t)
	p.give(joinRecord{Token: l.mint()})
	p.join().ends(ExitOK)
	if err := os.RemoveAll(p.data); err != nil {
		t.Fatal(err)
	}
	p.give(joinRecord{Token: l.mint()})
	p.join().ends(ExitFailure)
	var got joinReport
	if p.report(&got); got.Refused == "" || !strings.Contains(got.Error, "remove it first") {
		t.Errorf("the termination message is %+v, want the member that holds the address", got)
	}
}

// TestJoinCompletesAStoppedJoin: what a join that a stop interrupted left
// in the data directory does not keep the next from joining.
func TestJoinCompletesAStoppedJoin(t *testing.T) {
	p, l := newJoiningPod(t)
	identity(t, replicadir.Dir{Root: p.data}, false, true, false, true)
	p.give(joinRecord{Token: l.mint(), PodUID: "uid-control-1"})
	p.join().ends(ExitOK)
	p.joined()
}

// TestJoinDirectoryFailure: a failure of the data directory ends the run
// at once, for a retry with the same token would not mend it.
func TestJoinDirectoryFailure(t *testing.T) {
	for name, makeDir := range map[string]func(p *pod){
		"a Control Store":      func(p *pod) { identity(p.t, replicadir.Dir{Root: p.data}, false, false, true, false) },
		"a file in its place":  func(p *pod) { p.write(p.data, "x") },
		"an unreadable record": func(p *pod) { _ = os.MkdirAll(filepath.Join(p.tokens, "control-1"), 0o750) },
	} {
		t.Run(name, func(t *testing.T) {
			p, l := newJoiningPod(t)
			p.give(joinRecord{Token: l.mint()})
			if name == "an unreadable record" {
				_ = os.Remove(filepath.Join(p.tokens, "control-1"))
			}
			makeDir(p)
			p.join().ends(ExitFailure)
			var got joinReport
			if p.report(&got); got.Error == "" || got.Refused != "" {
				t.Errorf("the termination message is %+v, want an error and no refused token", got)
			}
			if len(l.pending()) != 0 {
				t.Error("the token was redeemed")
			}
		})
	}
}

// TestJoinStops: a pod deleted while it waits ends with a failure that
// says what it waited for.
func TestJoinStops(t *testing.T) {
	p, _ := newJoiningPod(t)
	c := p.join()
	asleep(t, p.clk, pollInterval)
	c.stop()
	c.ends(ExitFailure)
	var got joinReport
	if p.report(&got); !strings.Contains(got.Error, "waiting for a join token (the join Secret holds none for this pod)") {
		t.Errorf("the termination message is %q", got.Error)
	}
}

// TestRefusedIsBounded: only the newest refused tokens are remembered.
func TestRefusedIsBounded(t *testing.T) {
	j := &joinRun{state: t.TempDir()}
	hashes := make([]string, maxRefused+3)
	for i := range hashes {
		hashes[i] = fingerprint([]byte{byte(i)})
	}
	if err := j.refuse(hashes); err != nil {
		t.Fatal(err)
	}
	if got, err := j.refused(); err != nil || !slices.Equal(got, hashes[3:]) {
		t.Errorf("%d hashes kept (%v), want the newest %d", len(got), err, maxRefused)
	}
}
