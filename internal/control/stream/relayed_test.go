// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// dropped is the log record of what the leader does not take from a relay.
const dropped = "the leader dropped what a regional relay sent"

// says sends the leader a request of a kind as it is, which a relay that somebody
// took over words as it likes, and reads the answer into answer.
func (r *replica) says(kind string, req, answer any) {
	t := r.d.t
	t.Helper()
	raw, err := r.store.SendStatus(context.Background(), kind, must(json.Marshal(req))(t))
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if err := json.Unmarshal(raw, answer); err != nil {
		t.Fatalf("the answer to %s, %s: %v", kind, raw, err)
	}
}

// claimed returns the Enroll request that a relay passes on for a Node with an
// Enrollment token.
func (n *scripted) claimed(text string) enrollRequest {
	t := n.d.t
	t.Helper()
	tok := must(enrolltoken.Parse(text))(t)
	return enrollRequest{
		Token: &tokenClaim{ID: tok.ID, Cluster: tok.Cluster, Hash: tokenHash(text)}, NodeID: n.id.NodeID,
		CSR: must(nodecert.Request(n.key))(t), Source: sourceA,
	}
}

// vouched returns the Enroll request that a relay passes on for a Node with the token
// of a service account, which the relay says that it verified.
func (n *scripted) vouched(cluster, account string) enrollRequest {
	n.d.t.Helper()
	return enrollRequest{
		Account: &accountClaim{Cluster: cluster, Issuer: accountIssuer, Account: account, Pod: "ruralzd-0"}, NodeID: n.id.NodeID,
		CSR: must(nodecert.Request(n.key))(n.d.t), Source: sourceA,
	}
}

// took gives a Node the identity of its EnrollResponse.
func (n *scripted) took(resp *controlv1.EnrollResponse) {
	t := n.d.t
	t.Helper()
	n.cert = &tls.Certificate{Certificate: resp.GetCertificateChain(), Leaf: must(x509.ParseCertificate(resp.GetCertificateChain()[0]))(t), PrivateKey: n.key}
	n.d.view(func(v controlstore.View) {
		set, _ := v.AnchorSet()
		n.anchor = set.Version
	})
}

// TestEnrollThroughARelay: a Node enrolls at a regional relay as at a replica, with
// each kind of token for a Cluster of the relay, and opens its stream there at once.
// The audit log names the relay beside the Node's address.
func TestEnrollThroughARelay(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{relays: [][]string{{prod}}, accounts: a})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	for kind, token := range map[string]string{"minted": d.mint(prod), "service account": a.jwt(prod, "shop/ruralzd", "ruralzd-0")} {
		n := d.newcomer(prod)
		resp, err := r.redeem(n, token)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if resp.GetCluster() != prod || resp.GetEnvironment() != live || d.record(n.id.NodeID).Cluster != prod {
			t.Errorf("%s: enrolled into %s of %s", kind, resp.GetCluster(), resp.GetEnvironment())
		}
		entries := d.audits(audit.ActionNodeEnrolled)
		if last := entries[len(entries)-1]; !strings.HasPrefix(last.Source, sourceA) || !strings.HasSuffix(last.Source, " through regional relay "+string(r.id)) {
			t.Errorf("%s: the audit log says that it came from %q", kind, last.Source)
		}
		n.took(resp)
		l := n.open(r)
		l.ack(l.take())
		d.hears(n, "the acknowledgment", func(st fleet.NodeStatus) bool { return st.Acked == ref && st.Delivery == fleet.DeliverySettled })
	}
	if got := d.leader.value(catalog.ControlFeedDroppedTotal, catalog.FeedDropEnroll); got != 0 {
		t.Errorf("%v of the relay's requests were dropped", got)
	}
}

// TestRelayKnowsOnlyItsClusters: a regional relay tells a Node of another Cluster that
// it does not serve it, which leaves the Node its token and its identity, without
// asking the leader; of its own Clusters it judges like a replica.
func TestRelayKnowsOnlyItsClusters(t *testing.T) {
	a := &accounts{}
	d := deploy(t, options{relays: [][]string{{prod}}, accounts: a})
	r := d.replicas[1]
	token := d.mint(other)
	for kind, text := range map[string]string{"minted": token, "service account": a.jwt(other, "shop/edge", "")} {
		if _, err := r.redeem(d.newcomer(other), text); code(err) != controlstream.CodeNoLeader || !strings.Contains(err.Error(), other) {
			t.Errorf("%s: a Node of another Cluster enrolls: %v", kind, err)
		}
	}
	if got := r.store.requests(kindEnroll); got != 0 || a.count() != 0 || !d.token(token).UsedAt.IsZero() {
		t.Errorf("the relay asked the leader %d times and verified %d tokens", got, a.count())
	}
	enrolled, unknown, stranger := d.node(other), d.stranger(other), d.stranger(prod)
	d.tick(2 * time.Minute)
	enrolled.open(r).refused(controlstream.CodeNoLeader)
	unknown.open(r).refused(controlstream.CodeNoLeader)
	stranger.open(r).refused(controlstream.CodeIdentity)
	if _, err := r.redeem(d.newcomer(other), token); code(err) != controlstream.CodeNoLeader {
		t.Errorf("the token at the relay again: %v", err)
	}
	if _, err := d.replicas[0].redeem(d.newcomer(other), token); err != nil {
		t.Errorf("the same token at a replica: %v", err)
	}
	// No failure is counted against the Node's network for what the relay does not know.
	for range lockFailures + 1 {
		_, _ = r.redeem(d.newcomer(other), token)
	}
	if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
		t.Errorf("a Node of the relay's own Cluster from the same address: %v", err)
	}
}

// TestEnrollOutsideOfARelaysClusters: the leader admits no Node on the word of a relay
// but into a Cluster of the relay's record, whatever the relay says, and the word of a
// relay opens no service account that the leader's own settings do not admit. The
// token stays good.
func TestEnrollOutsideOfARelaysClusters(t *testing.T) {
	a := &accounts{}
	admitted := &accounts{} // by the settings of the relay alone
	d := deploy(t, options{relays: [][]string{{prod}}, accounts: a, relayAccounts: admitted})
	leader, r := d.replicas[0], d.replicas[1]
	a.jwt(prod, "shop/ruralzd", "")
	a.jwt(other, "shop/ruralzd", "")
	minted := d.mint(other)
	renamed := d.newcomer(prod).claimed(minted)
	renamed.Token.Cluster = prod
	onlyHere := admitted.jwt(prod, "shop/stranger", "")
	both := d.newcomer(prod).vouched(prod, "shop/ruralzd")
	both.Token = d.newcomer(prod).claimed(d.mint(prod)).Token
	named := d.newcomer(prod).vouched(prod, "shop/ruralzd")
	named.NodeID = "../nodes"
	for _, tt := range []struct {
		name, want string
		req        enrollRequest
	}{
		{"the minted token of another Cluster", controlstream.CodeNoLeader, d.newcomer(other).claimed(minted)},
		{"the same, said to be of the relay's", controlstream.CodeToken, renamed},
		{"a service account of another Cluster", controlstream.CodeNoLeader, d.newcomer(other).vouched(other, "shop/ruralzd")},
		{"an account that no entry of the leader names", controlstream.CodeToken, d.newcomer(prod).vouched(prod, "shop/stranger")},
		{"two tokens", controlstream.CodeToken, both},
		{"no token", controlstream.CodeToken, enrollRequest{NodeID: newNodeID(t), CSR: both.CSR}},
		{"no node.id", controlstream.CodeToken, named},
	} {
		var got enrollAnswer
		r.says(kindEnroll, tt.req, &got)
		if got.Code != tt.want || len(got.Chain) != 0 || strings.Contains(got.Detail, other) {
			t.Errorf("%s: %+v, want %s", tt.name, got.refusal, tt.want)
		}
		if d.recorded(tt.req.NodeID) {
			t.Errorf("%s: the Node has a record", tt.name)
		}
	}
	// The whole way: the relay verified the token by its own settings.
	if _, err := r.redeem(d.newcomer(prod), onlyHere); code(err) != controlstream.CodeToken {
		t.Errorf("an account that the relay's settings alone admit: %v", err)
	}
	if !d.token(minted).UsedAt.IsZero() || len(d.audits(audit.ActionNodeEnrolled)) != 0 {
		t.Error("a refused request used the token or is in the audit log")
	}
	// The request that says the wrong Cluster of a good token is refused like any bad
	// token: that is no matter of the relay.
	leader.counts(7, catalog.ControlFeedDroppedTotal, catalog.FeedDropEnroll)
	if _, err := leader.redeem(d.newcomer(other), minted); err != nil {
		t.Errorf("the token at a replica: %v", err)
	}
}

// TestEnrollOfARelayThatLeft: what the record of a relay says when the Node is
// admitted counts, also when it changed while the request ran: nothing of a relay
// commits after its removal.
func TestEnrollOfARelayThatLeft(t *testing.T) {
	for name, change := range map[string]func(d *deployment, r *replica){
		"removed":               func(d *deployment, r *replica) { d.dismiss(r) },
		"of other Clusters now": func(d *deployment, r *replica) { d.enlist(r, other) },
	} {
		t.Run(name, func(t *testing.T) {
			a := &accounts{}
			d := deploy(t, options{relays: [][]string{{prod}}, accounts: a})
			a.jwt(prod, "shop/ruralzd", "")
			leader, r := d.replicas[0], d.replicas[1]
			token := d.mint(prod)
			for _, req := range []enrollRequest{d.newcomer(prod).claimed(token), d.newcomer(prod).vouched(prod, "shop/ruralzd")} {
				d.enlist(r, prod)
				between := func() { change(d, r) }
				leader.store.between.Store(&between)
				for _, when := range []string{"while the request runs", "before it"} {
					var got enrollAnswer
					r.says(kindEnroll, req, &got)
					if ok := d.recorded(req.NodeID); ok || got.Code != controlstream.CodeNoLeader {
						t.Errorf("the relay changed %s: %+v, a record %t", when, got.refusal, ok)
					}
				}
			}
			if leader.store.between.Load() != nil {
				t.Error("no entry was proposed")
			}
			if !d.token(token).UsedAt.IsZero() || len(d.audits(audit.ActionNodeEnrolled)) != 0 {
				t.Error("the token is used or the enrollment is in the audit log")
			}
			d.enlist(r, prod)
			if _, err := r.redeem(d.newcomer(prod), token); err != nil {
				t.Errorf("the token once the relay is on record: %v", err)
			}
		})
	}
}

// TestEnrollLimitsOfARelay: the leader counts the rejected tokens that a relay passes
// on for the relay alone: it says itself where they came from, and so locks nobody out
// at another address.
func TestEnrollLimitsOfARelay(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}, {prod}}})
	leader, r, second := d.replicas[0], d.replicas[1], d.replicas[2]
	bad := d.newcomer(prod).claimed(d.mint(prod))
	bad.Token.Hash = tokenHash("another")
	var got enrollAnswer
	for range lockFailures {
		if r.says(kindEnroll, bad, &got); got.Code != controlstream.CodeToken {
			t.Fatalf("a bad token: %+v", got.refusal)
		}
	}
	if r.says(kindEnroll, d.newcomer(prod).claimed(d.mint(prod)), &got); got.Code != controlstream.CodeShed {
		t.Errorf("a good token from the same address through the relay: %+v", got.refusal)
	}
	for name, at := range map[string]*replica{"a replica": leader, "another relay": second} {
		if _, err := at.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
			t.Errorf("a good token from the same address at %s: %v", name, err)
		}
	}
}

// hears waits until the leader's status of a Node satisfies cond, and returns it.
func (d *deployment) hears(n *scripted, what string, cond func(fleet.NodeStatus) bool) fleet.NodeStatus {
	d.t.Helper()
	var st fleet.NodeStatus
	waitFor(d.t, "the leader to hear of "+what, func() bool {
		st = d.leader.known(n)
		return cond(st)
	})
	return st
}

// reports sends the leader a report that a relay words as it likes, in the name of
// its service.
func (r *replica) reports(nodes []nodeReport, beats []beatReport, events ...event) reportAnswer {
	t := r.d.t
	t.Helper()
	m := report{Instance: r.s.instance, Fresh: r.s.freshened.Load(), Streams: r.s.local.streams(), Events: events}
	for _, n := range nodes {
		m.Nodes = append(m.Nodes, must(json.Marshal(n))(t))
	}
	for _, b := range beats {
		m.Beats = append(m.Beats, must(json.Marshal(b))(t))
	}
	var a reportAnswer
	r.says(kindReport, m, &a)
	return a
}

// steadies waits until the leader has every status that there is, after which it only
// changes with the clock or a Node.
func (d *deployment) steadies(links ...*link) {
	d.t.Helper()
	for _, l := range links {
		l.sync()
	}
	d.pass(1)
	for _, r := range d.replicas {
		waitFor(d.t, "the reports", func() bool {
			r.s.local.mu.Lock()
			defer r.s.local.mu.Unlock()
			return len(r.s.local.dirty)+len(r.s.local.events) == 0
		})
	}
}

// TestReportOfARelay: the leader learns of the Nodes behind a relay what it learns of
// its own, and its answers reach the relay: a newer stream at a replica ends the one
// at the relay.
func TestReportOfARelay(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r, start := d.replicas[0], d.replicas[1], d.clk.Now()
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	st := d.hears(n, "the Node", func(st fleet.NodeStatus) bool { return st.Acked == ref })
	if st.Replica != r.id || st.Cluster != prod || !st.Connected {
		t.Errorf("the leader knows %+v", st)
	}
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the form does not hash to its digest"))
	d.hears(n, "the failed re-hash", func(st fleet.NodeStatus) bool { return st.RehashFailures == 1 })
	leader.counts(1, catalog.ControlNacksTotal, prod, nackTransient, codeDigest)
	l.ack(l.take())
	r.settled(n, ref)
	d.clk.Advance(time.Second)
	next := n.open(leader)
	d.hears(n, "the newer stream", func(st fleet.NodeStatus) bool { return st.Replica == leader.id })
	// The older one ends with the relay's next report.
	at := start.Add(reportInterval)
	d.due(at)
	d.clk.Set(at)
	l.refused(controlstream.CodeNodeTaken)
	next.quiet()
	if got := leader.value(catalog.ControlFeedDroppedTotal, catalog.FeedDropReport); got != 0 {
		t.Errorf("%v of the relay's reports were dropped", got)
	}
}

// TestReportOnANodeOfAnotherCluster: nothing in a relay's report touches a Node whose
// record has another Cluster than the relay's, whatever Cluster the report names: not
// its status, its stream, the metrics or the audit log. The leader counts what it drops,
// and logs it at most once a minute.
func TestReportOnANodeOfAnotherCluster(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	n, l := d.runningIn(other, leader, d.deliver(other, d.revision(upstream("orders", "v1", 10))))
	d.steadies(l)
	before := leader.known(n)
	forged := before
	forged.Cluster, forged.Connected, forged.ActiveDigest, forged.Acked = prod, false, controlstore.Digest{}, fleet.AssignmentRef{}
	nobody := newNodeID(t)
	send := func() {
		t.Helper()
		a := r.reports(
			[]nodeReport{{Stream: 99, Rev: 99, Interval: 1, Status: forged}, {Stream: 99, Rev: 99, Status: fleet.NodeStatus{NodeID: nobody, Cluster: prod}}},
			[]beatReport{{NodeID: n.id.NodeID, Stream: 99, Counters: map[string]fleet.Counters{"r1": {Requests: 9}}}},
			event{Seq: 1 << 40, Kind: eventNack, Cluster: prod, NodeID: n.id.NodeID, Code: codeSignature, Deterministic: true, SignatureFailed: true},
		)
		if len(a.Ends)+len(a.Refused)+len(a.Connected) != 0 || a.Code != "" {
			t.Errorf("the leader answers %+v", a)
		}
	}
	send()
	if after := leader.known(n); !reflect.DeepEqual(after, before) {
		t.Errorf("the status of the Node is %+v, was %+v", after, before)
	}
	if _, ok := leader.s.Node(nobody); ok {
		t.Error("the leader knows a Node without a record")
	}
	leader.counts(4, catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)
	d.clk.Advance(tickInterval)
	waitFor(t, "the log", func() bool { return leader.logs.count(dropped) == 1 })
	send()
	d.clk.Advance(auditInterval + tickInterval)
	l.quiet()
	if got := leader.logs.count(dropped); got != 1 {
		t.Errorf("logged %d times within a minute", got)
	}
	if got := len(d.audits(audit.ActionSignatureFailed)); got != 0 {
		t.Errorf("%d audit entries say what the relay made up", got)
	}
	for _, cluster := range []string{prod, other} {
		if got, ok := leader.series(catalog.ControlNacksTotal, cluster, nackDeterministic, codeSignature); ok && got != 0 {
			t.Errorf("%v NACKs are counted for Cluster %s", got, cluster)
		}
	}
	for range dropInterval / (10 * time.Second) {
		d.clk.Advance(10 * time.Second)
		l.sync()
	}
	waitFor(t, "the log of the next minute", func() bool { return leader.logs.count(dropped) == 2 })
	leader.counts(8, catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)
}

// connectedAs returns the report of a Node's first stream, changed by each of
// changes.
func (n *scripted) connectedAs(changes ...func(*nodeReport)) nodeReport {
	v := nodeReport{
		Stream: 1, Rev: 1, Interval: milli(controlstream.HeartbeatInterval),
		Status: fleet.NodeStatus{NodeID: n.id.NodeID, Connected: true, Delivery: fleet.DeliverySettled},
	}
	for _, change := range changes {
		change(&v)
	}
	return v
}

// TestReportOfARelayIsHeldToItsForm: what a relay says of its own Nodes has the form in
// which a replica keeps a Node's messages, or does not count. One thing that has none
// keeps no other back.
func TestReportOfARelayIsHeldToItsForm(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	n := d.node(prod)
	with := func(change func(*nodeReport)) nodeReport { return n.connectedAs(change) }
	many := map[string]fleet.Counters{}
	for i := range maxCounted + 1 {
		many[fmt.Sprintf("r%d", i)] = fleet.Counters{}
	}
	bad := []nodeReport{
		with(func(v *nodeReport) { v.Status.ActiveSigningKeyID = "key" }),
		with(func(v *nodeReport) { v.Status.LKGSigningKeyID = "key" }),
		with(func(v *nodeReport) { v.Status.SchemaLevels = map[string]uint32{"": 1} }),
		with(func(v *nodeReport) { v.Status.Counters = many }),
		with(func(v *nodeReport) { v.Status.RehashFailures = -1 }),
		with(func(v *nodeReport) { v.Status.Delivery = "somewhere" }),
		with(func(v *nodeReport) { v.Status.Nack = &fleet.NodeNack{Code: "oops"} }),
		with(func(v *nodeReport) { v.Status.Nack = &fleet.NodeNack{Code: codeDigest, Count: -1} }),
	}
	events := []event{
		{Seq: 1 << 40, Kind: "party", NodeID: n.id.NodeID, Code: codeDigest},
		{Seq: 1<<40 + 1, Kind: eventNack, NodeID: n.id.NodeID, Code: "oops"},
		{Seq: 1<<40 + 2, Kind: eventNack, NodeID: n.id.NodeID, Code: codeDigest, Digest: "sha256:x"},
	}
	r.reports(bad, []beatReport{{NodeID: n.id.NodeID, Stream: 1, Counters: many}}, events...)
	if _, ok := leader.s.Node(n.id.NodeID); ok {
		t.Error("the leader took a status that has no form")
	}
	leader.counts(float64(len(bad)+1+len(events)), catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)

	var a reportAnswer
	r.says(kindReport, report{Instance: r.s.instance, Nodes: []json.RawMessage{json.RawMessage(`{"stream":"x"}`), must(json.Marshal(n.connectedAs()))(t)}}, &a)
	leader.counts(float64(len(bad)+2+len(events)), catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)
	if _, ok := leader.s.Node(n.id.NodeID); !ok {
		t.Error("the status beside one that does not decode was dropped")
	}
	// A report that does not name the start of its relay says nothing.
	if r.says(kindReport, report{Nodes: []json.RawMessage{must(json.Marshal(n.connectedAs(func(v *nodeReport) { v.Rev, v.Status.Connected = 2, false })))(t)}}, &a); a.Code != controlstream.CodeNoLeader || !leader.known(n).Connected {
		t.Errorf("a report without an instance: %+v", a)
	}
}

// TestBoundsOfARelaysReport: no number, text or time in a relay's report is greater
// than one that a replica reports. The leader writes the times of a status into its
// records, where one that lies far ahead would outlast the relay.
func TestBoundsOfARelaysReport(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	n, m := d.node(prod), d.node(prod)
	now := d.clk.Now()
	far := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	a := r.reports([]nodeReport{
		n.connectedAs(func(v *nodeReport) {
			v.Interval, v.Opened, v.Seen, v.Connected = math.MaxInt64, math.MaxInt64, math.MinInt64, math.MaxInt64
			v.Status.BinaryVersion = "0.7.0\n"
			v.Status.RehashFailures, v.Status.RehashFailedAt = 3, now.Add(maxAhead+time.Second)
			v.Status.RedeliveredAt = far
			v.Status.Nack = &fleet.NodeNack{Code: codeDigest, Count: 1, Detail: "a\x00" + strings.Repeat("b", 2*controlstream.MaxNackDetail)}
			v.Status.RevokedKeysServed = []fleet.ServedKey{{Issuer: strings.Repeat("i", maxServedText)}, {Issuer: "https://idp.example"}}
		}),
		m.connectedAs(func(v *nodeReport) {
			v.Interval = math.MinInt64
			v.Status.BinaryVersion = "0.7.0"
			v.Status.RehashFailures, v.Status.RehashFailedAt = math.MaxInt, now.Add(maxAhead)
			v.Status.RedeliveredAt = now.Add(maxAhead)
		}),
	}, nil)
	if a.Code != "" {
		t.Fatalf("the leader answers %+v", a)
	}
	st := leader.known(n)
	if !st.Connected || st.BinaryVersion != "" || st.RehashFailures != 0 || !st.RehashFailedAt.IsZero() || !st.RedeliveredAt.IsZero() {
		t.Errorf("the status with times far ahead is %+v", st)
	}
	if st.LastSeen.After(now) || st.ConnectedAt.After(now) {
		t.Errorf("the Node was heard from at %s and connected at %s, after %s", st.LastSeen, st.ConnectedAt, now)
	}
	if len(st.Nack.Detail) != controlstream.MaxNackDetail || strings.Contains(st.Nack.Detail, "\x00") {
		t.Errorf("the detail of the NACK has %d bytes and begins %q", len(st.Nack.Detail), st.Nack.Detail[:2])
	}
	if len(st.RevokedKeysServed) != 1 || !st.RevokedKeysCut {
		t.Errorf("%d revoked keys that it serves, cut %t", len(st.RevokedKeysServed), st.RevokedKeysCut)
	}
	st = leader.known(m)
	if st.BinaryVersion != "0.7.0" || st.RehashFailures != math.MaxInt32 || !st.RehashFailedAt.Equal(now.Add(maxAhead)) || !st.RedeliveredAt.Equal(now.Add(maxAhead)) {
		t.Errorf("the status within the bounds is %+v", st)
	}
	leader.counts(1, catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)
	// The leader judges the silence of a Node by an interval that one is told.
	d.clk.Advance(time.Second)
	waitFor(t, "the Node with no interval to count as silent", func() bool { return !leader.known(m).Connected })
	d.clk.Advance(disconnectAfter(maxInterval))
	waitFor(t, "the Node with the longest interval to count as silent", func() bool { return !leader.known(n).Connected })

	refused := leader.value(catalog.ControlEnrollmentsTotal, resultRejected)
	r.says(kindReport, report{Instance: r.s.instance, Fresh: r.s.freshened.Load(), Refused: math.MaxUint64}, &a)
	leader.counts(refused+maxRefusedTold, catalog.ControlEnrollmentsTotal, resultRejected)
}

// TestReportOfARelayThatLeft: the leader takes of a report what the relay's record
// allows when it acts on it. Without one it takes nothing, and the relay may tell it
// again.
func TestReportOfARelayThatLeft(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	n, m := d.node(prod), d.node(other)
	nodes := []nodeReport{n.connectedAs(), m.connectedAs(func(v *nodeReport) { v.Stream = 2 })}
	taken := func(what string, want ...bool) {
		t.Helper()
		for i, of := range []*scripted{n, m} {
			if _, ok := leader.s.Node(of.id.NodeID); ok != want[i] {
				t.Errorf("%s: the leader knows the Node of %s: %t", what, of.id.Cluster, ok)
			}
		}
	}
	d.dismiss(r)
	if a := r.reports(nodes, nil); a.Code != controlstream.CodeNoLeader || !strings.Contains(a.Detail, "not on record") {
		t.Errorf("a relay without a record is answered %+v", a)
	}
	taken("without a record", false, false)
	d.enlist(r, prod)
	change := func() {
		leader.store.before.Store(nil)
		d.enlist(r, other)
	}
	leader.store.before.Store(&change)
	if a := r.reports(nodes, nil); a.Code != "" {
		t.Errorf("a relay of other Clusters now is answered %+v", a)
	}
	taken("its Clusters changed while the report was on its way", false, true)
	leader.counts(2, catalog.ControlFeedDroppedTotal, catalog.FeedDropReport)
}

// TestClusterThatARelayLoses: once the record of a regional relay lacks a Cluster, the
// relay ends the streams of that Cluster's Nodes and takes no new one, both in the way
// that leaves a Node its identity. For the leader they are at the relay no more, whatever
// the relay says of them. A Node of the relay's other Cluster notices nothing. With the
// Cluster on its record again the relay serves its Nodes as before, without a restart.
func TestClusterThatARelayLoses(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod, other}}})
	leader, r := d.replicas[0], d.replicas[1]
	revision := d.revision(upstream("orders", "v1", 10))
	goes, l := d.runningIn(prod, r, d.deliver(prod, revision))
	stays, m := d.runningIn(other, r, d.deliver(other, revision))
	at := func(n *scripted, what string, holds *replica, connected bool) {
		t.Helper()
		d.hears(n, what, func(st fleet.NodeStatus) bool { return st.Replica == holds.id && st.Connected == connected })
	}
	at(goes, "the Node that goes", r, true)
	at(stays, "the Node that stays", r, true)

	d.enlist(r, other)
	l.refused(controlstream.CodeNoLeader)
	goes.open(r).refused(controlstream.CodeNoLeader)
	if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); code(err) != controlstream.CodeNoLeader {
		t.Errorf("a new Node of the Cluster enrolls: %v", err)
	}
	d.pass(1, m)
	at(goes, "the Node that went", r, false)
	if st := leader.known(stays); st.Replica != r.id || !st.Connected {
		t.Errorf("the leader knows the Node of the other Cluster as %+v", st)
	}
	l = goes.open(leader)
	at(goes, "the Node at a replica", leader, true)
	l.quiet()

	d.enlist(r, other, prod)
	d.clk.Advance(time.Second)
	back := goes.open(r)
	at(goes, "the Node at the relay again", r, true)
	back.quiet()
	m.quiet()
}

// renews sends the leader the renewal of a Node as the replica passes it on, which a
// relay that somebody took over words as it likes.
func (r *replica) renews(n *scripted, csr []byte, proof *signed.Envelope) renewAnswer {
	r.d.t.Helper()
	var a renewAnswer
	r.says(kindRenew, renewRequest{Certificate: n.cert.Leaf.Raw, CSR: csr, Proof: proof, Source: sourceA}, &a)
	return a
}

// TestRenewThroughARelay: a Node renews its certificate at a regional relay as at a
// replica, and the audit log names the relay beside the Node's address.
func TestRenewThroughARelay(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	r := d.replicas[1]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	first, key := n.cert, newKey(t)
	l.askRenewal(key)
	n.cert = l.renewed(key)
	l.quiet()
	n.open(r).quiet()
	if got := d.record(n.id.NodeID).Serials; !slices.Equal(got, []string{serial(first), serial(n.cert)}) {
		t.Errorf("the record holds %v", got)
	}
	entries := d.audits(audit.ActionNodeEnrolled)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Source, "127.0.0.1:") || !strings.HasSuffix(entries[0].Source, " through regional relay "+string(r.id)) {
		t.Errorf("audited %+v", entries)
	}
	if got := d.leader.value(catalog.ControlFeedDroppedTotal, catalog.FeedDropRenew); got != 0 {
		t.Errorf("%v of the relay's requests were dropped", got)
	}
}

// TestRenewOutsideOfARelaysClusters: the leader renews a certificate that a relay
// passes on only when both the Cluster that it names and the one of the Node's record
// are the relay's. The Node keeps its identity, and the record stays as it is.
func TestRenewOutsideOfARelaysClusters(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	enrolledIn := func(n *scripted, cluster string) *scripted {
		rec := n.recordFor(n.cert)
		rec.Cluster = cluster
		d.put(fleet.BucketNodes, n.id.NodeID, rec)
		return n
	}
	nodes := map[string]*scripted{
		"a Node of another Cluster":               d.node(other),
		"a certificate of another Cluster":        enrolledIn(d.stranger(other), prod),
		"a record that names another Cluster now": enrolledIn(d.stranger(prod), other),
	}
	for name, n := range nodes {
		before, csr := d.record(n.id.NodeID), must(nodecert.Request(newKey(t)))(t)
		a := r.renews(n, csr, provenBy(t, n.key, csr, d.clk.Now()))
		if a.Code != controlstream.CodeNoLeader || len(a.Chain) != 0 || strings.Contains(a.Detail, other) {
			t.Errorf("%s: %+v with a chain of %d", name, a.refusal, len(a.Chain))
		}
		if got := d.record(n.id.NodeID); !reflect.DeepEqual(got, before) {
			t.Errorf("%s: the record is %+v, was %+v", name, got, before)
		}
	}
	leader.counts(float64(len(nodes)), catalog.ControlFeedDroppedTotal, catalog.FeedDropRenew)
	if got := len(d.audits(audit.ActionNodeEnrolled)); got != 0 {
		t.Errorf("%d renewals are in the audit log", got)
	}
}

// TestRenewOfARelayThatLeft: what the record of a relay says when the renewal commits
// counts, also when it changed while the request ran.
func TestRenewOfARelayThatLeft(t *testing.T) {
	for name, change := range map[string]func(d *deployment, r *replica){
		"removed":               func(d *deployment, r *replica) { d.dismiss(r) },
		"of other Clusters now": func(d *deployment, r *replica) { d.enlist(r, other) },
	} {
		t.Run(name, func(t *testing.T) {
			d := deploy(t, options{relays: [][]string{{prod}}})
			leader, r, n := d.replicas[0], d.replicas[1], d.node(prod)
			csr := must(nodecert.Request(newKey(t)))(t)
			proof := provenBy(t, n.key, csr, d.clk.Now())
			between := func() { change(d, r) }
			leader.store.between.Store(&between)
			for _, when := range []string{"while the request runs", "before it"} {
				if a := r.renews(n, csr, proof); a.Code != controlstream.CodeNoLeader || len(d.record(n.id.NodeID).Serials) != 1 {
					t.Errorf("the relay changed %s: %+v, the record holds %v", when, a.refusal, d.record(n.id.NodeID).Serials)
				}
			}
			if leader.store.between.Load() != nil {
				t.Error("no entry was proposed")
			}
			d.enlist(r, prod)
			if a := r.renews(n, csr, proof); a.Code != "" {
				t.Errorf("once the relay is on record: %+v", a.refusal)
			}
		})
	}
}

// TestRetirementThroughARelay: the record that retires the deployment counts whoever
// brings it, as the trust root signed it. The audit log names the relay, and the Node
// only when it is one of the relay's Clusters.
func TestRetirementThroughARelay(t *testing.T) {
	for _, tt := range []struct {
		name, cluster string
		actor         func(r *replica, n *scripted) audit.Actor
	}{
		{"a Node of the relay", prod, func(_ *replica, n *scripted) audit.Actor {
			return audit.Actor{Kind: audit.ActorNode, Name: n.id.NodeID}
		}},
		{"a Node of another Cluster", other, func(r *replica, _ *scripted) audit.Actor {
			return audit.Actor{Kind: audit.ActorRelay, Name: string(r.id)}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := deploy(t, options{relays: [][]string{{prod}}})
			r, n := d.replicas[1], d.node(tt.cluster)
			ask := func(rec signed.Envelope) (a refusal) {
				r.says(kindRetired, presented{Record: rec, NodeID: n.id.NodeID, Source: sourceA}, &a)
				return a
			}
			if a := ask(d.retirement(newKey(t), d.epoch, d.serverCA())); a.Code != controlstream.CodeIdentity {
				t.Errorf("a record of another root: %+v", a)
			}
			d.dismiss(r)
			if a := ask(d.own()); a.Code != controlstream.CodeNoLeader {
				t.Errorf("a relay without a record: %+v", a)
			}
			d.enlist(r, prod)
			leaves := func() { d.dismiss(r) }
			d.leader.store.between.Store(&leaves)
			if a := ask(d.own()); a.Code != controlstream.CodeNoLeader {
				t.Errorf("a relay that is removed meanwhile: %+v", a)
			}
			if _, ok := d.committed(); ok {
				t.Fatal("the record of a relay that left is committed")
			}
			d.enlist(r, prod)
			if a := ask(d.own()); a.Code != "" {
				t.Errorf("the deployment's record: %+v", a)
			}
			entries := d.audits(audit.ActionTrustPolicyChanged)
			if len(entries) != 1 || entries[0].Actor != tt.actor(r, n) || entries[0].Source != sourceA+" through regional relay "+string(r.id) {
				t.Errorf("audited %+v", entries)
			}
			if _, ok := d.committed(); !ok {
				t.Error("the record is not committed")
			}
		})
	}
}

// TestRelayRetires: a Node behind a relay that presents the record ends the service of
// the relay and of the whole deployment.
func TestRelayRetires(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	r := d.replicas[1]
	d.node(prod).presents(r, d.own()).refused(controlstream.CodeNoLeader)
	waitFor(t, "the record to commit", func() bool { _, ok := d.committed(); return ok })
	for _, at := range d.replicas {
		at.stopped()
	}
}

// recorded reports whether a Node has a record.
func (d *deployment) recorded(id string) (ok bool) {
	d.t.Helper()
	var err error
	d.view(func(v controlstore.View) { _, _, ok, err = fleet.Get[fleet.Node](v, fleet.BucketNodes, id) })
	if err != nil {
		d.t.Fatal(err)
	}
	return ok
}
