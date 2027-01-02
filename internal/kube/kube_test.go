// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/secret"
)

// waitLimit bounds every wait for an event a test caused.
const waitLimit = 10 * time.Second

// apiRequest is one request the fake API server received.
type apiRequest struct {
	method, path string
	query        url.Values
	auth         string
	accept       string
	agent        string
	// contentType and body are a status write's.
	contentType, body string
}

// apiServer is a fake Kubernetes API server for the Secrets of namespace
// edge: GET of one Secret answers get, and a watch serves the event lists
// a test queues, one list per watch request, holding the stream open
// until the request ends or the list says to end it. The collections of a
// test are served the same way, their lists from the answers it queues, as
// are the writes to the status of their objects.
type apiServer struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// secrets are the Secrets get returns, by name; status, when not 0,
	// answers get with that status instead.
	secrets map[string]map[string]string
	rv      map[string]string
	status  int
	big     bool
	reqs    []apiRequest
	watches chan watchScript
	// collections are the paths whose lists and watches lists and watches
	// answer.
	collections map[string]bool
	lists       chan listScript
	writes      chan listScript
}

// listScript answers one list or write request: status with body, or with its
// Status body without one, a redirect when it names a location, or body; none
// leaves the request without an answer until it ends.
type listScript struct {
	status   int
	location string
	body     string
}

// watchScript is what one watch request streams: events, then what a test
// sends on more until it closes it, then whether to end the stream (else
// it stays open until the client ends it). hang never answers the request.
type watchScript struct {
	events []string
	more   chan string
	end    bool
	status int
	hang   bool
}

func newAPIServer(t *testing.T) *apiServer {
	t.Helper()
	a := &apiServer{
		t: t, secrets: map[string]map[string]string{}, rv: map[string]string{},
		watches:     make(chan watchScript, 16),
		collections: map[string]bool{}, lists: make(chan listScript, 16), writes: make(chan listScript, 16),
	}
	a.srv = httptest.NewTLSServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *apiServer) serve(w http.ResponseWriter, r *http.Request) {
	req := apiRequest{
		method: r.Method, path: r.URL.Path, query: r.URL.Query(), auth: r.Header.Get("Authorization"),
		accept: r.Header.Get("Accept"), agent: r.Header.Get("User-Agent"),
	}
	if r.Method == http.MethodPatch {
		b, _ := io.ReadAll(r.Body)
		req.contentType, req.body = r.Header.Get("Content-Type"), string(b)
	}
	object, status := strings.CutSuffix(r.URL.Path, "/status")
	a.mu.Lock()
	a.reqs = append(a.reqs, req)
	collection := a.collections[r.URL.Path] && r.Method == http.MethodGet
	write := status && r.Method == http.MethodPatch && a.collections[path.Dir(object)]
	a.mu.Unlock()
	const prefix = "/api/v1/namespaces/edge/secrets"
	switch {
	case collection && r.URL.Query().Get("watch") == "true":
		a.watch(w, r)
	case collection:
		a.answer(w, r, a.lists)
	case write:
		a.answer(w, r, a.writes)
	case r.URL.Path == prefix && r.URL.Query().Get("watch") == "true":
		a.watch(w, r)
	case strings.HasPrefix(r.URL.Path, prefix+"/"):
		a.get(w, strings.TrimPrefix(r.URL.Path, prefix+"/"))
	default:
		a.t.Errorf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *apiServer) get(w http.ResponseWriter, name string) {
	a.mu.Lock()
	status, data, ok, rv, big := a.status, a.secrets[name], false, a.rv[name], a.big
	if data != nil {
		ok = true
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case status != 0:
		w.WriteHeader(status)
		_, _ = io.WriteString(w, statusBody(status))
	case !ok:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, statusBody(http.StatusNotFound))
	case big:
		_, _ = io.WriteString(w, `{"kind":"Secret","apiVersion":"v1","metadata":{"name":"`+name+`"},"data":{"k":"`+strings.Repeat("A", MaxBodyBytes)+`"}}`) //nolint:gosec // G705: a test server answering its own client
	default:
		_, _ = io.WriteString(w, secretJSON(name, rv, data))
	}
}

// answer serves the next answer of queue.
func (a *apiServer) answer(w http.ResponseWriter, r *http.Request, queue <-chan listScript) {
	var s listScript
	select {
	case s = <-queue:
	case <-r.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.location != "" {
		w.Header().Set("Location", s.location)
	}
	switch {
	case s.status != 0 && s.body != "":
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, s.body)
	case s.status != 0:
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, statusBody(s.status))
	case s.body != "":
		_, _ = io.WriteString(w, s.body)
	default:
		<-r.Context().Done()
	}
}

func (a *apiServer) watch(w http.ResponseWriter, r *http.Request) {
	var s watchScript
	select {
	case s = <-a.watches:
	case <-r.Context().Done():
		return
	}
	if s.hang {
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.status != 0 {
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, statusBody(s.status))
		return
	}
	w.WriteHeader(http.StatusOK)
	send := func(ev string) {
		_, _ = io.WriteString(w, ev)
		_ = http.NewResponseController(w).Flush()
	}
	send("")
	for _, ev := range s.events {
		send(ev + "\n")
	}
	for s.more != nil {
		select {
		case ev, ok := <-s.more:
			if !ok {
				s.more = nil
				continue
			}
			send(ev + "\n")
		case <-r.Context().Done():
			return
		}
	}
	if !s.end {
		<-r.Context().Done()
	}
}

// requests returns the requests received.
func (a *apiServer) requests() []apiRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]apiRequest(nil), a.reqs...)
}

// secretJSON returns a Secret object.
func secretJSON(name, rv string, data map[string]string) string {
	enc := map[string]string{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	b, _ := json.Marshal(map[string]any{
		"kind": "Secret", "apiVersion": "v1",
		"metadata": map[string]any{"name": name, "namespace": "edge", "resourceVersion": rv},
		"data":     enc,
	})
	return string(b)
}

// event returns a watch event of typ carrying obj.
func event(typ, obj string) string { return `{"type":"` + typ + `","object":` + obj + `}` }

// statusBody returns a metav1.Status of code.
func statusBody(code int) string {
	reason := map[int]string{404: "NotFound", 403: "Forbidden", 401: "Unauthorized", 409: "Conflict", 410: "Expired", 422: "Invalid", 500: "InternalError"}[code]
	b, _ := json.Marshal(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": code, "reason": reason, "message": "test status"})
	return string(b)
}

// cluster is a service account directory and environment pointing a
// client at the fake API server.
type cluster struct {
	api *apiServer
	dir string
	env map[string]string
	clk *clocktest.Fake
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	api := newAPIServer(t)
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.srv.Certificate().Raw})
	for name, body := range map[string][]byte{"ca.crt": ca, "token": []byte("sa-token\n"), "namespace": []byte("edge\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	u, _ := url.Parse(api.srv.URL)
	host, port, _ := net.SplitHostPort(u.Host)
	return &cluster{api: api, dir: dir, env: map[string]string{envServiceHost: host, envServicePort: port}, clk: clocktest.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))}
}

func (c *cluster) options() Options {
	return Options{
		LookupEnv:         func(n string) (string, bool) { v, ok := c.env[n]; return v, ok },
		ServiceAccountDir: c.dir,
		Clock:             c.clk,
		QPS:               -1,
	}
}

func (c *cluster) secrets(t *testing.T) *Secrets {
	t.Helper()
	client, err := NewInCluster(c.options())
	if err != nil {
		t.Fatal(err)
	}
	s, err := client.Secrets()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewInCluster(t *testing.T) {
	c := newCluster(t)
	client, err := NewInCluster(c.options())
	if err != nil || client.Namespace() != "edge" {
		t.Fatalf("NewInCluster = %v, %v; want namespace edge", client, err)
	}
	out := c.options()
	out.LookupEnv = func(string) (string, bool) { return "", false }
	if _, err := NewInCluster(out); !errors.Is(err, ErrNotInCluster) {
		t.Errorf("outside a Pod: %v, want ErrNotInCluster", err)
	}
	for _, file := range []string{"ca.crt", "namespace"} {
		broken := newCluster(t)
		if file == "namespace" {
			if err := os.WriteFile(filepath.Join(broken.dir, file), []byte(" \n"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(filepath.Join(broken.dir, file)); err != nil {
			t.Fatal(err)
		}
		if _, err := NewInCluster(broken.options()); err == nil {
			t.Errorf("a broken %s was accepted", file)
		}
	}
}

// TestClientLogs has client-go write its own logs to the Logger of the
// client, and nowhere without one.
func TestClientLogs(t *testing.T) {
	c := newCluster(t)
	var out bytes.Buffer
	o := c.options()
	o.Logger = slog.New(slog.NewTextHandler(&out, nil))
	if _, err := NewInCluster(o); err != nil {
		t.Fatal(err)
	}
	if klog.Error("a watch broke"); !strings.Contains(out.String(), "a watch broke") {
		t.Errorf("the Logger has %q, want client-go's line", out.String())
	}
	out.Reset()
	o.Logger = nil
	if _, err := NewInCluster(o); err != nil {
		t.Fatal(err)
	}
	if klog.Error("a watch broke"); out.Len() != 0 {
		t.Errorf("without a Logger, the one before has %q", out.String())
	}
	if klog.Background().Enabled() {
		t.Error("without a Logger, client-go's lines go somewhere")
	}
}

func TestSecretsRead(t *testing.T) {
	// A read gets the one Secret with the service account's token; its
	// State is the resourceVersion.
	c := newCluster(t)
	c.api.secrets["llm-keys"] = map[string]string{"anthropic": "a-key"}
	c.api.rv["llm-keys"] = "41"
	s := c.secrets(t)
	e, err := s.Read(t.Context(), "llm-keys")
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Values["anthropic"]) != "a-key" || e.State != "41" {
		t.Errorf("entries = %q at %v, want a-key at 41", e.Values["anthropic"], e.State)
	}
	reqs := c.api.requests()
	if len(reqs) != 1 || reqs[0].method != http.MethodGet || reqs[0].path != "/api/v1/namespaces/edge/secrets/llm-keys" || reqs[0].auth != "Bearer sa-token" {
		t.Errorf("requests = %+v", reqs)
	}
}

func TestSecretsReadFailures(t *testing.T) {
	// Failures name the Secret and a fixed reason; a body over
	// MaxBodyBytes fails.
	for _, tc := range []struct {
		name   string
		status int
		big    bool
		want   string
	}{
		{"missing", 0, false, "Secret edge/absent not found"},
		{"forbidden", http.StatusForbidden, false, "may not read kubernetes Secret edge/absent"},
		{"unauthorized", http.StatusUnauthorized, false, "refused the Node's service account token"},
		{"server error", http.StatusInternalServerError, false, "answered 500"},
		{"too large", 0, true, "exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			c.api.status, c.api.big = tc.status, tc.big
			if tc.big {
				c.api.secrets["absent"] = map[string]string{"k": "v"}
			}
			_, err := c.secrets(t).Read(t.Context(), "absent")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Read = %v, want %q", err, tc.want)
			}
		})
	}
}

// observations collects what Follow observes.
type observations struct {
	ch chan observed
}

type observed struct {
	values map[string]string
	err    error
}

func newObservations() *observations { return &observations{ch: make(chan observed, 64)} }

func (o *observations) observe(e secret.Entries, err error) {
	v := map[string]string{}
	for k, b := range e.Values {
		v[k] = string(b)
	}
	o.ch <- observed{values: v, err: err}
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

// follow runs Follow on a goroutine; the returned stop ends it and waits.
func follow(t *testing.T, s *Secrets, name string, from secret.Entries, o *observations) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Follow(ctx, name, from, o.observe)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func TestSecretsFollowWatchesOneName(t *testing.T) {
	// Follow watches the one name from the read's resourceVersion and
	// observes each change; a deletion is a failure. It never lists.
	c := newCluster(t)
	s := c.secrets(t)
	o := newObservations()
	c.api.watches <- watchScript{events: []string{
		event("MODIFIED", secretJSON("tls", "12", map[string]string{"crt": "v2"})),
		event("BOOKMARK", `{"kind":"Secret","apiVersion":"v1","metadata":{"resourceVersion":"13"}}`),
		event("DELETED", secretJSON("tls", "14", nil)),
	}}
	stop := follow(t, s, "tls", secret.Entries{State: "11"}, o)
	if ob := o.next(t, "modified"); ob.err != nil || ob.values["crt"] != "v2" {
		t.Fatalf("observed %+v, want crt v2", ob)
	}
	if ob := o.next(t, "deleted"); !errors.Is(ob.err, ErrSecretDeleted) {
		t.Fatalf("observed %+v, want a deletion", ob)
	}
	stop()
	reqs := c.api.requests()
	if len(reqs) == 0 {
		t.Fatal("no watch request")
	}
	q := reqs[0].query
	if q.Get("fieldSelector") != "metadata.name=tls" || q.Get("resourceVersion") != "11" || q.Get("watch") != "true" || q.Get("allowWatchBookmarks") != "true" {
		t.Errorf("watch query = %v", q)
	}
	for _, r := range reqs {
		if r.path == "/api/v1/namespaces/edge/secrets" && r.query.Get("watch") != "true" {
			t.Errorf("Follow listed the Secrets: %+v", r)
		}
	}
}

func TestSecretsFollowReadsAgainWhenExpired(t *testing.T) {
	// An expired resourceVersion reads the Secret again, observes it and
	// watches from its resourceVersion; a watch the server ends is opened
	// again from the last resourceVersion seen.
	c := newCluster(t)
	c.api.secrets["tls"] = map[string]string{"crt": "v3"}
	c.api.rv["tls"] = "30"
	s := c.secrets(t)
	o := newObservations()
	c.api.watches <- watchScript{events: []string{event("ERROR", statusBody(http.StatusGone))}, end: true}
	c.api.watches <- watchScript{events: []string{event("MODIFIED", secretJSON("tls", "31", map[string]string{"crt": "v4"}))}, end: true}
	c.api.watches <- watchScript{}
	follow(t, s, "tls", secret.Entries{State: "5"}, o)
	if ob := o.next(t, "read after expiry"); ob.err != nil || ob.values["crt"] != "v3" {
		t.Fatalf("observed %+v, want the read's v3", ob)
	}
	if ob := o.next(t, "watch after the read"); ob.values["crt"] != "v4" {
		t.Fatalf("observed %+v, want v4", ob)
	}
	deadline := time.Now().Add(waitLimit)
	for {
		var rvs []string
		for _, r := range c.api.requests() {
			if r.query.Get("watch") == "true" {
				rvs = append(rvs, r.query.Get("resourceVersion"))
			}
		}
		if len(rvs) >= 3 {
			if strings.Join(rvs[:3], ",") != "5,30,31" {
				t.Errorf("watched from %v, want 5, then the read's 30, then the event's 31", rvs)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watches from %v", rvs)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSecretsFollowRetriesFailures(t *testing.T) {
	// A failed read is observed and retried after the backoff delay.
	c := newCluster(t)
	c.api.status = http.StatusInternalServerError
	c.api.secrets["tls"] = map[string]string{"crt": "v1"}
	c.api.rv["tls"] = "7"
	c.api.watches <- watchScript{}
	s := c.secrets(t)
	o := newObservations()
	follow(t, s, "tls", secret.Entries{}, o)
	if ob := o.next(t, "failed read"); ob.err == nil || !strings.Contains(ob.err.Error(), "answered 500") {
		t.Fatalf("observed %+v, want the 500", ob)
	}
	c.api.mu.Lock()
	c.api.status = 0
	c.api.mu.Unlock()
	deadline := time.Now().Add(waitLimit)
	for c.clk.Pending() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no retry was scheduled")
		}
		time.Sleep(time.Millisecond)
	}
	c.clk.Advance(RetryInitial)
	if ob := o.next(t, "retried read"); ob.err != nil || ob.values["crt"] != "v1" {
		t.Fatalf("observed %+v, want v1", ob)
	}
}

func TestLimitedBody(t *testing.T) {
	b := &limitedBody{rc: io.NopCloser(bytes.NewReader([]byte("abcdef"))), left: 4}
	got, err := io.ReadAll(b)
	if !errors.Is(err, errBodyTooLarge) || string(got) != "abcd" {
		t.Errorf("ReadAll = %q, %v; want abcd and the cap", got, err)
	}
	b = &limitedBody{rc: io.NopCloser(bytes.NewReader([]byte("abcd"))), left: 4}
	if got, err := io.ReadAll(b); err != nil || string(got) != "abcd" {
		t.Errorf("ReadAll at the cap = %q, %v", got, err)
	}
}
