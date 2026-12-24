// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/secret"
)

// waitLimit bounds every wait for an event a test caused.
const waitLimit = 10 * time.Second

// vaultRequest is one request the fake Vault received.
type vaultRequest struct {
	method, path, token string
	body                map[string]any
}

// fakeVault is a fake Vault server whose answers a test scripts per path.
type fakeVault struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// handlers answer by "METHOD path"; a missing one is 404.
	handlers map[string]func(r vaultRequest) (int, any)
	reqs     []vaultRequest
	logins   int
}

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{t: t, handlers: map[string]func(vaultRequest) (int, any){}}
	v.srv = httptest.NewTLSServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	req := vaultRequest{method: r.Method, path: r.URL.Path, token: r.Header.Get(headerToken)}
	_ = json.Unmarshal(raw, &req.body)
	v.mu.Lock()
	v.reqs = append(v.reqs, req)
	h := v.handlers[r.Method+" "+r.URL.Path]
	if strings.HasSuffix(r.URL.Path, "/login") {
		v.logins++
	}
	v.mu.Unlock()
	if r.Header.Get(headerRequest) != "true" {
		v.t.Errorf("%s %s without %s", r.Method, r.URL.Path, headerRequest)
	}
	if h == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"errors":[]}`)
		return
	}
	status, body := h(req)
	w.Header().Set("Content-Type", "application/json")
	if loc, ok := body.(redirect); ok {
		w.Header().Set("Location", string(loc))
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	switch b := body.(type) {
	case string:
		_, _ = io.WriteString(w, b)
	case nil:
	default:
		_ = json.NewEncoder(w).Encode(b)
	}
}

// redirect answers with a Location.
type redirect string

func (v *fakeVault) handle(key string, h func(vaultRequest) (int, any)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.handlers[key] = h
}

func (v *fakeVault) requests(prefix string) []vaultRequest {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []vaultRequest
	for _, r := range v.reqs {
		if strings.HasPrefix(r.method+" "+r.path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func (v *fakeVault) loginCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.logins
}

// login answers logins with tokens tok-1, tok-2, ... of ttl seconds.
func (v *fakeVault) login(path string, ttl int, renewable bool) {
	n := 0
	var mu sync.Mutex
	v.handle("POST /v1/auth/"+path+"/login", func(vaultRequest) (int, any) {
		mu.Lock()
		n++
		tok := "tok-" + strconv.Itoa(n)
		mu.Unlock()
		return 200, map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": ttl, "renewable": renewable}}
	})
}

// harness is a Client of method on a fake Vault with a fake clock.
type harness struct {
	t   *testing.T
	v   *fakeVault
	clk *clocktest.Fake
	dir string
	c   *Client
}

func newHarness(t *testing.T, method Method) *harness {
	t.Helper()
	h := &harness{t: t, v: newFakeVault(t), clk: clocktest.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)), dir: t.TempDir()}
	pool := x509.NewCertPool()
	pool.AddCert(h.v.srv.Certificate())
	cfg := Config{
		Addr: h.v.srv.URL, Roots: pool, Method: method, Role: "ruralzd",
		AllowedPrefixes: []string{"secret/data", "/kv/", "database/creds"},
		RoleIDFile:      h.write("role-id", "role-123\n"), SecretIDFile: h.write("secret-id", "secret-456\n"),
		TokenFile: h.write("token", "agent-token-1\n"), ServiceAccountTokenFile: h.write("sa-token", "sa-jwt\n"),
		Clock: h.clk,
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.c = c
	return h
}

func (h *harness) write(name, content string) string {
	h.t.Helper()
	p := filepath.Join(h.dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// advanceArmed advances the clock by d once a timer is armed.
func (h *harness) advanceArmed(d time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for h.clk.Pending() == 0 {
		if time.Now().After(deadline) {
			h.t.Fatal("no timer was armed")
		}
		time.Sleep(time.Millisecond)
	}
	h.clk.Advance(d)
}

// observations collects what Follow observes.
type observations struct{ ch chan observed }

type observed struct {
	values map[string]string
	err    error
}

func (o *observations) observe(e secret.Entries, err error) {
	v := map[string]string{}
	for k, b := range e.Values {
		v[k] = string(b)
	}
	o.ch <- observed{v, err}
}

func (o *observations) next(t *testing.T, what string) observed {
	t.Helper()
	select {
	case ob := <-o.ch:
		return ob
	case <-time.After(waitLimit):
		t.Fatalf("%s: nothing observed", what)
		return observed{}
	}
}

// follow runs Follow from from until the test ends.
func (h *harness) follow(name string, from secret.Entries) *observations {
	o := &observations{ch: make(chan observed, 64)}
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.c.Follow(ctx, name, from, o.observe)
	}()
	h.t.Cleanup(func() {
		cancel()
		<-done
	})
	return o
}

func kv2(fields map[string]any) map[string]any {
	return map[string]any{
		"lease_id": "", "renewable": false, "lease_duration": 0,
		"data": map[string]any{"data": fields, "metadata": map[string]any{"version": 3}},
	}
}

func TestNewValidates(t *testing.T) {
	ok := []string{"secret/data"}
	for _, cfg := range []Config{
		{Addr: "http://vault.example:8200", Method: MethodToken, AllowedPrefixes: ok},
		{Addr: "https://", Method: MethodToken, AllowedPrefixes: ok},
		{Addr: "https://vault.example?x=1", Method: MethodToken, AllowedPrefixes: ok},
		{Addr: "https://vault.example", Method: "userpass", AllowedPrefixes: ok},
		{Addr: "https://vault.example", Method: MethodToken},
		{Addr: "https://vault.example", Method: MethodToken, AllowedPrefixes: []string{"ns1/auth"}},
		{Addr: "https://vault.example", Method: MethodToken, AllowedPrefixes: []string{"secret//data"}},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) accepted", cfg)
		}
	}
}

func TestReadKVVersion2WithKubernetesLogin(t *testing.T) {
	// The kubernetes method logs in with the service account token for
	// the role; a KV version 2 read yields data.data's string members.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 3600, true)
	h.v.handle("GET /v1/secret/data/app", func(r vaultRequest) (int, any) {
		if r.token != "tok-1" {
			return 403, nil
		}
		return 200, kv2(map[string]any{"password": "p@ss", "port": 5432})
	})
	e, err := h.c.Read(t.Context(), "secret/data/app")
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Values["password"]) != "p@ss" || len(e.Values) != 1 {
		t.Errorf("values = %q, want only the string member", e.Values)
	}
	login := h.v.requests("POST /v1/auth/kubernetes/login")
	if len(login) != 1 || login[0].body["role"] != "ruralzd" || login[0].body["jwt"] != "sa-jwt" {
		t.Errorf("login = %+v", login)
	}
	if l, ok := e.State.(*lease); !ok || l.id != "" {
		t.Errorf("state = %+v, want a lease-less secret", e.State)
	}
}

func TestReadKVVersion1AndDynamic(t *testing.T) {
	h := newHarness(t, MethodToken)
	h.v.handle("GET /v1/auth/token/lookup-self", func(vaultRequest) (int, any) {
		return 200, map[string]any{"data": map[string]any{"ttl": 0}}
	})
	h.v.handle("GET /v1/kv/app", func(vaultRequest) (int, any) {
		return 200, map[string]any{"lease_duration": 2764800, "data": map[string]any{"token": "abc"}}
	})
	h.v.handle("GET /v1/database/creds/app", func(vaultRequest) (int, any) {
		return 200, map[string]any{
			"lease_id": "database/creds/app/1", "renewable": true, "lease_duration": 3600,
			"data": map[string]any{"username": "u1", "password": "p1"},
		}
	})
	e, err := h.c.Read(t.Context(), "kv/app")
	if err != nil || string(e.Values["token"]) != "abc" {
		t.Fatalf("KV v1 = %q, %v", e.Values, err)
	}
	e, err = h.c.Read(t.Context(), "/database/creds/app/")
	if err != nil || string(e.Values["username"]) != "u1" || string(e.Values["password"]) != "p1" {
		t.Fatalf("dynamic = %q, %v", e.Values, err)
	}
	if l := e.State.(*lease); l.id != "database/creds/app/1" || !l.renewable || l.duration != time.Hour {
		t.Errorf("lease = %+v", l)
	}
	if r := h.v.requests("GET /v1/kv/app"); len(r) != 1 || r[0].token != "agent-token-1" {
		t.Errorf("token method sent %+v", r)
	}
}

func TestReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		h    func(vaultRequest) (int, any)
		want string
		is   error
	}{
		{"deleted version", "secret/data/app", func(vaultRequest) (int, any) {
			return 200, map[string]any{"data": map[string]any{"data": nil, "metadata": map[string]any{"deletion_time": "x"}}}
		}, "", ErrDeletedVersion},
		{"forbidden", "secret/data/app", func(vaultRequest) (int, any) { return 403, nil }, "403 permission denied", nil},
		{"missing", "secret/data/none", nil, "404", nil},
		{"server error", "secret/data/app", func(vaultRequest) (int, any) { return 503, nil }, "503", nil},
		{"redirect", "secret/data/app", func(vaultRequest) (int, any) { return 307, redirect("https://127.0.0.1:1/v1/secret/data/app") }, "", ErrRedirect},
		{"malformed", "secret/data/app", func(vaultRequest) (int, any) { return 200, "{" }, "not the JSON", nil},
		{"too large", "secret/data/app", func(vaultRequest) (int, any) {
			return 200, `{"data":{"k":"` + strings.Repeat("a", MaxBodyBytes) + `"}}`
		}, "exceeds", nil},
		{"dot segment", "secret/../sys/raw", nil, "segment", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, MethodKubernetes)
			h.v.login("kubernetes", 3600, true)
			if tc.h != nil {
				h.v.handle("GET /v1/"+tc.path, tc.h)
			}
			_, err := h.c.Read(t.Context(), tc.path)
			if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) || (tc.want != "" && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("Read = %v, want %q %v", err, tc.want, tc.is)
			}
			if strings.Contains(err.Error(), "tok-") {
				t.Errorf("error %v repeats a token", err)
			}
		})
	}
}

// roundTripper is a transport over a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestLateAnswerIsNoAnswer checks that an answer which comes once its
// request has ended is none, although an empty 200 reads as a secret
// without values, which a watch would take for its new content.
func TestLateAnswerIsNoAnswer(t *testing.T) {
	h := newHarness(t, MethodToken)
	h.c.hc.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	if e, err := h.c.Read(ctx, "secret/data/app"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Read = %+v, %v, want %v", e, err, context.DeadlineExceeded)
	}
	if _, err := h.c.do(ctx, http.MethodGet, "auth/token/lookup-self", "tok", nil, "vault token lookup"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("do = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestReadBoundsPaths(t *testing.T) {
	// A reference reads only under an allowed prefix, segment-aligned, and
	// never a path with a segment naming Vault's own mounts, wherever a
	// namespace prefix puts it: auth/token/lookup-self would resolve the
	// Node's token, which a Bundle could then send to an origin it names.
	// Nothing is sent for a refused path.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 3600, true)
	for p, want := range map[string]error{
		"auth/token/lookup-self":                 errSystemPath,
		"/sys/mounts":                            errSystemPath,
		"identity/entity/name/edge":              errSystemPath,
		"cubbyhole/response":                     errSystemPath,
		"secret/data/ns1/auth/token/lookup-self": errSystemPath,
		"secret/data/team/sys":                   errSystemPath,
		"other/app":                              errNotAllowed,
		"secret/dataX/app":                       errNotAllowed,
		"secret":                                 errNotAllowed,
	} {
		if _, err := h.c.Read(t.Context(), p); !errors.Is(err, want) {
			t.Errorf("Read(%q) = %v, want %v", p, err, want)
		}
	}
	if r := h.v.requests(""); len(r) != 0 {
		t.Errorf("Vault got %d requests for refused paths", len(r))
	}
	h.v.handle("GET /v1/kv", func(vaultRequest) (int, any) {
		return 200, map[string]any{"data": map[string]any{"k": "v"}}
	})
	if _, err := h.c.Read(t.Context(), "kv"); err != nil {
		t.Errorf("the prefix itself was refused: %v", err)
	}
}

func TestReadLogsInAgainOnForbidden(t *testing.T) {
	// A 403 logs in again and sends the request once more.
	h := newHarness(t, MethodAppRole)
	h.v.login("approle", 3600, true)
	h.v.handle("GET /v1/kv/app", func(r vaultRequest) (int, any) {
		if r.token != "tok-2" {
			return 403, nil
		}
		return 200, map[string]any{"data": map[string]any{"k": "v"}}
	})
	if _, err := h.c.Read(t.Context(), "kv/app"); err != nil {
		t.Fatal(err)
	}
	login := h.v.requests("POST /v1/auth/approle/login")
	if len(login) != 2 || login[0].body["role_id"] != "role-123" || login[0].body["secret_id"] != "secret-456" {
		t.Errorf("logins = %+v, want two AppRole logins with the files' IDs", login)
	}
}

func TestTokenMethodFollowsTheSinkFile(t *testing.T) {
	// The token method reads the sink file before each request, looks up
	// each new token, and the replaced token once more.
	h := newHarness(t, MethodToken)
	h.v.handle("GET /v1/auth/token/lookup-self", func(vaultRequest) (int, any) {
		return 200, map[string]any{"data": map[string]any{"ttl": 600}}
	})
	h.v.handle("GET /v1/kv/app", func(vaultRequest) (int, any) {
		return 200, map[string]any{"data": map[string]any{"k": "v"}}
	})
	for range 2 {
		if _, err := h.c.Read(t.Context(), "kv/app"); err != nil {
			t.Fatal(err)
		}
	}
	h.write("token", "agent-token-2")
	if _, err := h.c.Read(t.Context(), "kv/app"); err != nil {
		t.Fatal(err)
	}
	var sent, looked []string
	for _, r := range h.v.requests("GET /v1/kv/app") {
		sent = append(sent, r.token)
	}
	for _, r := range h.v.requests("GET /v1/auth/token/lookup-self") {
		looked = append(looked, r.token)
	}
	if strings.Join(sent, ",") != "agent-token-1,agent-token-1,agent-token-2" {
		t.Errorf("tokens sent = %v", sent)
	}
	if strings.Join(looked, ",") != "agent-token-1,agent-token-2,agent-token-1" {
		t.Errorf("tokens looked up = %v", looked)
	}
}

func TestFollowRenewsThenReadsAgain(t *testing.T) {
	// A renewable lease is renewed at two thirds of its duration for the
	// same duration; a shorter grant reads the secret again at two thirds
	// of what is left, observing the new credentials.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 86400, true)
	n := 0
	h.v.handle("GET /v1/database/creds/app", func(vaultRequest) (int, any) {
		n++
		return 200, map[string]any{
			"lease_id": "l-" + strconv.Itoa(n), "renewable": true, "lease_duration": 90,
			"data": map[string]any{"username": "u" + strconv.Itoa(n)},
		}
	})
	h.v.handle("PUT /v1/sys/leases/renew", func(r vaultRequest) (int, any) {
		return 200, map[string]any{"lease_id": r.body["lease_id"], "renewable": true, "lease_duration": 30}
	})
	e, err := h.c.Read(t.Context(), "database/creds/app")
	if err != nil {
		t.Fatal(err)
	}
	o := h.follow("database/creds/app", e)
	h.advanceArmed(60 * time.Second)
	deadline := time.Now().Add(waitLimit)
	for len(h.v.requests("PUT /v1/sys/leases/renew")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the lease was never renewed")
		}
		time.Sleep(time.Millisecond)
	}
	renew := h.v.requests("PUT /v1/sys/leases/renew")[0]
	if renew.body["lease_id"] != "l-1" || renew.body["increment"] != float64(90) {
		t.Errorf("renewal = %+v, want l-1 for 90 s", renew.body)
	}
	h.advanceArmed(20 * time.Second)
	if ob := o.next(t, "re-read"); ob.err != nil || ob.values["username"] != "u2" {
		t.Fatalf("observed %+v, want u2", ob)
	}
}

func TestFollowReadsKVAgainAndRetries(t *testing.T) {
	// A secret without a lease is read again every KVInterval; a failed
	// re-read is observed and retried after RetryInitial.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 0, false)
	fail := false
	var mu sync.Mutex
	n := 0
	h.v.handle("GET /v1/secret/data/app", func(vaultRequest) (int, any) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			fail = false
			return 500, nil
		}
		n++
		return 200, kv2(map[string]any{"k": "v" + strconv.Itoa(n)})
	})
	e, err := h.c.Read(t.Context(), "secret/data/app")
	if err != nil {
		t.Fatal(err)
	}
	o := h.follow("secret/data/app", e)
	h.advanceArmed(KVInterval)
	if ob := o.next(t, "KV re-read"); ob.values["k"] != "v2" {
		t.Fatalf("observed %+v, want v2", ob)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	h.advanceArmed(KVInterval)
	if ob := o.next(t, "failed re-read"); ob.err == nil {
		t.Fatalf("observed %+v, want the 500", ob)
	}
	h.advanceArmed(RetryInitial)
	if ob := o.next(t, "retry"); ob.err != nil || ob.values["k"] != "v3" {
		t.Fatalf("observed %+v, want v3", ob)
	}
}

func TestFollowRenewsTheLoginToken(t *testing.T) {
	// The login token is renewed at two thirds of its TTL; once renewal
	// grants less than asked it is replaced by a new login at the next
	// two thirds.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 30, true)
	h.v.handle("POST /v1/auth/token/renew-self", func(r vaultRequest) (int, any) {
		return 200, map[string]any{"auth": map[string]any{"client_token": r.token, "lease_duration": 15, "renewable": true}}
	})
	h.v.handle("GET /v1/secret/data/app", func(vaultRequest) (int, any) {
		return 200, kv2(map[string]any{"k": "v"})
	})
	e, err := h.c.Read(t.Context(), "secret/data/app")
	if err != nil {
		t.Fatal(err)
	}
	h.follow("secret/data/app", e)
	h.advanceArmed(20 * time.Second)
	deadline := time.Now().Add(waitLimit)
	for len(h.v.requests("POST /v1/auth/token/renew-self")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the token was never renewed")
		}
		time.Sleep(time.Millisecond)
	}
	h.advanceArmed(10 * time.Second)
	for h.v.loginCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the unextendable token was never replaced")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFollowReadsAgainBeforeTheTokenEnds(t *testing.T) {
	// A lease whose token cannot outlive it is read again at two thirds
	// of the token's time left.
	h := newHarness(t, MethodKubernetes)
	h.v.login("kubernetes", 90, false)
	n := 0
	h.v.handle("GET /v1/database/creds/app", func(vaultRequest) (int, any) {
		n++
		return 200, map[string]any{
			"lease_id": "l-" + strconv.Itoa(n), "renewable": true, "lease_duration": 3600,
			"data": map[string]any{"username": "u" + strconv.Itoa(n)},
		}
	})
	h.v.handle("PUT /v1/sys/leases/renew", func(r vaultRequest) (int, any) {
		return 200, map[string]any{"lease_id": r.body["lease_id"], "renewable": true, "lease_duration": 3600}
	})
	e, err := h.c.Read(t.Context(), "database/creds/app")
	if err != nil {
		t.Fatal(err)
	}
	o := h.follow("database/creds/app", e)
	h.advanceArmed(60 * time.Second)
	if ob := o.next(t, "re-read before the token ends"); ob.err != nil || ob.values["username"] != "u2" {
		t.Fatalf("observed %+v, want u2", ob)
	}
	if h.v.loginCount() != 2 {
		t.Errorf("logins = %d, want a new login for the re-read", h.v.loginCount())
	}
}
