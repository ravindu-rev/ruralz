// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/satoken"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// accountIssuer signs the service account tokens of these tests.
const accountIssuer = "https://oidc.example"

// accounts is an Accounts whose tokens a test writes.
type accounts struct {
	mu       sync.Mutex
	admits   map[string]satoken.Admission
	err      error
	verified int
}

// jwt returns a token of the form of a service account's that names an
// account and a Pod.
func (a *accounts) jwt(cluster, account, pod string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admits == nil {
		a.admits = map[string]satoken.Admission{}
	}
	text := fmt.Sprintf("header.claims%d.signature", len(a.admits))
	a.admits[text] = satoken.Admission{Cluster: cluster, Issuer: accountIssuer, ServiceAccount: account, Pod: pod}
	return text
}

// fail makes every verification end with err, nil for none.
func (a *accounts) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

// count returns how many tokens were verified.
func (a *accounts) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verified
}

func (a *accounts) Cluster(token string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.admits[token].Cluster
}

func (a *accounts) Verify(_ context.Context, token string) (satoken.Admission, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verified++
	if a.err != nil {
		return satoken.Admission{}, a.err
	}
	ad, ok := a.admits[token]
	if !ok {
		return satoken.Admission{}, fmt.Errorf("%w: no entry has its subject", satoken.ErrRefused)
	}
	return ad, nil
}

// Admits says what the entries of the leader admit: what any token of the test does.
func (a *accounts) Admits(ad satoken.Admission) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, known := range a.admits {
		if known.Cluster == ad.Cluster && known.Issuer == ad.Issuer && known.ServiceAccount == ad.ServiceAccount {
			return true
		}
	}
	return false
}

// TestEnrollServiceAccount: a Pod's service account token enrolls its Node
// into the entry's Cluster at any replica, which verifies the token itself
// and tells the leader only what it proves; the record and the audit log name
// the service account. The token stays good for the next Node.
func TestEnrollServiceAccount(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, accounts: a})
	r := d.replicas[1]
	token := a.jwt(prod, "shop/ruralzd", "ruralzd-0")
	n := d.newcomer(prod)
	resp, err := r.client(nil).Enroll(t.Context(), n.request(token))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCluster() != prod || resp.GetEnvironment() != live || len(resp.GetCertificateChain()) != 2 {
		t.Errorf("enrolled into %s of %s with %d certificates", resp.GetCluster(), resp.GetEnvironment(), len(resp.GetCertificateChain()))
	}
	leaf := must(x509.ParseCertificate(resp.GetCertificateChain()[0]))(t)
	key := must(signed.KeyID(&n.key.PublicKey))(t)
	if got := d.record(n.id.NodeID); got.Admission != "shop/ruralzd" || got.Cluster != prod || got.Key != key || len(got.Serials) != 1 || got.Serials[0] != leaf.SerialNumber.Text(16) {
		t.Errorf("the record is %+v", got)
	}
	entries := d.audits(audit.ActionNodeEnrolled)
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Target, "admitted by service account shop/ruralzd") || !strings.HasPrefix(entries[0].Source, "127.0.0.1:") ||
		!strings.HasSuffix(entries[0].Source, " (service account shop/ruralzd, pod ruralzd-0 of "+accountIssuer+")") {
		t.Errorf("audited %+v", entries)
	}
	forward, _, err := r.s.claim(t.Context(), sourceA, n.request(token))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(forward); err != nil || strings.Contains(string(b), token) || forward.Account == nil || forward.Token != nil {
		t.Errorf("the leader is sent %s, %v", b, err)
	}
	if _, err := r.redeem(d.newcomer(prod), token); err != nil {
		t.Errorf("the next Node with the same token: %v", err)
	}
	unbound := d.newcomer(other)
	if _, err := r.redeem(unbound, a.jwt(other, "shop/edge", "")); err != nil || d.record(unbound.id.NodeID).Cluster != other {
		t.Errorf("a token bound to no Pod: %v", err)
	}
	if got := d.audits(audit.ActionNodeEnrolled); len(got) != 3 || !strings.HasSuffix(got[2].Source, " (service account shop/edge of "+accountIssuer+")") {
		t.Errorf("audited %+v", got)
	}
}

// TestEnrollServiceAccountAgain: a Node whose answer was lost enrolls again under its
// node.id with its key and any token of its service account, at any replica and at a
// regional relay. It is given the certificate that it was issued, and nothing changes:
// not its record, not the audit log, and it takes no second place under the Node cap.
// Nobody else is admitted under that node.id, nor is the Node once it is revoked.
func TestEnrollServiceAccountAgain(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, relays: [][]string{{prod, other}}, accounts: a})
	minted := d.mint(prod)
	d.limits.set(1, 100)
	n := d.newcomer(prod)
	first, err := d.replicas[0].redeem(n, a.jwt(prod, "shop/ruralzd", "ruralzd-0"))
	if err != nil {
		t.Fatal(err)
	}
	index := d.changed(n)
	for _, r := range d.replicas {
		d.tick(time.Minute)
		again, err := r.redeem(n, a.jwt(prod, "shop/ruralzd", "ruralzd-0"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(again.GetCertificateChain(), first.GetCertificateChain(), bytes.Equal) {
			t.Errorf("replica %s gives the Node another certificate", r.id)
		}
		if got := d.changed(n); got != index {
			t.Errorf("replica %s changed the record of the Node at index %d", r.id, got)
		}
	}
	// One entry of the Enrollment, and those of the ticks.
	if got := len(d.audits(audit.ActionNodeEnrolled)); got != 1+len(d.replicas) {
		t.Errorf("%d audit entries, want %d", got, 1+len(d.replicas))
	}
	d.leader.counts(1, catalog.ControlEnrollmentsTotal, resultIssued)
	n.took(first)
	for _, r := range d.replicas {
		// Of two streams that open at one moment the leader keeps the first.
		d.clk.Advance(time.Second)
		n.open(r).sync()
	}

	thief := *n
	thief.key = newKey(t)
	for name, c := range map[string]struct {
		n     *scripted
		token string
	}{
		"another key":             {&thief, a.jwt(prod, "shop/ruralzd", "ruralzd-1")},
		"another service account": {n, a.jwt(prod, "shop/edge", "")},
		"another Cluster":         {n, a.jwt(other, "shop/ruralzd", "")},
		"an Enrollment token":     {n, minted},
	} {
		for _, r := range d.replicas[1:] {
			if _, err := r.redeem(c.n, c.token); code(err) != controlstream.CodeNodeTaken {
				t.Errorf("%s at replica %s: %v, want %s", name, r.id, err, controlstream.CodeNodeTaken)
			}
		}
	}
	if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	if _, err := d.replicas[1].redeem(n, a.jwt(prod, "shop/ruralzd", "ruralzd-0")); code(err) != controlstream.CodeNodeTaken {
		t.Errorf("a revoked Node: %v, want %s", err, controlstream.CodeNodeTaken)
	}
}

// TestRepeatedEnrollKeepsTheNodesCertificate: the request of a service account stays
// good, so whoever passed it on may send it again as often as it likes. That never
// takes the certificate from the Node that it uses, whose stream stays open. Once the
// Node renewed it, the request is refused.
func TestRepeatedEnrollKeepsTheNodesCertificate(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, relays: [][]string{{prod}}, accounts: a})
	token := a.jwt(prod, "shop/ruralzd", "")
	for who, r := range map[string]*replica{"a replica": d.replicas[1], "a regional relay": d.replicas[2]} {
		n := d.newcomer(prod)
		req := n.vouched(prod, "shop/ruralzd")
		resp, err := r.redeem(n, token)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		n.took(resp)
		l := n.open(d.replicas[0])
		l.sync()
		index := d.changed(n)
		for range maxSerials + 1 {
			var got enrollAnswer
			if r.says(kindEnroll, req, &got); len(got.Chain) == 0 || !bytes.Equal(got.Chain[0], n.cert.Certificate[0]) {
				t.Fatalf("%s repeats the request: %+v", who, got.refusal)
			}
		}
		if got := d.changed(n); got != index {
			t.Errorf("%s changed the record of the Node at index %d", who, got)
		}
		l.sync()

		key := newKey(t)
		l.askRenewal(key)
		next := l.renewed(key)
		index = d.changed(n)
		if rec := d.record(n.id.NodeID); len(rec.Certificate) != 0 || !slices.Equal(rec.Serials, []string{serial(n.cert), serial(next)}) {
			t.Errorf("%s: after the renewal the record is %+v", who, rec)
		}
		for range maxSerials + 1 {
			var got enrollAnswer
			if r.says(kindEnroll, req, &got); got.Code != controlstream.CodeNodeTaken || len(got.Chain) != 0 {
				t.Fatalf("%s repeats the request after the renewal: %+v, want %s", who, got, controlstream.CodeNodeTaken)
			}
		}
		if got := d.changed(n); got != index {
			t.Errorf("%s changed the record of the Node at index %d after its renewal", who, got)
		}
		l.sync()
		n.key, n.cert = key, next
		for _, at := range d.replicas {
			d.clk.Advance(time.Second)
			n.open(at).sync()
		}
	}
}

// TestEnrollAgainWithoutTheFirstCertificate: the record of an earlier release does not
// hold the certificate of the Enrollment. The Node that repeats the request is issued
// exactly one more, which its record holds from then on, and it may use either. One
// that holds more than one certificate has renewed: the request is refused.
func TestEnrollAgainWithoutTheFirstCertificate(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{relays: [][]string{{prod}}, accounts: a})
	token := a.jwt(prod, "shop/ruralzd", "")
	for i, r := range d.replicas {
		// No place under the Node cap is left for the second certificate.
		d.limits.set(i+1, 100)
		n := d.newcomer(prod)
		first, err := r.redeem(n, token)
		if err != nil {
			t.Fatal(err)
		}
		n.took(first)
		old := d.record(n.id.NodeID)
		old.Certificate = nil
		d.commit(must(fleet.Put(fleet.BucketNodes, old.ID, old, controlstore.Cond{}))(t))
		more, err := r.redeem(n, token)
		if err != nil {
			t.Fatal(err)
		}
		second := must(x509.ParseCertificate(more.GetCertificateChain()[0]))(t)
		rec, index := d.record(n.id.NodeID), d.changed(n)
		if !slices.Equal(rec.Serials, []string{serial(n.cert), second.SerialNumber.Text(16)}) || !bytes.Equal(rec.Certificate, second.Raw) ||
			!rec.NotAfter.Equal(second.NotAfter) || !rec.EnrolledAt.Equal(old.EnrolledAt) {
			t.Errorf("at replica %s the record is %+v", r.id, rec)
		}
		for range maxSerials + 1 {
			var got enrollAnswer
			if r.says(kindEnroll, n.vouched(prod, "shop/ruralzd"), &got); len(got.Chain) == 0 || !bytes.Equal(got.Chain[0], second.Raw) {
				t.Fatalf("a further repeat at replica %s: %+v", r.id, got.refusal)
			}
		}
		if got := d.changed(n); got != index {
			t.Errorf("a further repeat at replica %s changed the record at index %d", r.id, got)
		}
		n.open(d.replicas[0]).sync()
		n.took(more)
		n.open(d.replicas[0]).sync()

		rec.Certificate = nil
		d.commit(must(fleet.Put(fleet.BucketNodes, rec.ID, rec, controlstore.Cond{}))(t))
		if _, err := r.redeem(n, token); code(err) != controlstream.CodeNodeTaken {
			t.Errorf("a Node that renewed under the earlier release, at replica %s: %v, want %s", r.id, err, controlstream.CodeNodeTaken)
		}
	}
}

// TestEnrollAgainBeforeRelays: a deployment whose Control Store version has no relays
// keeps the record of a Node as the release before writes it, without the certificate:
// of a Node that repeats its request the first time is issued another one, and then
// the node.id is taken.
func TestEnrollAgainBeforeRelays(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, accounts: a, version: "0.6.0"})
	n, token := d.newcomer(prod), a.jwt(prod, "shop/ruralzd", "")
	for i, want := range []string{"", "", controlstream.CodeNodeTaken, controlstream.CodeNodeTaken} {
		if _, err := d.replicas[i%2].redeem(n, token); code(err) != want {
			t.Errorf("request %d: %v, want the code %q", i+1, err, want)
		}
	}
	if rec := d.record(n.id.NodeID); len(rec.Serials) != 2 || len(rec.Certificate) != 0 {
		t.Errorf("the record is %+v", rec)
	}
}

// TestEnrollServiceAccountRefusals: a refused token is RZ-CP-001 with the
// text of every refused token, its reason is only in the log, and ten of them
// lock their address and the Cluster the claims name, and no other Cluster's
// Nodes behind that address. A token nobody can judge is RZ-CP-010 and locks
// nobody out.
func TestEnrollServiceAccountRefusals(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, accounts: a})
	r := d.replicas[1]
	token, elsewhere := a.jwt(prod, "shop/ruralzd", "ruralzd-0"), a.jwt(other, "shop/ruralzd", "ruralzd-0")

	a.fail(fmt.Errorf("%w: no answer within 5s", satoken.ErrUnavailable))
	for range 2 * lockFailures {
		if _, err := r.redeem(d.newcomer(prod), token); retryAfter(t, err) != satoken.RetryInterval {
			t.Fatalf("while the issuer is away: %v, want a retry after %s", err, satoken.RetryInterval)
		}
	}
	a.fail(nil)
	if _, err := r.redeem(d.newcomer(prod), token); err != nil {
		t.Errorf("once the issuer is back: %v", err)
	}

	a.fail(fmt.Errorf("%w: its signature is not of its issuer's key", satoken.ErrRefused))
	for i := range lockFailures {
		_, err := r.redeem(d.newcomer(prod), token)
		if code(err) != controlstream.CodeToken || !strings.Contains(err.Error(), tokenRefused) || strings.Contains(err.Error(), "signature") {
			t.Fatalf("refused token %d: %v", i, err)
		}
	}
	if got := r.logs.count("its signature is not of its issuer's key"); got != lockFailures {
		t.Errorf("%d reasons are logged, want %d", got, lockFailures)
	}
	a.fail(nil)
	before := a.count()
	if _, err := r.redeem(d.newcomer(prod), token); retryAfter(t, err) < lockWindow-time.Second {
		t.Errorf("after %d refused tokens: %v", lockFailures, err)
	}
	if got := a.count(); got != before {
		t.Error("a token of a locked source was verified")
	}
	if _, err := r.redeem(d.newcomer(other), elsewhere); err != nil {
		t.Errorf("another Cluster's Node behind that address: %v", err)
	}

	undefined := a.jwt("prod-9", "shop/ruralzd", "")
	if _, err := r.s.Enroll(t.Context(), sourceB, d.newcomer(prod).request(undefined)); code(err) != controlstream.CodeNoLeader || !strings.Contains(err.Error(), "prod-9") {
		t.Errorf("an entry of an undefined Cluster: %v", err)
	}
	if _, err := r.s.Enroll(t.Context(), sourceB, d.newcomer(prod).request("a.token.of-no-entry")); code(err) != controlstream.CodeToken {
		t.Errorf("a token of no entry: %v", err)
	}
	const refused = 3*lockFailures + 3
	d.pass(1)
	d.leader.counts(refused, catalog.ControlEnrollmentsTotal, resultRejected)
}

// TestEnrollLockOfANetwork: refused tokens from the addresses of one /64 lock
// all of it out of the Cluster, which the answer names, and no other network.
// The log of each refusal and the audit entry of a Node hold its own address.
func TestEnrollLockOfANetwork(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{accounts: a})
	r := d.replicas[0]
	token := a.jwt(prod, "shop/ruralzd", "ruralzd-0")
	enroll := func(address string) error {
		_, err := r.s.Enroll(t.Context(), "["+address+"]:40001", d.newcomer(prod).request(token))
		return err
	}
	a.fail(fmt.Errorf("%w: its signature is not of its issuer's key", satoken.ErrRefused))
	for i := range lockFailures {
		address := fmt.Sprintf("2001:db8:1:2::%x", i+1)
		if err := enroll(address); code(err) != controlstream.CodeToken {
			t.Fatalf("refused token %d: %v", i, err)
		}
		if got := r.logs.count("address=" + address + " "); got != 1 {
			t.Errorf("%d records name the address %s, want that of its refusal", got, address)
		}
	}
	a.fail(nil)
	if err := enroll("2001:db8:1:2:a:b:c:d"); retryAfter(t, err) != lockWindow || !strings.Contains(err.Error(), "from 2001:db8:1:2::/64;") {
		t.Errorf("another address of the network: %v", err)
	}
	if err := enroll("2001:db8:1:3::1"); err != nil {
		t.Errorf("an address of another network: %v", err)
	}
	if got := d.audits(audit.ActionNodeEnrolled); len(got) != 1 || !strings.HasPrefix(got[0].Source, "[2001:db8:1:3::1]:40001 ") {
		t.Errorf("the audit log says %+v of the Node that enrolled", got)
	}
}

// TestEnrollBeforeTheClusterIsDefined: the Nodes of a Helm release start before
// the operator uploads an anchor set and defines their Cluster. They are told to
// ask again, not that their token is refused, which they would not offer again
// for 10 minutes and more, and lock nobody out however often they ask. Once the
// deployment has both, the same token admits them. An Enrollment token of a
// Cluster that was removed since stays good the same way.
func TestEnrollBeforeTheClusterIsDefined(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{replicas: 2, accounts: a, bare: true})
	r := d.replicas[1]
	waits := func(when, token, why string) {
		t.Helper()
		for range 2 * lockFailures {
			if _, err := r.redeem(d.newcomer(prod), token); code(err) != controlstream.CodeNoLeader || !strings.Contains(err.Error(), why) {
				t.Fatalf("%s: %v, want %s: %s", when, err, controlstream.CodeNoLeader, why)
			}
		}
		d.clk.Advance(time.Minute)
	}
	admits := func(when, token string) {
		t.Helper()
		if _, err := r.redeem(d.newcomer(prod), token); err != nil {
			t.Errorf("%s: %v", when, err)
		}
	}
	const undefined, unanchored = "Cluster " + prod + " is not defined", "no anchor set is accepted yet"
	account := a.jwt(prod, "shop/ruralzd", "ruralzd-0")
	waits("a new deployment", account, undefined)
	d.define(prod)
	waits("without an anchor set", account, unanchored)
	if err := d.leader.keys.PinRoot(t.Context(), &d.root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	d.anchor(d.root, testStart(), testStart())
	admits("a deployment that is set up", account)

	minted := d.mint(prod)
	d.remove(fleet.BucketClusters, prod)
	waits("an Enrollment token of a Cluster that was removed", minted, undefined)
	d.define(prod)
	admits("an Enrollment token of a Cluster that is defined again", minted)
}

// TestVerificationsAreBounded: a replica verifies a bounded number of
// service account tokens at once, and one more is told to come back while an
// Enrollment token still enrolls.
func TestVerificationsAreBounded(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{accounts: a})
	r := d.replicas[0]
	for range maxVerifications {
		r.s.verifications <- struct{}{}
	}
	if _, err := r.redeem(d.newcomer(prod), a.jwt(prod, "shop/ruralzd", "")); retryAfter(t, err) != time.Second {
		t.Errorf("past the bound: %v", err)
	}
	if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
		t.Errorf("an Enrollment token past the bound: %v", err)
	}
	<-r.s.verifications
	if _, err := r.redeem(d.newcomer(prod), a.jwt(prod, "shop/ruralzd", "")); err != nil {
		t.Errorf("below the bound: %v", err)
	}
}
