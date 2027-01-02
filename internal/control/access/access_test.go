// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package access

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/authenticator"
)

// rig is a Directory over an in-memory Control Store.
type rig struct {
	clk   *clocktest.Fake
	store *controlstoretest.Store
	d     *Directory
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigOf(t, nil)
}

// newRigOf returns a rig whose Directory takes its salts, secrets and IDs from
// random, crypto/rand when that is nil.
func newRigOf(t *testing.T, random io.Reader) *rig {
	t.Helper()
	clk := clocktest.New(time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	k := make([]byte, keys.KEKSize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	kek, err := keys.NewKEK(k)
	if err != nil {
		t.Fatal(err)
	}
	c, err := keys.New(keys.Options{Store: store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{clk: clk, store: store, d: New(Options{Store: store, Sealer: c, Clock: clk, Iterations: 1000, Rand: random})}
}

// newUser creates and enrolls an account with the tests' password and
// returns its otpauth URI.
func (r *rig) newUser(t *testing.T, name string, grants []Grant) (string, error) {
	t.Helper()
	token, _, err := r.d.CreateUser(t.Context(), name, grants, admin())
	if err != nil {
		return "", err
	}
	_, uri, err := r.d.Enroll(t.Context(), token, "correct horse battery", "10.0.0.3:1")
	return uri, err
}

// admin is the acting principal of the tests.
func admin() Who {
	return Who{Actor: audit.Actor{Kind: "user", Name: "root"}, Role: RoleAdmin, Source: "10.0.0.1:5000"}
}

// appOf returns the authenticator app that scanned an otpauth URI.
func appOf(t *testing.T, uri string) *authenticator.App {
	t.Helper()
	app, err := authenticator.New(uri)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// code returns the code that an authenticator app shows now, once that is no
// code of the steps before.
func (r *rig) code(app *authenticator.App) string {
	step := authenticator.StepOf(r.clk.Now())
	for fresh := app.Fresh(step); step < fresh; step++ {
		r.clk.Advance(totpStep)
	}
	return app.Code(step)
}

// wrongCode returns a code that is not that of an authenticator app now.
func (r *rig) wrongCode(app *authenticator.App) string {
	return app.Wrong(authenticator.StepOf(r.clk.Now()))
}

// codeOf returns err's RZ code.
func codeOf(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// TestTOTPVectors checks the RFC 6238 SHA-1 vectors, six digits.
func TestTOTPVectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		if got := totpCode(secret, unix/30); got != want {
			t.Errorf("TOTP at %d = %s, want %s", unix, got, want)
		}
	}
	now := time.Unix(59, 0)
	if step, ok := totpMatch(secret, "287082", now.Add(totpStep)); !ok || step != 1 {
		t.Errorf("a code one step old = %d, %v", step, ok)
	}
	if _, ok := totpMatch(secret, "287082", now.Add(2*totpStep)); ok {
		t.Error("a code two steps old passed")
	}
	if _, ok := totpMatch(secret, "28708", now); ok {
		t.Error("a five-digit code passed")
	}
}

// TestPassword hashes with a salt and the iteration count it records.
func TestPassword(t *testing.T) {
	a, err := hashPassword(rand.Reader, "correct horse battery", 1000)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := hashPassword(rand.Reader, "correct horse battery", 1000)
	if !a.verify("correct horse battery") || a.verify("correct horse batterz") || string(a.Hash) == string(b.Hash) || a.Iterations != 1000 {
		t.Error("hashPassword does not salt, verify or record its iterations")
	}
	if New(Options{}).o.Iterations != DefaultIterations {
		t.Error("the default iteration count is not 600,000")
	}
}

// TestCreateUserAndLogin creates an account, signs in once per TOTP code
// and refuses every bad credential alike.
func TestCreateUserAndLogin(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "alice", []Grant{{Role: RoleOperator, Scope: Global()}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uri, "otpauth://totp/Ruralz%20Control:alice?") || !strings.Contains(uri, "issuer=Ruralz%20Control&") {
		t.Errorf("otpauth URI = %s", uri)
	}
	app := appOf(t, uri)
	if _, err := r.newUser(t, "alice", nil); !errors.Is(err, ErrExists) {
		t.Errorf("a second alice = %v, want ErrExists", err)
	}
	if _, _, err := r.d.CreateUser(t.Context(), "Alice", nil, admin()); codeOf(err) != CodeInvalid {
		t.Errorf("a bad name = %v, want %s", err, CodeInvalid)
	}
	if _, err := r.newUser(t, "carol", []Grant{{Role: "root", Scope: Global()}}); codeOf(err) != CodeInvalid {
		t.Errorf("an unknown role = %v", err)
	}
	for name, tc := range map[string]struct{ user, password, code string }{
		"a wrong password": {"alice", "wrong password!!", r.code(app)},
		"a wrong code":     {"alice", "correct horse battery", r.wrongCode(app)},
		"an unknown user":  {"zed", "correct horse battery", r.code(app)},
	} {
		if _, _, _, err := r.d.Login(t.Context(), tc.user, tc.password, tc.code, "10.0.0.2:1"); codeOf(err) != CodeAuthentication {
			t.Errorf("%s: Login = %v, want %s", name, err, CodeAuthentication)
		}
	}
	code := r.code(app)
	cookie, csrf, expires, err := r.d.Login(t.Context(), "alice", "correct horse battery", code, "10.0.0.2:1")
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(r.clk.Now().Add(SessionLifetime)) || csrf == "" {
		t.Errorf("session expires %v, csrf %q", expires, csrf)
	}
	if _, _, _, err := r.d.Login(t.Context(), "alice", "correct horse battery", code, "10.0.0.2:1"); codeOf(err) != CodeAuthentication {
		t.Errorf("a reused code = %v, want %s", err, CodeAuthentication)
	}
	p, err := r.d.AuthenticateSession(cookie)
	if err != nil || p.User != "alice" || p.Kind != KindSession || p.CSRF != csrf || !p.Allows(RoleViewer, Scope{Kind: ScopeCluster, Name: "c"}) {
		t.Errorf("AuthenticateSession = %+v, %v", p, err)
	}
	r.clk.Advance(SessionLifetime)
	if _, err := r.d.AuthenticateSession(cookie); codeOf(err) != CodeAuthentication {
		t.Errorf("an expired session = %v", err)
	}
	if n, err := r.d.Sweep(t.Context()); err != nil || n != 1 {
		t.Errorf("Sweep = %d, %v", n, err)
	}
}

// TestSweepTakesAnyBacklog: more expired sessions than one 1 MiB Raft
// entry can delete, as a deployment without a leader for longer than a
// session lives accumulates, are all deleted by one sweep, in several
// entries.
func TestSweepTakesAnyBacklog(t *testing.T) {
	r := newRig(t)
	const expired = 12000
	var ops []controlstore.Op
	for i := range expired {
		b, err := json.Marshal(sessionRecord{User: "alice", Expires: r.clk.Now().Add(SessionLifetime)})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, controlstore.Put{Bucket: bucketSessions, Key: fmt.Sprintf("%064x", i), Value: b})
	}
	for batch := range slices.Chunk(ops, 1000) {
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: batch}); err != nil {
			t.Fatal(err)
		}
	}
	r.clk.Advance(SessionLifetime)
	before := r.store.Proposals
	if n, err := r.d.Sweep(t.Context()); err != nil || n != expired {
		t.Errorf("Sweep of %d expired sessions = %d, %v", expired, n, err)
	}
	if r.store.Proposals-before < 2 {
		t.Errorf("the sweep took %d entries, want several", r.store.Proposals-before)
	}
	if n, err := r.d.Sweep(t.Context()); err != nil || n != 0 {
		t.Errorf("a second sweep = %d, %v, want nothing left", n, err)
	}
}

// TestStepUpAndLogout consumes a fresh code and ends a session.
func TestStepUpAndLogout(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	app := appOf(t, uri)
	if err := r.d.StepUp(t.Context(), "alice", r.code(app)); err != nil {
		t.Fatal(err)
	}
	if err := r.d.StepUp(t.Context(), "alice", r.code(app)); codeOf(err) != CodeAuthentication {
		t.Errorf("a reused step-up code = %v", err)
	}
	r.clk.Advance(totpStep)
	cookie, _, _, err := r.d.Login(t.Context(), "alice", "correct horse battery", r.code(app), "s")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.d.Logout(t.Context(), cookie, "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.AuthenticateSession(cookie); codeOf(err) != CodeAuthentication {
		t.Errorf("a logged-out session = %v", err)
	}
}

// TestTokens issues scoped expiring API tokens whose grants follow the
// user's bindings.
func TestTokens(t *testing.T) {
	r := newRig(t)
	ops := Grant{Role: RoleOperator, Scope: Global()}
	audGrant := Grant{Role: RoleAuditor, Scope: Global()}
	if _, err := r.newUser(t, "ci", []Grant{ops, audGrant}); err != nil {
		t.Fatal(err)
	}
	tok, meta, err := r.d.CreateToken(t.Context(), TokenSpec{User: "ci", Grants: []Grant{ops}}, admin())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, TokenPrefix+meta.ID+".") || !meta.Expires.Equal(r.clk.Now().Add(DefaultTokenDays*24*time.Hour)) {
		t.Errorf("token %s, meta %+v", tok, meta)
	}
	p, err := r.d.AuthenticateBearer(tok)
	if err != nil || p.Kind != KindToken || p.User != "ci" || len(p.Grants) != 1 || p.Allows(RoleAuditor, Global()) {
		t.Errorf("AuthenticateBearer = %+v, %v", p, err)
	}
	for name, spec := range map[string]TokenSpec{
		"a grant the user lacks":   {User: "ci", Grants: []Grant{{Role: RoleAdmin, Scope: Global()}}},
		"an unknown operation":     {User: "ci", Operations: []string{"nodes.erase"}},
		"never without operations": {User: "ci", Never: true},
		"too long":                 {User: "ci", Days: MaxTokenDays + 1},
		"a negative lifetime":      {User: "ci", Days: -1},
		"the unmatched pseudo-op":  {User: "ci", Operations: []string{"_unmatched"}},
	} {
		if _, _, err := r.d.CreateToken(t.Context(), spec, admin()); codeOf(err) != CodeInvalid {
			t.Errorf("%s: CreateToken = %v, want %s", name, err, CodeInvalid)
		}
	}
	scoped, smeta, err := r.d.CreateToken(t.Context(), TokenSpec{User: "ci", Operations: []string{"replicas.create", "replicas.delete"}, Never: true}, admin())
	if err != nil || !smeta.Expires.IsZero() {
		t.Fatalf("a never-expiring scoped token = %+v, %v", smeta, err)
	}
	sp, _ := r.d.AuthenticateBearer(scoped)
	if !sp.Admits("replicas.delete") || sp.Admits("audit.list") {
		t.Error("the scoped token's operations are not enforced")
	}
	id, _, _ := parseToken(tok)
	if _, err := r.d.AuthenticateBearer(TokenPrefix + id + "." + strings.Repeat("A", 43)); codeOf(err) != CodeAuthentication {
		t.Errorf("a forged secret = %v", err)
	}
	v, _ := r.d.List()
	var opsBinding string
	for _, b := range v.Bindings {
		if b.Role == RoleOperator {
			opsBinding = b.ID
		}
	}
	if _, err := r.d.DeleteBinding(t.Context(), opsBinding, admin()); err != nil {
		t.Fatal(err)
	}
	if p, _ := r.d.AuthenticateBearer(tok); len(p.Grants) != 0 {
		t.Errorf("a token keeps a grant its user lost: %+v", p.Grants)
	}
	r.clk.Advance(DefaultTokenDays * 24 * time.Hour)
	if _, err := r.d.AuthenticateBearer(tok); codeOf(err) != CodeAuthentication {
		t.Errorf("an expired token = %v", err)
	}
	if err := r.d.DeleteToken(t.Context(), smeta.ID, admin()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.AuthenticateBearer(scoped); codeOf(err) != CodeAuthentication {
		t.Errorf("a revoked token = %v", err)
	}
}

// TestPrincipalExpires: a principal carries when its session or API token
// ends, and nothing for a token that never does.
func TestPrincipalExpires(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "ci", []Grant{{Role: RoleViewer, Scope: Global()}})
	if err != nil {
		t.Fatal(err)
	}
	secret, _, ends, err := r.d.Login(t.Context(), "ci", "correct horse battery", r.code(appOf(t, uri)), "10.0.0.3:1")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := r.d.AuthenticateSession(secret); err != nil || !p.Expires.Equal(ends) || !ends.Equal(r.clk.Now().Add(SessionLifetime)) {
		t.Errorf("a session's principal ends at %s, %v, want %s", p.Expires, err, ends)
	}
	for name, tc := range map[string]struct {
		spec TokenSpec
		want time.Time
	}{
		"no lifetime given": {TokenSpec{User: "ci"}, r.clk.Now().Add(DefaultTokenDays * 24 * time.Hour)},
		"the shortest":      {TokenSpec{User: "ci", Days: MinTokenDays}, r.clk.Now().Add(MinTokenDays * 24 * time.Hour)},
		"the longest":       {TokenSpec{User: "ci", Days: MaxTokenDays}, r.clk.Now().Add(MaxTokenDays * 24 * time.Hour)},
		"never, automation": {TokenSpec{User: "ci", Operations: []string{"replicas.delete"}, Never: true}, time.Time{}},
	} {
		tok, _, err := r.d.CreateToken(t.Context(), tc.spec, admin())
		if err != nil {
			t.Fatal(err)
		}
		if p, err := r.d.AuthenticateBearer(tok); err != nil || !p.Expires.Equal(tc.want) {
			t.Errorf("%s: the principal ends at %s, %v, want %s", name, p.Expires, err, tc.want)
		}
	}
}

// TestTokenWithoutGrants: the token of a user without bindings lists no
// grants, as an empty array rather than null.
func TestTokenWithoutGrants(t *testing.T) {
	r := newRig(t)
	if _, err := r.newUser(t, "idle", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.d.CreateToken(t.Context(), TokenSpec{User: "idle"}, admin()); err != nil {
		t.Fatal(err)
	}
	v, err := r.d.List()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"grants":[]`) || strings.Contains(string(b), "null") {
		t.Errorf("the access state = %s", b)
	}
}

// TestDeleteUser removes the account's bindings, tokens, sessions and
// TOTP secret.
func TestDeleteUser(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "alice", []Grant{{Role: RoleViewer, Scope: Global()}})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := r.d.CreateToken(t.Context(), TokenSpec{User: "alice"}, admin())
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, _, err := r.d.Login(t.Context(), "alice", "correct horse battery", r.code(appOf(t, uri)), "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.CreateSigningKey(t.Context(), "alice", sshKey(t), admin()); err != nil {
		t.Fatal(err)
	}
	if err := r.d.DeleteUser(t.Context(), "alice", admin()); err != nil {
		t.Fatal(err)
	}
	v, _ := r.d.List()
	if len(v.Users) != 0 || len(v.Bindings) != 0 || len(v.Tokens) != 0 || len(v.SigningKeys) != 0 {
		t.Errorf("left behind %+v", v)
	}
	if _, err := r.d.AuthenticateSession(cookie); err == nil {
		t.Error("the session survived")
	}
	if _, err := r.d.AuthenticateBearer(tok); err == nil {
		t.Error("the token survived")
	}
	if err := r.d.DeleteUser(t.Context(), "alice", admin()); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second delete = %v", err)
	}
	if _, err := r.d.CreateBinding(t.Context(), "alice", Grant{Role: RoleViewer, Scope: Global()}, admin()); !errors.Is(err, ErrNotFound) {
		t.Errorf("a binding for a deleted user = %v", err)
	}
}

// TestBootstrap: the bootstrap credential admits until a global admin and
// security-admin exist and its join tokens are redeemed, or 24 hours
// pass.
func TestBootstrap(t *testing.T) {
	r := newRig(t)
	cred, err := NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.d.CreateBootstrap(t.Context(), cred, admin()); err != nil {
		t.Fatal(err)
	}
	if p, err := r.d.AuthenticateBearer(cred); err != nil || p.Kind != KindBootstrap {
		t.Fatalf("AuthenticateBearer = %+v, %v", p, err)
	}
	other, _ := NewBootstrapCredential(rand.Reader)
	if _, err := r.d.AuthenticateBearer(other); codeOf(err) != CodeAuthentication {
		t.Errorf("another credential = %v", err)
	}
	op, err := r.d.BootstrapJoinTokenOp("01JTOKEN0000000000000000AA")
	if err != nil {
		t.Fatal(err)
	}
	token := controlstore.Put{Bucket: joinTokenBucket, Key: "01JTOKEN0000000000000000AA", Value: []byte(`{}`)}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op, token}}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct{ name, role string }{{"root", RoleAdmin}, {"sec", RoleSecurityAdmin}} {
		if _, err := r.newUser(t, u.name, []Grant{{Role: u.role, Scope: Global()}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.d.AuthenticateBearer(cred); err != nil {
		t.Errorf("the credential ended while its join token waits: %v", err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Delete{Bucket: joinTokenBucket, Key: "01JTOKEN0000000000000000AA"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.AuthenticateBearer(cred); codeOf(err) != CodeAuthentication {
		t.Errorf("the credential outlived its purpose: %v", err)
	}
	r2 := newRig(t)
	if err := r2.d.CreateBootstrap(t.Context(), cred, admin()); err != nil {
		t.Fatal(err)
	}
	r2.clk.Advance(BootstrapLifetime)
	if _, err := r2.d.AuthenticateBearer(cred); codeOf(err) != CodeAuthentication {
		t.Errorf("an expired credential = %v", err)
	}
	if !MayBootstrapCreate([]Grant{{Role: RoleAdmin, Scope: Global()}}) || MayBootstrapCreate([]Grant{{Role: RoleViewer, Scope: Global()}}) || MayBootstrapCreate(nil) {
		t.Error("MayBootstrapCreate")
	}
	if err := r2.d.CreateBootstrap(t.Context(), "rzboot1.short", admin()); err == nil {
		t.Error("a malformed bootstrap credential was stored")
	}
}

// TestIsStoredBootstrap: a replica that wrote a bootstrap credential finds out
// whether the Control Store holds that one, another or none, whether or not it
// still admits.
func TestIsStoredBootstrap(t *testing.T) {
	r := newRig(t)
	ours, err := NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(when, cred string, wantStored, wantSame bool) {
		t.Helper()
		if stored, same, err := r.d.IsStoredBootstrap(cred); err != nil || stored != wantStored || same != wantSame {
			t.Errorf("IsStoredBootstrap %s = %v, %v, %v, want %v, %v", when, stored, same, err, wantStored, wantSame)
		}
	}
	expect("before one is stored", ours, false, false)
	if err := r.d.CreateBootstrap(t.Context(), theirs, admin()); err != nil {
		t.Fatal(err)
	}
	// A second one is without effect, and no error.
	if err := r.d.CreateBootstrap(t.Context(), ours, admin()); err != nil {
		t.Fatal(err)
	}
	expect("of the one that is not stored", ours, true, false)
	expect("of the stored one", theirs, true, true)
	r.clk.Advance(BootstrapLifetime)
	expect("of the stored one after its end", theirs, true, true)
}

// TestRoles: inclusion and scope coverage.
func TestRoles(t *testing.T) {
	for _, tc := range []struct {
		role, need string
		want       bool
	}{
		{RoleAdmin, RoleAuditor, true},
		{RoleAdmin, RoleSecurityAdmin, true},
		{RoleAdmin, RoleApprover, false},
		{RoleOperator, RoleViewer, true},
		{RoleOperator, RoleEditor, false},
		{RoleAuditor, RoleViewer, false},
		{RoleApprover, RoleApprover, true},
		{RoleViewer, RoleAuditor, false},
	} {
		if got := Includes(tc.role, tc.need); got != tc.want {
			t.Errorf("Includes(%s, %s) = %v", tc.role, tc.need, got)
		}
	}
	p := Principal{Grants: []Grant{{Role: RoleOperator, Scope: Scope{Kind: ScopeCluster, Name: "eu"}}}}
	if !p.Allows(RoleViewer, Scope{Kind: ScopeCluster, Name: "eu"}) || p.Allows(RoleViewer, Scope{Kind: ScopeCluster, Name: "us"}) || p.Allows(RoleViewer, Global()) {
		t.Error("a Cluster-scoped grant covers the wrong scopes")
	}
}

// TestAllowsIn: a global grant covers every Environment and Cluster, an
// Environment's its Clusters, and a Cluster's neither its Environment nor
// another Cluster.
func TestAllowsIn(t *testing.T) {
	global := Grant{Role: RoleViewer, Scope: Global()}
	prod := Grant{Role: RoleOperator, Scope: Scope{Kind: ScopeEnvironment, Name: "prod"}}
	eu := Grant{Role: RoleOperator, Scope: Scope{Kind: ScopeCluster, Name: "prod-eu"}}
	for _, tc := range []struct {
		name                       string
		grant                      Grant
		need, environment, cluster string
		want                       bool
	}{
		{"global, a Cluster", global, RoleViewer, "prod", "prod-eu", true},
		{"global, an Environment", global, RoleViewer, "prod", "", true},
		{"global, another role", global, RoleOperator, "prod", "prod-eu", false},
		{"an Environment's Cluster", prod, RoleOperator, "prod", "prod-eu", true},
		{"the Environment", prod, RoleOperator, "prod", "", true},
		{"an included role", prod, RoleViewer, "prod", "prod-us", true},
		{"another Environment's Cluster", prod, RoleOperator, "staging", "staging-eu", false},
		{"nothing named", prod, RoleOperator, "", "", false},
		{"the Cluster", eu, RoleOperator, "prod", "prod-eu", true},
		{"another Cluster", eu, RoleOperator, "prod", "prod-us", false},
		{"the Cluster's Environment", eu, RoleOperator, "prod", "", false},
	} {
		p := Principal{Grants: []Grant{tc.grant}}
		if got := p.AllowsIn(tc.need, tc.environment, tc.cluster); got != tc.want {
			t.Errorf("%s: AllowsIn(%s, %q, %q) = %v, want %v", tc.name, tc.need, tc.environment, tc.cluster, got, tc.want)
		}
	}
	p := Principal{Grants: []Grant{eu}}
	if !p.AllowsAnywhere(RoleViewer) || p.AllowsAnywhere(RoleApprover) || (Principal{}).AllowsAnywhere(RoleViewer) {
		t.Error("AllowsAnywhere does not follow the principal's grants")
	}
}

// TestLoginFailuresReadAlike: a wrong password, a wrong code and a reused
// code are the same failure, so the answer names no factor.
func TestLoginFailuresReadAlike(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	app := appOf(t, uri)
	code := r.code(app)
	if _, _, _, err := r.d.Login(t.Context(), "alice", "correct horse battery", code, "s"); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, tc := range []struct{ password, code string }{
		{"wrong password!!", code}, {"correct horse battery", r.wrongCode(app)}, {"correct horse battery", code},
	} {
		_, _, _, err := r.d.Login(t.Context(), "alice", tc.password, tc.code, "s")
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] || msgs[1] != msgs[2] {
		t.Errorf("sign-in failures differ: %q", msgs)
	}
}

// secretReader yields a TOTP secret where one is read, and random bytes for
// all else.
type secretReader string

func (s secretReader) Read(p []byte) (int, error) {
	if len(p) == len(s) {
		return copy(p, s), nil
	}
	return rand.Read(p)
}

// TestEqualCodesOfTwoSteps: each code is accepted once, also where the next
// step has the same one, as happens to one step in a million: its person uses
// the code of the step after it.
func TestEqualCodesOfTwoSteps(t *testing.T) {
	// The step has the code of the one before it, with this secret.
	const step, secret = 62075369, "12345678901234567890"
	r := newRigOf(t, secretReader(secret))
	r.clk.Set(authenticator.StartOf(step - 1))
	uri, err := r.newUser(t, "alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	app := appOf(t, uri)
	code := app.Code(step - 1)
	if code != app.Code(step) {
		t.Fatalf("the codes of the two steps are %s and %s", code, app.Code(step))
	}
	if err := r.d.StepUp(t.Context(), "alice", code); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(totpStep)
	if err := r.d.StepUp(t.Context(), "alice", app.Code(step)); codeOf(err) != CodeAuthentication {
		t.Errorf("a code used in the step before = %v, want %s", err, CodeAuthentication)
	}
	if err := r.d.StepUp(t.Context(), "alice", r.code(app)); err != nil || !r.clk.Now().Equal(authenticator.StartOf(step+1)) {
		t.Errorf("the next code, at %v = %v, want it accepted at %v", r.clk.Now(), err, authenticator.StartOf(step+1).UTC())
	}
}

// TestDeletedUsersPrincipalsAdmitNothing: a session or token whose user
// record is gone, as when it was created during the user's deletion,
// authenticates no one.
func TestDeletedUsersPrincipalsAdmitNothing(t *testing.T) {
	r := newRig(t)
	uri, err := r.newUser(t, "alice", []Grant{{Role: RoleViewer, Scope: Global()}})
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, _, err := r.d.Login(t.Context(), "alice", "correct horse battery", r.code(appOf(t, uri)), "s")
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := r.d.CreateToken(t.Context(), TokenSpec{User: "alice"}, admin())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Delete{Bucket: bucketUsers, Key: "alice"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.AuthenticateSession(cookie); codeOf(err) != CodeAuthentication {
		t.Errorf("a session of a deleted user = %v", err)
	}
	if _, err := r.d.AuthenticateBearer(tok); codeOf(err) != CodeAuthentication {
		t.Errorf("a token of a deleted user = %v", err)
	}
}

// TestNeverExpiringScope: only a token scoped to the replacement Job's
// operations may never expire.
func TestNeverExpiringScope(t *testing.T) {
	r := newRig(t)
	if _, err := r.newUser(t, "job", []Grant{{Role: RoleAdmin, Scope: Global()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.d.CreateToken(t.Context(), TokenSpec{User: "job", Operations: []string{"replicas.delete", "access.users.create"}, Never: true}, admin()); codeOf(err) != CodeInvalid {
		t.Errorf("a never-expiring token for Access = %v, want %s", err, CodeInvalid)
	}
	want := []string{"trust.get", "replicas.list", "replicas.create", "replicas.delete"}
	if got := AutomationOperations(); !slices.Equal(got, want) {
		t.Errorf("AutomationOperations = %v, want the replacement Job's %v", got, want)
	}
	job := []string{"replicas.list", "replicas.create", "replicas.delete"}
	tok, _, err := r.d.CreateToken(t.Context(), TokenSpec{User: "job", Operations: job, Never: true}, admin())
	if err != nil {
		t.Fatalf("the replacement Job's token = %v", err)
	}
	p, err := r.d.AuthenticateBearer(tok)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range job {
		if !p.Admits(op) {
			t.Errorf("the replacement Job's token does not admit %s", op)
		}
	}
	for _, op := range []string{"replicas.transfer", "access.users.create", "audit.list"} {
		if p.Admits(op) {
			t.Errorf("the replacement Job's token admits %s", op)
		}
	}
}

// TestEnroll: an account signs in only after its person redeems the
// one-time token with their own password; a used, forged or expired token
// is refused alike.
func TestEnroll(t *testing.T) {
	r := newRig(t)
	token, expires, err := r.d.CreateUser(t.Context(), "dana", []Grant{{Role: RoleViewer, Scope: Global()}}, admin())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, EnrollPrefix) || !expires.Equal(r.clk.Now().Add(EnrollmentLifetime)) {
		t.Errorf("token %q expires %v", token, expires)
	}
	if v, _ := r.d.List(); len(v.Users) != 1 || v.Users[0].Enrolled {
		t.Errorf("a new account is enrolled: %+v", v.Users)
	}
	if _, _, _, err := r.d.Login(t.Context(), "dana", "correct horse battery", "000000", "s"); codeOf(err) != CodeAuthentication {
		t.Errorf("an unenrolled sign-in = %v", err)
	}
	if _, _, err := r.d.Enroll(t.Context(), token, "short", "s"); codeOf(err) != CodeInvalid {
		t.Errorf("a short password = %v, want %s", err, CodeInvalid)
	}
	user, uri, err := r.d.Enroll(t.Context(), token, "my own long password", "s")
	if err != nil || user != "dana" {
		t.Fatalf("Enroll = %s, %v", user, err)
	}
	if _, _, _, err := r.d.Login(t.Context(), "dana", "my own long password", r.code(appOf(t, uri)), "s"); err != nil {
		t.Errorf("the enrolled sign-in = %v", err)
	}
	if v, _ := r.d.List(); !v.Users[0].Enrolled {
		t.Error("the account did not record its enrollment")
	}
	if _, _, err := r.d.Enroll(t.Context(), token, "another long password", "s"); codeOf(err) != CodeAuthentication {
		t.Errorf("a reused token = %v", err)
	}
	if _, _, err := r.d.Enroll(t.Context(), EnrollPrefix+strings.Repeat("A", 43), "another long password", "s"); codeOf(err) != CodeAuthentication {
		t.Errorf("a forged token = %v", err)
	}
	late, _, err := r.d.CreateUser(t.Context(), "erin", nil, admin())
	if err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(EnrollmentLifetime)
	if _, _, err := r.d.Enroll(t.Context(), late, "my own long password", "s"); codeOf(err) != CodeAuthentication {
		t.Errorf("an expired token = %v", err)
	}
	if n, err := r.d.Sweep(t.Context()); err != nil || n == 0 {
		t.Errorf("Sweep = %d, %v", n, err)
	}
}
