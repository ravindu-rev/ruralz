// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	sigv4check "github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4/check"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// waitLimit bounds every wait for an event a test caused; reaching it
// fails the test instead of hanging it. No assertion depends on timing.
const waitLimit = 10 * time.Second

// Test identities.
const (
	testNodeID  = "01JFZ8K3W7Q4M2N5P6R7S8T9V0"
	testRoleARN = "arn:aws:iam::123456789012:role/gateway"
	testPolicy  = "aws-sign"
	stsKeyID    = "ASIASTSEXAMPLE1"
	imdsKeyID   = "ASIAIMDSEXAMPLE1"
)

// keylessStart is the fake clock's start.
func keylessStart() time.Time { return time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC) }

// memSecrets is a secret.Store over a map; set replaces a value, as a
// rotation does, and drop removes one.
type memSecrets struct {
	mu   sync.Mutex
	vals map[secret.Ref]secret.Value
}

func newMemSecrets() *memSecrets { return &memSecrets{vals: map[secret.Ref]secret.Value{}} }

func (s *memSecrets) set(r v1alpha1.SecretRef, v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vals[secret.RefOf(r)] = secret.NewValue([]byte(v))
}

func (s *memSecrets) drop(r v1alpha1.SecretRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.vals, secret.RefOf(r))
}

// Get implements secret.Store.
func (s *memSecrets) Get(r secret.Ref) (secret.Value, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vals[r]
	return v, ok
}

// Watch implements secret.Store; nothing watches in these tests.
func (*memSecrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// recGauge and recCounter record what a Filter reports.
type (
	recGauge   struct{ v, sets atomic.Int64 }
	recCounter struct{ n atomic.Uint64 }
)

func (g *recGauge) Add(_ emit.Stripe, d int64)    { g.v.Add(d) }
func (g *recGauge) Set(v int64)                   { g.v.Store(v); g.sets.Add(1) }
func (c *recCounter) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// recReasons records the failed fetches of each reason.
type recReasons [emit.NumAIRefreshFailureReasons]recCounter

// handles returns the counters for a Holder.
func (r *recReasons) handles() (out [emit.NumAIRefreshFailureReasons]emit.Counter) {
	for i := range r {
		out[i] = &r[i]
	}
	return out
}

// only fails unless one failed fetch counts, for reason.
func (r *recReasons) only(t *testing.T, reason int) {
	t.Helper()
	for i, name := range catalog.AIRefreshFailureReasons() {
		want := uint64(0)
		if i == reason {
			want = 1
		}
		if n := r[i].n.Load(); n != want {
			t.Errorf("%d failed fetches count as %s, want %d", n, name, want)
		}
	}
}

// lockedBuffer is a log destination safe for concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// awsRequest is one request a mock AWS endpoint received.
type awsRequest struct {
	method, path string
	header       http.Header
	form         url.Values
}

// awsServer is a mock AWS endpoint whose answers a test scripts; it
// records every request.
type awsServer struct {
	srv     *httptest.Server
	respond atomic.Pointer[func(n int, r awsRequest, w http.ResponseWriter)]
	mu      sync.Mutex
	reqs    []awsRequest
}

// newAWSServer starts a mock over TLS (STS) or cleartext HTTP (IMDSv2).
func newAWSServer(t *testing.T, tlsOn bool, respond func(n int, r awsRequest, w http.ResponseWriter)) *awsServer {
	t.Helper()
	s := &awsServer{}
	s.respond.Store(&respond)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		rec := awsRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), form: form}
		s.mu.Lock()
		s.reqs = append(s.reqs, rec)
		n := len(s.reqs)
		s.mu.Unlock()
		(*s.respond.Load())(n, rec, w)
	})
	if tlsOn {
		s.srv = httptest.NewTLSServer(h)
	} else {
		s.srv = httptest.NewServer(h)
	}
	t.Cleanup(s.srv.Close)
	return s
}

func (s *awsServer) setResponder(r func(n int, req awsRequest, w http.ResponseWriter)) {
	s.respond.Store(&r)
}

func (s *awsServer) requests() []awsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]awsRequest(nil), s.reqs...)
}

// stsBody returns an AssumeRoleWithWebIdentity response.
func stsBody(id, key, token, expiration string) string {
	return `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">` +
		`<AssumeRoleWithWebIdentityResult><SubjectFromWebIdentityToken>system:serviceaccount:edge:ruralzd</SubjectFromWebIdentityToken>` +
		`<Credentials><SessionToken>` + token + `</SessionToken><SecretAccessKey>` + key + `</SecretAccessKey>` +
		`<Expiration>` + expiration + `</Expiration><AccessKeyId>` + id + `</AccessKeyId></Credentials>` +
		`</AssumeRoleWithWebIdentityResult><ResponseMetadata><RequestId>req-1</RequestId></ResponseMetadata></AssumeRoleWithWebIdentityResponse>`
}

// stsIssue answers every request n with credentials "sts-<n>" expiring
// an hour after the fake clock's start plus n-1 forty-minute refreshes.
func stsIssue() func(int, awsRequest, http.ResponseWriter) {
	return func(n int, _ awsRequest, w http.ResponseWriter) {
		exp := keylessStart().Add(time.Duration(n-1)*40*time.Minute + time.Hour)
		writeBody(w, http.StatusOK, "text/xml", stsBody(stsKeyID+strconv.Itoa(n), "sts-secret-"+strconv.Itoa(n), "sts-token-"+strconv.Itoa(n), exp.Format(time.RFC3339)))
	}
}

// stsError answers with an STS error response of code.
func stsError(status int, code string) func(int, awsRequest, http.ResponseWriter) {
	return func(_ int, _ awsRequest, w http.ResponseWriter) {
		writeBody(w, status, "text/xml", `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>`+code+`</Code><Message>token is not valid for sts-secret-leak</Message></Error><RequestId>r</RequestId></ErrorResponse>`)
	}
}

func writeBody(w http.ResponseWriter, status int, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// imdsIssue answers IMDSv2: a session token for a PUT with a TTL, the role
// listing and the role's credentials for GETs carrying it; creds is the
// credentials document.
func imdsIssue(t *testing.T, creds func(n int) string) func(int, awsRequest, http.ResponseWriter) {
	var docs atomic.Int64
	return func(_ int, r awsRequest, w http.ResponseWriter) {
		switch {
		case r.method == http.MethodPut && r.path == imdsTokenPath:
			if r.header.Get(headerIMDSTTL) == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeBody(w, http.StatusOK, "text/plain", "imds-session-token")
		case r.header.Get(headerIMDSToken) != "imds-session-token":
			w.WriteHeader(http.StatusUnauthorized)
		case r.method == http.MethodGet && r.path == imdsRolesPath:
			writeBody(w, http.StatusOK, "text/plain", "\ngateway-role\nother-role\n")
		case r.method == http.MethodGet && r.path == imdsRolesPath+"gateway-role":
			writeBody(w, http.StatusOK, "text/plain", creds(int(docs.Add(1))))
		default:
			t.Errorf("unexpected IMDSv2 request %s %s", r.method, r.path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// imdsCreds returns an IMDSv2 credentials document.
func imdsCreds(code, key, token, expiration string) string {
	b, _ := json.Marshal(map[string]string{
		"Code": code, "LastUpdated": "2026-06-07T08:00:00Z", "Type": "AWS-HMAC",
		"AccessKeyId": imdsKeyID, "SecretAccessKey": key, "Token": token, "Expiration": expiration,
	})
	return string(b)
}

// keylessHarness runs an upstream credential registry on a fake clock
// with Sources reaching mock STS and IMDSv2 endpoints on loopback, which
// the allow list admits.
type keylessHarness struct {
	t        *testing.T
	clk      *clocktest.Fake
	reg      *upstreamcred.Registry
	src      Sources
	sts      *awsServer
	imds     *awsServer
	logs     *lockedBuffer
	tokens   string
	fetched  atomic.Int64
	fetchSig chan struct{}
}

func newKeyless(t *testing.T) *keylessHarness {
	t.Helper()
	h := &keylessHarness{t: t, clk: clocktest.New(keylessStart()), logs: &lockedBuffer{}, fetchSig: make(chan struct{}, 1)}
	h.sts = newAWSServer(t, true, stsIssue())
	h.imds = newAWSServer(t, false, imdsIssue(t, func(int) string {
		return imdsCreds("Success", "imds-secret", "imds-token", keylessStart().Add(6*time.Hour).Format(time.RFC3339))
	}))
	h.reg = upstreamcred.NewRegistry(upstreamcred.Options{
		Clock:  h.clk,
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)),
		AfterFetch: func() {
			h.fetched.Add(1)
			select {
			case h.fetchSig <- struct{}{}:
			default:
			}
		},
	})
	guard, err := egress.ParseAllow("127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(h.sts.srv.Certificate())
	h.src = Sources{Registry: h.reg, Guard: guard, TLS: tlsconf.Client(pool), NodeID: testNodeID, stsURL: h.sts.srv.URL, imdsURL: h.imds.srv.URL}
	h.tokens = filepath.Join(t.TempDir(), "token")
	h.writeToken("projected-token-1\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.reg.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
	return h
}

func (h *keylessHarness) writeToken(v string) {
	h.t.Helper()
	if err := os.WriteFile(h.tokens, []byte(v), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// webConfig returns a web-identity config reading the harness's token
// file.
func (h *keylessHarness) webConfig() *v1alpha1.AuthUpstreamSigV4Config {
	return &v1alpha1.AuthUpstreamSigV4Config{
		Region: "eu-west-1", Service: "execute-api", Credentials: v1alpha1.SigV4CredentialsWebIdentity,
		RoleARN: testRoleARN, WebIdentityTokenFile: h.tokens,
	}
}

func imdsConfig() *v1alpha1.AuthUpstreamSigV4Config {
	return &v1alpha1.AuthUpstreamSigV4Config{Region: "eu-west-1", Service: "execute-api", Credentials: v1alpha1.SigV4CredentialsInstanceMetadata}
}

// keylessFilter is a Filter with the handles it records into.
type keylessFilter struct {
	*Filter
	age      *recGauge
	failures *recCounter
}

// build builds the Policy name with cfg on the harness's Sources; the
// test's cleanup closes the Filter.
func (h *keylessHarness) build(name string, cfg *v1alpha1.AuthUpstreamSigV4Config) keylessFilter {
	h.t.Helper()
	k := keylessFilter{age: &recGauge{}, failures: &recCounter{}}
	f, err := Factory{Credentials: h.src.For}.Build(h.t.Context(), filter.BuildEnv{
		Policy:  &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: Type}},
		Config:  cfg,
		Clock:   h.clk,
		Scope:   phase.ScopeUpstream,
		Phases:  phase.Of(phase.OnUpstreamRequest),
		Metrics: &emit.PolicyMetrics{UpstreamTokenAge: k.age, UpstreamRefreshes: k.failures},
	})
	if err != nil {
		h.t.Fatalf("Build: %v", err)
	}
	k.Filter = f.(*Filter)
	h.t.Cleanup(func() { _ = k.Close() })
	return k
}

// advanceArmed advances the fake clock by d once Run armed its timer.
func (h *keylessHarness) advanceArmed(d time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for h.clk.Pending() == 0 {
		if time.Now().After(deadline) {
			h.t.Fatal("Run never armed its timer")
		}
		time.Sleep(time.Millisecond)
	}
	h.clk.Advance(d)
}

// waitFetches waits until n fetches finished.
func (h *keylessHarness) waitFetches(n int64) {
	h.t.Helper()
	deadline := time.NewTimer(waitLimit)
	defer deadline.Stop()
	for h.fetched.Load() < n {
		select {
		case <-h.fetchSig:
		case <-deadline.C:
			h.t.Fatalf("%d fetches finished, want %d", h.fetched.Load(), n)
		}
	}
}

// signed signs a request to an API Gateway host with f and returns it.
func signed(t *testing.T, f *Filter) *http.Request {
	t.Helper()
	r := outgoingRequest(http.MethodGet, "abc.execute-api.eu-west-1.amazonaws.com", "/prod/orders", "", nil)
	signOn(t, f, leg(r))
	return r
}

// wantSignedWith fails unless r is signed with the access key ID id and
// carries the session token.
func wantSignedWith(t *testing.T, r *http.Request, id, token string) {
	t.Helper()
	if a := r.Header.Get("Authorization"); !strings.Contains(a, "Credential="+id+"/") {
		t.Errorf("Authorization = %q, want the credential of %s", a, id)
	}
	if got := r.Header.Get("X-Amz-Security-Token"); got != token {
		t.Errorf("X-Amz-Security-Token = %q, want %q", got, token)
	}
}

// TestWebIdentity checks the web-identity source: an unsigned
// AssumeRoleWithWebIdentity form POST to the regional STS endpoint with
// the role, the session ruralz-<node.id> and the projected token trimmed
// of its newline; requests are signed with the credentials STS returns,
// which are refreshed at two thirds of their lifetime with the token file
// read anew; the credentials' age is recorded.
func TestWebIdentity(t *testing.T) {
	h := newKeyless(t)
	f := h.build(testPolicy, h.webConfig())
	wantSignedWith(t, signed(t, f.Filter), stsKeyID+"1", "sts-token-1")
	reqs := h.sts.requests()
	if len(reqs) != 1 {
		t.Fatalf("STS got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.method != http.MethodPost || r.path != "/" || !strings.HasPrefix(r.header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		t.Errorf("STS request = %s %s %q", r.method, r.path, r.header.Get("Content-Type"))
	}
	want := url.Values{
		"Action": {"AssumeRoleWithWebIdentity"}, "Version": {"2011-06-15"}, "RoleArn": {testRoleARN},
		"RoleSessionName": {"ruralz-" + testNodeID}, "WebIdentityToken": {"projected-token-1"},
	}
	if r.form.Encode() != want.Encode() {
		t.Errorf("STS form = %v, want %v", r.form, want)
	}
	for name := range r.header {
		if strings.EqualFold(name, "Authorization") || strings.HasPrefix(strings.ToLower(name), "x-amz-") {
			t.Errorf("STS request carries %s, want an unsigned call", name)
		}
	}
	h.waitFetches(1)
	h.writeToken("projected-token-2")
	h.advanceArmed(40 * time.Minute)
	h.waitFetches(2)
	wantSignedWith(t, signed(t, f.Filter), stsKeyID+"2", "sts-token-2")
	if got := h.sts.requests()[1].form.Get("WebIdentityToken"); got != "projected-token-2" {
		t.Errorf("refresh sent token %q, want the rotated file's", got)
	}
	if f.age.v.Load() != 0 || f.age.sets.Load() == 0 {
		t.Errorf("credential age = %d after %d sets, want 0 recorded", f.age.v.Load(), f.age.sets.Load())
	}
	if n := f.failures.n.Load(); n != 0 {
		t.Errorf("failures = %d, want 0", n)
	}
}

// TestWebIdentityDefaults checks the parameters a web-identity config
// leaves out: the EKS token path and the regional STS endpoint.
func TestWebIdentityDefaults(t *testing.T) {
	p := Sources{NodeID: testNodeID}.keylessOf(&v1alpha1.AuthUpstreamSigV4Config{Region: "cn-north-1", Credentials: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: testRoleARN})
	const eks = "/var/run/secrets/eks.amazonaws.com/serviceaccount/token"
	if p.tokenFile != DefaultWebIdentityTokenFile || DefaultWebIdentityTokenFile != eks {
		t.Errorf("token file = %q, want the EKS path", p.tokenFile)
	}
	if p.endpoint != "https://sts.cn-north-1.amazonaws.com.cn" || p.session != "ruralz-"+testNodeID || p.roleARN != testRoleARN {
		t.Errorf("parameters = %+v", p)
	}
	if p := (Sources{}).keylessOf(imdsConfig()); p.endpoint != IMDSAddress || IMDSAddress != "http://169.254.169.254" {
		t.Errorf("IMDSv2 endpoint = %q", p.endpoint)
	}
}

// TestWebIdentityFailures checks that every failed exchange is 401
// RZ-AUTH-020, counted once and logged once with a fixed message: an STS
// refusal names a known error code and never the message text, and the
// token file, the response and its members are checked.
func TestWebIdentityFailures(t *testing.T) {
	exp := keylessStart().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name    string
		token   *string
		respond func(int, awsRequest, http.ResponseWriter)
		want    error
		// code is the STS error code the failure names; "" for none.
		code string
	}{
		{"refused", nil, stsError(http.StatusBadRequest, "InvalidIdentityToken"), nil, "InvalidIdentityToken"},
		{"unknown code", nil, stsError(http.StatusForbidden, "SomethingNew"), nil, ""},
		{"not xml", nil, func(_ int, _ awsRequest, w http.ResponseWriter) { writeBody(w, http.StatusOK, "text/xml", "{}") }, errSTSMalformed, ""},
		{"no session token", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/xml", stsBody(stsKeyID, "k", "", exp))
		}, errNoKeys, ""},
		{"bad expiration", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/xml", stsBody(stsKeyID, "k", "t", "tomorrow"))
		}, errExpiration, ""},
		{"key id with a space", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/xml", stsBody("ASIA X", "k", "t", exp))
		}, errKeyChars, ""},
		{"expired", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/xml", stsBody(stsKeyID, "k", "t", keylessStart().Format(time.RFC3339)))
		}, upstreamcred.ErrExpired, ""},
		{"too large", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/xml", strings.Repeat(" ", MaxResponseBytes+1))
		}, nil, ""},
		{"redirect", nil, func(_ int, _ awsRequest, w http.ResponseWriter) {
			w.Header().Set("Location", "https://127.0.0.1:1/")
			w.WriteHeader(http.StatusFound)
		}, nil, ""},
		{"empty token file", ptr(" \n"), stsIssue(), errNoWebToken, ""},
		{"large token file", ptr(strings.Repeat("t", MaxResponseBytes+1)), stsIssue(), errTokenFileSize, ""},
		{"no token file", ptr(""), stsIssue(), os.ErrNotExist, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newKeyless(t)
			h.sts.setResponder(tc.respond)
			cfg := h.webConfig()
			switch {
			case tc.token == nil:
			case *tc.token == "":
				cfg.WebIdentityTokenFile = filepath.Join(t.TempDir(), "absent")
			default:
				h.writeToken(*tc.token)
			}
			f := h.build(testPolicy, cfg)
			r := outgoingRequest(http.MethodGet, "abc.execute-api.eu-west-1.amazonaws.com", "/", "", nil)
			res := f.Handle(t.Context(), phase.OnUpstreamRequest, leg(r))
			wantUndecided(t, res, tc.want)
			var se *statusError
			if errors.As(res.Err, &se) && se.code != tc.code {
				t.Errorf("failure names code %q, want %q", se.code, tc.code)
			}
			if tc.code != "" && (se == nil || !strings.Contains(res.Err.Error(), tc.code)) {
				t.Errorf("failure %v, want the STS error code %s", res.Err, tc.code)
			}
			h.waitFetches(1)
			logs := h.logs.String()
			if n := f.failures.n.Load(); n != 1 || strings.Count(logs, upstreamcred.MsgFetchFailed) != 1 || !strings.Contains(logs, testPolicy) {
				t.Errorf("failures = %d, logs = %s; want one counted and logged with the Policy", n, logs)
			}
			for _, leak := range []string{"sts-secret-leak", "projected-token"} {
				if strings.Contains(logs, leak) || strings.Contains(res.Err.Error(), leak) {
					t.Errorf("failure output holds %q: %v %s", leak, res.Err, logs)
				}
			}
		})
	}
}

func ptr(s string) *string { return &s }

// TestInstanceMetadata checks the instance-metadata source: a PUT for a
// session token with its TTL, the role listing, the first role's
// credentials, each GET with the session token, all over cleartext HTTP to
// one origin; requests are signed with those credentials.
func TestInstanceMetadata(t *testing.T) {
	h := newKeyless(t)
	f := h.build(testPolicy, imdsConfig())
	wantSignedWith(t, signed(t, f.Filter), imdsKeyID, "imds-token")
	reqs := h.imds.requests()
	if len(reqs) != 3 {
		t.Fatalf("IMDSv2 got %d requests, want 3", len(reqs))
	}
	steps := []string{http.MethodPut + " " + imdsTokenPath, http.MethodGet + " " + imdsRolesPath, http.MethodGet + " " + imdsRolesPath + "gateway-role"}
	for i, r := range reqs {
		if got := r.method + " " + r.path; got != steps[i] {
			t.Errorf("IMDSv2 request %d = %s, want %s", i+1, got, steps[i])
		}
	}
	if ttl := reqs[0].header.Get(headerIMDSTTL); ttl != imdsTokenSeconds {
		t.Errorf("session token TTL = %q, want %s", ttl, imdsTokenSeconds)
	}
	if len(h.sts.requests()) != 0 {
		t.Error("instance-metadata called STS")
	}
}

// TestInstanceMetadataFailures checks the IMDSv2 answers that fail a
// fetch with 401 RZ-AUTH-020.
func TestInstanceMetadataFailures(t *testing.T) {
	exp := keylessStart().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name    string
		respond func(t *testing.T) func(int, awsRequest, http.ResponseWriter)
		want    error
	}{
		{"token refused", func(*testing.T) func(int, awsRequest, http.ResponseWriter) {
			return func(_ int, _ awsRequest, w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
		}, nil},
		{"no role", func(*testing.T) func(int, awsRequest, http.ResponseWriter) {
			return func(_ int, r awsRequest, w http.ResponseWriter) {
				if r.method == http.MethodPut {
					writeBody(w, http.StatusOK, "text/plain", "imds-session-token")
					return
				}
				writeBody(w, http.StatusOK, "text/plain", "\n")
			}
		}, errNoRole},
		{"bad session token", func(*testing.T) func(int, awsRequest, http.ResponseWriter) {
			return func(_ int, _ awsRequest, w http.ResponseWriter) { writeBody(w, http.StatusOK, "text/plain", "a b") }
		}, errIMDSToken},
		{"code", func(t *testing.T) func(int, awsRequest, http.ResponseWriter) {
			return imdsIssue(t, func(int) string { return imdsCreds("Failure", "k", "t", exp) })
		}, errIMDSCode},
		{"not json", func(t *testing.T) func(int, awsRequest, http.ResponseWriter) {
			return imdsIssue(t, func(int) string { return "<xml/>" })
		}, errIMDSMalformed},
		{"no secret", func(t *testing.T) func(int, awsRequest, http.ResponseWriter) {
			return imdsIssue(t, func(int) string { return imdsCreds("Success", "", "t", exp) })
		}, errNoKeys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newKeyless(t)
			h.imds.setResponder(tc.respond(t))
			f := h.build(testPolicy, imdsConfig())
			r := outgoingRequest(http.MethodGet, "abc.execute-api.eu-west-1.amazonaws.com", "/", "", nil)
			wantUndecided(t, f.Handle(t.Context(), phase.OnUpstreamRequest, leg(r)), tc.want)
		})
	}
}

// TestKeylessNeedsTheAllowList checks that STS and IMDSv2 are reached only
// through the egress guard: without a RURALZ_FETCH_ALLOW entry, a fetch
// at IMDSv2's fixed link-local address and one at a loopback STS mock fail
// with RZ-AUTH-020 before any connection.
func TestKeylessNeedsTheAllowList(t *testing.T) {
	h := newKeyless(t)
	h.src.Guard, h.src.imdsURL = nil, ""
	f := h.build(testPolicy, imdsConfig())
	r := outgoingRequest(http.MethodGet, "abc.execute-api.eu-west-1.amazonaws.com", "/", "", nil)
	wantUndecided(t, f.Handle(t.Context(), phase.OnUpstreamRequest, leg(r)), egress.ErrDenied)
	f = h.build("aws-web", h.webConfig())
	wantUndecided(t, f.Handle(t.Context(), phase.OnUpstreamRequest, leg(r)), egress.ErrDenied)
	if n := len(h.sts.requests()); n != 0 {
		t.Errorf("STS mock got %d requests without an allow entry", n)
	}
}

// TestKeylessUntrustedSTS checks that the STS server is verified: a
// certificate the client does not trust fails the fetch.
func TestKeylessUntrustedSTS(t *testing.T) {
	h := newKeyless(t)
	h.src.TLS = nil
	f := h.build(testPolicy, h.webConfig())
	r := outgoingRequest(http.MethodGet, "abc.execute-api.eu-west-1.amazonaws.com", "/", "", nil)
	wantUndecided(t, f.Handle(t.Context(), phase.OnUpstreamRequest, leg(r)), nil)
	if n := len(h.sts.requests()); n != 0 {
		t.Errorf("untrusted STS got %d requests", n)
	}
}

// TestKeylessEntrySharing checks that the Filters of consecutive
// snapshots share one credential per Policy and parameters, a changed role
// gets another, and the last Close releases the entry.
func TestKeylessEntrySharing(t *testing.T) {
	h := newKeyless(t)
	a := h.build(testPolicy, h.webConfig())
	b := h.build(testPolicy, h.webConfig())
	wantSignedWith(t, signed(t, a.Filter), stsKeyID+"1", "sts-token-1")
	wantSignedWith(t, signed(t, b.Filter), stsKeyID+"1", "sts-token-1")
	other := h.webConfig()
	other.RoleARN = testRoleARN + "-2"
	c := h.build(testPolicy, other)
	wantSignedWith(t, signed(t, c.Filter), stsKeyID+"2", "sts-token-2")
	if n := h.reg.Len(); n != 2 {
		t.Errorf("registry holds %d entries, want 2", n)
	}
	for _, f := range []keylessFilter{a, b, c} {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.reg.Len(); n != 0 {
		t.Errorf("registry holds %d entries after the last Close, want 0", n)
	}
}

// TestNoRegistry checks that keyless sources need the registry: Sources
// without one refuse them as the Node's fault.
func TestNoRegistry(t *testing.T) {
	_, err := Factory{Credentials: Sources{}.For}.Build(t.Context(), filter.BuildEnv{Config: imdsConfig()})
	if !errors.Is(err, ErrNoCredentialSource) {
		t.Errorf("Build = %v, want ErrNoCredentialSource", err)
	}
	if _, err := (Sources{}).For(filter.BuildEnv{Config: &v1alpha1.CORSConfig{}}); err == nil {
		t.Error("For of another type's config succeeded")
	}
}

// TestStaticKeys checks the static source: the access key ID and the
// secrets from the table, trimmed of a key file's newline, read on every
// request so a rotation signs from the next one on; the session token is
// sent as X-Amz-Security-Token.
func TestStaticKeys(t *testing.T) {
	secrets := newMemSecrets()
	secrets.set(keyRef(), exampleSecret+"\n")
	secrets.set(tokenRef(), "static-token-1\r\n")
	f, err := Factory{Credentials: Sources{}.For}.Build(t.Context(), filter.BuildEnv{Config: staticConfig(), Secrets: secrets, Clock: clocktest.New(s3Date())})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = f.(*Filter).Close() })
	src, _ := f.(*Filter).src.(*staticKeys)
	if src == nil {
		t.Fatalf("source = %T, want static keys", f.(*Filter).src)
	}
	c, err := src.Credentials(t.Context(), emit.NoopExcluder())
	if err != nil || c.AccessKeyID != exampleKeyID || string(c.SecretAccessKey.Reveal()) != exampleSecret || string(c.SessionToken.Reveal()) != "static-token-1" {
		t.Fatalf("Credentials = %v, %v; want the trimmed example keys", c, err)
	}
	r := outgoingRequest(http.MethodGet, "lambda.us-east-1.amazonaws.com", "/", "", nil)
	signOn(t, f.(*Filter), leg(r))
	wantSignedWith(t, r, exampleKeyID, "static-token-1")
	secrets.set(tokenRef(), "static-token-2")
	r = outgoingRequest(http.MethodGet, "lambda.us-east-1.amazonaws.com", "/", "", nil)
	signOn(t, f.(*Filter), leg(r))
	wantSignedWith(t, r, exampleKeyID, "static-token-2")

	secrets.drop(tokenRef())
	if _, err := src.Credentials(t.Context(), emit.NoopExcluder()); !errors.Is(err, errTokenGone) {
		t.Errorf("Credentials without the token = %v, want errTokenGone", err)
	}
	secrets.drop(keyRef())
	if _, err := src.Credentials(t.Context(), emit.NoopExcluder()); !errors.Is(err, errKeyGone) {
		t.Errorf("Credentials without the key = %v, want errKeyGone", err)
	}
}

// TestRotatedKeySigns checks that a secret access key whose value changed
// under the same access key ID signs from the next request on, on the same
// day, for the same Region and service: the AWS service that knows only the
// new value accepts it, and once the old value is back, that one again.
func TestRotatedKeySigns(t *testing.T) {
	secrets := newMemSecrets()
	secrets.set(tokenRef(), exampleToken)
	secrets.set(keyRef(), "first-value")
	f, err := Factory{Credentials: Sources{}.For}.Build(t.Context(), filter.BuildEnv{Config: staticConfig(), Secrets: secrets, Clock: clocktest.New(s3Date())})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = f.(*Filter).Close() })
	for _, value := range []string{"first-value", "second-value", "second-value", "first-value"} {
		secrets.set(keyRef(), value)
		r := outgoingRequest(http.MethodGet, "lambda.us-east-1.amazonaws.com", "/", "", nil)
		signOn(t, f.(*Filter), leg(r))
		if _, err := awssig.Verify(r, nil, awssig.Keys{AccessKeyID: exampleKeyID, SecretAccessKey: value, SessionToken: exampleToken}); err != nil {
			t.Errorf("the request after the rotation to %q does not verify: %v", value, err)
		}
	}
}

// TestStaticKeysUnresolved checks that Build refuses static keys whose
// secrets the Revision did not resolve with RZ-CFG-026.
func TestStaticKeysUnresolved(t *testing.T) {
	onlyKey := newMemSecrets()
	onlyKey.set(keyRef(), exampleSecret)
	for _, tc := range []struct {
		name    string
		secrets secret.Store
	}{
		{"no table", nil},
		{"no key", newMemSecrets()},
		{"no token", onlyKey},
	} {
		_, err := Factory{Credentials: Sources{}.For}.Build(t.Context(), filter.BuildEnv{Config: staticConfig(), Secrets: tc.secrets})
		if code, _ := errcode.CodeOf(err); code != CodeUnresolved {
			t.Errorf("%s: Build = %v, want %s", tc.name, err, CodeUnresolved)
		}
	}
}

// TestKeylessCredentialsNeverPrint checks that fetched credentials never
// reach output: the registry's credential and the Credentials print
// redacted.
func TestKeylessCredentialsNeverPrint(t *testing.T) {
	h := newKeyless(t)
	f := h.build(testPolicy, h.webConfig())
	c, err := f.src.Credentials(t.Context(), emit.NoopExcluder())
	if err != nil {
		t.Fatal(err)
	}
	var b lockedBuffer
	slog.New(slog.NewTextHandler(&b, nil)).Info("credentials", "c", c)
	if out := b.String(); strings.Contains(out, "sts-secret-1") || strings.Contains(out, "sts-token-1") {
		t.Errorf("log %q holds a secret", out)
	}
}

// keyRef and tokenRef are the static secrets of the test configs.
func keyRef() v1alpha1.SecretRef {
	return v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/aws/keys.json", Key: "secretAccessKey"}
}

func tokenRef() v1alpha1.SecretRef {
	return v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/aws/keys.json", Key: "sessionToken"}
}

// staticConfig returns a valid static config with a session token.
func staticConfig() *v1alpha1.AuthUpstreamSigV4Config {
	return &v1alpha1.AuthUpstreamSigV4Config{
		Region: "us-east-1", Service: "lambda", Credentials: v1alpha1.SigV4CredentialsStatic,
		AccessKeyID:     exampleKeyID,
		SecretAccessKey: &v1alpha1.SecretValue{SecretRef: keyRef()},
		SessionToken:    &v1alpha1.SecretValue{SecretRef: tokenRef()},
	}
}

// TestBuildRefusesWhatCheckReports checks that the Factory and Sources.For
// refuse, with RZ-CFG-005, the configs the offline check reports: a region
// that is no host name label and a field the source does not take.
func TestBuildRefusesWhatCheckReports(t *testing.T) {
	badRegion := staticConfig()
	badRegion.Region = "us-east-1.example"
	notTaken := imdsConfig()
	notTaken.RoleARN = testRoleARN
	for _, tc := range []struct {
		name string
		cfg  *v1alpha1.AuthUpstreamSigV4Config
		rule error
	}{
		{"region", badRegion, sigv4check.ErrRegion},
		{"not taken", notTaken, sigv4check.ErrNotTaken},
	} {
		_, err := Factory{Credentials: Sources{}.For}.Build(t.Context(), filter.BuildEnv{Config: tc.cfg, Secrets: newMemSecrets()})
		if code, _ := errcode.CodeOf(err); code != CodeConfig || !errors.Is(err, tc.rule) {
			t.Errorf("%s: Build = %v, want RZ-CFG-005 with the rule", tc.name, err)
		}
		if _, err := (Sources{}).For(filter.BuildEnv{Config: tc.cfg}); !errors.Is(err, tc.rule) {
			t.Errorf("%s: For = %v, want the rule", tc.name, err)
		}
	}
}

// TestSTSEndpoint checks the regional STS endpoint of each AWS
// partition.
func TestSTSEndpoint(t *testing.T) {
	for region, want := range map[string]string{
		"us-east-1":       "https://sts.us-east-1.amazonaws.com",
		"us-gov-west-1":   "https://sts.us-gov-west-1.amazonaws.com",
		"cn-north-1":      "https://sts.cn-north-1.amazonaws.com.cn",
		"eusc-de-east-1":  "https://sts.eusc-de-east-1.amazonaws.eu",
		"us-iso-east-1":   "https://sts.us-iso-east-1.c2s.ic.gov",
		"us-isob-east-1":  "https://sts.us-isob-east-1.sc2s.sgov.gov",
		"us-isof-south-1": "https://sts.us-isof-south-1.csp.hci.ic.gov",
		"eu-isoe-west-1":  "https://sts.eu-isoe-west-1.cloud.adc-e.uk",
	} {
		if got := STSEndpoint(region); got != want {
			t.Errorf("STSEndpoint(%q) = %q, want %q", region, got, want)
		}
	}
}
