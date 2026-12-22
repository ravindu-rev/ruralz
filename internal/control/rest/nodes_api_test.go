// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/stream"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// nodesStart is the time of the Node tests.
func nodesStart() time.Time { return time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC) }

// The Nodes of the tests, the newest last, one in each state and one of
// another Cluster.
const (
	nodeGone  = "01MBG00000000000000000000G"
	nodeStale = "01MBG00000000000000000001E"
	nodeHeld  = "01MBG00000000000000000002H"
	nodeAway  = "01MBG00000000000000000003A"
	nodeSlow  = "01MBG00000000000000000004S"
	nodeWell  = "01MBG00000000000000000005W"
	nodeOther = "01MBG00000000000000000006X"
)

// memoryStore is the test Control Store with nothing of what only a
// replica's has.
type memoryStore struct {
	Store
	m *controlstoretest.Store
}

func (s memoryStore) View(fn func(controlstore.View)) error { return s.m.View(fn) }

// liveNodeStatuses is a leader's view of the Nodes.
type liveNodeStatuses struct {
	fleet.Live
	byID map[string]fleet.NodeStatus
}

func (l liveNodeStatuses) Node(id string) (fleet.NodeStatus, bool) {
	st, ok := l.byID[id]
	return st, ok
}

// enroller is the Control Stream's side of the operations: it records what
// it was asked and revokes in the test store.
type enroller struct {
	m       *controlstoretest.Store
	now     time.Time
	err     error
	minted  []string
	entries []audit.Entry
}

func (e *enroller) note(raw []byte, err error) error {
	if err != nil {
		return err
	}
	var entry audit.Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return err
	}
	e.entries = append(e.entries, entry)
	return nil
}

func (e *enroller) Mint(_ context.Context, m stream.MintRequest) (string, enrolltoken.Token, error) {
	if e.err != nil {
		return "", enrolltoken.Token{}, e.err
	}
	t := enrolltoken.Token{
		ID: "01MBG0000000000000000000T7", Cluster: m.Cluster, Expires: e.now.Add(time.Hour),
		ServerCA: "sha256:" + strings.Repeat("ca", 32), TrustRoot: "sha256:" + strings.Repeat("0f", 32),
	}
	if err := e.note(m.Audit(t)); err != nil {
		return "", enrolltoken.Token{}, err
	}
	e.minted = append(e.minted, m.Cluster)
	return "rznode1.secret", t, nil
}

func (e *enroller) Revoke(ctx context.Context, id string, entry func(fleet.Node) ([]byte, error)) (fleet.Node, error) {
	var n fleet.Node
	if err := e.m.View(func(v controlstore.View) { n, _, _, _ = fleet.Get[fleet.Node](v, fleet.BucketNodes, id) }); err != nil {
		return fleet.Node{}, err
	}
	n.RevokedAt = e.now
	put, err := fleet.Put(fleet.BucketNodes, id, n, controlstore.Cond{})
	if err != nil {
		return fleet.Node{}, err
	}
	if _, err := e.m.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{put}}); err != nil {
		return fleet.Node{}, err
	}
	return n, e.note(entry(n))
}

// nodeAPI serves the Node operations over a test Control Store.
type nodeAPI struct {
	s *Server
	m *controlstoretest.Store
	e *enroller
}

// newNodeAPI returns the operations over two Clusters of one Environment
// and one of another, with a Node in each state.
func newNodeAPI(t *testing.T) *nodeAPI {
	t.Helper()
	clk := clocktest.New(nodesStart())
	a := &nodeAPI{m: controlstoretest.New(clk)}
	a.e = &enroller{m: a.m, now: nodesStart()}
	digest := controlstore.Sum([]byte("revision"))
	epoch := uint64(nodesStart().Add(-24 * time.Hour).UnixNano()) //nolint:gosec // G115: positive.
	live := liveNodeStatuses{byID: map[string]fleet.NodeStatus{}}
	var ops []controlstore.Op
	put := func(bucket, key string, rec any) {
		op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, op)
	}
	for name, env := range map[string]string{"shop-eu": "prod", "shop-us": "prod", "lab": "dev"} {
		put(fleet.BucketClusters, name, fleet.Cluster{Name: name, Spec: v1alpha1.ClusterSpec{Environment: env}, At: nodesStart()})
	}
	for _, id := range []string{nodeGone, nodeStale, nodeHeld, nodeAway, nodeSlow, nodeWell, nodeOther} {
		n := fleet.Node{
			ID: id, Cluster: "shop-eu", Environment: "prod", Admission: "01MBG0000000000000000000T0", EnrolledAt: nodesStart().Add(-48 * time.Hour),
			Serials: []string{"0a"}, NotAfter: nodesStart().Add(28 * 24 * time.Hour),
		}
		st := fleet.NodeStatus{
			NodeID: id, Cluster: "shop-eu", Replica: "01MBG0000000000000000000R0", Connected: true, ConnectedAt: nodesStart().Add(-time.Hour), LastSeen: nodesStart(),
			BinaryVersion: "0.2.0", SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, Ready: true, ActiveDigest: digest, LKGDigest: digest,
			Delivery: fleet.DeliverySettled, Acked: fleet.AssignmentRef{Epoch: epoch, Seq: 4, Digest: digest},
		}
		switch id {
		case nodeGone:
			n.RevokedAt = nodesStart().Add(-time.Minute)
		case nodeStale:
			n.NotAfter = nodesStart()
		case nodeAway:
			st.Connected = false
		case nodeSlow:
			st.Delivery = fleet.DeliveryLagging
		case nodeOther:
			n.Cluster, n.Environment, st.Cluster = "lab", "dev", "lab"
		}
		put(fleet.BucketNodes, id, n)
		if id != nodeGone && id != nodeStale {
			live.byID[id] = st
		}
	}
	a.commit(t, ops...)
	a.s = &Server{o: Options{Store: memoryStore{m: a.m}, Clock: clk, Logger: discard(), Live: live, Nodes: a.e}}
	return a
}

// commit commits ops.
func (a *nodeAPI) commit(t *testing.T, ops ...controlstore.Op) {
	t.Helper()
	if _, err := a.m.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
}

// grants returns a user with one role, globally or as scope says.
func grants(role string, scope access.Scope) access.Principal {
	return access.Principal{Kind: access.KindSession, User: "ana", Grants: []access.Grant{{Role: role, Scope: scope}}}
}

// inCluster is the scope of one Cluster.
func inCluster(name string) access.Scope {
	return access.Scope{Kind: access.ScopeCluster, Name: name}
}

// call sends a request by a principal through the operation's route, past
// authentication.
func (a *nodeAPI) call(t *testing.T, p access.Principal, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	for _, op := range nodesResource().operations {
		mux.HandleFunc(op.Method+" "+op.Path, func(w http.ResponseWriter, r *http.Request) {
			req := &request{r: r, op: op, principal: p, source: "192.0.2.7:5000", id: "rid"}
			err := a.s.authorize(r.Context(), req)
			if err == nil {
				err = nodesResource().handlers(a.s)[op.Name](w, req)
			}
			if err != nil {
				a.s.problem(w, "rid", 0, err)
			}
		})
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body)))
	return rec
}

// refusedWith returns the status and code of a problem document.
func refusedWith(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("%v in %s", err, rec.Body)
	}
	return fmt.Sprintf("%d %s", rec.Code, doc.Code)
}

// TestNodesList: the list holds the Nodes of the Clusters a principal may
// read, newest first and in pages, and of one Cluster or state on request.
func TestNodesList(t *testing.T) {
	a := newNodeAPI(t)
	quarantine(t, a, fleet.Delivery{Target: 4}, 4)
	viewer := grants(access.RoleViewer, access.Global())
	for _, tc := range []struct {
		name, query string
		by          access.Principal
		want        []string
		next        string
	}{
		{"all", "", viewer, []string{nodeOther, nodeWell, nodeSlow, nodeAway, nodeHeld, nodeStale, nodeGone}, ""},
		{"a page", "?limit=2", viewer, []string{nodeOther, nodeWell}, nodeWell},
		{"the page after it", "?limit=5&cursor=" + nodeWell, viewer, []string{nodeSlow, nodeAway, nodeHeld, nodeStale, nodeGone}, ""},
		{"one Cluster", "?cluster=lab", viewer, []string{nodeOther}, ""},
		{"a Cluster without Nodes", "?cluster=shop-us", viewer, []string{}, ""},
		{"revoked", "?state=revoked", viewer, []string{nodeGone}, ""},
		{"expired", "?state=expired", viewer, []string{nodeStale}, ""},
		{"quarantined", "?state=quarantined", viewer, []string{nodeHeld}, ""},
		{"disconnected", "?state=disconnected", viewer, []string{nodeAway}, ""},
		{"lagging", "?state=lagging", viewer, []string{nodeSlow}, ""},
		{"connected", "?state=connected", viewer, []string{nodeOther, nodeWell}, ""},
		{"connected of one Cluster", "?state=connected&cluster=shop-eu", viewer, []string{nodeWell}, ""},
		{"a reader of one Cluster", "", grants(access.RoleViewer, inCluster("lab")), []string{nodeOther}, ""},
		{"a reader of one Cluster asking for another", "?cluster=shop-eu", grants(access.RoleViewer, inCluster("lab")), []string{}, ""},
		{"a reader of one Environment", "?limit=1", grants(access.RoleOperator, access.Scope{Kind: access.ScopeEnvironment, Name: "prod"}), []string{nodeWell}, nodeWell},
	} {
		rec := a.call(t, tc.by, http.MethodGet, "/api/v1/nodes"+tc.query, "")
		var page nodePage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || page.Nodes == nil {
			t.Errorf("%s: %d %s, %v", tc.name, rec.Code, rec.Body, err)
			continue
		}
		got := []string{}
		for _, n := range page.Nodes {
			got = append(got, n.NodeID)
		}
		if !slices.Equal(got, tc.want) || page.Next != tc.next {
			t.Errorf("%s: %v, next %q; want %v, %q", tc.name, got, page.Next, tc.want, tc.next)
		}
	}
	for query, want := range map[string]string{"?state=lost": "400 RZ-CP-025", "?limit=0": "400 RZ-CP-025"} {
		if got := refusedWith(t, a.call(t, viewer, http.MethodGet, "/api/v1/nodes"+query, "")); got != want {
			t.Errorf("%s = %s, want %s", query, got, want)
		}
	}
	if got := refusedWith(t, a.call(t, access.Principal{Kind: access.KindSession, User: "ana"}, http.MethodGet, "/api/v1/nodes", "")); got != "403 RZ-CP-007" {
		t.Errorf("a user without a role = %s", got)
	}
}

// quarantine puts nodeHeld in quarantine up to assignment seq of the
// epoch and serves shop-eu the delivery d.
func quarantine(t *testing.T, a *nodeAPI, d fleet.Delivery, seq uint64) {
	t.Helper()
	d.Cluster, d.Environment = "shop-eu", "prod"
	var epoch uint64
	if err := a.m.View(func(v controlstore.View) { epoch = v.Epoch() }); err != nil {
		t.Fatal(err)
	}
	if epoch == 0 {
		epoch = uint64(nodesStart().UnixNano()) //nolint:gosec // G115: positive.
		a.commit(t, controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: epoch, Epoch: epoch, Signed: []byte("{}")}})
	}
	d.Epoch = epoch
	delivery, err := fleet.Put(fleet.BucketDeliveries, "shop-eu", d, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	held, err := fleet.Put(fleet.BucketQuarantine, fleet.Key("shop-eu", nodeHeld), fleet.Quarantine{
		NodeID: nodeHeld, Cluster: "shop-eu", Epoch: epoch, Seq: seq, Reason: fleet.QuarantineNack, Detail: "it refused", At: nodesStart(), By: "ana",
	}, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	a.commit(t, delivery, held)
}

// TestNodeQuarantine: a Node counts as quarantined while its quarantine
// holds what its Cluster is served, the Base of a Rollout under way
// included, and no longer once a later assignment released it.
func TestNodeQuarantine(t *testing.T) {
	plan := controlstore.Sum([]byte("plan"))
	for _, tc := range []struct {
		name string
		d    fleet.Delivery
		seq  uint64
		held bool
	}{
		{"the assignment", fleet.Delivery{Target: 4, Base: 3}, 4, true},
		{"an assignment before it", fleet.Delivery{Target: 4, Base: 3}, 3, false},
		{"the Base of a Rollout", fleet.Delivery{Target: 4, Base: 3, Plan: plan, Batches: 2}, 3, true},
		{"what came before a first Rollout", fleet.Delivery{Target: 4, Plan: plan, Batches: 2}, 3, false},
		{"an older assignment than either", fleet.Delivery{Target: 4, Base: 3, Plan: plan, Batches: 2}, 2, false},
	} {
		a := newNodeAPI(t)
		quarantine(t, a, tc.d, tc.seq)
		var got nodeView
		rec := a.call(t, grants(access.RoleViewer, access.Global()), http.MethodGet, "/api/v1/nodes/"+nodeHeld, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want, state := (*quarantineView)(nil), nodeConnected
		if tc.held {
			want, state = &quarantineView{Reason: fleet.QuarantineNack, Detail: "it refused", At: nodesStart(), By: "ana"}, nodeQuarantined
		}
		if got.State != state || !reflect.DeepEqual(got.Quarantine, want) {
			t.Errorf("%s: %s %+v, want %s %+v", tc.name, got.State, got.Quarantine, state, want)
		}
	}
}

// TestNodeHasToEnrollAgain: a Node whose certificate a restore refuses, or
// whose Cluster moved to another Environment, is as expired as one whose
// certificate ran out, though its stream may not have ended yet.
func TestNodeHasToEnrollAgain(t *testing.T) {
	for name, ops := range map[string]func(t *testing.T) controlstore.Op{
		"a restore": func(t *testing.T) controlstore.Op {
			epoch := signed.Time{Time: nodesStart()}
			raw, err := json.Marshal(backup.RestoreRecord{At: nodesStart(), Backup: "backup-1", RetiredStoreEpoch: epoch, StoreEpoch: epoch})
			if err != nil {
				t.Fatal(err)
			}
			return controlstore.Put{Bucket: backup.BucketRecovery, Key: backup.KeyRestore, Value: raw}
		},
		"a moved Cluster": func(t *testing.T) controlstore.Op {
			op, err := fleet.Put(fleet.BucketClusters, "shop-eu", fleet.Cluster{Name: "shop-eu", Spec: v1alpha1.ClusterSpec{Environment: "dev"}}, controlstore.Cond{})
			if err != nil {
				t.Fatal(err)
			}
			return op
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newNodeAPI(t)
			a.commit(t, ops(t))
			for _, target := range []string{"/api/v1/nodes/" + nodeWell, "/api/v1/nodes?state=expired&cluster=shop-eu&limit=1"} {
				rec := a.call(t, grants(access.RoleViewer, access.Global()), http.MethodGet, target, "")
				if !strings.Contains(rec.Body.String(), `"nodeId":"`+nodeWell+`"`) || !strings.Contains(rec.Body.String(), `"state":"expired"`) {
					t.Errorf("GET %s = %d %s, want %s expired", target, rec.Code, rec.Body, nodeWell)
				}
			}
		})
	}
}

// fullStatus is a status with every member set.
func fullStatus() fleet.NodeStatus {
	d := controlstore.Sum([]byte("revision"))
	at := nodesStart()
	ref := fleet.AssignmentRef{Epoch: 1798970400123456789, Seq: 7, Digest: d}
	return fleet.NodeStatus{
		NodeID: nodeWell, Cluster: "shop-eu", Replica: "01MBG0000000000000000000R0", Connected: true, ConnectedAt: at, LastSeen: at,
		BinaryVersion: "0.2.0", SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, Ready: true, Draining: true,
		ActiveDigest: d, ActiveSigningKeyID: "sha256:aa", LKGDigest: d, LKGSigningKeyID: "sha256:bb", AnchorSetVersion: 1798970400123456789,
		RevocationSeq: 9, RevokedKeysServed: []fleet.ServedKey{{Issuer: "https://idp.example", KeyID: "k1"}}, RevokedKeysCut: true,
		Delivery: fleet.DeliveryPending, Owed: ref, Acked: ref,
		Nack:          &fleet.NodeNack{Assignment: ref, Code: "RZ-CFG-027", Deterministic: true, Detail: "no", At: at, Count: 2},
		RedeliveredAt: at, RehashFailures: 1, RehashFailedAt: at,
		Counters: map[string]fleet.Counters{"01MBG0000000000000000000C0": {Requests: 3, ServerErrors: 2, Rejections: 1}},
	}
}

// TestNodeGet: one Node with what it last reported, in which digests and
// assignments are absent rather than zero, and epochs and versions are
// times; a Node no replica reported has no status.
func TestNodeGet(t *testing.T) {
	a := newNodeAPI(t)
	viewer := grants(access.RoleViewer, access.Global())
	live, _ := a.s.o.Live.(liveNodeStatuses)
	live.byID[nodeWell] = fullStatus()
	live.byID[nodeSlow] = fleet.NodeStatus{NodeID: nodeSlow, Cluster: "shop-eu", Replica: "r", Connected: true, ConnectedAt: nodesStart(), LastSeen: nodesStart(), Delivery: fleet.DeliverySettled}
	d := controlstore.Sum([]byte("revision")).String()
	assignment := `{"storeEpoch":"2027-01-03T10:00:00.123456789Z","assignmentSeq":7,"digest":"` + d + `"}`
	common := `"cluster":"shop-eu","environment":"prod","state":"%s","admission":"01MBG0000000000000000000T0","enrolledAt":"2027-01-02T10:00:00Z","certificateNotAfter":"%s"`
	record := func(state, notAfter string) string { return fmt.Sprintf(common, state, notAfter) }
	for id, want := range map[string]string{
		nodeStale: `{"nodeId":"` + nodeStale + `",` + record("expired", "2027-01-04T10:00:00Z") + `}`,
		nodeGone:  `{"nodeId":"` + nodeGone + `",` + record("revoked", "2027-02-01T10:00:00Z") + `,"revokedAt":"2027-01-04T09:59:00Z"}`,
		nodeSlow: `{"nodeId":"` + nodeSlow + `",` + record("connected", "2027-02-01T10:00:00Z") + `,"status":{"replica":"r","connected":true,` +
			`"connectedAt":"2027-01-04T10:00:00Z","lastSeen":"2027-01-04T10:00:00Z","binaryVersion":"","schemaLevels":{},"ready":false,"draining":false,"revocationSeq":0,"delivery":"settled"}}`,
		nodeWell: `{"nodeId":"` + nodeWell + `",` + record("connected", "2027-02-01T10:00:00Z") + `,"status":{"replica":"01MBG0000000000000000000R0","connected":true,` +
			`"connectedAt":"2027-01-04T10:00:00Z","lastSeen":"2027-01-04T10:00:00Z","binaryVersion":"0.2.0","schemaLevels":{"ruralz/v1alpha1":1},"ready":true,"draining":true,` +
			`"activeDigest":"` + d + `","activeSigningKeyId":"sha256:aa","lkgDigest":"` + d + `","lkgSigningKeyId":"sha256:bb","anchorSetVersion":"2027-01-03T10:00:00.123456789Z",` +
			`"revocationSeq":9,"revokedKeysServed":[{"issuer":"https://idp.example","kid":"k1"}],"revokedKeysCut":true,"delivery":"pending","owed":` + assignment + `,"acked":` + assignment + `,` +
			`"nack":{"assignment":` + assignment + `,"code":"RZ-CFG-027","deterministic":true,"detail":"no","at":"2027-01-04T10:00:00Z","count":2},` +
			`"redeliveredAt":"2027-01-04T10:00:00Z","rehashFailures":1,"rehashFailedAt":"2027-01-04T10:00:00Z",` +
			`"counters":{"01MBG0000000000000000000C0":{"requests":3,"serverErrors":2,"rejections":1}}}}`,
	} {
		rec := a.call(t, viewer, http.MethodGet, "/api/v1/nodes/"+id, "")
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != want {
			t.Errorf("Node %s = %d\n%s\nwant\n%s", id, rec.Code, got, want)
		}
	}
	for _, tc := range []struct {
		name, id, want string
		by             access.Principal
	}{
		{"an unknown Node", "01MBG00000000000000000009Z", "404 RZ-CP-025", viewer},
		{"a Node of another Cluster", nodeOther, "403 RZ-CP-007", grants(access.RoleViewer, inCluster("shop-eu"))},
	} {
		if got := refusedWith(t, a.call(t, tc.by, http.MethodGet, "/api/v1/nodes/"+tc.id, "")); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestNodeRevoke: a security-admin of the Node's Cluster revokes it, which
// the audit entry says, and nobody else does.
func TestNodeRevoke(t *testing.T) {
	a := newNodeAPI(t)
	target := "/api/v1/nodes/" + nodeWell + "/revoke"
	for _, tc := range []struct {
		name, target, want string
		by                 access.Principal
	}{
		{"an operator", target, "403 RZ-CP-007", grants(access.RoleOperator, access.Global())},
		{"a security-admin of another Cluster", target, "403 RZ-CP-007", grants(access.RoleSecurityAdmin, inCluster("lab"))},
		{"the bootstrap credential", target, "403 RZ-CP-007", access.Principal{Kind: access.KindBootstrap}},
		{"an unknown Node", "/api/v1/nodes/01MBG00000000000000000009Z/revoke", "404 RZ-CP-025", grants(access.RoleSecurityAdmin, access.Global())},
	} {
		if got := refusedWith(t, a.call(t, tc.by, http.MethodPost, tc.target, "")); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
	if len(a.e.entries) != 0 {
		t.Fatalf("a refused revocation was audited: %+v", a.e.entries)
	}
	rec := a.call(t, grants(access.RoleSecurityAdmin, inCluster("shop-eu")), http.MethodPost, target, "")
	var got nodeView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.NodeID != nodeWell || got.State != nodeRevoked || !got.RevokedAt.Equal(nodesStart()) {
		t.Errorf("revoke = %d %s, %v", rec.Code, rec.Body, err)
	}
	want := audit.Entry{
		Time: nodesStart(), Actor: audit.Actor{Kind: "user", Name: "ana"}, Role: access.RoleSecurityAdmin, Action: audit.ActionNodeRevoked,
		Target: "node " + nodeWell + " of Cluster shop-eu", Source: "192.0.2.7:5000", Result: audit.ResultSuccess,
	}
	if len(a.e.entries) != 1 || !reflect.DeepEqual(a.e.entries[0], want) {
		t.Errorf("audited %+v, want %+v", a.e.entries, want)
	}
}

// TestEnrollmentTokenCreate: a security-admin of the Cluster, or an API
// token of one, mints a token for it, which the audit entry names; the
// answer carries the token with the fingerprints it pins, and a refusal
// says when to ask again.
func TestEnrollmentTokenCreate(t *testing.T) {
	const target = "/api/v1/enrollment-tokens"
	secAdmin := grants(access.RoleSecurityAdmin, access.Global())
	scoped := grants(access.RoleSecurityAdmin, inCluster("shop-eu"))
	scoped.Kind, scoped.TokenID, scoped.Operations = access.KindToken, "01MBG0000000000000000000P0", []string{"enrollment-tokens.create"}
	other := scoped
	other.Operations = []string{"nodes.revoke"}
	a := newNodeAPI(t)
	for _, tc := range []struct {
		name, body, want string
		by               access.Principal
	}{
		{"an admin of the Cluster's Environment who is no security-admin", `{"cluster":"shop-eu"}`, "403 RZ-CP-007", grants(access.RoleOperator, access.Global())},
		{"a security-admin of another Cluster", `{"cluster":"shop-eu"}`, "403 RZ-CP-007", grants(access.RoleSecurityAdmin, inCluster("shop-us"))},
		{"an API token for another operation", `{"cluster":"shop-eu"}`, "403 RZ-CP-007", other},
		{"the bootstrap credential", `{"cluster":"shop-eu"}`, "403 RZ-CP-007", access.Principal{Kind: access.KindBootstrap}},
		{"no Cluster", `{}`, "400 RZ-CP-025", secAdmin},
		{"an unknown member", `{"cluster":"shop-eu","days":9}`, "400 RZ-CP-025", secAdmin},
		{"no body", ``, "400 RZ-CP-025", secAdmin},
	} {
		if got := refusedWith(t, a.call(t, tc.by, http.MethodPost, target, tc.body)); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
	if len(a.e.minted) != 0 {
		t.Fatalf("a refused request minted for %v", a.e.minted)
	}
	rec := a.call(t, scoped, http.MethodPost, target, `{"cluster":"shop-eu"}`)
	want := `{"id":"01MBG0000000000000000000T7","cluster":"shop-eu","token":"rznode1.secret","expires":"2027-01-04T11:00:00Z",` +
		`"serverCaFingerprint":"sha256:` + strings.Repeat("ca", 32) + `","trustRootFingerprint":"sha256:` + strings.Repeat("0f", 32) + `"}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusCreated || got != want {
		t.Errorf("minted %d %s, want %s", rec.Code, got, want)
	}
	entry := audit.Entry{
		Time: nodesStart(), Actor: audit.Actor{Kind: "token", Name: "01MBG0000000000000000000P0 of ana"}, Role: access.RoleSecurityAdmin, Action: audit.ActionNodeTokenIssued,
		Target: "Enrollment token 01MBG0000000000000000000T7 for Cluster shop-eu", Source: "192.0.2.7:5000", Result: audit.ResultSuccess,
	}
	if len(a.e.entries) != 1 || !reflect.DeepEqual(a.e.entries[0], entry) {
		t.Errorf("audited %+v, want %+v", a.e.entries, entry)
	}
	for _, tc := range []struct {
		name  string
		err   error
		by    access.Principal
		body  string
		want  string
		after string
	}{
		{"an undefined Cluster", fmt.Errorf("%w: Cluster staging", access.ErrNotFound), secAdmin, `{"cluster":"staging"}`, "404 RZ-CP-025", ""},
		{"an undefined Cluster by another Cluster's security-admin", fmt.Errorf("%w: Cluster staging", access.ErrNotFound), scoped, `{"cluster":"staging"}`, "403 RZ-CP-007", ""},
		{"the quota", &stream.RetryError{After: 90*time.Second + time.Millisecond, Err: errcode.Errorf(controlstream.CodeShed, "quota")}, secAdmin, `{"cluster":"shop-eu"}`, "503 RZ-CP-010", "91"},
		{"no trust", errcode.Errorf(stream.CodeKeyUnavailable, "no trust root"), secAdmin, `{"cluster":"shop-eu"}`, "503 RZ-CP-014", ""},
	} {
		a.e.err = tc.err
		rec := a.call(t, tc.by, http.MethodPost, target, tc.body)
		if got := refusedWith(t, rec); got != tc.want || rec.Header().Get("Retry-After") != tc.after {
			t.Errorf("%s = %s, Retry-After %q; want %s, %q", tc.name, got, rec.Header().Get("Retry-After"), tc.want, tc.after)
		}
	}
}

// TestNodesWithoutAControlStream: a server that runs none enrolls and
// revokes nothing, and reports each Node disconnected.
func TestNodesWithoutAControlStream(t *testing.T) {
	a := newNodeAPI(t)
	a.s.o.Nodes, a.s.o.Live = nil, nil
	secAdmin := grants(access.RoleSecurityAdmin, access.Global())
	for target, body := range map[string]string{"/api/v1/nodes/" + nodeWell + "/revoke": "", "/api/v1/enrollment-tokens": `{"cluster":"shop-eu"}`} {
		if got := refusedWith(t, a.call(t, secAdmin, http.MethodPost, target, body)); got != "503 RZ-CP-004" {
			t.Errorf("%s = %s, want 503 RZ-CP-004", target, got)
		}
	}
	var got nodeView
	rec := a.call(t, secAdmin, http.MethodGet, "/api/v1/nodes/"+nodeWell, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.State != nodeDisconnected || got.Status != nil {
		t.Errorf("a Node = %d %s, %v", rec.Code, rec.Body, err)
	}
}

// schemaNode follows members of the OpenAPI document and the $refs on the
