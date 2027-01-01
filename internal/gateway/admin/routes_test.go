// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// TestEndpoints checks the endpoint table of "Admin endpoints": each path
// answers GET with its handler under its credential.
func TestEndpoints(t *testing.T) {
	f := newFixture(t, nil)
	snapshots, err := json.Marshal(testSnapshots())
	if err != nil {
		t.Fatal(err)
	}
	sources, err := json.Marshal(testEventSources())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, token string
		status      int
		body        string
	}{
		{PathHealthz, "", http.StatusOK, `{"status":"ok"}`},
		{PathReadyz, "", http.StatusServiceUnavailable, `{"status":"not_ready","reasons":[{"reason":"no_revision"},{"reason":"listeners_unbound"}]}`},
		{PathMetrics, metricsToken, http.StatusOK, "metrics"},
		{PathMetrics, operatorToken, http.StatusOK, "metrics"},
		{PathSnapshots, operatorToken, http.StatusOK, string(snapshots)},
		{PathUpstreams, operatorToken, http.StatusOK, "upstreams"},
		{PathEventSources, operatorToken, http.StatusOK, string(sources)},
		{PathConfigDump, operatorToken, http.StatusOK, "dump"},
	} {
		w := f.do(t, http.MethodGet, tc.path, tc.token)
		if w.Code != tc.status || w.Body.String() != tc.body {
			t.Errorf("GET %s = %d %q, want %d %q", tc.path, w.Code, w.Body, tc.status, tc.body)
		}
	}
}

// TestHealthzAndReadyzOpen checks that /healthz and /readyz answer
// without a credential, and that /readyz follows the readiness state.
func TestHealthzAndReadyzOpen(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodGet, PathHealthz, "")
	if w.Code != http.StatusOK || w.Body.String() != `{"status":"ok"}` {
		t.Fatalf("healthz = %d %s", w.Code, w.Body)
	}
	for name, want := range map[string]string{
		"Content-Type":   "application/json",
		"Cache-Control":  "no-store",
		"Content-Length": strconv.Itoa(len(`{"status":"ok"}`)),
	} {
		if got := w.Header().Get(name); got != want {
			t.Errorf("healthz %s %q, want %q", name, got, want)
		}
	}
	d, err := revision.Parse("sha256:162af81f5de482d540e09cf25205ffe39b705fd2dcf5eca88eb42e92b098a85e")
	if err != nil {
		t.Fatal(err)
	}
	f.ready.SetListeners()
	f.ready.SetRevision(d)
	w = f.do(t, http.MethodGet, PathReadyz, "")
	if want := `{"status":"ready","revision":"rev-162af81f5de4"}`; w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("readyz = %d %s, want 200 %s", w.Code, w.Body, want)
	}
}

// TestSnapshotsBody checks /debug/snapshots: the injected view as JSON,
// not cached.
func TestSnapshotsBody(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodGet, PathSnapshots, operatorToken)
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q", got)
	}
	var v struct {
		Snapshots     []map[string]any `json:"snapshots"`
		Pending       *string          `json:"pending"`
		LastKnownGood *string          `json:"lastKnownGood"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Snapshots) != 1 || v.Pending != nil || v.LastKnownGood == nil {
		t.Fatalf("body %s", w.Body)
	}
}

// TestUnknownPaths checks that a path with no endpoint is a 404 problem
// document with RZ-RT-020, compared exactly: no trailing-slash, case or
// prefix match.
func TestUnknownPaths(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{
		"/", "/nope", "/healthz/", "/HEALTHZ", "/readyz/x", "/metrics/", "/debug/", "/debug/pprof",
		"/debug/pprof/nope", "/debug/pprof/heap/x", "/debug/snapshots/", "/config", "/config/dump/x", "/tap/", "/tapx",
	} {
		t.Run(path, func(t *testing.T) {
			checkProblem(t, f.do(t, http.MethodGet, path, operatorToken), http.StatusNotFound, CodeNotFound)
		})
	}
}

// TestMethodNotAllowed checks that the endpoints of every Node answer GET
// only: any other method on a known path is a 405 problem document with
// RZ-RT-021 and Allow: GET, so no admin request can change anything; an
// unknown path stays 404 whatever the method.
func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, nil)
	for _, tc := range []struct {
		method, path, token string
	}{
		{http.MethodPost, PathHealthz, ""},
		{http.MethodHead, PathReadyz, ""},
		{http.MethodPut, PathMetrics, metricsToken},
		{http.MethodDelete, PathConfigDump, operatorToken},
		{http.MethodPost, PathSnapshots, operatorToken},
		{http.MethodPatch, PathUpstreams, operatorToken},
		{http.MethodPost, PathEventSources, operatorToken},
		{http.MethodPost, PathTap, operatorToken},
		{http.MethodPost, PathPprof + "symbol", operatorToken},
		{http.MethodOptions, PathPprof, operatorToken},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := f.do(t, tc.method, tc.path, tc.token)
			checkProblem(t, w, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
			if got := w.Header().Get("Allow"); got != http.MethodGet {
				t.Errorf("Allow %q, want GET", got)
			}
		})
	}
	checkProblem(t, f.do(t, http.MethodPost, "/nope", operatorToken), http.StatusNotFound, CodeNotFound)
}

// TestTestMessages checks /test/messages, which only a Node has that was given
// its handler: it answers POST alone, under the credential of /debug/*, and
// its handler gets the body, which that of no other endpoint does.
func TestTestMessages(t *testing.T) {
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	ask := func(f *fixture, method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("message"))
		r.RemoteAddr = loopbackPeer
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, r)
		return w
	}
	f := newFixture(t, func(c *Config) { c.TestMessages, c.Upstreams = echo, echo })
	if w := ask(f, http.MethodPost, PathTestMessages, operatorToken); w.Code != http.StatusOK || w.Body.String() != "message" {
		t.Errorf("POST %s = %d %q, want the body that it was sent", PathTestMessages, w.Code, w.Body)
	}
	if w := ask(f, http.MethodGet, PathUpstreams, operatorToken); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("GET %s = %d %q, want that it gets no body", PathUpstreams, w.Code, w.Body)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut} {
		w := ask(f, method, PathTestMessages, operatorToken)
		checkProblem(t, w, http.StatusMethodNotAllowed, CodeMethodNotAllowed)
		if got := w.Header().Get("Allow"); got != http.MethodPost {
			t.Errorf("%s %s: Allow %q, want POST", method, PathTestMessages, got)
		}
	}
	checkProblem(t, ask(f, http.MethodPost, PathTestMessages, ""), http.StatusUnauthorized, adminauth.CodeMissing)
	checkProblem(t, ask(f, http.MethodPost, PathTestMessages, metricsToken), http.StatusUnauthorized, adminauth.CodeInvalid)
	checkProblem(t, ask(f, http.MethodPost, PathTestMessages+"/", operatorToken), http.StatusNotFound, CodeNotFound)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		checkProblem(t, ask(newFixture(t, nil), method, PathTestMessages, operatorToken), http.StatusNotFound, CodeNotFound)
	}
}

// TestAuthenticationBeforeRouting checks the admin credential rule: every
// path but /healthz and /readyz needs a credential before it is routed,
// unknown paths included, so a 404 never answers an unauthenticated
// request; refusals are 401 problem documents with the Bearer challenge.
func TestAuthenticationBeforeRouting(t *testing.T) {
	f := newFixture(t, nil)
	for _, tc := range []struct {
		path, token, code string
	}{
		{"/nope", "", adminauth.CodeMissing},
		{PathMetrics, "", adminauth.CodeMissing},
		{PathTap, "", adminauth.CodeMissing},
		{PathConfigDump, metricsToken, adminauth.CodeInvalid},
		{PathPprof, metricsToken, adminauth.CodeInvalid},
		{"/nope", metricsToken, adminauth.CodeInvalid},
		{PathSnapshots, "wrong-token-000000000000000000000", adminauth.CodeInvalid},
	} {
		t.Run(tc.path+" "+tc.code, func(t *testing.T) {
			w := f.do(t, http.MethodGet, tc.path, tc.token)
			checkProblem(t, w, http.StatusUnauthorized, tc.code)
			if got := w.Header().Get("WWW-Authenticate"); got != adminauth.Challenge {
				t.Errorf("WWW-Authenticate %q", got)
			}
		})
	}
}

// TestOperatorPathsOffWithoutOperatorToken checks that without an
// operator token only /healthz, /readyz and /metrics answer.
func TestOperatorPathsOffWithoutOperatorToken(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		c.Auth = newAuth(t, adminauth.Settings{MetricsTokenFile: tokenFile(t, "metrics", metricsToken)}, &logBuffer{})
	})
	if w := f.do(t, http.MethodGet, PathMetrics, metricsToken); w.Code != http.StatusOK {
		t.Fatalf("metrics = %d", w.Code)
	}
	for _, path := range []string{PathSnapshots, PathUpstreams, PathEventSources, PathConfigDump, PathTap, PathPprof} {
		checkProblem(t, f.do(t, http.MethodGet, path, metricsToken), http.StatusUnauthorized, adminauth.CodeInvalid)
	}
}

// TestUninjectedEndpointsAre404 checks that an endpoint whose handler the
// wiring did not inject is not served.
func TestUninjectedEndpointsAre404(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		c.Tap, c.Metrics, c.ConfigDump, c.Upstreams, c.Snapshots, c.EventSources = nil, nil, nil, nil, nil, nil
	})
	for _, path := range []string{PathTap, PathMetrics, PathConfigDump, PathUpstreams, PathSnapshots, PathEventSources} {
		checkProblem(t, f.do(t, http.MethodGet, path, operatorToken), http.StatusNotFound, CodeNotFound)
	}
	if w := f.do(t, http.MethodGet, PathHealthz, ""); w.Code != http.StatusOK {
		t.Fatalf("healthz = %d", w.Code)
	}
}

// TestAuditedPaths checks that /tap and /config/dump uses reach the
// audit log with path, peer and credential kind, never the token.
func TestAuditedPaths(t *testing.T) {
	f := newFixture(t, nil)
	f.do(t, http.MethodGet, PathConfigDump, operatorToken)
	logs := f.logs.String()
	if !strings.Contains(logs, `"path":"/config/dump"`) || !strings.Contains(logs, `"credential":"operator"`) ||
		!strings.Contains(logs, loopbackPeer) {
		t.Fatalf("no audit record for /config/dump: %s", logs)
	}
	if strings.Contains(logs, operatorToken) {
		t.Fatal("the audit log carries the token")
	}
}

// TestProblemDocumentFormat checks that router errors are RFC 9457
// documents with code and requestId and nothing from the request.
func TestProblemDocumentFormat(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodGet, "/nope?echo=<script>", operatorToken)
	want := string(problem.Append(nil, problem.New(CodeNotFound, testRequestID)))
	if got := w.Body.String(); got != want {
		t.Fatalf("body %s, want %s", got, want)
	}
}

// TestVersionOnAuthenticatedResponses checks ruralz-version of
// docs/architecture/03-data-plane.md "Admin endpoints": every response to
// an authenticated request carries the Node's build version, the router's
// 404 and 405 problem documents and the /tap stream included, under every
// admitted credential; the open paths and refused requests carry none.
func TestVersionOnAuthenticatedResponses(t *testing.T) {
	const version = "1.4.2-test"
	f := newFixture(t, func(c *Config) { c.Version = version })
	for _, tc := range []struct {
		name, method, path, token string
		want                      string
	}{
		{name: "metrics with the metrics token", method: http.MethodGet, path: PathMetrics, token: metricsToken, want: version},
		{name: "metrics with the operator token", method: http.MethodGet, path: PathMetrics, token: operatorToken, want: version},
		{name: "config dump", method: http.MethodGet, path: PathConfigDump, token: operatorToken, want: version},
		{name: "snapshots", method: http.MethodGet, path: PathSnapshots, token: operatorToken, want: version},
		{name: "upstreams", method: http.MethodGet, path: PathUpstreams, token: operatorToken, want: version},
		{name: "event sources", method: http.MethodGet, path: PathEventSources, token: operatorToken, want: version},
		{name: "profile index", method: http.MethodGet, path: PathPprof, token: operatorToken, want: version},
		{name: "unknown path 404", method: http.MethodGet, path: "/nope", token: operatorToken, want: version},
		{name: "method 405", method: http.MethodPost, path: PathConfigDump, token: operatorToken, want: version},
		{name: "healthz open", method: http.MethodGet, path: PathHealthz},
		{name: "healthz with a token", method: http.MethodGet, path: PathHealthz, token: operatorToken},
		{name: "readyz open", method: http.MethodGet, path: PathReadyz},
		{name: "no credential 401", method: http.MethodGet, path: PathConfigDump},
		{name: "invalid token 401", method: http.MethodGet, path: PathConfigDump, token: "wrong-canary-0123456789abcdef"},
		{name: "metrics token off its path 401", method: http.MethodGet, path: PathConfigDump, token: metricsToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := f.do(t, tc.method, tc.path, tc.token)
			got := w.Header().Values(HeaderVersion)
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || got[0] != tc.want) {
				t.Errorf("%s %s: ruralz-version %q (status %d), want %q", tc.method, tc.path, got, w.Code, tc.want)
			}
		})
	}

	// The default is the binary's build version.
	def := newFixture(t, nil)
	if got := def.do(t, http.MethodGet, PathConfigDump, operatorToken).Header().Get("ruralz-version"); got != buildinfo.Get().Version {
		t.Errorf("default ruralz-version %q, want the build version %q", got, buildinfo.Get().Version)
	}

	// A stream carries it in its header section.
	base := serve(t, f.srv, "http")
	resp := clientGet(t, http.DefaultClient, base+PathTap, operatorToken)
	defer func() { _ = resp.Body.Close() }()
	if got := resp.Header.Get("Ruralz-Version"); resp.StatusCode != http.StatusOK || got != version {
		t.Errorf("/tap = %d with ruralz-version %q, want 200 with %q", resp.StatusCode, got, version)
	}
}
