// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	clitrust "github.com/ravindu-rev/ruralz/internal/cli/trust"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
)

// offlineRoot is a trust root as its offline host holds it: the private
// key's file, and the public key's, which trust.rootKeyFile names.
type offlineRoot struct {
	private, public string
	der             []byte
	id              string
}

// newOfflineRoot generates a trust root.
func newOfflineRoot(t *testing.T) *offlineRoot {
	t.Helper()
	key := signingtest.NewKey(t)
	dir := t.TempDir()
	r := &offlineRoot{private: filepath.Join(dir, "root.key"), public: filepath.Join(dir, "root.pub")}
	for path, b := range map[string][]byte{r.private: key.PKCS8PEM(t), r.public: key.PublicKeyPEM(t)} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	block, _ := pem.Decode(key.PublicKeyPEM(t))
	r.der, r.id = block.Bytes, controlstore.Sum(block.Bytes).String()
	return r
}

// signFile signs the unsigned object in file with ruralz trust sign on
// the store clock, and returns the Signed object's file.
func (h *harness) signFile(t *testing.T, root *offlineRoot, file string) string {
	t.Helper()
	out := file + ".signed"
	var stdout, stderr bytes.Buffer
	sio := command.NewIO(&stdout, &stderr, nil, h.clk.Now, "linux")
	args := []string{"trust", "sign", file, "--root-key-file", root.private, "--output-file", out}
	if code := command.Execute(t.Context(), sio, "ruralz", clitrust.Specs(clitrust.Options{Clock: h.clk}), args); code != command.ExitOK {
		t.Fatalf("ruralz trust sign = %d %s", code, stderr.String())
	}
	return out
}

// sign signs an unsigned object, as signFile does, and returns the Signed
// object's JSON.
func (h *harness) sign(t *testing.T, root *offlineRoot, unsigned any) []byte {
	t.Helper()
	b, err := json.Marshal(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "unsigned.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(h.signFile(t, root, file))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// post sends a body as it is.
func (c *apiClient) post(path string, body []byte, headers map[string]string) reply {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, "https://"+c.n.r.lns[PortAPI].Addr().String()+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, body: b}
}

// operator is an account that signs in and steps up, a TOTP code each.
type operator struct {
	h    *harness
	name string
	uri  string
	s    session
}

// operator creates, enrolls and signs in an account with one role.
func (h *harness) operator(t *testing.T, b *bootstrapped, name, role string) *operator {
	t.Helper()
	h.nextStep()
	token := b.c.createUser(name, role, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	o := &operator{h: h, name: name, uri: b.c.enroll(token)}
	o.signIn(t, b.c)
	return o
}

// signIn opens the account's session on the client's replica.
func (o *operator) signIn(t *testing.T, c *apiClient) {
	t.Helper()
	o.h.nextStep()
	s, rep := c.login(o.name, password, o.h.totpFor(t, o.uri))
	if rep.status != http.StatusCreated {
		t.Fatalf("sign in %s = %d %s", o.name, rep.status, rep.body)
	}
	o.s = s
}

// stepUp returns the session's write headers with a fresh TOTP code.
func (o *operator) stepUp(t *testing.T) map[string]string {
	t.Helper()
	o.h.nextStep()
	return with(o.s.writes(), rest.HeaderTOTP, o.h.totpFor(t, o.uri))
}

// mint issues an API token of the bootstrap admin.
func (h *harness) mint(t *testing.T, b *bootstrapped, spec map[string]any) string {
	t.Helper()
	h.nextStep()
	spec["user"] = "root"
	rep := b.c.call(http.MethodPost, "/api/v1/access/tokens", spec, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if rep.status != http.StatusCreated {
		t.Fatalf("mint %v = %d %s", spec, rep.status, rep.body)
	}
	var out struct {
		Token string `json:"token"`
	}
	rep.json(t, &out)
	return out.Token
}

// trustAnswer is what the tests read of GET /api/v1/trust.
type trustAnswer struct {
	TrustRootFingerprint string            `json:"trustRootFingerprint"`
	ServerCAFingerprint  string            `json:"serverCaFingerprint"`
	Roots                []signed.Root     `json:"roots"`
	RootLinks            []json.RawMessage `json:"rootLinks"`
	StoreEpoch           *signed.Time      `json:"storeEpoch"`
	AnchorSet            *signed.AnchorSet `json:"anchorSet"`
	SignedAnchorSet      json.RawMessage   `json:"signedAnchorSet"`
	OnlineKeys           []trustAnswerKey  `json:"onlineKeys"`
	ActiveKeyID          string            `json:"activeKeyId"`
	PendingKeyID         string            `json:"pendingKeyId"`
	NextAnchorSet        json.RawMessage   `json:"nextAnchorSet"`
	next                 *signed.UnsignedAnchorSet
}

// trustAnswerKey is a held key of the answer.
type trustAnswerKey struct {
	signed.OnlineKey
	State string `json:"state"`
}

// trustOf decodes an answer carrying the trust, held to its schema.
func trustOf(t *testing.T, rep reply) trustAnswer {
	t.Helper()
	checkSchema(t, "Trust", rep.body)
	var out trustAnswer
	rep.json(t, &out)
	if len(out.NextAnchorSet) > 0 {
		out.next = &signed.UnsignedAnchorSet{}
		if err := json.Unmarshal(out.NextAnchorSet, out.next); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// getTrust reads the deployment's trust.
func (c *apiClient) getTrust(headers map[string]string) trustAnswer {
	c.t.Helper()
	rep := c.call(http.MethodGet, "/api/v1/trust", nil, headers)
	if rep.status != http.StatusOK {
		c.t.Fatalf("GET trust = %d %s", rep.status, rep.body)
	}
	return trustOf(c.t, rep)
}

// states joins the held keys' states, oldest first.
func (a trustAnswer) states() string {
	var out []string
	for _, k := range a.OnlineKeys {
		out = append(out, k.State)
	}
	return strings.Join(out, " ")
}

// acceptNextSet signs the anchor set the deployment names next and uploads
// it as custodian.
func (h *harness) acceptNextSet(t *testing.T, c *apiClient, custodian *operator, root *offlineRoot) trustAnswer {
	t.Helper()
	next := c.getTrust(custodian.s.headers()).next
	if next == nil {
		t.Fatal("the deployment names no next anchor set")
	}
	h.clk.Advance(time.Second)
	rep := c.post("/api/v1/trust/anchor-sets", h.sign(t, root, next), custodian.stepUp(t))
	if rep.status != http.StatusCreated {
		t.Fatalf("upload the anchor set = %d %s", rep.status, rep.body)
	}
	return trustOf(t, rep)
}

// config is the process configuration that pins the root.
func (r *offlineRoot) config() string { return "trust:\n  rootKeyFile: " + r.public + "\n" }

// TestTrustResource takes a deployment through its trust with the files
// ruralz trust sign reads and writes: the first anchor set, which opens
// the storeEpoch and activates the online key; a rotation, whose key is
// pending until the switch; and a root link, after which only the new
// root's anchor sets are accepted. GET /api/v1/trust answers each state
// and the anchor set to sign next, and each change is audited.
func TestTrustResource(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config() + "pluginTrustPolicy:\n  mode: enforce\n")
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	c, read := b.c, custodian.s.headers()

	serverCA, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	first := c.getTrust(read)
	if first.TrustRootFingerprint != root.id || first.ServerCAFingerprint != pki.Fingerprint(serverCA) ||
		len(first.Roots) != 1 || first.Roots[0].KeyID != root.id || len(first.RootLinks) != 0 {
		t.Errorf("the first trust = %+v, want root %s and server CA %s", first, root.id, pki.Fingerprint(serverCA))
	}
	if first.StoreEpoch != nil || first.AnchorSet != nil || first.states() != "new" || first.ActiveKeyID != "" {
		t.Errorf("before an anchor set: storeEpoch %v, set %v, keys %q, active %q", first.StoreEpoch, first.AnchorSet, first.states(), first.ActiveKeyID)
	}
	if first.next == nil || first.next.StoreEpoch != nil || len(first.next.OnlineKeys) != 1 || string(first.next.PluginTrustPolicy) != `{"mode":"enforce"}` {
		t.Fatalf("the first set to sign = %s", first.NextAnchorSet)
	}
	if _, err := n.r.keys.Signer(); err == nil {
		t.Error("a key signs before an anchor set lists it")
	}

	accepted := h.acceptNextSet(t, c, custodian, root)
	if accepted.StoreEpoch == nil || accepted.AnchorSet == nil || !accepted.StoreEpoch.Equal(accepted.AnchorSet.Version.Time) || !accepted.AnchorSet.OpensEpoch() {
		t.Fatalf("the first accepted set = %+v at storeEpoch %v, want it to open the epoch", accepted.AnchorSet, accepted.StoreEpoch)
	}
	if accepted.states() != "active" || accepted.ActiveKeyID != first.OnlineKeys[0].KeyID {
		t.Errorf("after the first set: keys %q, active %s", accepted.states(), accepted.ActiveKeyID)
	}
	checkSchema(t, "Signed", accepted.SignedAnchorSet)
	env, err := signed.ParseEnvelope(accepted.SignedAnchorSet)
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "AnchorSet", env.Payload)
	if set, err := (signed.RootChain{Roots: accepted.Roots}).OpenAnchorSet(env); err != nil || set.ServerCAFingerprint != first.ServerCAFingerprint {
		t.Errorf("the Signed set a Node verifies = %+v, %v", set, err)
	}
	if !n.hasTrustAudit("custodian", "anchor set version "+accepted.AnchorSet.Version.Format(time.RFC3339Nano), env.Payload) {
		t.Error("the accepted anchor set was not audited with its version and digest")
	}

	rep := c.call(http.MethodPost, "/api/v1/trust/rotate", nil, bearer(b.adminToken))
	if rep.status != http.StatusCreated {
		t.Fatalf("rotate = %d %s", rep.status, rep.body)
	}
	checkSchema(t, "HeldOnlineKey", rep.body)
	var created trustAnswerKey
	rep.json(t, &created)
	if _, err := created.Key(); err != nil || created.State != "new" {
		t.Errorf("rotate answered %s: %v, want a new key's public half", rep.body, err)
	}
	if strings.Contains(string(rep.body), "wrapped") || !n.hasAuditTarget(audit.ActionTrustPolicyChanged, "online key "+created.KeyID) {
		t.Errorf("rotate answered %s, or was not audited", rep.body)
	}
	rotating := c.getTrust(read)
	if rotating.states() != "active new" || rotating.next == nil || len(rotating.next.OnlineKeys) != 2 ||
		rotating.next.StoreEpoch == nil || !rotating.next.StoreEpoch.Equal(accepted.StoreEpoch.Time) {
		t.Errorf("after rotate: keys %q, next %s; want both keys in the current storeEpoch", rotating.states(), rotating.NextAnchorSet)
	}
	listed := h.acceptNextSet(t, c, custodian, root)
	if listed.states() != "active pending" || listed.PendingKeyID != created.KeyID || listed.ActiveKeyID != accepted.ActiveKeyID ||
		!listed.StoreEpoch.Equal(accepted.StoreEpoch.Time) {
		t.Errorf("after the rotation's set: keys %q, pending %s, storeEpoch %v", listed.states(), listed.PendingKeyID, listed.StoreEpoch)
	}

	next := newOfflineRoot(t)
	h.clk.Advance(time.Second)
	link := h.sign(t, root, map[string]any{"rootKey": next.der})
	rep = c.post("/api/v1/trust/root-links", link, custodian.stepUp(t))
	if rep.status != http.StatusCreated {
		t.Fatalf("upload the root link = %d %s", rep.status, rep.body)
	}
	linked := trustOf(t, rep)
	if linked.TrustRootFingerprint != next.id || len(linked.Roots) != 2 || linked.Roots[1].Since == nil || len(linked.RootLinks) != 1 {
		t.Fatalf("after the root link = %+v, want root %s newest", linked, next.id)
	}
	linkEnv, err := signed.ParseEnvelope(linked.RootLinks[0])
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "RootLink", linkEnv.Payload)
	if !n.hasTrustAudit("custodian", "root link to root "+next.id, linkEnv.Payload) {
		t.Error("the root link was not audited with its root and digest")
	}
	h.clk.Advance(time.Second)
	if rep := c.post("/api/v1/trust/anchor-sets", h.sign(t, root, linked.next), custodian.stepUp(t)); rep.code() != keys.CodeTrustRefused {
		t.Errorf("a set the superseded root signed = %d %s", rep.status, rep.body)
	}
	if last := h.acceptNextSet(t, c, custodian, next); !last.AnchorSet.Version.After(listed.AnchorSet.Version.Time) {
		t.Errorf("the new root's set has version %v, not after %v", last.AnchorSet.Version, listed.AnchorSet.Version)
	}
}

// hasTrustAudit reports a trust-policy.changed entry by user naming
// target and the payload's digest.
func (n *node) hasTrustAudit(user, target string, payload []byte) bool {
	for _, e := range n.audits() {
		if e.Action == audit.ActionTrustPolicyChanged && e.Actor.Name == user && e.Target == target && e.Result == audit.ResultSuccess &&
			slices.Equal(e.Digests, []string{controlstore.Sum(payload).String()}) && e.Role == access.RoleSecurityAdmin && e.Source != "" {
			return true
		}
	}
	return false
}

// hasAuditTarget reports a successful entry of action naming target.
func (n *node) hasAuditTarget(action, target string) bool {
	for _, e := range n.audits() {
		if e.Action == action && e.Target == target && e.Result == audit.ResultSuccess {
			return true
		}
	}
	return false
}

// TestTrustUploadsAreRefused: an upload the trust root did not sign, or
// that is out of order or malformed, changes nothing and commits no
// trust-policy.changed entry; a signature that does not verify commits a
// signature.failed one.
func TestTrustUploadsAreRefused(t *testing.T) {
	h := newHarness(t)
	root, stranger := newOfflineRoot(t), newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	h.acceptNextSet(t, b.c, custodian, root)
	accepted := h.acceptNextSet(t, b.c, custodian, root)
	h.clk.Advance(time.Minute)

	set := *accepted.next
	edit := func(change func(*signed.UnsignedAnchorSet)) signed.UnsignedAnchorSet {
		s := set
		change(&s)
		return s
	}
	old := signed.Time{Time: accepted.AnchorSet.Version.Add(-time.Second)}
	otherEpoch := signed.Time{Time: accepted.StoreEpoch.Add(-time.Hour)}
	tampered := func(b []byte) []byte {
		env, err := signed.ParseEnvelope(b)
		if err != nil {
			t.Fatal(err)
		}
		env.Payload = bytes.Replace(env.Payload, []byte(set.ServerCAFingerprint), []byte("sha256:"+strings.Repeat("0", 64)), 1)
		out, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const sets, links = "/api/v1/trust/anchor-sets", "/api/v1/trust/root-links"
	for _, tc := range []struct {
		name, path string
		body       []byte
		status     int
		code       string
		want       string
		signature  bool
	}{
		{name: "a set another root signed", path: sets, body: h.sign(t, stranger, set), status: 422, code: keys.CodeTrustRefused, want: stranger.id, signature: true},
		{name: "a tampered set", path: sets, body: tampered(h.sign(t, root, set)), status: 422, code: keys.CodeTrustRefused, want: "does not verify", signature: true},
		{name: "the accepted set again", path: sets, body: accepted.SignedAnchorSet, status: 422, code: keys.CodeTrustRefused, want: "version"},
		{name: "an older set", path: sets, body: h.sign(t, root, edit(func(s *signed.UnsignedAnchorSet) { s.Version = &old })), status: 422, code: keys.CodeTrustRefused, want: "version"},
		{name: "a set of another storeEpoch", path: sets, body: h.sign(t, root, edit(func(s *signed.UnsignedAnchorSet) { s.StoreEpoch = &otherEpoch })), status: 422, code: keys.CodeTrustRefused, want: "storeEpoch"},
		{name: "a set naming another server CA", path: sets, body: h.sign(t, root, edit(func(s *signed.UnsignedAnchorSet) { s.ServerCAFingerprint = stranger.id })), status: 422, code: keys.CodeTrustRefused, want: "server CA"},
		{name: "a root link as a set", path: sets, body: h.sign(t, root, map[string]any{"rootKey": stranger.der}), status: 422, code: keys.CodeTrustRefused},
		{name: "a link another root signed", path: links, body: h.sign(t, stranger, map[string]any{"rootKey": root.der}), status: 422, code: keys.CodeTrustRefused, want: stranger.id, signature: true},
		{name: "a set as a root link", path: links, body: h.sign(t, root, set), status: 422, code: keys.CodeTrustRefused},
		{name: "no body", path: sets, status: 400, code: access.CodeInvalid, want: "ruralz trust sign"},
		{name: "an unsigned set", path: sets, body: accepted.NextAnchorSet, status: 400, code: access.CodeInvalid, want: "ruralz trust sign"},
		{name: "an unknown member", path: links, body: []byte(`{"payload":"e30=","keyId":"` + root.id + `","signature":"AAAA","note":1}`), status: 400, code: access.CodeInvalid},
		{name: "a body over 1 MiB", path: sets, body: bytes.Repeat([]byte(" "), rest.MaxBody+1), status: 413, code: access.CodeInvalid},
	} {
		changed, failed := countAudit(n, audit.ActionTrustPolicyChanged), countAudit(n, audit.ActionSignatureFailed)
		rep := b.c.post(tc.path, tc.body, custodian.stepUp(t))
		if rep.status != tc.status || rep.code() != tc.code || !strings.Contains(string(rep.body), tc.want) {
			t.Errorf("%s = %d %s, want %d %s naming %q", tc.name, rep.status, rep.body, tc.status, tc.code, tc.want)
		}
		if got := countAudit(n, audit.ActionTrustPolicyChanged); got != changed {
			t.Errorf("%s committed %d trust-policy.changed entries", tc.name, got-changed)
		}
		if got := countAudit(n, audit.ActionSignatureFailed) - failed; got != map[bool]int{true: 1}[tc.signature] {
			t.Errorf("%s committed %d signature.failed entries", tc.name, got)
		}
		now := b.c.getTrust(custodian.s.headers())
		if !bytes.Equal(now.SignedAnchorSet, accepted.SignedAnchorSet) || len(now.Roots) != 1 {
			t.Errorf("%s changed the trust: %+v", tc.name, now)
		}
	}
	for _, e := range n.audits() {
		if e.Action == audit.ActionSignatureFailed && (e.Result != audit.ResultFailure || e.Actor.Name != "custodian" || len(e.Digests) != 1) {
			t.Errorf("the signature.failed entry = %+v", e)
		}
	}
}

// TestTrustAuthorization: every role that includes viewer reads the
// trust, only admin rotates, and an upload needs security-admin with
// step-up; a token that never expires, as a chart's replacement Job
// holds, reads the trust and nothing more.
func TestTrustAuthorization(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe(newOfflineRoot(t).config())
	b := h.bootstrap(t, n)
	reads := []string{access.RoleViewer, access.RoleOperator, access.RoleEditor, access.RoleSecurityAdmin, access.RoleAdmin}
	uploads := []string{access.RoleSecurityAdmin, access.RoleAdmin}
	allowed := func(roles []string, role string, status int) int {
		if slices.Contains(roles, role) {
			return status
		}
		return http.StatusForbidden
	}
	for _, role := range access.Roles() {
		o := h.operator(t, b, "a-"+role, role)
		if rep := b.c.call(http.MethodGet, "/api/v1/trust", nil, o.s.headers()); rep.status != allowed(reads, role, http.StatusOK) {
			t.Errorf("%s reading the trust = %d %s", role, rep.status, rep.body)
		}
		if rep := b.c.call(http.MethodPost, "/api/v1/trust/rotate", nil, o.s.writes()); rep.status != allowed([]string{access.RoleAdmin}, role, http.StatusCreated) {
			t.Errorf("%s rotating = %d %s", role, rep.status, rep.body)
		}
		for _, path := range []string{"/api/v1/trust/anchor-sets", "/api/v1/trust/root-links"} {
			want := access.CodeDenied
			if slices.Contains(uploads, role) {
				want += "+stepUp"
			}
			if rep := b.c.post(path, []byte("{}"), o.s.writes()); rep.code() != want {
				t.Errorf("%s uploading to %s without a TOTP code = %d %s, want %s", role, path, rep.status, rep.code(), want)
			}
			if rep := b.c.post(path, []byte("{}"), o.stepUp(t)); rep.status != allowed(uploads, role, http.StatusBadRequest) {
				t.Errorf("%s uploading {} to %s = %d %s", role, path, rep.status, rep.body)
			}
		}
	}
	job := bearer(h.mint(t, b, map[string]any{"never": true, "operations": []string{"trust.get"}}))
	if got := b.c.getTrust(job); got.ServerCAFingerprint == "" || got.TrustRootFingerprint == "" {
		t.Errorf("the replacement Job's token reads %+v, want both fingerprints", got)
	}
	if rep := b.c.call(http.MethodPost, "/api/v1/trust/rotate", nil, job); rep.code() != access.CodeDenied {
		t.Errorf("the replacement Job's token rotating = %d %s", rep.status, rep.code())
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/trust", nil, nil); rep.code() != access.CodeAuthentication {
		t.Errorf("no credential = %d %s", rep.status, rep.code())
	}
}

// TestBootstrapCredentialReadsTheFingerprints: before anyone has an
// account the bootstrap credential reads the two fingerprints that pin a
// Node's first dial, and nothing else of the trust.
func TestBootstrapCredentialReadsTheFingerprints(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b, err := os.ReadFile(filepath.Join(n.dir, bootstrapCredentialFile))
	if err != nil {
		t.Fatal(err)
	}
	cred, c := bearer(strings.TrimSpace(string(b))), n.client(t)
	rep := c.call(http.MethodGet, "/api/v1/trust", nil, cred)
	var got map[string]any
	rep.json(t, &got)
	serverCA, _ := got["serverCaFingerprint"].(string)
	want := map[string]any{
		"trustRootFingerprint": root.id, "serverCaFingerprint": serverCA,
		"roots": []any{}, "rootLinks": []any{}, "onlineKeys": []any{},
	}
	if rep.status != http.StatusOK || !strings.HasPrefix(serverCA, "sha256:") || !reflect.DeepEqual(got, want) {
		t.Errorf("the bootstrap credential reads %d %s", rep.status, rep.body)
	}
	for _, path := range []string{"/api/v1/trust/rotate", "/api/v1/trust/anchor-sets", "/api/v1/trust/root-links"} {
		if rep := c.post(path, []byte("{}"), cred); rep.code() != access.CodeDenied {
			t.Errorf("the bootstrap credential at %s = %d %s", path, rep.status, rep.code())
		}
	}
	reader := h.operator(t, h.bootstrap(t, n), "reader", access.RoleViewer)
	if full := c.getTrust(reader.s.headers()); full.ServerCAFingerprint != serverCA || len(full.Roots) == 0 || full.next == nil {
		t.Errorf("a viewer reads %+v, want the whole trust", full)
	}
}

// TestTrustWithoutARoot: a deployment with no pinned trust root answers
// an empty chain and accepts nothing.
func TestTrustWithoutARoot(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	got := b.c.getTrust(custodian.s.headers())
	if got.TrustRootFingerprint != "" || len(got.Roots) != 0 || got.next == nil {
		t.Errorf("the trust without a root = %+v", got)
	}
	for path, unsigned := range map[string]any{
		"/api/v1/trust/anchor-sets": got.next, "/api/v1/trust/root-links": map[string]any{"rootKey": newOfflineRoot(t).der},
	} {
		if rep := b.c.post(path, h.sign(t, root, unsigned), custodian.stepUp(t)); rep.code() != keys.CodeTrustRefused || !strings.Contains(string(rep.body), "trust.rootKeyFile") {
			t.Errorf("POST %s without a root = %d %s", path, rep.status, rep.body)
		}
	}
}

// TestNextAnchorSetCarriesTheLeadersPolicy: the anchor set to sign
// carries the pluginTrustPolicy the leader's process configuration holds
// now, whichever replica answers.
func TestNextAnchorSetCarriesTheLeadersPolicy(t *testing.T) {
	h := newGroup(t)
	root := newOfflineRoot(t)
	policy := func(mode string) string { return root.config() + "pluginTrustPolicy:\n  mode: " + mode + "\n" }
	n1 := h.firstServe(policy("enforce"))
	b := h.bootstrap(t, n1)
	c2 := h.joined(t, n1, policy("off")).client(t)
	if got := c2.getTrust(bearer(b.adminToken)); got.next == nil || string(got.next.PluginTrustPolicy) != `{"mode":"enforce"}` {
		t.Errorf("through the follower, the next set = %s, want the leader's policy", got.NextAnchorSet)
	}
	n1.writeConfig(policy("warn"))
	n1.sigs <- syscall.SIGHUP
	waitFor(t, "the reloaded policy in the next anchor set", func() bool {
		got := c2.getTrust(bearer(b.adminToken))
		return got.next != nil && string(got.next.PluginTrustPolicy) == `{"mode":"warn"}`
	})
	n1.writeConfig(root.config())
	n1.sigs <- syscall.SIGHUP
	waitFor(t, "the removed policy to leave the next anchor set", func() bool {
		got := c2.getTrust(bearer(b.adminToken))
		return got.next != nil && len(got.next.PluginTrustPolicy) == 0
	})
}

// TestEmergencyRemoval removes a stolen online key with what GET
// /api/v1/trust answers: the created key alone, no storeEpoch and
// compromisedSince. The set opens a higher storeEpoch at once, the new
// key signs, and the removed key never comes back in a next set.
func TestEmergencyRemoval(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	before := h.acceptNextSet(t, b.c, custodian, root)
	if rep := b.c.call(http.MethodPost, "/api/v1/trust/rotate", nil, bearer(b.adminToken)); rep.status != http.StatusCreated {
		t.Fatalf("rotate = %d %s", rep.status, rep.body)
	}
	next := b.c.getTrust(custodian.s.headers()).next
	since := signed.Time{Time: h.clk.Now().Add(-time.Hour)}
	next.OnlineKeys = slices.DeleteFunc(next.OnlineKeys, func(k signed.OnlineKey) bool { return k.KeyID == before.ActiveKeyID })
	next.StoreEpoch, next.CompromisedSince = nil, &since
	h.clk.Advance(time.Second)
	rep := b.c.post("/api/v1/trust/anchor-sets", h.sign(t, root, next), custodian.stepUp(t))
	if rep.status != http.StatusCreated {
		t.Fatalf("the emergency removal's set = %d %s", rep.status, rep.body)
	}
	after := trustOf(t, rep)
	if !after.StoreEpoch.After(before.StoreEpoch.Time) || after.ActiveKeyID != next.OnlineKeys[0].KeyID || after.states() != "retiring active" {
		t.Errorf("after the removal: storeEpoch %v, active %s, keys %q", after.StoreEpoch, after.ActiveKeyID, after.states())
	}
	if after.next == nil || len(after.next.OnlineKeys) != 1 || after.next.OnlineKeys[0].KeyID == before.ActiveKeyID ||
		after.next.CompromisedSince == nil || !after.next.CompromisedSince.Equal(since.Time) {
		t.Errorf("the set after the removal = %s, want the new key alone and compromisedSince", after.NextAnchorSet)
	}
	signer, err := n.r.keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := signed.KeyID(signer.Public()); id != after.ActiveKeyID {
		t.Errorf("%s signs, want %s", id, after.ActiveKeyID)
	}
}

// TestRotateIsBounded: created keys no anchor set lists are refused past
// eight, naming what to do, until a set lists the newest.
func TestRotateIsBounded(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	h.acceptNextSet(t, b.c, custodian, root)
	rotate := func() reply { return b.c.call(http.MethodPost, "/api/v1/trust/rotate", nil, bearer(b.adminToken)) }
	for i := range 8 {
		if rep := rotate(); rep.status != http.StatusCreated {
			t.Fatalf("rotation %d = %d %s", i+1, rep.status, rep.body)
		}
	}
	if rep := rotate(); rep.status != http.StatusConflict || rep.code() != access.CodeInvalid || !strings.Contains(string(rep.body), "anchor set") {
		t.Errorf("a ninth unlisted key = %d %s, want 409", rep.status, rep.body)
	}
	if got := h.acceptNextSet(t, b.c, custodian, root); got.states() != "active"+strings.Repeat(" retiring", 7)+" pending" {
		t.Errorf("after a set listing the newest: keys %q", got.states())
	}
	if rep := rotate(); rep.status != http.StatusCreated {
		t.Errorf("a rotation after the set = %d %s", rep.status, rep.body)
	}
}
