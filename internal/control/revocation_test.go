// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rootHolder holds the trust root of a deployment in memory and signs its
// anchor sets.
type rootHolder struct {
	t   *testing.T
	key *ecdsa.PrivateKey
}

// trust pins a trust root and accepts its first anchor set, which opens a
// storeEpoch and lists the online key the deployment holds, so the leader
// signs.
func (n *node) trust(t *testing.T) *rootHolder {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.r.keys.PinRoot(t.Context(), &k.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	online, err := n.r.keys.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	root := &rootHolder{t: t, key: k}
	now := signed.Time{Time: n.h.clk.Now().UTC()}
	root.anchor(n, now, now, online)
	return root
}

// anchor signs an anchor set, which the replica accepts.
func (o *rootHolder) anchor(n *node, version, epoch signed.Time, keys ...signed.OnlineKey) {
	o.t.Helper()
	fp, ok := n.r.serverCAFingerprint()
	if !ok {
		o.t.Fatal("no server CA")
	}
	env, err := signed.Sign(o.t.Context(), signed.KeySigner{Key: o.key}, signed.AnchorSet{Version: version, StoreEpoch: epoch, OnlineKeys: keys, ServerCAFingerprint: fp})
	if err != nil {
		o.t.Fatal(err)
	}
	if _, err := n.r.keys.AcceptAnchorSet(o.t.Context(), env, nil); err != nil {
		o.t.Fatal(err)
	}
}

// define records a Cluster.
func (n *node) define(t *testing.T, cluster, environment string) {
	t.Helper()
	op, err := fleet.Put(fleet.BucketClusters, cluster, fleet.Cluster{Name: cluster, Spec: v1alpha1.ClusterSpec{Environment: environment}, At: n.h.clk.Now()}, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
		t.Fatal(err)
	}
}

// revocable returns a leader that signs, whose Clusters prod-eu and prod-us
// of the Environment prod and dev-1 of dev each have a revocation feed.
func (h *harness) revocable(t *testing.T) (*bootstrapped, *rootHolder) {
	t.Helper()
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	root := n.trust(t)
	for cluster, environment := range map[string]string{"prod-eu": "prod", "prod-us": "prod", "dev-1": "dev"} {
		n.define(t, cluster, environment)
	}
	waitFor(t, "the feeds of the Clusters", func() bool {
		h.clk.Advance(time.Second)
		return !slices.ContainsFunc([]string{"prod-eu", "prod-us", "dev-1"}, func(cluster string) bool {
			_, _, ok := n.r.revocations.Since(cluster, 0)
			return !ok
		})
	})
	return b, root
}

// member is a user with one grant, who calls the API with a token.
type member struct {
	b          *bootstrapped
	token, uri string
}

// member creates and enrolls a user whose one grant is role in a scope,
// "environment/prod" or "cluster/prod-eu", empty for everywhere.
func (b *bootstrapped) member(t *testing.T, name, role, scope string) *member {
	t.Helper()
	admin := &member{b: b, token: b.adminToken, uri: b.adminURI}
	kind, of, _ := strings.Cut(cmp.Or(scope, access.ScopeGlobal), "/")
	grant := map[string]any{"role": role, "scope": map[string]string{"kind": kind, "name": of}}
	made := admin.write(t, http.MethodPost, "/api/v1/access/users", map[string]any{"name": name, "grants": []any{grant}})
	if made.status != http.StatusCreated {
		t.Fatalf("create %s = %d %s", name, made.status, made.body)
	}
	var user struct {
		EnrollToken string `json:"enrollToken"`
	}
	made.json(t, &user)
	m := &member{b: b, uri: b.c.enroll(user.EnrollToken)}
	minted := admin.write(t, http.MethodPost, "/api/v1/access/tokens", map[string]any{"user": name, "days": 1})
	if minted.status != http.StatusCreated {
		t.Fatalf("a token for %s = %d %s", name, minted.status, minted.body)
	}
	var tok struct {
		Token string `json:"token"`
	}
	minted.json(t, &tok)
	m.token = tok.Token
	return m
}

// read calls the API without step-up.
func (m *member) read(method, path string, body any) reply {
	m.b.c.t.Helper()
	return m.b.c.call(method, path, body, bearer(m.token))
}

// write calls the API with a fresh TOTP code.
func (m *member) write(t *testing.T, method, path string, body any) reply {
	t.Helper()
	h := m.b.n.h
	h.nextStep()
	return m.b.c.call(method, path, body, with(bearer(m.token), rest.HeaderTOTP, h.totpFor(t, m.uri)))
}

// revoke adds an entry and returns it.
func (m *member) revoke(t *testing.T, cluster string, item map[string]any) revocation.Entry {
	t.Helper()
	rep := m.write(t, http.MethodPost, "/api/v1/revocations", map[string]any{"cluster": cluster, "item": item, "reason": "leaked"})
	if rep.status != http.StatusCreated {
		t.Fatalf("revoke %v in %s = %d %s", item, cluster, rep.status, rep.body)
	}
	var e revocation.Entry
	rep.json(t, &e)
	return e
}

// revocations is a page of GET /api/v1/revocations.
type revocations struct {
	Clusters []revocation.State `json:"clusters"`
	Entries  []revocation.Entry `json:"entries"`
	Next     string             `json:"next"`
}

// list reads a page; query is empty or begins with "?".
func (m *member) list(t *testing.T, query string) revocations {
	t.Helper()
	rep := m.read(http.MethodGet, "/api/v1/revocations"+query, nil)
	if rep.status != http.StatusOK {
		t.Fatalf("list%s = %d %s", query, rep.status, rep.body)
	}
	var out revocations
	rep.json(t, &out)
	return out
}

// names returns the names a page's Clusters and entries have, for
// comparison.
func (r revocations) names() string {
	var parts []string
	for _, c := range r.Clusters {
		parts = append(parts, c.Cluster)
	}
	parts = append(parts, "|")
	for _, e := range r.Entries {
		parts = append(parts, e.Cluster+":"+cmp.Or(e.Item.Username, e.Item.KID, e.Item.JTI))
	}
	return strings.Join(parts, " ")
}

// basicItem and keyItem are items of the REST API.
func basicItem(user string) map[string]any { return map[string]any{"type": "basic", "username": user} }

func keyItem(kid string) map[string]any {
	return map[string]any{"type": "key", "issuer": "https://idp.example", "kid": kid}
}

// TestRESTRevocations adds, reads, lists and removes entries: a write needs
// step-up, an entry that revokes the credential already is answered instead
// of a second one, only the entry of a key is removed, each change is
// audited with who made it, and the leader exports the fullest feed.
func TestRESTRevocations(t *testing.T) {
	h := newHarness(t)
	b, _ := h.revocable(t)
	n := b.n
	sec := b.member(t, "alice", access.RoleSecurityAdmin, "")
	byAlice := func(a audit.Actor) bool { return a.Kind == "token" && strings.HasSuffix(a.Name, " of alice") }

	body := map[string]any{"cluster": "prod-eu", "item": basicItem("bob"), "reason": "left the company"}
	if rep := sec.read(http.MethodPost, "/api/v1/revocations", body); rep.status != http.StatusForbidden || rep.code() != access.CodeDenied+"+stepUp" {
		t.Errorf("a create without step-up = %d %s", rep.status, rep.body)
	}
	created := sec.write(t, http.MethodPost, "/api/v1/revocations", body)
	var bob revocation.Entry
	created.json(t, &bob)
	if created.status != http.StatusCreated || bob.Cluster != "prod-eu" || bob.Item.Username != "bob" || bob.Reason != "left the company" ||
		!byAlice(bob.CreatedBy) || bob.CreatedAt.IsZero() || !bob.ExpiresAt.IsZero() || bob.ID != fmt.Sprintf("prod-eu.%d", bob.Sequence) {
		t.Fatalf("create = %d %s", created.status, created.body)
	}
	if rep := sec.read(http.MethodGet, "/api/v1/revocations/"+bob.ID, nil); rep.status != http.StatusOK || string(rep.body) != string(created.body) {
		t.Errorf("get = %d %s, want %s", rep.status, rep.body, created.body)
	}
	again := sec.write(t, http.MethodPost, "/api/v1/revocations", body)
	if again.status != http.StatusOK || string(again.body) != string(created.body) {
		t.Errorf("the same credential again = %d %s, want the entry there is", again.status, again.body)
	}

	// A request in a form no entry has changes nothing.
	for name, body := range map[string]any{
		"an unknown member":      map[string]any{"cluster": "prod-eu", "item": basicItem("x"), "reason": "x", "sequence": 9},
		"no Cluster":             map[string]any{"item": basicItem("x"), "reason": "x"},
		"no item":                map[string]any{"cluster": "prod-eu", "reason": "x"},
		"no reason":              map[string]any{"cluster": "prod-eu", "item": basicItem("x")},
		"a long reason":          map[string]any{"cluster": "prod-eu", "item": basicItem("x"), "reason": strings.Repeat("x", 1025)},
		"an unknown type":        map[string]any{"cluster": "prod-eu", "item": map[string]any{"type": "passkey"}, "reason": "x"},
		"a housekeeping type":    map[string]any{"cluster": "prod-eu", "item": map[string]any{"type": "collected", "through": 9}, "reason": "x"},
		"an unknown item member": map[string]any{"cluster": "prod-eu", "item": map[string]any{"type": "basic", "username": "x", "realm": "y"}, "reason": "x"},
		"a token that ended":     map[string]any{"cluster": "prod-eu", "item": map[string]any{"type": "jwt", "issuer": "i", "jti": "j", "exp": testStart.Add(-time.Hour)}, "reason": "x"},
		"no object":              []string{"prod-eu"},
	} {
		if rep := sec.write(t, http.MethodPost, "/api/v1/revocations", body); rep.status != http.StatusBadRequest || rep.code() != access.CodeInvalid {
			t.Errorf("%s = %d %s, want 400 %s", name, rep.status, rep.body, access.CodeInvalid)
		}
	}
	for name, call := range map[string]func() reply{
		"a create in an unknown Cluster": func() reply {
			return sec.write(t, http.MethodPost, "/api/v1/revocations", map[string]any{"cluster": "nowhere", "item": basicItem("x"), "reason": "x"})
		},
		"a list of an unknown Cluster": func() reply { return sec.read(http.MethodGet, "/api/v1/revocations?cluster=nowhere", nil) },
		"an entry that does not exist": func() reply { return sec.read(http.MethodGet, "/api/v1/revocations/prod-eu.1", nil) },
		"an ID of no entry":            func() reply { return sec.read(http.MethodGet, "/api/v1/revocations/bob", nil) },
		"a removal of no entry": func() reply {
			return sec.write(t, http.MethodDelete, "/api/v1/revocations/prod-eu.1", nil)
		},
	} {
		if rep := call(); rep.status != http.StatusNotFound || rep.code() != access.CodeInvalid {
			t.Errorf("%s = %d %s, want 404", name, rep.status, rep.body)
		}
	}
	for _, query := range []string{"?type=passkey", "?type=collected", "?limit=0", "?limit=1001", "?cursor=x"} {
		if rep := sec.read(http.MethodGet, "/api/v1/revocations"+query, nil); rep.status != http.StatusBadRequest || rep.code() != access.CodeInvalid {
			t.Errorf("list%s = %d %s, want 400", query, rep.status, rep.body)
		}
	}

	// The list pages by Cluster and in each from the newest entry.
	kid := sec.revoke(t, "prod-eu", keyItem("k1"))
	sec.revoke(t, "prod-eu", basicItem("carol"))
	sec.revoke(t, "dev-1", basicItem("dave"))
	for query, want := range map[string]string{
		"":                          "dev-1 prod-eu prod-us | dev-1:dave prod-eu:carol prod-eu:k1 prod-eu:bob",
		"?limit=2":                  "dev-1 prod-eu prod-us | dev-1:dave prod-eu:carol",
		"?type=basic":               "dev-1 prod-eu prod-us | dev-1:dave prod-eu:carol prod-eu:bob",
		"?cluster=prod-eu&type=key": "prod-eu | prod-eu:k1",
		"?cluster=prod-us":          "prod-us |",
		"?limit=2&cursor=" + kid.ID: "dev-1 prod-eu prod-us | prod-eu:bob",
		"?cluster=prod-eu&limit=1&cursor=" + bob.ID: "prod-eu |",
	} {
		if got := sec.list(t, query).names(); got != want {
			t.Errorf("list%s = %q, want %q", query, got, want)
		}
	}
	var paged []string
	for cursor, pages := "", 0; pages < 9; pages++ {
		page := sec.list(t, "?limit=1&cursor="+cursor)
		for _, e := range page.Entries {
			paged = append(paged, e.ID)
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if len(paged) != 4 || paged[3] != bob.ID {
		t.Errorf("the pages of one entry hold %v", paged)
	}

	// Its state tells how full a feed is and how old its mark.
	waitFor(t, "a fresh mark", func() bool {
		h.clk.Advance(time.Second)
		st := sec.list(t, "?cluster=prod-eu").Clusters[0]
		return st.MarkAgeSeconds < 10 && st.MarkIssuedAt.After(testStart)
	})
	st := sec.list(t, "?cluster=prod-eu").Clusters[0]
	if st.Entries != 3 || st.ByType["basic"] != 2 || st.ByType["key"] != 1 || st.Cap != 100_000 || st.ReservedKeys != 1_000 || len(st.KeysServed) != 0 || st.Sequence < kid.Sequence {
		t.Errorf("state = %+v", st)
	}
	waitFor(t, "the leader's gauges", func() bool {
		h.clk.Advance(time.Second)
		_, metrics := n.admin(t, "/metrics", true)
		return strings.Contains(metrics, "ruralz_control_revocation_entries 3\n") && strings.Contains(metrics, "ruralz_control_revoked_keys_served 0\n")
	})

	// Only a key's entry is removed by hand.
	if rep := sec.write(t, http.MethodDelete, "/api/v1/revocations/"+bob.ID, nil); rep.status != http.StatusBadRequest || rep.code() != access.CodeInvalid {
		t.Errorf("removing the entry of a user = %d %s, want 400", rep.status, rep.body)
	}
	if rep := sec.read(http.MethodDelete, "/api/v1/revocations/"+kid.ID, nil); rep.code() != access.CodeDenied+"+stepUp" {
		t.Errorf("a removal without step-up = %d %s", rep.status, rep.body)
	}
	if rep := sec.write(t, http.MethodDelete, "/api/v1/revocations/"+kid.ID, nil); rep.status != http.StatusNoContent || len(rep.body) != 0 {
		t.Errorf("a removal = %d %s", rep.status, rep.body)
	}
	if rep := sec.read(http.MethodGet, "/api/v1/revocations/"+kid.ID, nil); rep.status != http.StatusNotFound {
		t.Errorf("the removed entry = %d %s", rep.status, rep.body)
	}
	if rep := sec.write(t, http.MethodDelete, "/api/v1/revocations/"+kid.ID, nil); rep.status != http.StatusNotFound {
		t.Errorf("a second removal = %d %s", rep.status, rep.body)
	}

	// Each change is audited in its own entry, with the token's user, role
	// and address.
	var changes []string
	for _, a := range n.audits() {
		if a.Action != audit.ActionCredentialRevoked {
			continue
		}
		if !byAlice(a.Actor) || a.Role != access.RoleSecurityAdmin || !strings.HasPrefix(a.Source, "127.0.0.1") || a.Result != audit.ResultSuccess {
			t.Errorf("audit entry %+v", a)
		}
		changes = append(changes, a.Target)
	}
	if len(changes) != 5 || !strings.Contains(changes[0], bob.ID) || !strings.Contains(changes[0], "left the company") || !strings.Contains(changes[4], kid.ID+" removed") {
		t.Errorf("audited:\n%s", strings.Join(changes, "\n"))
	}
}

// TestRESTRevocationScopes: a security-admin of one Cluster or Environment
// reads and changes its entries alone, and learns of no other Cluster
// whether it exists; any other role is refused.
func TestRESTRevocationScopes(t *testing.T) {
	h := newHarness(t)
	b, _ := h.revocable(t)
	root := &member{b: b, token: b.adminToken, uri: b.adminURI}
	entries := map[string]revocation.Entry{}
	for _, cluster := range []string{"prod-eu", "prod-us", "dev-1"} {
		entries[cluster] = root.revoke(t, cluster, keyItem("leaked"))
	}
	for _, tc := range []struct {
		name, role, scope string
		covers            []string
	}{
		{"eu", access.RoleSecurityAdmin, "cluster/prod-eu", []string{"prod-eu"}},
		{"prod", access.RoleSecurityAdmin, "environment/prod", []string{"prod-eu", "prod-us"}},
		{"viewer", access.RoleViewer, "", nil},
		{"operator", access.RoleOperator, "cluster/prod-eu", nil},
	} {
		m := b.member(t, tc.name, tc.role, tc.scope)
		if len(tc.covers) == 0 {
			if rep := m.read(http.MethodGet, "/api/v1/revocations", nil); rep.status != http.StatusForbidden || rep.code() != access.CodeDenied {
				t.Errorf("%s lists = %d %s, want 403", tc.name, rep.status, rep.body)
			}
		} else {
			page := m.list(t, "")
			var clusters, listed []string
			for _, c := range page.Clusters {
				clusters = append(clusters, c.Cluster)
			}
			for _, e := range page.Entries {
				listed = append(listed, e.Cluster)
			}
			if !slices.Equal(clusters, tc.covers) || !slices.Equal(slices.Compact(listed), tc.covers) {
				t.Errorf("%s lists the Clusters %v and entries of %v, want %v", tc.name, clusters, listed, tc.covers)
			}
		}
		for _, cluster := range []string{"prod-eu", "prod-us", "dev-1", "nowhere"} {
			covered := slices.Contains(tc.covers, cluster)
			id := cluster + ".7"
			if e, ok := entries[cluster]; ok {
				id = e.ID
			}
			for name, call := range map[string]struct {
				reply reply
				want  int
			}{
				"list":   {m.read(http.MethodGet, "/api/v1/revocations?cluster="+cluster, nil), http.StatusOK},
				"get":    {m.read(http.MethodGet, "/api/v1/revocations/"+id, nil), http.StatusOK},
				"create": {m.write(t, http.MethodPost, "/api/v1/revocations", map[string]any{"cluster": cluster, "item": keyItem(tc.name), "reason": "x"}), http.StatusCreated},
				"delete": {m.write(t, http.MethodDelete, "/api/v1/revocations/"+id, nil), http.StatusNoContent},
			} {
				want := http.StatusForbidden
				if covered {
					want = call.want
				}
				if call.reply.status != want || (!covered && call.reply.code() != access.CodeDenied) {
					t.Errorf("%s of %s: %s = %d %s, want %d", name, cluster, tc.name, call.reply.status, call.reply.body, want)
				}
			}
			if covered { // The next member finds the entry again.
				entries[cluster] = root.revoke(t, cluster, keyItem("leaked"))
			}
		}
	}
}

// TestRESTRevocationsWithoutAKey: before the trust root signed an anchor
// set no online key signs entries, and the request says so.
func TestRESTRevocationsWithoutAKey(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	n.define(t, "prod-eu", "prod")
	root := &member{b: b, token: b.adminToken, uri: b.adminURI}
	rep := root.write(t, http.MethodPost, "/api/v1/revocations", map[string]any{"cluster": "prod-eu", "item": basicItem("bob"), "reason": "x"})
	if rep.status != http.StatusServiceUnavailable || !slices.Contains([]string{"RZ-CP-014", "RZ-CP-020"}, rep.code()) {
		t.Errorf("a create without an online key = %d %s, want 503", rep.status, rep.body)
	}
	if page := root.list(t, ""); len(page.Clusters) != 0 || len(page.Entries) != 0 {
		t.Errorf("a list before any feed = %+v", page)
	}
}

// follower joins a second replica to n's and waits until it votes.
func (b *bootstrapped) follower(t *testing.T) *node {
	t.Helper()
	h := b.n.h
	var tok struct {
		Token string `json:"token"`
	}
	b.c.call(http.MethodPost, "/api/v1/replicas", nil, bearer(b.adminToken)).json(t, &tok)
	n2 := h.newNode("")
	if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), replicadir.Dir{Root: n2.dir}, tok.Token, "", n2.advertise()); err != nil {
		t.Fatal(err)
	}
	n2.start()
	waitFor(t, "the follower to vote and serve 8090", func() bool {
		h.clk.Advance(raft5s())
		voters := 0
		_ = b.n.r.store.View(func(v controlstore.View) {
			for _, m := range v.Members() {
				if m.Voter {
					voters++
				}
			}
		})
		return voters == 2 && n2.issued()
	})
	return n2
}

// TestRevocationsOnAFollower: a follower forwards the REST operations to
// the leader, and its copy of a feed takes the entries from the Control
// Store and each new mark from the leader's answers, so its Control Stream
// server delivers both. Once it leads, it signs the marks and entries
// itself, later than the leader before it.
func TestRevocationsOnAFollower(t *testing.T) {
	h := newHarness(t)
	b, _ := h.revocable(t)
	n1, n2 := b.n, b.follower(t)
	through := &member{b: &bootstrapped{n: n2, c: n2.client(t)}, token: b.adminToken, uri: b.adminURI}
	bob := through.revoke(t, "prod-eu", basicItem("bob"))
	if page := through.list(t, "?cluster=prod-eu"); page.names() != "prod-eu | prod-eu:bob" {
		t.Errorf("a list through the follower = %s", page.names())
	}
	newest := func(n *node) signed.HighWaterMark {
		_, env, ok := n.r.revocations.Since("prod-eu", 0)
		if !ok {
			return signed.HighWaterMark{}
		}
		var m signed.HighWaterMark
		if err := json.Unmarshal(env.Payload, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	waitFor(t, "the entry in the follower's copy", func() bool {
		h.clk.Advance(time.Second)
		return newest(n2).Sequence == bob.Sequence
	})
	entries, _, _ := n2.r.revocations.Since("prod-eu", bob.Sequence-1)
	if len(entries) != 1 {
		t.Errorf("the follower holds %d entries after sequence %d, want 1", len(entries), bob.Sequence-1)
	}

	// The marks between entries never enter the Raft log, so only the
	// status messages can bring a later one.
	first := newest(n2)
	waitFor(t, "a later mark on the follower", func() bool {
		h.clk.Advance(time.Second)
		return newest(n2).IssueTime.After(first.IssueTime.Add(20 * time.Second))
	})
	if m := newest(n2); m.Sequence != bob.Sequence {
		t.Errorf("the follower's mark = %+v, want one of sequence %d", m, bob.Sequence)
	}

	last := newest(n1)
	if rep := through.read(http.MethodPost, "/api/v1/replicas/"+n1.r.id+"/transfer", nil); rep.status != http.StatusNoContent {
		t.Fatalf("a transfer = %d %s", rep.status, rep.body)
	}
	waitFor(t, "the follower to lead", n2.leads)
	carol := through.revoke(t, "prod-eu", basicItem("carol"))
	if carol.Sequence != bob.Sequence+1 {
		t.Errorf("the next leader signed at sequence %d, want %d", carol.Sequence, bob.Sequence+1)
	}
	waitFor(t, "the next leader's mark on the replica that led before", func() bool {
		h.clk.Advance(time.Second)
		m := newest(n1)
		return m.Sequence == carol.Sequence && m.IssueTime.After(last.IssueTime.Time)
	})
}
