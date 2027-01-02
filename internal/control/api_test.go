// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/testkit/authenticator"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	pkiTest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// apiClient calls one replica's 8090 over TLS verified against its server
// CA on the store clock.
type apiClient struct {
	t    *testing.T
	n    *node
	http *http.Client
}

// client returns an API client of the replica.
func (n *node) client(t *testing.T) *apiClient {
	t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &apiClient{t: t, n: n, http: &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: n.host(), MinVersion: tls.VersionTLS13, Time: n.h.clk.Now},
	}}}
}

// reply is one API answer.
type reply struct {
	status  int
	body    []byte
	cookies []*http.Cookie
}

// json decodes the body.
func (r reply) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

// code returns a problem document's code.
func (r reply) code() string {
	var p struct {
		Code   string `json:"code"`
		StepUp bool   `json:"stepUp"`
	}
	_ = json.Unmarshal(r.body, &p)
	if p.StepUp {
		return p.Code + "+stepUp"
	}
	return p.Code
}

// call sends one request with headers, a JSON body when body is not nil.
func (c *apiClient) call(method, path string, body any, headers map[string]string) reply {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(c.t.Context(), method, "https://"+c.n.r.lns[PortAPI].Addr().String()+path, rd)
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
	return reply{status: resp.StatusCode, body: b, cookies: resp.Cookies()}
}

// bearer returns the Authorization header of a credential.
func bearer(cred string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + cred}
}

// with adds headers.
func with(h map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// totpFor returns the code of an otpauth URI's account on the store clock,
// once that is no code of the steps before.
func (h *harness) totpFor(t *testing.T, uri string) string {
	t.Helper()
	app, err := authenticator.New(uri)
	if err != nil {
		t.Fatal(err)
	}
	step := authenticator.StepOf(h.clk.Now())
	for fresh := app.Fresh(step); step < fresh; step++ {
		h.nextStep()
	}
	return app.Code(step)
}

// TestCodeThatWasThere: a step whose code the one before it had passes, since a
// replica may have taken that code.
func TestCodeThatWasThere(t *testing.T) {
	const uri, step = "otpauth://totp/x?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", 62075369
	h := newHarness(t)
	h.clk.Set(authenticator.StartOf(step - 1))
	first := h.totpFor(t, uri)
	h.nextStep()
	if second, now := h.totpFor(t, uri), authenticator.StepOf(h.clk.Now()); second == first || now != step+1 {
		t.Errorf("after the code %s: %s at step %d, want another at step %d", first, second, now, step+1)
	}
}

// nextStep moves the store clock to the next TOTP step, so a user's next
// code differs from the last.
func (h *harness) nextStep() { h.clk.Advance(30 * time.Second) }

// session is a signed-in user's cookies.
type session struct {
	cookie, csrf string
}

// headers returns a session's read headers.
func (s session) headers() map[string]string {
	return map[string]string{"Cookie": rest.CookieSession + "=" + s.cookie}
}

// writes returns a session's write headers.
func (s session) writes() map[string]string {
	return with(s.headers(), rest.HeaderCSRF, s.csrf)
}

// login signs a user in.
func (c *apiClient) login(user, password, code string) (session, reply) {
	c.t.Helper()
	rep := c.call(http.MethodPost, "/api/v1/session", map[string]string{"user": user, "password": password, "totp": code}, nil)
	var s session
	for _, ck := range rep.cookies {
		switch ck.Name {
		case rest.CookieSession:
			s.cookie = ck.Value
			if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteStrictMode {
				c.t.Errorf("the session cookie is not HttpOnly, Secure and SameSite=Strict: %+v", ck)
			}
		case rest.CookieCSRF:
			s.csrf = ck.Value
		}
	}
	return s, rep
}

// bootstrapped holds an admin and a security-admin made with the
// bootstrap credential.
type bootstrapped struct {
	n          *node
	c          *apiClient
	adminURI   string
	adminToken string
}

const password = "correct horse battery"

// createUser creates an account with one global grant and returns its
// enrollment token.
func (c *apiClient) createUser(name, role string, headers map[string]string) string {
	c.t.Helper()
	rep := c.call(http.MethodPost, "/api/v1/access/users", map[string]any{
		"name": name, "grants": []map[string]any{{"role": role, "scope": map[string]string{"kind": "global"}}},
	}, headers)
	if rep.status != http.StatusCreated {
		c.t.Fatalf("create %s = %d %s", name, rep.status, rep.body)
	}
	var out struct {
		EnrollToken string `json:"enrollToken"`
	}
	rep.json(c.t, &out)
	return out.EnrollToken
}

// enroll redeems an enrollment token with the tests' password and returns
// the account's otpauth URI.
func (c *apiClient) enroll(token string) string {
	c.t.Helper()
	rep := c.call(http.MethodPost, "/api/v1/access/enroll", map[string]string{"token": token, "password": password}, nil)
	if rep.status != http.StatusOK {
		c.t.Fatalf("enroll = %d %s", rep.status, rep.body)
	}
	var out struct {
		TOTPURI string `json:"totpUri"`
	}
	rep.json(c.t, &out)
	return out.TOTPURI
}

// bootstrap creates and enrolls root (admin) and sec (security-admin)
// with the bootstrap credential, and an admin API token for root.
func (h *harness) bootstrap(t *testing.T, n *node) *bootstrapped {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(n.dir, bootstrapCredentialFile))
	if err != nil {
		t.Fatal(err)
	}
	cred := strings.TrimSpace(string(b))
	c := n.client(t)
	rootURI := c.enroll(c.createUser("root", access.RoleAdmin, bearer(cred)))
	secToken := c.createUser("sec", access.RoleSecurityAdmin, bearer(cred))
	// The credential lasts until both have enrolled.
	if rep := c.call(http.MethodGet, "/api/v1/access", nil, bearer(cred)); rep.status != http.StatusForbidden {
		t.Errorf("the bootstrap credential before the security-admin enrolled = %d %s", rep.status, rep.body)
	}
	c.enroll(secToken)
	if rep := c.call(http.MethodGet, "/api/v1/replicas", nil, bearer(cred)); rep.status != http.StatusUnauthorized {
		t.Errorf("the bootstrap credential after its purpose = %d", rep.status)
	}
	root := struct{ TOTPURI string }{rootURI}
	s, rep := c.login("root", password, h.totpFor(t, root.TOTPURI))
	if rep.status != http.StatusCreated {
		t.Fatalf("login = %d %s", rep.status, rep.body)
	}
	n.flush(t)
	h.nextStep()
	tok := c.call(http.MethodPost, "/api/v1/access/tokens", map[string]any{"user": "root", "days": 1},
		with(s.writes(), rest.HeaderTOTP, h.totpFor(t, root.TOTPURI)))
	if tok.status != http.StatusCreated {
		t.Fatalf("token = %d %s", tok.status, tok.body)
	}
	var issued struct {
		Token string `json:"token"`
	}
	tok.json(t, &issued)
	return &bootstrapped{n: n, c: c, adminURI: root.TOTPURI, adminToken: issued.Token}
}

// TestRESTBootstrapAndAccess: the bootstrap credential creates only the
// first admin and security-admin; a session's writes need the CSRF echo
// and step-up; tokens follow their grants; nobody edits their own
// bindings.
func TestRESTBootstrapAndAccess(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	fi, err := os.Stat(filepath.Join(n.dir, bootstrapCredentialFile))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 && runtimeUnix() {
		t.Errorf("the bootstrap credential file has mode %v", fi.Mode().Perm())
	}
	cred, _ := os.ReadFile(filepath.Join(n.dir, bootstrapCredentialFile))
	c := n.client(t)
	if rep := c.call(http.MethodGet, "/api/v1/access", nil, bearer(strings.TrimSpace(string(cred)))); rep.status != http.StatusForbidden {
		t.Errorf("the bootstrap credential reading access = %d", rep.status)
	}
	viewer := c.call(http.MethodPost, "/api/v1/access/users", map[string]any{
		"name": "v", "grants": []map[string]any{{"role": "viewer", "scope": map[string]string{"kind": "global"}}},
	}, bearer(strings.TrimSpace(string(cred))))
	if viewer.status != http.StatusForbidden {
		t.Errorf("the bootstrap credential creating a viewer = %d", viewer.status)
	}
	b := h.bootstrap(t, n)
	h.nextStep()
	s, rep := c.login("root", password, h.totpFor(t, b.adminURI))
	if rep.status != http.StatusCreated {
		t.Fatalf("root login = %d %s", rep.status, rep.body)
	}
	if rep := c.call(http.MethodGet, "/api/v1/access", nil, s.headers()); rep.status != http.StatusOK {
		t.Errorf("GET access with a session = %d", rep.status)
	}
	user := map[string]any{"name": "ops", "grants": []map[string]any{{"role": "viewer", "scope": map[string]string{"kind": "global"}}}}
	if rep := c.call(http.MethodPost, "/api/v1/access/users", user, s.headers()); rep.code() != access.CodeDenied {
		t.Errorf("a write without the CSRF echo = %d %s", rep.status, rep.code())
	}
	if rep := c.call(http.MethodPost, "/api/v1/access/users", user, s.writes()); rep.code() != access.CodeDenied+"+stepUp" {
		t.Errorf("a write without step-up = %d %s", rep.status, rep.code())
	}
	h.nextStep()
	created := c.call(http.MethodPost, "/api/v1/access/users", user, with(s.writes(), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if created.status != http.StatusCreated {
		t.Fatalf("create ops = %d %s", created.status, created.body)
	}
	var made struct {
		EnrollToken string `json:"enrollToken"`
	}
	created.json(t, &made)
	if strings.Contains(string(created.body), "otpauth") {
		t.Errorf("the creating answer carries the account's TOTP secret: %s", created.body)
	}
	if _, rep := c.login("ops", password, "000000"); rep.code() != access.CodeAuthentication {
		t.Errorf("an unenrolled sign-in = %d %s", rep.status, rep.body)
	}
	ops := struct{ TOTPURI string }{c.enroll(made.EnrollToken)}
	if rep := c.call(http.MethodPost, "/api/v1/access/enroll", map[string]string{"token": made.EnrollToken, "password": password}, nil); rep.code() != access.CodeAuthentication {
		t.Errorf("a second enrollment = %d %s", rep.status, rep.body)
	}
	h.nextStep()
	self := c.call(http.MethodPost, "/api/v1/access/bindings", map[string]any{"user": "root", "role": "auditor", "scope": map[string]string{"kind": "global"}},
		with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if self.status != http.StatusForbidden || !strings.Contains(string(self.body), "own bindings") {
		t.Errorf("a binding for oneself = %d %s", self.status, self.body)
	}
	opsSession, rep := c.login("ops", password, h.totpFor(t, ops.TOTPURI))
	if rep.status != http.StatusCreated {
		t.Fatalf("ops login = %d", rep.status)
	}
	if rep := c.call(http.MethodGet, "/api/v1/access", nil, opsSession.headers()); rep.code() != access.CodeDenied {
		t.Errorf("a viewer reading access = %d %s", rep.status, rep.code())
	}
	if rep := c.call(http.MethodGet, "/api/v1/openapi.yaml", nil, opsSession.headers()); rep.status != http.StatusOK || !bytes.HasPrefix(rep.body, []byte("openapi: 3.1.0")) {
		t.Errorf("GET openapi.yaml = %d", rep.status)
	}
	if rep := c.call(http.MethodDelete, "/api/v1/session", nil, opsSession.writes()); rep.status != http.StatusNoContent {
		t.Errorf("logout = %d %s", rep.status, rep.body)
	}
	if rep := c.call(http.MethodGet, "/api/v1/openapi.yaml", nil, opsSession.headers()); rep.code() != access.CodeAuthentication {
		t.Errorf("a signed-out session = %d %s", rep.status, rep.code())
	}
	if rep := c.call(http.MethodGet, "/api/v1/nothing", nil, nil); rep.status != http.StatusNotFound || rep.code() != access.CodeInvalid {
		t.Errorf("an unknown path = %d %s", rep.status, rep.code())
	}
	if rep := c.call(http.MethodPut, "/api/v1/access", nil, nil); rep.status != http.StatusMethodNotAllowed {
		t.Errorf("an unknown method = %d", rep.status)
	}
	if rep := c.call(http.MethodPost, "/api/v1/session", map[string]any{"user": "root", "unknownMember": 1}, nil); rep.code() != access.CodeInvalid {
		t.Errorf("an unknown member = %d %s", rep.status, rep.code())
	}
}

// runtimeUnix reports whether file modes are meaningful here.
func runtimeUnix() bool { return filepath.Separator == '/' }

// TestRESTSignInThrottle locks a user after 10 failures, counts the
// refusals over the cap and audits the minute's failures once.
func TestRESTSignInThrottle(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	for range 10 {
		if _, rep := b.c.login("root", "wrong password here", "000000"); rep.code() != access.CodeAuthentication {
			t.Fatalf("a wrong sign-in = %d %s", rep.status, rep.code())
		}
	}
	h.nextStep()
	if _, rep := b.c.login("root", password, h.totpFor(t, b.adminURI)); rep.code() != access.CodeAuthentication || !strings.Contains(string(rep.body), "locked") {
		t.Errorf("a correct sign-in while locked = %d %s", rep.status, rep.body)
	}
	h.clk.Advance(time.Minute)
	t.Cleanup(func() {
		if t.Failed() {
			for _, e := range n.audits() {
				t.Logf("audit %s %s %s", e.Action, e.Target, e.Result)
			}
		}
	})
	waitFor(t, "session.failed entries counting 11 failures", func() bool {
		h.walk(time.Minute)
		total := 0
		for _, e := range n.audits() {
			if e.Action == audit.ActionSessionFailed && e.Result == audit.ResultFailure {
				var k int
				if _, err := fmt.Sscanf(e.Target, "%d sign-in failures", &k); err == nil {
					total += k
				}
			}
		}
		return total == 11
	})
	h.clk.Advance(10 * time.Minute)
	if _, rep := b.c.login("root", password, h.totpFor(t, b.adminURI)); rep.status != http.StatusCreated {
		t.Errorf("a sign-in after the lock = %d %s", rep.status, rep.body)
	}
	_, metrics := n.admin(t, "/metrics", true)
	if !strings.Contains(metrics, "ruralz_control_auth_failures_total 1") {
		t.Error("the refusal over the cap was not counted")
	}
}

// TestRESTAudit lists entries newest first with a cursor, verifies the
// chain, exports NDJSON oldest first, and keeps all of it across a seal.
func TestRESTAudit(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	type page struct {
		Entries []struct {
			Seq    uint64          `json:"seq"`
			Sealed bool            `json:"sealed"`
			Entry  json.RawMessage `json:"entry"`
		} `json:"entries"`
		Next string `json:"next"`
	}
	var p page
	b.c.call(http.MethodGet, "/api/v1/audit?limit=2", nil, auth).json(t, &p)
	if len(p.Entries) != 2 || p.Next == "" || p.Entries[0].Seq <= p.Entries[1].Seq {
		t.Fatalf("first page = %+v", p)
	}
	var p2 page
	b.c.call(http.MethodGet, "/api/v1/audit?limit=2&cursor="+p.Next, nil, auth).json(t, &p2)
	if len(p2.Entries) == 0 || p2.Entries[0].Seq >= p.Entries[1].Seq {
		t.Errorf("second page = %+v", p2)
	}
	var created page
	b.c.call(http.MethodGet, "/api/v1/audit?action=user.changed", nil, auth).json(t, &created)
	// Two accounts, each created and enrolled.
	if len(created.Entries) != 4 {
		t.Errorf("user.changed entries = %d, want 4", len(created.Entries))
	}
	h.clk.Advance(sealAge + sealCheck)
	waitFor(t, "a sealed segment", func() bool {
		segs := 0
		_ = n.r.store.View(func(v controlstore.View) { segs = len(v.AuditSegments()) })
		return segs > 0
	})
	var v struct {
		OK       bool     `json:"ok"`
		Segments int      `json:"segments"`
		Problems []string `json:"problems"`
	}
	b.c.call(http.MethodGet, "/api/v1/audit/verify", nil, auth).json(t, &v)
	if !v.OK || v.Segments == 0 {
		t.Errorf("verify = %+v", v)
	}
	var after page
	b.c.call(http.MethodGet, "/api/v1/audit?limit=1000", nil, auth).json(t, &after)
	sealed := 0
	for _, e := range after.Entries {
		if e.Sealed {
			sealed++
		}
	}
	if sealed == 0 {
		t.Error("the list lost the sealed entries")
	}
	export := b.c.call(http.MethodGet, "/api/v1/audit/export", nil, auth)
	var last uint64
	lines := 0
	sc := bufio.NewScanner(bytes.NewReader(export.body))
	for sc.Scan() {
		var e struct {
			Seq uint64 `json:"seq"`
		}
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || e.Seq <= last {
			t.Fatalf("export line %q out of order", sc.Text())
		}
		last = e.Seq
		lines++
	}
	if lines != len(after.Entries) {
		t.Errorf("export holds %d entries, the list %d", lines, len(after.Entries))
	}
}

// TestRESTReplicasAndControlStore: the replica list, join tokens, which there
// are none of for a Control Store in a database, a leadership transfer request
// for another replica, the Control Store status and a refused finalize.
func TestRESTReplicasAndControlStore(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	h.clk.Advance(raft5s())
	var list struct {
		Replicas []struct {
			ServerID      string `json:"serverId"`
			Membership    string `json:"membership"`
			Leader        bool   `json:"leader"`
			ConfigDigest  string `json:"configDigest"`
			ConfigMatches bool   `json:"configMatches"`
		} `json:"replicas"`
	}
	waitFor(t, "the leader's own report", func() bool {
		h.walk(raft5s())
		b.c.call(http.MethodGet, "/api/v1/replicas", nil, auth).json(t, &list)
		return len(list.Replicas) == 1 && list.Replicas[0].ConfigDigest != ""
	})
	if r := list.Replicas[0]; r.ServerID != n.r.id || r.Membership != "voter" || !r.Leader || !r.ConfigMatches {
		t.Errorf("replica = %+v", r)
	}
	var tok struct {
		Token string `json:"token"`
		Peer  string `json:"peer"`
	}
	rep := b.c.call(http.MethodPost, "/api/v1/replicas", nil, auth)
	if h.database != "" {
		if rep.status != http.StatusForbidden || rep.code() != join.CodeRefused || !strings.Contains(string(rep.body), "ruralz control serve") {
			t.Errorf("a join token for a Control Store in PostgreSQL = %d %s, want %s and what to do instead", rep.status, rep.body, join.CodeRefused)
		}
	} else if rep.json(t, &tok); rep.status != http.StatusCreated || tok.Peer != n.advertise() || !strings.HasPrefix(tok.Token, "rzjoin1.") {
		t.Errorf("join token = %d %+v", rep.status, tok)
	}
	if rep := b.c.call(http.MethodPost, "/api/v1/replicas/01JRBPNC0000000000000000AA/transfer", nil, auth); rep.status != http.StatusNoContent {
		t.Errorf("a transfer off another replica = %d", rep.status)
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/control-store", nil, auth); rep.status != http.StatusOK {
		t.Errorf("GET control-store = %d", rep.status)
	}
	h.nextStep()
	fin := b.c.call(http.MethodPost, "/api/v1/control-store/finalize", nil, with(auth, rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if fin.status != http.StatusConflict || fin.code() != "RZ-CP-021" {
		t.Errorf("finalize with nothing to finalize = %d %s", fin.status, fin.body)
	}
	h.nextStep()
	if rep := b.c.call(http.MethodDelete, "/api/v1/replicas/01JRBPNC0000000000000000AA", nil, with(auth, rest.HeaderTOTP, h.totpFor(t, b.adminURI))); rep.status != http.StatusNotFound {
		t.Errorf("removing an unknown replica = %d %s", rep.status, rep.body)
	}
	_, metrics := n.admin(t, "/metrics", true)
	for _, want := range []string{`ruralz_control_api_requests_total{operation="replicas.list",status_class="2xx"}`, `ruralz_control_audit_events_total{action="user.changed",result="success"} 4`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

// raft5s is the status report interval.
func raft5s() time.Duration { return 5 * time.Second }

// TestRESTForwarding: a follower serves local reads itself and forwards
// writes and leader reads to the leader, which records the client
// address the follower saw; a transfer requested through the follower
// moves leadership to it.
func TestRESTForwarding(t *testing.T) {
	h := newGroup(t)
	n1 := h.firstServe("")
	b := h.bootstrap(t, n1)
	var n2 *node
	if h.database == "" {
		// The token of the REST API, and not one that the test made by itself.
		var tok struct {
			Token string `json:"token"`
		}
		b.c.call(http.MethodPost, "/api/v1/replicas", nil, bearer(b.adminToken)).json(t, &tok)
		n2 = h.newNode("")
		if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), replicadir.Dir{Root: n2.dir}, tok.Token, "", n2.advertise()); err != nil {
			t.Fatal(err)
		}
		n2.start()
	} else {
		n2 = h.another(t, n1, "")
	}
	waitFor(t, "the follower to vote and serve 8090", func() bool {
		h.walk(raft5s())
		return n1.votes(n2) && n2.issued()
	})
	c2 := n2.client(t)
	var list struct {
		Replicas []struct {
			ServerID string `json:"serverId"`
		} `json:"replicas"`
	}
	if rep := c2.call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Fatalf("a leader read through the follower = %d %s", rep.status, rep.body)
	} else {
		rep.json(t, &list)
	}
	if len(list.Replicas) != 2 {
		t.Errorf("the forwarded list holds %d replicas", len(list.Replicas))
	}
	h.nextStep()
	s, rep := c2.login("root", password, h.totpFor(t, b.adminURI))
	if rep.status != http.StatusCreated || s.cookie == "" {
		t.Fatalf("a sign-in through the follower = %d %s", rep.status, rep.body)
	}
	waitFor(t, "the forwarded sign-in's audit entry with the client address", func() bool {
		for _, e := range n1.audits() {
			if e.Action == audit.ActionSessionCreated && strings.HasPrefix(e.Source, "127.0.0.1:") {
				return true
			}
		}
		return false
	})
	if rep := c2.call(http.MethodGet, "/api/v1/audit?limit=1", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Errorf("a local read on the follower = %d", rep.status)
	}
	if rep := c2.call(http.MethodPost, "/api/v1/replicas/"+n1.r.id+"/transfer", nil, bearer(b.adminToken)); rep.status != http.StatusNoContent {
		t.Fatalf("a transfer through the follower = %d %s", rep.status, rep.body)
	}
	waitFor(t, "the follower to lead", n2.leads)
	waitFor(t, "the transfer's audit entry", func() bool {
		for _, e := range n2.audits() {
			if e.Action == audit.ActionLeadershipTransferred && e.Result == audit.ResultSuccess {
				return true
			}
		}
		return false
	})
}

// auditSink starts an audit sink, and returns it with the lines of a
// configuration file that name it.
func auditSink(t *testing.T) (*otlpsink.Sink, string) {
	t.Helper()
	ca, err := pkiTest.NewCA(pkiTest.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	sink, err := otlpsink.Start(t.Context(), otlpsink.Config{TLS: serverTLS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	caFile := filepath.Join(t.TempDir(), "sink-ca.crt")
	if err := os.WriteFile(caFile, ca.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return sink, "audit:\n  otlp:\n    endpoint: https://" + sink.Addr() + "\n    caFile: " + caFile + "\n"
}

// TestAuditExport exports every committed entry to the audit sink in
// order, advancing the mark and the lag gauge, and retries a partial
// success until the sink accepts.
func TestAuditExport(t *testing.T) {
	sink, settings := auditSink(t)
	h := newHarness(t)
	n := h.firstServe(settings)
	exported := func() map[uint64]bool {
		out := map[uint64]bool{}
		for _, r := range sink.Logs() {
			if v, ok := otlpsink.Attr(r.Proto.GetAttributes(), "ruralz.audit.seq"); ok {
				out[uint64(v.GetIntValue())] = true //nolint:gosec // G115: positive.
			}
		}
		return out
	}
	caughtUp := func() bool {
		h.walk(time.Second)
		got := exported()
		var mark markRecord
		_ = n.r.store.View(func(v controlstore.View) {
			if rec, ok := v.Record(bucketAudit, keyMark); ok {
				_ = json.Unmarshal(rec.Value, &mark)
			}
		})
		entries := n.audits()
		return len(entries) > 0 && len(got) == len(entries) && mark.Seq == uint64(len(entries))
	}
	waitFor(t, "the sink to hold every entry and the mark to follow", caughtUp)
	if err := sink.SetMode(otlpsink.Partial{Rejected: 1, Message: "refused"}); err != nil {
		t.Fatal(err)
	}
	h.bootstrap(t, n)
	waitFor(t, "a lagging export", func() bool {
		h.walk(time.Second)
		_, m := n.admin(t, "/metrics", true)
		return strings.Contains(m, "ruralz_control_audit_export_lag_entries") && !strings.Contains(m, "ruralz_control_audit_export_lag_entries 0")
	})
	if err := sink.SetMode(otlpsink.Accept{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the export to catch up after the sink accepts", func() bool {
		h.walk(time.Minute)
		return caughtUp()
	})
}

// TestRESTTokenLimits: a token carries only grants its issuer holds, so
// an admin mints no approver token; a scoped token stands in for step-up
// only where the operation allows it.
func TestRESTTokenLimits(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	step := func() map[string]string { h.nextStep(); return with(auth, rest.HeaderTOTP, h.totpFor(t, b.adminURI)) }
	b.c.createUser("appr", access.RoleApprover, step())
	if rep := b.c.call(http.MethodPost, "/api/v1/access/tokens", map[string]any{"user": "appr"}, step()); rep.status != http.StatusForbidden || rep.code() != access.CodeDenied {
		t.Errorf("an admin minting an approver token = %d %s", rep.status, rep.body)
	}
	mint := func(ops ...string) string {
		var out struct {
			Token string `json:"token"`
		}
		rep := b.c.call(http.MethodPost, "/api/v1/access/tokens", map[string]any{"user": "root", "days": 1, "operations": ops}, step())
		if rep.status != http.StatusCreated {
			t.Fatalf("mint %v = %d %s", ops, rep.status, rep.body)
		}
		rep.json(t, &out)
		return out.Token
	}
	users := mint("access.users.create")
	if rep := b.c.call(http.MethodPost, "/api/v1/access/users", map[string]any{"name": "x"}, bearer(users)); rep.code() != access.CodeDenied+"+stepUp" {
		t.Errorf("a token scoped to Access skipped step-up: %d %s", rep.status, rep.body)
	}
	voters := mint("replicas.delete")
	if rep := b.c.call(http.MethodDelete, "/api/v1/replicas/01JRBPNC0000000000000000AA", nil, bearer(voters)); rep.status != http.StatusNotFound {
		t.Errorf("a token scoped to voter removal = %d %s, want past step-up to 404", rep.status, rep.body)
	}
}
