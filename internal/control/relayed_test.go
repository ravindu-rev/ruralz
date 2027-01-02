// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// lab is a Cluster of another Environment than shop.
const lab = "lab-eu"

// defineLab defines the Cluster lab.
func (n *node) defineLab(t *testing.T) {
	t.Helper()
	n.commit(t, controlstore.Proposal{Ops: []controlstore.Op{
		record(t, fleet.BucketClusters, lab, fleet.Cluster{Name: lab, Spec: v1alpha1.ClusterSpec{Environment: "test"}, At: n.h.clk.Now()}),
	}})
}

// renew asks for the Node's next certificate over its stream and returns the answer.
func (g *gateway) renew(s controlstream.ClientStream) *controlv1.RenewResponse {
	g.t.Helper()
	csr, err := nodecert.Request(p256(g.t))
	if err != nil {
		g.t.Fatal(err)
	}
	proof, err := signed.Sign(g.t.Context(), signed.KeySigner{Key: g.key}, signed.RenewalProofOf(csr, g.h.clk.Now()))
	if err != nil {
		g.t.Fatal(err)
	}
	g.send(s, &controlv1.StreamRequest{Message: &controlv1.StreamRequest_RenewRequest{RenewRequest: &controlv1.RenewRequest{Csr: csr, Proof: controlstream.Signed(proof)}}})
	return g.next(s).GetRenewResponse()
}

// meddling keys, in the context of a request to the leader, a func() that runs right
// before the first entry that the leader proposes for it.
type meddling struct{}

// meddled is a Control Store that runs it.
type meddled struct{ controlstore.Replica }

func (s meddled) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if meddle, ok := ctx.Value(meddling{}).(func()); ok {
		meddle()
	}
	return s.Replica.Propose(ctx, p)
}

// Who sends a request of a regional relay: the relay itself, and others that send the
// same.
const (
	byItself    = "the relay of the Cluster"
	byStranger  = "a relay without a record"
	byRemoved   = "one that is removed while the request runs"
	byMoved     = "one that loses the Cluster while the request runs"
	byElsewhere = "one of another Cluster"
)

// requests are what the leader answers the first request of each status-forwarding
// kind that a regional relay sends. Before the relay gets its answer, others send the
// same request.
type requests struct {
	t      *testing.T
	leader *node
	// commits are the kinds for which the leader commits an entry.
	commits []string
	mu      sync.Mutex
	// others counts the relays that the test made up.
	others int
	// took says by kind and by sender what the leader took.
	took map[string]map[string]string
}

// wrap has a leader answer the others first.
func (r *requests) wrap(answer controlstore.StatusHandler) controlstore.StatusHandler {
	return func(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
		if from.Role != controlstore.RoleRelay || !r.first(ctx, answer, from, kind, payload) {
			return answer(ctx, from, kind, payload)
		}
		took := map[string]string{}
		for _, who := range []string{byStranger, byRemoved, byMoved, byElsewhere} {
			if (who == byRemoved || who == byMoved) && !slices.Contains(r.commits, kind) {
				continue
			}
			r.mu.Lock()
			r.others++
			id := relayID(r.others)
			r.mu.Unlock()
			took[who] = r.other(ctx, answer, who, id, kind, payload)
		}
		out, err := answer(ctx, from, kind, payload)
		took[byItself] = r.taken(kind, payload, out, err)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.took[kind] = took
		return out, err
	}
}

// first reports whether a request is the first one of its kind that holds something:
// a report names a Node, and there are marks for the relay.
func (r *requests) first(ctx context.Context, answer controlstore.StatusHandler, from controlstore.PeerIdentity, kind string, payload json.RawMessage) bool {
	switch kind {
	case "nodeReport":
		if len(reported(payload)) == 0 {
			return false
		}
	case revocation.StatusMarks:
		if out, err := answer(ctx, from, kind, payload); err != nil || r.taken(kind, payload, out, err) == "" {
			return false
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, seen := r.took[kind]; seen {
		return false
	}
	r.took[kind] = nil
	return true
}

// other sends the request as another relay, and returns what the leader took of it.
func (r *requests) other(ctx context.Context, answer controlstore.StatusHandler, who, id, kind string, payload json.RawMessage) string {
	admin := context.WithoutCancel(ctx) // What an admin does goes on without the request.
	rec := func(cluster string) {
		relay := controlstore.Relay{ServerID: controlstore.ServerID(id), Address: "relay.test:8091", Clusters: []string{cluster}, JoinedAt: r.leader.h.clk.Now()}
		op, err := fleet.Put(controlstore.BucketRelays, id, relay, controlstore.Cond{})
		if err == nil {
			_, err = r.leader.r.store.Propose(admin, controlstore.Proposal{Ops: []controlstore.Op{op}})
		}
		if err != nil {
			r.t.Errorf("the record of %s: %v", who, err)
		}
	}
	meddled := false
	switch who {
	case byRemoved, byMoved:
		rec(shop)
		ctx = context.WithValue(ctx, meddling{}, sync.OnceFunc(func() {
			if meddled = true; who == byMoved {
				rec(lab)
				return
			}
			if err := r.leader.removeRelay(admin, id); err != nil {
				r.t.Errorf("remove the relay: %v", err)
			}
		}))
		defer func() {
			if !meddled {
				r.t.Errorf("the leader commits nothing for the request %s of %s", kind, who)
			}
		}()
	case byElsewhere:
		rec(lab)
	}
	out, err := answer(ctx, controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: controlstore.ServerID(id)}, kind, payload)
	return r.taken(kind, payload, out, err)
}

// reported returns the Nodes that a report names.
func reported(payload json.RawMessage) []string {
	var r struct {
		Nodes []struct {
			Status fleet.NodeStatus `json:"status"`
		} `json:"nodes"`
	}
	if json.Unmarshal(payload, &r) != nil {
		return nil
	}
	var ids []string
	for _, n := range r.Nodes {
		ids = append(ids, n.Status.NodeID)
	}
	return ids
}

// taken returns what the leader took of a request, by its answer: "taken", the code of
// a refusal, and "" for a request without an effect. Of marks it names the Clusters.
func (r *requests) taken(kind string, payload, out json.RawMessage, err error) string {
	if code, _ := errcode.CodeOf(err); err != nil {
		return code
	}
	var answered struct {
		Code string `json:"code"`
	}
	if len(out) > 0 {
		if err := json.Unmarshal(out, &answered); err != nil {
			return err.Error()
		}
	}
	if answered.Code != "" {
		return answered.Code
	}
	switch kind {
	case "nodeReport":
		for _, id := range reported(payload) {
			if st, ok := r.leader.r.nodes.Node(id); !ok || !st.Connected {
				return ""
			}
		}
		return "taken"
	case revocation.StatusMarks:
		var a struct {
			Marks []signed.Envelope `json:"marks"`
		}
		err := json.Unmarshal(out, &a)
		var of []string
		for _, env := range a.Marks {
			var m signed.HighWaterMark
			err = errors.Join(err, json.Unmarshal(env.Payload, &m))
			of = append(of, m.Cluster)
		}
		if err != nil {
			return err.Error()
		}
		return strings.Join(of, " ")
	default:
		return "taken"
	}
}

// TestWhatARelaySendsTheLeader: of each status-forwarding kind that a replica knows
// the leader takes from a regional relay what is of the relay's Clusters, by the
// record of the relay as it is when the leader acts, and the other kinds from a
// replica alone. A kind without a row here fails the test, as somebody has to decide
// first what of it a relay may send.
func TestWhatARelaySendsTheLeader(t *testing.T) {
	h := newRegion(t)
	sent := &requests{t: t, commits: []string{"nodeEnroll", "nodeRenew", "nodeRetired"}, took: map[string]map[string]string{}}
	h.onStatus(sent.wrap)
	onStatus := h.tweak
	h.tweak = func(o *Options) {
		onStatus(o)
		o.store = func(s controlstore.Replica) controlstore.Replica { return meddled{s} }
	}
	leader, b, _, retirement := h.retirable(t)
	sent.leader = leader
	leader.defineLab(t)

	relay := h.relay(t, leader, "", shop)
	g := h.enrolled(t, relay, b.c.mint(bearer(b.adminToken)))
	s := g.open(relay)
	if resp := g.renew(s); resp.GetError() != nil {
		t.Errorf("the renewal through the relay: %v", resp.GetError())
	}
	seen := func(kind string) bool {
		sent.mu.Lock()
		defer sent.mu.Unlock()
		return sent.took[kind] != nil
	}
	waitFor(t, "a report and a request for marks", func() bool {
		if seen("nodeReport") && seen(revocation.StatusMarks) {
			return true
		}
		h.walk(raft5s())
		_ = g.beat(s)
		return false
	})
	kinds := leader.r.statusKinds()
	for kind, k := range kinds {
		if !k.Relays {
			if _, err := relay.r.store.SendStatus(t.Context(), kind, json.RawMessage(`{}`)); err == nil {
				t.Errorf("the leader takes %q from a relay", kind)
			}
		}
	}
	if err := g.present(relay, retirement); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a Hello with the retirement record ended with %v", err)
	}
	waitFor(t, "the retirement record to reach the leader", func() bool { return seen("nodeRetired") })

	// The answer to a Node that is not the relay's to speak for leaves the Node what it
	// has, and it asks at another address.
	const ask = controlstream.CodeNoLeader
	replicasAlone := map[string]string{byStranger: join.CodeRefused, byElsewhere: join.CodeRefused, byItself: join.CodeRefused}
	want := map[string]map[string]string{
		// The record changes while it signs in TestCertificatesWhileARelayLeaves.
		statusCertificates:   {byStranger: join.CodeRefused, byElsewhere: join.CodeRefused, byItself: "taken"},
		statusConfigApplied:  replicasAlone,
		join.StatusRelayJoin: replicasAlone,
		"nodeEnroll":         {byStranger: ask, byRemoved: ask, byMoved: ask, byElsewhere: ask, byItself: "taken"},
		"nodeRenew":          {byStranger: ask, byRemoved: ask, byMoved: ask, byElsewhere: ask, byItself: "taken"},
		// The record changes before the leader takes the report in
		// TestReportOfARelayThatLeft of the Control Stream.
		"nodeReport": {byStranger: ask, byElsewhere: "", byItself: "taken"},
		// The trust root signed the record, so it counts whoever brings it: the first
		// one that the leader takes ends the deployment. TestRetirementThroughARelay of
		// the Control Stream has the relay of the Cluster.
		"nodeRetired": {byStranger: ask, byRemoved: ask, byMoved: "taken"},
		// The marks and the relay's record are read at once.
		revocation.StatusMarks: {byStranger: "", byElsewhere: lab, byItself: shop},
	}
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		if want[kind] == nil {
			t.Errorf("no row says what the leader takes of %q from a regional relay", kind)
		}
	}
	sent.mu.Lock()
	defer sent.mu.Unlock()
	for kind, senders := range want {
		if _, known := kinds[kind]; !known {
			t.Errorf("no service has the kind %q", kind)
		}
		for who, took := range senders {
			if got, sent := sent.took[kind][who]; !sent || got != took {
				t.Errorf("of %q from %s the leader took %q (sent: %v), want %q", kind, who, got, sent, took)
			}
		}
	}
	// A relay that does not serve the Node's Cluster cannot name the Node.
	if got := leader.retirementAudits(); len(got) != 1 || got[0].Actor.Kind != audit.ActorRelay || got[0].Actor.Name == relay.r.id || strings.Contains(got[0].Target, g.id) {
		t.Errorf("the retirement is audited as %+v", got)
	}
}

// watchedKeys is the custody of the CA keys, which runs a func() before each signature.
type watchedKeys struct {
	pki.Keys
	before func()
}

func (s watchedKeys) PrivateKey(purpose, id string) (*ecdsa.PrivateKey, bool, error) {
	s.before()
	return s.Keys.PrivateKey(purpose, id)
}

// putRelay puts a regional relay with these Clusters on record.
func (n *node) putRelay(t *testing.T, id, address string, clusters ...string) {
	t.Helper()
	relay := controlstore.Relay{ServerID: controlstore.ServerID(id), Address: address, Clusters: clusters, JoinedAt: n.h.clk.Now()}
	n.commit(t, controlstore.Proposal{Ops: []controlstore.Op{record(t, controlstore.BucketRelays, id, relay)}})
}

// removeRelay removes a regional relay.
func (n *node) removeRelay(ctx context.Context, id string) error {
	entry, err := audit.Entry{
		Time: n.h.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: n.r.id}, Action: audit.ActionReplicaRemoved, Target: id, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return err
	}
	return n.r.store.RemoveRelay(ctx, controlstore.ServerID(id), entry)
}

// relayID returns the server ID of the i-th relay that a test makes up.
func relayID(i int) string { return fmt.Sprintf("01JRE1AY%018d", i) }

// TestCertificatesOfARelay: the leader certifies a regional relay by its record alone.
// The peer certificate names the relay and nothing else, and only dials; that of 8091
// names the host that the relay's Nodes dial, the relay and the Clusters that it asked
// for. The leader refuses what the record does not have.
func TestCertificatesOfARelay(t *testing.T) {
	h := newRegion(t)
	leader := h.firstServe("")
	id := relayID(1)
	leader.putRelay(t, id, "relay.ap-south.example.com:8091", lab, shop)
	csr, err := replicadir.Dir{Root: t.TempDir()}.CSR(replicadir.Server)
	if err != nil {
		t.Fatal(err)
	}
	a, err := leader.r.issueRelay(id, certificatesRequest{Peer: csr, Server: csr, Clusters: []string{shop}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		chain  [][]byte
		hosts  []string
		uris   []string
		usages []x509.ExtKeyUsage
	}{
		"8092": {a.Peer, nil, []string{"urn:ruralz:relay:" + id}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		"8091": {a.Server, []string{"relay.ap-south.example.com"}, []string{"urn:ruralz:relay:" + id, "urn:ruralz:cluster:" + shop}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}},
	} {
		if len(tc.chain) != 2 {
			t.Fatalf("%s: a chain of %d", name, len(tc.chain))
		}
		leaf, err := x509.ParseCertificate(tc.chain[0])
		if err != nil {
			t.Fatal(err)
		}
		var uris []string
		for _, u := range leaf.URIs {
			uris = append(uris, u.String())
		}
		if !slices.Equal(leaf.DNSNames, tc.hosts) || len(leaf.IPAddresses) != 0 || !slices.Equal(uris, tc.uris) || !slices.Equal(leaf.ExtKeyUsage, tc.usages) {
			t.Errorf("the certificate for %s names %v, %v and %v for %v, want %v and %v for %v", name, leaf.DNSNames, leaf.IPAddresses, uris, leaf.ExtKeyUsage, tc.hosts, tc.uris, tc.usages)
		}
	}
	for name, tc := range map[string]struct {
		id   string
		req  certificatesRequest
		want string
	}{
		"a relay without a record":    {relayID(2), certificatesRequest{Peer: csr}, "no regional relay"},
		"a member":                    {leader.r.id, certificatesRequest{Peer: csr}, "no regional relay"},
		"a certificate of 8090":       {id, certificatesRequest{Peer: csr, API: csr}, "neither 8090 nor 8093"},
		"a certificate of 8093":       {id, certificatesRequest{Webhook: csr}, "neither 8090 nor 8093"},
		"no Cluster":                  {id, certificatesRequest{Server: csr}, "serves 1 to 100 Clusters, not 0"},
		"a Cluster twice":             {id, certificatesRequest{Server: csr, Clusters: []string{shop, shop}}, "named twice"},
		"a Cluster of another record": {id, certificatesRequest{Server: csr, Clusters: []string{shop, "store-us"}}, "may not serve Cluster store-us"},
	} {
		got, err := leader.r.issueRelay(tc.id, tc.req)
		if !coded(err, join.CodeRefused) || !strings.Contains(err.Error(), tc.want) || got.Peer != nil || got.Server != nil {
			t.Errorf("%s: %v, want %s that says %q and no certificate", name, err, join.CodeRefused, tc.want)
		}
	}
}

// TestCertificatesWhileARelayLeaves: a relay gets no certificate that the leader
// signed after the relay was removed, or after it lost a Cluster that the certificate
// names.
func TestCertificatesWhileARelayLeaves(t *testing.T) {
	h := newRegion(t)
	leader := h.firstServe("")
	csr, err := replicadir.Dir{Root: t.TempDir()}.CSR(replicadir.Server)
	if err != nil {
		t.Fatal(err)
	}
	const address = "127.0.0.1:8091"
	for i, tc := range []struct {
		name   string
		change func(id string)
		want   string
	}{
		{"a relay that is removed", func(id string) {
			if err := leader.removeRelay(t.Context(), id); err != nil {
				t.Error(err)
			}
		}, "no regional relay"},
		{"a relay that loses the Cluster", func(id string) { leader.putRelay(t, id, address, lab) }, "may not serve Cluster " + shop},
		{"a relay that loses another Cluster", func(id string) { leader.putRelay(t, id, address, shop) }, ""},
	} {
		for what, req := range map[string]certificatesRequest{
			"8091": {Server: csr, Clusters: []string{shop}}, "both": {Peer: csr, Server: csr, Clusters: []string{shop}},
		} {
			id := relayID(10*i + len(what))
			leader.putRelay(t, id, address, lab, shop)
			changed := false
			during := watchedKeys{leader.r.keys, func() {
				if !changed {
					changed = true
					tc.change(id)
				}
			}}
			r := &replica{store: leader.r.store, ca: pki.New(leader.r.store, during, h.clk, leader.r.id)}
			a, err := r.issueRelay(id, req)
			switch {
			case !changed:
				t.Errorf("%s, %s: nothing was signed", tc.name, what)
			case tc.want == "" && (err != nil || len(a.Server) != 2):
				t.Errorf("%s, %s: %v, want the certificates", tc.name, what, err)
			case tc.want != "" && (!coded(err, join.CodeRefused) || !strings.Contains(err.Error(), tc.want) || a.Server != nil || a.Peer != nil):
				t.Errorf("%s, %s: %v, want %s that says %q and no certificate", tc.name, what, err, join.CodeRefused, tc.want)
			}
		}
	}
}
