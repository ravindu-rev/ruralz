// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// relaysStore is the leader's Control Store of a deployment with relays. It
// notes what is removed, and with which audit entry.
type relaysStore struct {
	fleetStore
	removed *[]string
}

func (s relaysStore) RemoveVoter(_ context.Context, id controlstore.ServerID, entry []byte) error {
	return s.remove("voter", id, entry)
}

func (s relaysStore) RemoveRelay(_ context.Context, id controlstore.ServerID, entry []byte) error {
	return s.remove("relay", id, entry)
}

func (s relaysStore) remove(what string, id controlstore.ServerID, entry []byte) error {
	if id == "r8" {
		return fmt.Errorf("%w: %s", controlstore.ErrNotFound, id)
	}
	var e struct{ Action, Target string }
	if err := json.Unmarshal(entry, &e); err != nil {
		return err
	}
	*s.removed = append(*s.removed, fmt.Sprintf("%s %s: %s %s", what, id, e.Action, e.Target))
	return nil
}

// relaysRig is a fleetRig of a deployment that takes relays in: r1, which leads,
// and r2 are its voters, and r9 is a relay for prod-eu and dev-1.
type relaysRig struct {
	*fleetRig
	removed []string
}

func newRelaysRig(t *testing.T, opts ...join.Option) *relaysRig {
	t.Helper()
	r := &relaysRig{fleetRig: newFleetRig(t)}
	kek, err := keys.NewKEK(bytes.Repeat([]byte{7}, keys.KEKSize))
	if err != nil {
		t.Fatal(err)
	}
	custodian, err := keys.New(keys.Options{Store: r.store, KEK: kek, Clock: r.clk})
	if err != nil {
		t.Fatal(err)
	}
	ca := pki.New(r.store, custodian, r.clk, "r1")
	if err := ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	r.o.Joiner, r.o.Advertise = join.New(r.store, nil, ca, r.clk, opts...), "r1.example.com:8092"
	r.store.SetMembers([]controlstore.Member{{ServerID: "r1", Address: "r1:8092", Voter: true}, {ServerID: "r2", Address: "r2:8092", Voter: true}})
	r.relay(t, "r9", "dev-1", "prod-eu")
	r.o.Store = relaysStore{fleetStore: r.o.Store.(fleetStore), removed: &r.removed}
	return r
}

// relay puts a relay on record.
func (r *relaysRig) relay(t *testing.T, id controlstore.ServerID, clusters ...string) {
	t.Helper()
	put, err := controlstore.Relay{ServerID: id, Address: "control.eu.example.com:8091", Clusters: clusters, JoinedAt: r.clk.Now()}.Record()
	if err != nil {
		t.Fatal(err)
	}
	r.commitOps(t, put)
}

// reports has the leader know reports.
func (r *relaysRig) reports(reports ...controlstore.LiveReport) {
	s := r.o.Store.(relaysStore)
	s.reports = reports
	r.o.Store = s
}

// lastAudit returns the newest audit entry.
func (r *relaysRig) lastAudit(t *testing.T) string {
	t.Helper()
	var last string
	if err := r.store.View(func(v controlstore.View) {
		if es := v.AuditEntries(); len(es) > 0 {
			last = string(es[len(es)-1].Data)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return last
}

// tokens returns how many join tokens the Control Store holds.
func (r *relaysRig) tokens(t *testing.T) int {
	t.Helper()
	n := 0
	if err := r.store.View(func(v controlstore.View) {
		v.Records("join-tokens", "", func(controlstore.Record) bool { n++; return true })
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// passesOn is how a replica that does not lead would ask the leader, which none
// of these tests needs.
func passesOn(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("the leader was asked")
}

// TestMintRelayToken mints the token of a relay for the Clusters that the request
// names, and that of a replica without a body or with its role. The answer and
// the audit entry say which, and a request for a token that no relay can redeem
// is refused before anything is stored.
func TestMintRelayToken(t *testing.T) {
	r := newRelaysRig(t, join.WithRelays(passesOn))
	admin := r.scoped(t, "ada", access.RoleAdmin, access.Global())
	const path = "/api/v1/replicas"
	for _, tt := range []struct {
		name, body, target string
		role               controlstore.Role
		clusters           []string
	}{
		{"a relay", `{"role":"relay","clusters":["prod-us","prod-eu"]}`, " of a relay for Clusters prod-eu, prod-us", controlstore.RoleRelay, []string{"prod-eu", "prod-us"}},
		{"a relay for one Cluster", `{"role":"relay","clusters":["dev-1"]}`, " of a relay for Cluster dev-1", controlstore.RoleRelay, []string{"dev-1"}},
		{"no body", "", "", controlstore.RoleReplica, nil},
		{"an empty object", "{}", "", controlstore.RoleReplica, nil},
		{"a replica", `{"role":"replica"}`, "", controlstore.RoleReplica, nil},
	} {
		a := r.act(t, path, admin, "", tt.body)
		var got joinTokenAnswer
		a.into(t, http.StatusCreated, &got)
		token, err := join.ParseToken(got.Token)
		if err != nil {
			t.Errorf("%s: ParseToken = %v", tt.name, err)
			continue
		}
		if got.Role != tt.role || token.Joins() != tt.role || !slices.Equal(got.Clusters, tt.clusters) || !slices.Equal(token.Clusters, tt.clusters) || got.Peer != r.o.Advertise {
			t.Errorf("%s: the answer is %s, its token for role %s and Clusters %v; want role %s and Clusters %v", tt.name, a.body, token.Joins(), token.Clusters, tt.role, tt.clusters)
		}
		if entry := r.lastAudit(t); !strings.Contains(entry, `"action":"control.join-token.issued"`) || !strings.Contains(entry, `"target":"join token `+token.ID+tt.target+`"`) {
			t.Errorf("%s: the audit entry is %s, want the target %q", tt.name, entry, "join token "+token.ID+tt.target)
		}
	}
	const invalid = access.CodeInvalid
	refuses := func(all ...refusal) {
		t.Helper()
		minted := r.tokens(t)
		for i := range all {
			all[i].method, all[i].path, all[i].token = http.MethodPost, path, cmp.Or(all[i].token, admin)
		}
		r.refuses(t, all)
		if got := r.tokens(t); got != minted {
			t.Errorf("the refused requests stored %d tokens", got-minted)
		}
	}
	refuses([]refusal{
		{name: "a Cluster that is not defined", body: `{"role":"relay","clusters":["prod-eu","prod-ap"]}`, status: http.StatusNotFound, code: invalid},
		{name: "no Cluster", body: `{"role":"relay"}`, status: http.StatusBadRequest, code: invalid},
		{name: "a Cluster twice", body: `{"role":"relay","clusters":["prod-eu","prod-eu"]}`, status: http.StatusBadRequest, code: invalid},
		{name: "no Cluster name", body: `{"role":"relay","clusters":["Prod EU"]}`, status: http.StatusBadRequest, code: invalid},
		{name: "a replica with Clusters", body: `{"clusters":["prod-eu"]}`, status: http.StatusBadRequest, code: invalid},
		{name: "another role", body: `{"role":"witness"}`, status: http.StatusBadRequest, code: invalid},
		{name: "another member", body: `{"role":"relay","clusters":["prod-eu"],"region":"eu"}`, status: http.StatusBadRequest, code: invalid},
		{name: "two values", body: `{} {}`, status: http.StatusBadRequest, code: invalid},
		{name: "a security-admin", body: `{}`, token: r.scoped(t, "sam", access.RoleSecurityAdmin, access.Global()), status: http.StatusForbidden, code: access.CodeDenied},
	}...)
	for i := range controlstore.MaxRelays - 1 {
		r.relay(t, controlstore.ServerID(fmt.Sprintf("r1%02d", i)), "dev-1")
	}
	refuses(refusal{name: "the relay after the last", body: `{"role":"relay","clusters":["prod-eu"]}`, status: http.StatusConflict, code: invalid})
}

// TestMintRelayTokenWhileUnserved: a build that serves no relay refuses the token
// of one with the text of its milestone, and mints that of a replica.
func TestMintRelayTokenWhileUnserved(t *testing.T) {
	r := newRelaysRig(t)
	admin := r.scoped(t, "ada", access.RoleAdmin, access.Global())
	a := r.act(t, "/api/v1/replicas", admin, "", `{"role":"relay","clusters":["prod-eu"]}`)
	if a.status != http.StatusBadRequest || a.Code != access.CodeInvalid || !strings.Contains(a.Detail, "Planned (M4: Multi-region)") {
		t.Errorf("the token of a relay = %d %s, want 400 %s with the milestone", a.status, a.body, access.CodeInvalid)
	}
	if a := r.act(t, "/api/v1/replicas", admin, "", ""); a.status != http.StatusCreated {
		t.Errorf("the token of a replica = %d %s, want 201", a.status, a.body)
	}
}

// TestAllowClusters has a relay serve the Clusters of the request in the place of those
// before, which the answer and the audit entry name too. The same ones again leave no
// entry. Only a global admin may, and what no relay could serve is refused, as is a
// server ID that is no relay's.
func TestAllowClusters(t *testing.T) {
	r := newRelaysRig(t, join.WithRelays(passesOn))
	admin := r.scoped(t, "ada", access.RoleAdmin, access.Global())
	const path = "/api/v1/replicas/r9/allow"
	r.act(t, path, admin, "", `{"clusters":["prod-us","prod-eu"]}`).is(t, "other Clusters", http.StatusOK,
		`{"serverId":"r9","clusters":["prod-eu","prod-us"],"before":["dev-1","prod-eu"]}`)
	entry := r.lastAudit(t)
	for _, want := range []string{
		`"action":"control.replica.changed"`, `"target":"relay r9 from Clusters dev-1, prod-eu to Clusters prod-eu, prod-us"`,
		` of ada"`, `"role":"admin"`, `"result":"success"`,
	} {
		if !strings.Contains(entry, want) {
			t.Errorf("the audit entry is %s, without %s", entry, want)
		}
	}
	r.act(t, path, admin, "", `{"clusters":["dev-1"]}`).is(t, "one Cluster", http.StatusOK,
		`{"serverId":"r9","clusters":["dev-1"],"before":["prod-eu","prod-us"]}`)
	if entry = r.lastAudit(t); !strings.Contains(entry, `"target":"relay r9 from Clusters prod-eu, prod-us to Cluster dev-1"`) {
		t.Errorf("the audit entry is %s", entry)
	}
	proposals := r.store.Proposals
	r.act(t, path, admin, "", `{"clusters":["dev-1"]}`).is(t, "the same again", http.StatusOK,
		`{"serverId":"r9","clusters":["dev-1"],"before":["dev-1"]}`)
	if got := r.store.Proposals; got != proposals {
		t.Errorf("the same Clusters again took %d entries", got-proposals)
	}

	const invalid = access.CodeInvalid
	refused := []refusal{
		{name: "another relay", path: "/api/v1/replicas/r8/allow", body: `{"clusters":["dev-1"]}`, status: http.StatusNotFound, code: invalid},
		{name: "a replica", path: "/api/v1/replicas/r1/allow", body: `{"clusters":["dev-1"]}`, status: http.StatusNotFound, code: invalid},
		{name: "a Cluster that is not defined", body: `{"clusters":["dev-1","prod-ap"]}`, status: http.StatusNotFound, code: invalid},
		{name: "no body", status: http.StatusBadRequest, code: invalid},
		{name: "no Cluster", body: `{}`, status: http.StatusBadRequest, code: invalid},
		{name: "an empty list", body: `{"clusters":[]}`, status: http.StatusBadRequest, code: invalid},
		{name: "a Cluster twice", body: `{"clusters":["dev-1","dev-1"]}`, status: http.StatusBadRequest, code: invalid},
		{name: "no Cluster name", body: `{"clusters":["Prod EU"]}`, status: http.StatusBadRequest, code: invalid},
		{name: "another member", body: `{"clusters":["dev-1"],"role":"relay"}`, status: http.StatusBadRequest, code: invalid},
		{name: "a security-admin", body: `{"clusters":["dev-1"]}`, token: r.scoped(t, "sam", access.RoleSecurityAdmin, access.Global()), status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an operator of its Clusters", body: `{"clusters":["dev-1"]}`, token: r.scoped(t, "ope", access.RoleOperator, access.Scope{Kind: access.ScopeCluster, Name: "dev-1"}), status: http.StatusForbidden, code: access.CodeDenied},
	}
	for i := range refused {
		refused[i].method, refused[i].path, refused[i].token = http.MethodPost, cmp.Or(refused[i].path, path), cmp.Or(refused[i].token, admin)
	}
	proposals = r.store.Proposals
	r.refuses(t, refused)
	if got := r.store.Proposals; got != proposals {
		t.Errorf("the refused requests took %d entries", got-proposals)
	}

	unserved := newRelaysRig(t)
	a := unserved.act(t, path, unserved.scoped(t, "ada", access.RoleAdmin, access.Global()), "", `{"clusters":["prod-eu"]}`)
	if a.status != http.StatusBadRequest || a.Code != invalid || !strings.Contains(a.Detail, "the regional relay is Planned (M4: Multi-region)") {
		t.Errorf("in a build that serves no relay the answer is %d %s, want 400 %s with the milestone", a.status, a.body, invalid)
	}
}

// TestRemoveRelay takes a relay off the record as such, and a member as a voter,
// each with an audit entry that names which it was.
func TestRemoveRelay(t *testing.T) {
	r := newRelaysRig(t, join.WithRelays(passesOn))
	admin := r.scoped(t, "ada", access.RoleAdmin, access.Global())
	remove := func(id string) answer {
		return r.send(t, http.MethodDelete, "/api/v1/replicas/"+id, admin, nil, r.stepUp("ada"))
	}
	if a := r.send(t, http.MethodDelete, "/api/v1/replicas/r9", admin, nil, nil); a.status != http.StatusForbidden || !a.StepUp {
		t.Errorf("a removal without a step-up = %d %s, want 403 that asks for one", a.status, a.body)
	}
	for _, id := range []string{"r9", "r2"} {
		if a := remove(id); a.status != http.StatusNoContent {
			t.Errorf("DELETE %s = %d %s, want 204", id, a.status, a.body)
		}
	}
	if a := remove("r8"); a.status != http.StatusNotFound {
		t.Errorf("DELETE of a replica that there is not = %d %s, want 404", a.status, a.body)
	}
	want := []string{"relay r9: control.replica.removed relay r9", "voter r2: control.replica.removed replica r2"}
	if !slices.Equal(r.removed, want) {
		t.Errorf("removed %q, want %q", r.removed, want)
	}
}

// TestListRelays shows the relays after the replicas, with their Clusters, and
// says nothing of whether their configuration is the leader's. None of them
// counts as a voter.
func TestListRelays(t *testing.T) {
	r := newRelaysRig(t, join.WithRelays(passesOn))
	r.relay(t, "r0", "dev-2")
	at := r.clk.Now()
	r.reports(
		controlstore.LiveReport{ServerID: "r1", BinaryVersion: "0.7.0", AppliedIndex: 40, ConfigDigest: "sha256:one", At: at},
		controlstore.LiveReport{ServerID: "r2", BinaryVersion: "0.7.0", AppliedIndex: 39, ConfigDigest: "sha256:two", At: at},
		controlstore.LiveReport{ServerID: "r9", BinaryVersion: "0.7.1", AppliedIndex: 38, ConfigDigest: "sha256:relay", At: at},
	)
	// The step-up that a user's enrollment takes moves the clock on.
	admin, viewer := r.scoped(t, "ada", access.RoleAdmin, access.Global()), r.scoped(t, "vic", access.RoleViewer, access.Global())
	r.get(t, "/api/v1/replicas", admin).is(t, "the replicas", http.StatusOK, `{"replicas":[
		{"serverId":"r1","address":"r1:8092","membership":"voter","leader":true,"binaryVersion":"0.7.0","appliedIndex":40,"configDigest":"sha256:one","configMatches":true,"lastReport":"2026-12-01T12:00:00Z"},
		{"serverId":"r2","address":"r2:8092","membership":"voter","leader":false,"binaryVersion":"0.7.0","appliedIndex":39,"configDigest":"sha256:two","configMatches":false,"lastReport":"2026-12-01T12:00:00Z"},
		{"serverId":"r0","address":"control.eu.example.com:8091","membership":"relay","clusters":["dev-2"],"leader":false},
		{"serverId":"r9","address":"control.eu.example.com:8091","membership":"relay","clusters":["dev-1","prod-eu"],"leader":false,"binaryVersion":"0.7.1","appliedIndex":38,"configDigest":"sha256:relay","lastReport":"2026-12-01T12:00:00Z"}
	]}`)
	r.o.Store = quorumStore{r.o.Store}
	r.get(t, "/api/v1/replicas/health", viewer).is(t, "the health", http.StatusOK, `{"version":"99.9","voters":2,"majority":2,"reporting":2,"replicas":[
		{"serverId":"r1","membership":"voter","leader":true,"reporting":true,"binaryVersion":"0.7.0","configMatches":true,"lastReport":"2026-12-01T12:00:00Z"},
		{"serverId":"r2","membership":"voter","leader":false,"reporting":true,"binaryVersion":"0.7.0","configMatches":false,"lastReport":"2026-12-01T12:00:00Z"},
		{"serverId":"r0","membership":"relay","clusters":["dev-2"],"leader":false,"reporting":false},
		{"serverId":"r9","membership":"relay","clusters":["dev-1","prod-eu"],"leader":false,"reporting":true,"binaryVersion":"0.7.1","lastReport":"2026-12-01T12:00:00Z"}
	]}`)
}

// quorumStore is a Control Store over Raft.
type quorumStore struct{ Store }

func (quorumStore) WriteQuorum(voters int) int { return voters/2 + 1 }

// TestDriftLeavesRelaysOut: a relay has a process configuration of its own, so
// one that differs from the leader's is no Drift.
func TestDriftLeavesRelaysOut(t *testing.T) {
	r := newRelaysRig(t, join.WithRelays(passesOn))
	r.reports(
		controlstore.LiveReport{ServerID: "r1", ConfigDigest: "sha256:one"},
		controlstore.LiveReport{ServerID: "r2", ConfigDigest: "sha256:two"},
		controlstore.LiveReport{ServerID: "r9", ConfigDigest: "sha256:relay"},
	)
	got := r.configDrift()
	if len(got) != 1 || got[0].Kind != rollout.DriftConfig || got[0].ServerID != "r2" {
		t.Errorf("configDrift = %+v, want that of r2 alone", got)
	}
}
