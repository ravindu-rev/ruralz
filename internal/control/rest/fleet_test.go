// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238's TOTP, which the server checks.
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// digestOf returns a digest that stands for a Revision nobody renders.
func digestOf(name string) controlstore.Digest { return controlstore.Sum([]byte(name)) }

// ulid returns the nth ID a test makes, in the order they are made.
func ulid(n int) string { return fmt.Sprintf("01JZ%022d", n) }

// fakeEngine is a Rollout engine that answers what a test set and notes
// what it is asked for.
type fakeEngine struct {
	calls     []string
	progress  rollout.Progress
	impact    rollout.Impact
	impacts   []rollout.ClusterImpact
	drift     []rollout.Drift
	rollout   fleet.Rollout
	promotion fleet.Promotion
	err       error
}

// note records a call by its words and the operator who made it.
func (e *fakeEngine) note(by *rollout.Operator, words ...string) {
	call := strings.Join(words, " ")
	if by != nil {
		call += " by " + by.User + " as " + by.Who.Role + " " + by.Who.Actor.Kind
	}
	e.calls = append(e.calls, call)
}

// took returns the calls since it was asked last.
func (e *fakeEngine) took() string {
	out := strings.Join(e.calls, "\n")
	e.calls = nil
	return out
}

func (e *fakeEngine) Progress(_ context.Context, id string) (rollout.Progress, error) {
	e.note(nil, "progress", id)
	return e.progress, e.err
}

func (e *fakeEngine) RolloutImpact(_ context.Context, id string) (rollout.Impact, error) {
	e.note(nil, "impact", id)
	return e.impact, e.err
}

func (e *fakeEngine) StartRollout(_ context.Context, cluster string, d controlstore.Digest, by rollout.Operator) (fleet.Rollout, error) {
	e.note(&by, "start", cluster, d.String())
	return e.rollout, e.err
}

func (e *fakeEngine) PauseRollout(_ context.Context, id string, by rollout.Operator) (fleet.Rollout, error) {
	e.note(&by, "pause", id)
	return e.rollout, e.err
}

func (e *fakeEngine) ResumeRollout(_ context.Context, id string, by rollout.Operator) (fleet.Rollout, error) {
	e.note(&by, "resume", id)
	return e.rollout, e.err
}

func (e *fakeEngine) RollbackRollout(_ context.Context, id string, by rollout.Operator) (fleet.Rollout, error) {
	e.note(&by, "rollback", id)
	return e.rollout, e.err
}

func (e *fakeEngine) ApproveRollout(_ context.Context, id string, d controlstore.Digest, by rollout.Operator) (fleet.Rollout, error) {
	e.note(&by, "approve Rollout", id, d.String())
	return e.rollout, e.err
}

func (e *fakeEngine) RejectRollout(_ context.Context, id string, d controlstore.Digest, reason string, by rollout.Operator) error {
	e.note(&by, "reject Rollout", id, d.String(), reason)
	return e.err
}

func (e *fakeEngine) PromotionImpact(_ context.Context, id string) ([]rollout.ClusterImpact, error) {
	e.note(nil, "impacts", id)
	return e.impacts, e.err
}

func (e *fakeEngine) ApprovePromotion(_ context.Context, id string, d controlstore.Digest, by rollout.Operator) (fleet.Promotion, error) {
	e.note(&by, "approve promotion", id, d.String())
	return e.promotion, e.err
}

func (e *fakeEngine) RejectPromotion(_ context.Context, id string, d controlstore.Digest, reason string, by rollout.Operator) (fleet.Promotion, error) {
	e.note(&by, "reject promotion", id, d.String(), reason)
	return e.promotion, e.err
}

func (e *fakeEngine) RetryPromotion(_ context.Context, id string, by rollout.Operator) (fleet.Promotion, error) {
	e.note(&by, "retry promotion", id)
	return e.promotion, e.err
}

func (e *fakeEngine) Drift(context.Context) ([]rollout.Drift, error) { return e.drift, e.err }

func (e *fakeEngine) RedeliverNode(_ context.Context, id string, by rollout.Operator) error {
	e.note(&by, "redeliver", id)
	return e.err
}

func (e *fakeEngine) QuarantineNode(_ context.Context, id, reason string, by rollout.Operator) error {
	e.note(&by, "quarantine", id, reason)
	return e.err
}

// fleetStore is the leader's Control Store with the reports of its
// replicas.
type fleetStore struct {
	leaderStore
	reports []raft.LiveReport
}

func (fleetStore) Leader() (controlstore.ServerID, string) { return "r1", "r1:8092" }
func (s fleetStore) LiveReports() []raft.LiveReport        { return s.reports }

// fleetRig is a gitRig with a Rollout engine and Nodes: two Clusters in dev
// and two in prod, which requires approval, in storeEpoch 7.
type fleetRig struct {
	*gitRig
	engine *fakeEngine
	// secrets are the TOTP secrets of the users operator made.
	secrets map[string][]byte
}

func newFleetRig(t *testing.T) *fleetRig {
	t.Helper()
	r := &fleetRig{gitRig: newGitRig(t), engine: &fakeEngine{}, secrets: map[string][]byte{}}
	approve := true
	for name, spec := range map[string]v1alpha1.EnvironmentSpec{
		"dev":  {Variables: map[string]string{"ORDERS_ADDR": "orders.dev:80"}},
		"prod": {Variables: map[string]string{"ORDERS_ADDR": "orders.prod:80"}, Promotion: &v1alpha1.Promotion{From: "dev", RequireApproval: &approve}},
	} {
		r.put(t, fleet.BucketEnvironments, name, fleet.Environment{Name: name, Spec: spec, Source: commitOf("defs"), At: r.clk.Now()})
	}
	r.o.Store, r.o.Rollouts = fleetStore{leaderStore: leaderStore{mem: r.store}}, r.engine
	r.commitOps(t, controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 7, Epoch: 7, Signed: []byte("{}")}})
	for name, environment := range map[string]string{"dev-1": "dev", "dev-2": "dev", "prod-eu": "prod", "prod-us": "prod"} {
		r.put(t, fleet.BucketClusters, name, fleet.Cluster{Name: name, Spec: v1alpha1.ClusterSpec{Environment: environment}, Source: commitOf("defs"), At: r.clk.Now()})
	}
	return r
}

// commitOf returns the change of a commit.
func commitOf(ref string) fleet.Source {
	return fleet.Source{Kind: fleet.SourceGit, Name: "https://git.example/shop", Ref: ref, Time: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)}
}

// sourceJSON is what commitOf returns as an answer carries it.
func sourceJSON(ref string) string {
	return `{"kind":"git","name":"https://git.example/shop","ref":"` + ref + `","time":"2026-12-01T11:00:00Z"}`
}

// commitOps commits ops as one entry.
func (r *fleetRig) commitOps(t *testing.T, ops ...controlstore.Op) {
	t.Helper()
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
}

// put commits a record.
func (r *fleetRig) put(t *testing.T, bucket, key string, rec any) {
	t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	r.commitOps(t, op)
}

// record records a Revision without content.
func (r *fleetRig) record(t *testing.T, environment string, d controlstore.Digest, meta fleet.RevisionMeta) {
	t.Helper()
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	r.commitOps(t, controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: environment, Digest: d, Meta: b, RecordedAt: r.clk.Now()}})
}

// assign accepts assignments of a Cluster, the first at assignmentSeq 1.
func (r *fleetRig) assign(t *testing.T, cluster, environment string, digests ...controlstore.Digest) {
	t.Helper()
	for i, d := range digests {
		r.commitOps(t, controlstore.Assign{Assignment: controlstore.Assignment{
			Cluster: cluster, Environment: environment, Digest: d, RolloutID: ulid(i), Fence: controlstore.Fence{Epoch: 7, Seq: uint64(i + 1)}, Signed: []byte("{}"),
		}})
	}
}

// promote accepts a Cluster's first promotion.
func (r *fleetRig) promote(t *testing.T, cluster string, d controlstore.Digest) {
	t.Helper()
	r.commitOps(t, controlstore.Promote{Promotion: controlstore.Promotion{Cluster: cluster, PromotedDigest: d, Fence: controlstore.Fence{Epoch: 7, Seq: 1}, Signed: []byte("{}")}})
}

// root is the admin who grants what the tests need.
func root() access.Who {
	return access.Who{Actor: audit.Actor{Kind: "user", Name: "root"}, Role: access.RoleAdmin}
}

// scoped returns a token of a new user with one role in a scope.
func (r *fleetRig) scoped(t *testing.T, user, role string, scope access.Scope) string {
	t.Helper()
	return r.granted(t, user, access.Grant{Role: role, Scope: scope})
}

// granted returns a token of a new user with some roles.
func (r *fleetRig) granted(t *testing.T, user string, grants ...access.Grant) string {
	t.Helper()
	enroll, _, err := r.users.CreateUser(t.Context(), user, grants, root())
	if err != nil {
		t.Fatal(err)
	}
	_, uri, err := r.users.Enroll(t.Context(), enroll, "correct horse battery staple", "192.0.2.1:5000")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	if r.secrets[user], err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret")); err != nil {
		t.Fatal(err)
	}
	token, _, err := r.users.CreateToken(t.Context(), access.TokenSpec{User: user}, root())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// stepUp returns the header with a user's TOTP code, a step after the last
// one.
func (r *fleetRig) stepUp(user string) map[string]string {
	r.clk.Advance(30 * time.Second)
	var step [8]byte
	binary.BigEndian.PutUint64(step[:], uint64(r.clk.Now().Unix()/30)) //nolint:gosec // G115: positive.
	mac := hmac.New(sha1.New, r.secrets[user])
	mac.Write(step[:])
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 0x0f
	return map[string]string{HeaderTOTP: fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[at:at+4])&0x7fffffff%1_000_000)}
}

// get reads a path with a token.
func (r *fleetRig) get(t *testing.T, path, token string) answer {
	t.Helper()
	return r.send(t, http.MethodGet, path, token, nil, nil)
}

// act posts a JSON body, without one for an empty text, with a user's
// step-up unless that is empty.
func (r *fleetRig) act(t *testing.T, path, token, user, body string) answer {
	t.Helper()
	var header map[string]string
	if user != "" {
		header = r.stepUp(user)
	}
	return r.send(t, http.MethodPost, path, token, strings.NewReader(body), header)
}

// is compares an answer's status and JSON body with the wanted ones, in
// which NAME stands for the digest of that name between angle brackets.
func (a answer) is(t *testing.T, what string, status int, want string) {
	t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		want = strings.ReplaceAll(want, "<"+name+">", digestOf(name).String())
	}
	var got, wanted any
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatalf("%s: the wanted JSON: %v\n%s", what, err, want)
	}
	if err := json.Unmarshal(a.body, &got); err != nil {
		t.Fatalf("%s: %d %s: %v", what, a.status, a.body, err)
	}
	if a.status != status || !reflect.DeepEqual(got, wanted) {
		var b bytes.Buffer
		_ = json.Indent(&b, a.body, "", "  ")
		t.Errorf("%s: %d\n%s\nwant %d\n%s", what, a.status, b.Bytes(), status, want)
	}
}

// names returns the member name of every element of the list in an answer.
func (a answer) names(t *testing.T, list, name string) string {
	t.Helper()
	var got map[string]json.RawMessage
	a.into(t, http.StatusOK, &got)
	var items []map[string]any
	if err := json.Unmarshal(got[list], &items); err != nil {
		t.Fatalf("%s: %v", a.body, err)
	}
	var out []string
	for _, item := range items {
		out = append(out, fmt.Sprint(item[name]))
	}
	return strings.Join(out, " ")
}

// refusal is a request that is refused.
type refusal struct {
	name, method, path, token string
	// stepUp is the user whose code the request carries, empty for none.
	stepUp, body string
	status       int
	code         string
}

// refuses sends every request and compares its status and code.
func (r *fleetRig) refuses(t *testing.T, all []refusal) {
	t.Helper()
	for _, tt := range all {
		var a answer
		if tt.method == http.MethodGet {
			a = r.get(t, tt.path, tt.token)
		} else {
			a = r.act(t, tt.path, tt.token, tt.stepUp, tt.body)
		}
		if a.status != tt.status || a.Code != tt.code {
			t.Errorf("%s: %s %s answers %d %s, want %d %s", tt.name, tt.method, tt.path, a.status, a.body, tt.status, tt.code)
		}
	}
	if calls := r.engine.took(); calls != "" {
		t.Errorf("the refused requests reached the Rollout engine: %s", calls)
	}
}
