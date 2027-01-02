// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// streamClient returns an HTTP client of the replica's 8091 that verifies
// its server certificate and offers none.
func (h *harness) streamClient(t *testing.T, n *node) *http.Client {
	t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Time: h.clk.Now}, ForceAttemptHTTP2: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// metrics returns the replica's /metrics.
func (n *node) metrics(t *testing.T) promtext.Set {
	t.Helper()
	code, body := n.admin(t, "/metrics", true)
	if code != http.StatusOK {
		t.Fatalf("/metrics = %d %s", code, body)
	}
	set, err := promtext.ParseBytes([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// TestStartRemovesOTELEnvironment: a replica removes every OTEL_* variable
// before it builds an OpenTelemetry constructor, so no option of the SDK
// comes from the environment (ADR-0018 row Export).
func TestStartRemovesOTELEnvironment(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=from-the-environment")
	h := newHarness(t)
	h.firstServe("")
	if v, ok := os.LookupEnv("OTEL_RESOURCE_ATTRIBUTES"); ok {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q is still in the environment of a started replica", v)
	}
}

// TestOptionsStream: Options.Stream wraps everything 8091 serves, below
// TLS, so a test sees the calls of a Node and may answer in the replica's
// place.
func TestOptionsStream(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var seen []string
	h.tweak = func(o *Options) {
		o.Stream = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, r.URL.Path)
				mu.Unlock()
				if r.TLS == nil {
					t.Error("a request without its TLS state reached the wrapper")
				}
				if r.URL.Path == "/faulted" {
					w.WriteHeader(http.StatusTeapot)
					return
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	n := h.firstServe("")
	client := h.streamClient(t, n)
	for path, want := range map[string]int{"/faulted": http.StatusTeapot, "/v2/": http.StatusUnauthorized} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+n.r.lns[PortStream].Addr().String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if (resp.StatusCode == http.StatusTeapot) != (want == http.StatusTeapot) {
			t.Errorf("GET %s = %d; the wrapper answers /faulted alone, and the replica the rest", path, resp.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Errorf("the wrapper saw %q, want both requests", seen)
	}
}

// TestOptionsEmbedded: a replica that shares its process with others leaves
// raft's metric sink alone, a library global, so none records the commits
// of another; one that has the process to itself installs it.
func TestOptionsEmbedded(t *testing.T) {
	commits := func(t *testing.T, embedded bool) float64 {
		t.Helper()
		h := newHarness(t)
		h.tweak = func(o *Options) { o.Embedded = embedded }
		n := h.firstServe("")
		return n.metrics(t).Sum("ruralz_control_raft_commit_duration_seconds_count", nil)
	}
	if got := commits(t, false); got == 0 {
		t.Error("a replica with the process to itself counts none of its raft commits")
	}
	if got := commits(t, true); got != 0 {
		t.Errorf("an embedded replica counts %v raft commits, want none: it installed the process-wide sink", got)
	}
}

// TestOptionsPasswordIterations: Options.PasswordIterations sets the PBKDF2
// cost of the passwords a replica stores, which without it is the one that
// docs/architecture/08-security-and-identity.md asks of every password.
func TestOptionsPasswordIterations(t *testing.T) {
	for name, tc := range map[string]struct{ set, want int }{
		"replaced": {set: 1000, want: 1000},
		"unset":    {want: access.DefaultIterations},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.tweak = func(o *Options) { o.PasswordIterations = tc.set }
			n := h.firstServe("")
			h.bootstrap(t, n)
			for _, user := range []string{"root", "sec"} {
				var stored struct {
					Password struct {
						Iterations int `json:"iterations"`
					} `json:"password"`
				}
				var err error
				if viewErr := n.r.store.View(func(v controlstore.View) {
					r, _ := v.Record("access-users", user)
					err = json.Unmarshal(r.Value, &stored)
				}); viewErr != nil || err != nil {
					t.Fatalf("the account %s: %v, %v", user, viewErr, err)
				}
				if got := stored.Password.Iterations; got != tc.want {
					t.Errorf("the password of %s is hashed with %d iterations, want %d", user, got, tc.want)
				}
			}
		})
	}
}

// TestRunWith: RunWith serves with its own dependencies until a signal
// reaches the channel Options.Notify was given, which is how a process with
// several replicas stops one of them.
func TestRunWith(t *testing.T) {
	h := newHarness(t)
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	o := n.options()
	registered := make(chan chan<- os.Signal, 1)
	o.Notify = func(c chan<- os.Signal, _ ...os.Signal) { registered <- c }
	stopped := make(chan struct{})
	o.StopNotify = func(chan<- os.Signal) { close(stopped) }
	exit := make(chan int, 1)
	go func() { exit <- RunWith(context.Background(), nil, n.out, io.Discard, o) }()
	sigs := <-registered
	sigs <- syscall.SIGTERM
	select {
	case code := <-exit:
		if code != ExitOK {
			t.Errorf("RunWith = %d after SIGTERM, want %d:\n%s", code, ExitOK, n.out.String())
		}
	case <-time.After(waitBound):
		t.Fatalf("RunWith did not return after SIGTERM:\n%s", n.out.String())
	}
	<-stopped
}
