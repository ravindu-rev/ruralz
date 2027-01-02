// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// testStart is the store clock's start in these tests; certificates are
// issued and verified on it. Raft elects and replicates on the real
// clock, so the tests poll conditions under waitBound.
var testStart = time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)

// waitBound bounds every real-time wait.
const waitBound = 30 * time.Second

// syncBuffer is a concurrency-safe log buffer.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// harness is the shared key-encryption key, admin token and store clock
// of a test's replicas.
type harness struct {
	t     *testing.T
	clk   *replicaClock
	kek   string
	token string
	// binary is the product version of the replicas that start next, that
	// of the test's build when empty.
	binary string
	// registryCAs verify the certificates of registries[]; nil is the
	// system roots.
	registryCAs *x509.CertPool
	// pods is the Kubernetes cluster the replicas made next run in, nil for
	// none, and chart the deployment of the Helm chart there that they are of,
	// nil for none.
	pods  *kubernetes
	chart *release
	// tweak changes the options of the replicas that start next; nil
	// changes nothing.
	tweak func(*Options)
	// settings are lines of every replica's configuration file.
	settings string
	// patience is how long the replicas hear nothing of one another before
	// a follower starts an election and a leader steps down.
	patience time.Duration
	// database is the connection string of the database in which the replicas
	// made next keep their Control Store, "" for replicas that keep it over
	// Raft.
	database string
	// server is the server of that database, nil for a test that has none or
	// that ends it itself.
	server databaseServer
	// regional has the replicas that start next be of a build that serves regional
	// relays, as those under the postgres driver are.
	regional bool
	// nodes are the replicas made so far.
	nodes []*node
}

// The patience of a test's replicas. raft measures it on the real clock, so
// that of several replicas leaves a machine under load its time: a leader
// that steps down refuses what the test asks of it. A replica alone cannot
// lose its majority, and waits the patience out before it first leads.
const (
	alonePatience = 100 * time.Millisecond
	groupPatience = 500 * time.Millisecond
)

// databaseServer is a PostgreSQL server that a test ends and starts again.
type databaseServer interface {
	Stop()
	Restart()
}

// onDatabase returns the connection string of a database of its own for each
// harness, and the server. It is nil, and the replicas keep their Control Store
// over Raft, except while TestOnPostgres runs the tests of whole replicas again.
var onDatabase func(t *testing.T) (string, databaseServer)

// onStatus has the replicas that start next, under either driver, answer what
// the others ask of a leader by the handler that wrap makes of their own.
func (h *harness) onStatus(wrap func(answer controlstore.StatusHandler) controlstore.StatusHandler) {
	h.tweak = func(o *Options) {
		overRaft, onPostgres := o.Raft, o.Postgres
		o.Raft = func(c *raft.Config) {
			overRaft(c)
			c.StatusHandler = wrap(c.StatusHandler)
		}
		o.Postgres = func(c *postgres.Config) {
			onPostgres(c)
			c.StatusHandler = wrap(c.StatusHandler)
		}
	}
}

// newGroup returns the harness of a test that runs several replicas at a
// time.
func newGroup(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.patience = groupPatience
	return h
}

// newHarness returns the harness of a test that runs one replica at a time.
func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	k := make([]byte, keys.KEKSize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, clk: &replicaClock{Fake: clocktest.New(testStart)}, patience: alonePatience,
		kek: filepath.Join(dir, "kek"), token: filepath.Join(dir, "admin-token"),
	}
	if err := os.WriteFile(h.kek, k, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.token, []byte("operator-token-0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if onDatabase != nil {
		h.database, h.server = onDatabase(t)
	}
	return h
}

// node is one test replica, or a regional relay.
type node struct {
	h *harness
	// relay says that it is a relay.
	relay    bool
	dir      string
	cfgFile  string
	env      map[string]string
	peerPort string
	peerLn   net.Listener
	out      *syncBuffer
	sigs     chan os.Signal
	r        *replica
	exit     chan int
	// pod is the service account directory of the replica's Pod, "" outside
	// Kubernetes.
	pod string
	// address is the peer address of a replica of the Helm chart, "" of
	// another one, which advertises its loopback port.
	address string
	// urlFile holds the connection string of a replica under the postgres
	// driver, "" under the raft driver.
	urlFile string
	// extra are the lines that writeConfig last added to the harness's.
	extra string
}

// newNode prepares a replica with a fresh data directory, a configuration
// file of the harness's key plus extra, and a port for 8092 that no other
// socket takes while the replica is down.
func (h *harness) newNode(extra string) *node {
	h.t.Helper()
	n := &node{h: h, dir: filepath.Join(h.t.TempDir(), "data"), cfgFile: filepath.Join(h.t.TempDir(), "ruralz-control.yaml"), out: &syncBuffer{}}
	n.peerPort = strconv.Itoa(proc.FreePort(h.t))
	n.peerLn = listen(h.t.Context(), h.t, n.peerPort)
	if h.database != "" {
		n.onPostgres(h.database)
	}
	h.add(n, extra)
	if h.pods != nil {
		h.pods.host(n)
	}
	if h.chart != nil {
		h.chart.host(n)
	}
	return n
}

// add gives a prepared node its configuration file and its environment, and shows
// its log when the test fails.
func (h *harness) add(n *node, extra string) {
	h.t.Helper()
	n.writeConfig(extra)
	n.env = map[string]string{EnvConfig: n.cfgFile, EnvDataDir: n.dir, "RURALZ_ADMIN_TOKEN_FILE": h.token}
	h.nodes = append(h.nodes, n)
	h.t.Cleanup(func() {
		if out := n.out.String(); h.t.Failed() && out != "" {
			h.t.Logf("log of the node at %s:\n%s", n.advertise(), out)
		}
	})
}

// writeConfig writes the configuration file, with extra, whose controlStore
// names no driver. That of a relay holds nothing else.
func (n *node) writeConfig(extra string) {
	n.h.t.Helper()
	n.extra = extra
	body := ""
	if !n.relay {
		body = "keyEncryptionKeyFile: " + n.h.kek + "\n" + n.h.settings
	}
	if n.urlFile != "" {
		const store = "controlStore:\n"
		driver := store + "  driver: postgres\n  postgres:\n    urlFile: " + n.urlFile + "\n"
		if strings.Contains(extra, store) {
			extra = strings.Replace(extra, store, driver, 1)
		} else {
			body += driver
		}
	}
	body += extra
	if err := os.WriteFile(n.cfgFile, []byte(body), 0o600); err != nil {
		n.h.t.Fatal(err)
	}
}

// advertise is the replica's peer address.
func (n *node) advertise() string {
	if n.address != "" {
		return n.address
	}
	return "127.0.0.1:" + n.peerPort
}

// host is the name in the replica's certificates.
func (n *node) host() string {
	host, _, _ := net.SplitHostPort(n.advertise())
	return host
}

// joinClient returns the client by which another replica joins.
func (h *harness) joinClient() join.Client {
	c := join.Client{Clock: h.clk}
	if h.chart != nil {
		c.Dial = h.chart.dial
	}
	return c
}

// options are the replica's dependencies: its settings, the harness's
// clock, loopback ports with 8092 fixed, and the harness's raft timing.
func (n *node) options() Options {
	binary, patience := n.h.binary, n.h.patience
	o := Options{
		Getenv: func(k string) string { return n.env[k] },
		Clock:  n.h.clk,
		Listen: func(ctx context.Context, port int, _ bool) (net.Listener, error) {
			if port == PortPeer {
				if ln := n.peerLn; ln != nil {
					n.peerLn = nil
					return ln, nil
				}
				return listen(ctx, n.h.t, n.peerPort), nil
			}
			return (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		},
		Raft: func(c *raft.Config) {
			c.HeartbeatTimeout, c.ElectionTimeout, c.LeaderLeaseTimeout, c.CommitTimeout = patience, patience, patience, 5*time.Millisecond
			if binary != "" {
				c.BinaryVersion = binary
			}
		},
		ServiceAccountDir: n.pod, RegistryCAs: n.h.registryCAs,
		// The race detector makes the hashes of a real count take seconds.
		PasswordIterations: 1000,
		// Without cgroups a replica leaves the Go runtime of the tests alone.
		files: fstest.MapFS{},
	}
	if n.h.chart != nil {
		n.h.chart.options(n, &o)
	}
	if n.h.regional || n.relay {
		serving := milestone.Preview()
		o.Serving = &serving
	}
	if n.urlFile != "" {
		n.postgresOptions(&o)
	}
	if n.h.tweak != nil {
		n.h.tweak(&o)
	}
	return o
}

// start starts the replica, which serves until stopped, and returns once it
// serves from its Control Store.
func (n *node) start() {
	n.h.t.Helper()
	n.launch()
	waitFor(n.h.t, "the replica to serve from its Control Store", func() bool {
		if len(n.exit) > 0 {
			n.h.t.Fatal("the replica stopped")
		}
		return n.r.up.Load()
	})
}

// launch starts the replica, which serves until stopped. One whose Control
// Store is in a database serves from it only once that answered.
func (n *node) launch() {
	n.h.t.Helper()
	if err := n.run(); err != nil {
		n.h.t.Fatalf("start: %v\n%s", err, n.out.String())
	}
}

// run starts the replica, which serves until stopped, or returns why it does
// not start.
func (n *node) run() error {
	n.h.t.Helper()
	if n.h.patience < groupPatience && slices.ContainsFunc(n.h.nodes, func(o *node) bool { return o.r != nil }) {
		n.h.t.Fatal("a test that runs several replicas at a time takes the harness of newGroup")
	}
	r, err := start(context.Background(), n.options(), n.out)
	if err != nil {
		return err
	}
	n.r, n.sigs, n.exit = r, make(chan os.Signal, 4), make(chan int, 1)
	go func() { n.exit <- r.serve(context.Background(), n.sigs) }()
	n.h.t.Cleanup(n.stop)
	return nil
}

// stop sends SIGTERM and waits for the exit code.
func (n *node) stop() {
	if n.r == nil {
		return
	}
	n.sigs <- syscall.SIGTERM
	select {
	case <-n.exit:
	case <-time.After(waitBound):
		n.h.t.Error("the replica did not stop")
	}
	n.r = nil
}

// listen binds a loopback listener, on port when not empty, retrying
// while a closed listener's port frees.
func listen(ctx context.Context, t *testing.T, port string) net.Listener {
	t.Helper()
	if port == "" {
		port = "0"
	}
	deadline := time.Now().Add(waitBound)
	for {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
		if err == nil {
			return ln
		}
		if port == "0" || time.Now().After(deadline) {
			t.Fatal(err)
		}
		pause()
	}
}

// pause waits for the next look of a poll.
func pause() {
	t := time.NewTimer(pollPause)
	defer t.Stop()
	<-t.C
}

// waitFor polls cond until it holds or waitBound passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		pause()
	}
}

// issued reports whether the replica serves all its certificates.
func (n *node) issued() bool {
	return n.r.creds.peer.leaf() != nil && n.r.creds.server.leaf() != nil && n.r.creds.api.leaf() != nil
}

// leads reports whether the replica leads past its Barrier.
func (n *node) leads() bool { return n.r.store.LeaderInfo() == 1 }

// credentialed reports whether the first serve recorded the bootstrap
// credential, whose file it writes before.
func (n *node) credentialed() bool {
	has, err := n.r.access.HasBootstrap()
	return err == nil && has
}

// auditActions returns the committed audit entries' actions and digests.
func (n *node) audits() []audit.Entry {
	var out []audit.Entry
	_ = n.r.store.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if json.Unmarshal(e.Data, &a) == nil {
				out = append(out, a)
			}
		}
	})
	return out
}

// hasAudit reports whether an entry of action holds digest, or any entry
// of action when digest is empty.
func (n *node) hasAudit(action, digest string) bool {
	for _, e := range n.audits() {
		if e.Action == action && (digest == "" || (len(e.Digests) == 1 && e.Digests[0] == digest)) {
			return true
		}
	}
	return false
}

// admin requests a 9902 path, with the operator token when token is set.
func (n *node) admin(t *testing.T, path string, token bool) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+n.r.lns[PortAdmin].Addr().String()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token {
		req.Header.Set("Authorization", "Bearer operator-token-0123456789")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// firstServe starts a replica on an empty data directory and waits until
// it leads with its CAs and certificates.
func (h *harness) firstServe(extra string) *node {
	h.t.Helper()
	n := h.newNode(extra)
	n.env[EnvAdvertise] = n.advertise()
	n.start()
	waitFor(h.t, "the first replica to lead with its certificates and its bootstrap credential", func() bool {
		return n.leads() && n.issued() && n.credentialed()
	})
	return n
}

// TestFirstServe: the first serve of an empty data directory records its
// identity, creates the three CAs, issues its own certificates, audits
// each, serves 9902, 8090 and 8091, and exports its configuration digest.
func TestFirstServe(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	d := replicadir.Dir{Root: n.dir}
	if id, ok, _ := d.ServerID(); !ok || id != n.r.id {
		t.Errorf("server-id = %q, %v; want %s", id, ok, n.r.id)
	}
	if adv, ok, _ := d.Advertise(); !ok || adv != n.advertise() {
		t.Errorf("advertise = %q, want %s", adv, n.advertise())
	}
	for _, kind := range pki.Kinds() {
		if _, err := n.r.ca.CA(kind); err != nil {
			t.Errorf("the %s CA: %v", kind, err)
		}
	}
	if err := checkPeerLeaf(n.r.creds.peer.leaf(), n.r.id, "127.0.0.1"); err != nil {
		t.Errorf("the peer certificate: %v", err)
	}
	waitFor(t, "the audit entries", func() bool {
		return n.hasAudit(audit.ActionCACreated, "") && n.hasAudit(audit.ActionTrustPolicyChanged, "") && n.hasAudit(audit.ActionConfigApplied, n.r.cfg.Load().Digest)
	})
	if code, body := n.admin(t, "/healthz", false); code != http.StatusOK {
		t.Errorf("/healthz = %d %s", code, body)
	}
	code, body := n.admin(t, "/readyz", false)
	var rz adminapi.Readyz
	if code != http.StatusOK || json.Unmarshal([]byte(body), &rz) != nil || rz.Status != "ready" {
		t.Errorf("/readyz = %d %s", code, body)
	}
	if code, _ := n.admin(t, "/metrics", false); code != http.StatusUnauthorized {
		t.Errorf("/metrics without a token = %d, want 401", code)
	}
	h.clk.Advance(time.Second)
	code, body = n.admin(t, "/metrics", true)
	for _, want := range []string{
		`ruralz_control_config_info{digest="` + n.r.cfg.Load().Digest + `"} 1`, "ruralz_control_leader_info 1",
		`ruralz_control_config_reloads_total{result="applied"} 0`, "ruralz_control_raft_commit_duration_seconds_count",
		`ruralz_control_crd_conversions_total{result="refused"} 0`, "ruralz_control_crd_conversion_duration_seconds_count 0",
	} {
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("/metrics = %d, lacks %q", code, want)
		}
	}
	if strings.Contains(body, "ruralz_http_") {
		t.Error("/metrics of Ruralz Control holds Gateway series")
	}
	if code, _ := n.admin(t, "/debug/pprof/goroutine", true); code != http.StatusOK {
		t.Errorf("/debug/pprof/goroutine = %d", code)
	}
	serverCA, _ := n.r.ca.CA(pki.KindServer)
	roots := x509.NewCertPool()
	roots.AddCert(serverCA)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Time: h.clk.Now}, ForceAttemptHTTP2: true,
	}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+n.r.lns[PortStream].Addr().String()+"/ruralz.control.v1.Unknown/Call", nil)
	req.Header.Set("Content-Type", "application/grpc")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("8091: %v", err)
	}
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.Header.Get("Grpc-Status") != grpcUnimplemented {
		t.Errorf("8091 answered %s with grpc-status %q", resp.Proto, resp.Header.Get("Grpc-Status"))
	}
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+n.r.lns[PortAPI].Addr().String()+"/api/v1/nothing", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("8090: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("8090 = %d, want 404", resp.StatusCode)
	}
}

// TestRestart: a later serve reads its identity from the data directory
// without RURALZ_ADVERTISE, keeps its CAs and certificates, and refuses a
// RURALZ_ADVERTISE naming another address.
func TestRestart(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	id := n.r.id
	ca, _ := n.r.ca.CA(pki.KindPeer)
	serial := n.r.creds.server.leaf().SerialNumber
	n.stop()
	delete(n.env, EnvAdvertise)
	n.start()
	waitFor(t, "the restarted replica to lead", n.leads)
	again, _ := n.r.ca.CA(pki.KindPeer)
	if n.r.id != id || !again.Equal(ca) || n.r.creds.server.leaf().SerialNumber.Cmp(serial) != 0 {
		t.Errorf("the restart changed the server ID, peer CA or server certificate")
	}
	n.stop()
	n.env[EnvAdvertise] = "127.0.0.1:1"
	if _, err := start(context.Background(), n.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "not "+n.advertise()) {
		t.Errorf("start with another RURALZ_ADVERTISE = %v", err)
	}
}

// TestStartRefuses every invalid start with exit 2.
func TestStartRefuses(t *testing.T) {
	h := newHarness(t)
	for name, tc := range map[string]struct {
		mod  func(n *node)
		want string
	}{
		"no RURALZ_CONFIG":    {mod: func(n *node) { delete(n.env, EnvConfig) }, want: EnvConfig},
		"no RURALZ_ADVERTISE": {mod: func(*node) {}, want: EnvAdvertise + " is required"},
		"a bad advertise":     {mod: func(n *node) { n.env[EnvAdvertise] = "nohost" }, want: EnvAdvertise},
		"an invalid file":     {mod: func(n *node) { n.writeConfig("unknownSetting: 1\n") }, want: `unknown field "unknownSetting"`},
		"a missing KEK file": {
			mod: func(n *node) {
				n.env[EnvAdvertise] = n.advertise()
				n.h.kek = filepath.Join(n.h.t.TempDir(), "absent")
				n.writeConfig("")
			}, want: "keyEncryptionKeyFile",
		},
		"a bad loopback setting": {mod: func(n *node) { n.env[EnvBindLoopback] = "yes" }, want: EnvBindLoopback},
		"a cleartext OTLP endpoint": {
			mod: func(n *node) {
				n.env[EnvAdvertise] = n.advertise()
				n.writeConfig("telemetry:\n  otlp:\n    endpoint: http://otel:4317\n")
			}, want: "not an https endpoint",
		},
	} {
		hh := *h
		n := hh.newNode("")
		tc.mod(n)
		_, err := start(context.Background(), n.options(), io.Discard)
		if exitOf(err) != ExitRefused || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: start = %v, want a refusal naming %q", name, err, tc.want)
		}
		if n.peerLn != nil {
			_ = n.peerLn.Close()
		}
	}
	var stderr bytes.Buffer
	if code := RunWith(context.Background(), []string{"--flag"}, io.Discard, &stderr, Options{}); code != ExitRefused || !strings.Contains(stderr.String(), "no flags or arguments") {
		t.Errorf("RunWith with an argument = %d, %s", code, stderr.String())
	}
}

// TestRunTakesTheProcessClock: ruralz-control takes its process clock
// before it reads a setting, ends with the documented exit code when there
// is none, and runs on the one it gets: the server ID a first serve
// generates carries that clock's time.
func TestRunTakesTheProcessClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"test build without clock commands", clock.ErrNoCommandDescriptor, ExitRefused, "runs only under the test harness"},
		{"wrapped missing descriptor", fmt.Errorf("start: %w", clock.ErrNoCommandDescriptor), ExitRefused, "runs only under the test harness"},
		{"stream without start", clock.ErrNoStart, ExitFailure, "process clock: " + clock.ErrNoStart.Error()},
		{"other clock failure", errors.New("clock socket closed"), ExitFailure, "process clock: clock socket closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			t.Setenv(EnvDataDir, dir)
			var stdout, stderr bytes.Buffer
			code := runOnClock(t.Context(), nil, &stdout, &stderr, func() (clock.Clock, error) { return nil, tc.err })
			if code != tc.code || !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("runOnClock = %d, %q; want %d naming %q", code, stderr.String(), tc.code, tc.want)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the replica touched its data directory without a clock: %v", err)
			}
		})
	}
	t.Run("the clock it gets", func(t *testing.T) {
		h := newHarness(t)
		h.kek = filepath.Join(t.TempDir(), "absent") // the start is refused after the server ID is written
		n := h.newNode("")
		_ = n.peerLn.Close()
		n.env[EnvAdvertise] = n.advertise()
		for k, v := range n.env {
			t.Setenv(k, v)
		}
		var stderr bytes.Buffer
		if code := runOnClock(t.Context(), nil, io.Discard, &stderr, func() (clock.Clock, error) { return h.clk, nil }); code != ExitRefused || !strings.Contains(stderr.String(), "keyEncryptionKeyFile") {
			t.Fatalf("runOnClock without a key-encryption key = %d, %q", code, stderr.String())
		}
		id, ok, err := replicadir.Dir{Root: n.dir}.ServerID()
		if err != nil || !ok {
			t.Fatalf("server ID: %v, %v", ok, err)
		}
		u, err := ulid.Parse(id)
		if err != nil {
			t.Fatal(err)
		}
		if !u.Time().Equal(testStart) {
			t.Errorf("the server ID was generated at %v, want the process clock's %v", u.Time(), testStart)
		}
	})
}

// TestServeRefusesAnUnfinishedRestore: a directory that holds the online
// key ruralz control restore --prepare generated neither bootstraps a new
// deployment nor serves what a killed restore left beside the key, and
// the refused start changes nothing there, so the restore can complete.
func TestServeRefusesAnUnfinishedRestore(t *testing.T) {
	h := newHarness(t)
	for name, files := range map[string][]string{
		"prepared": {"restore-online-key"},
		"killed before the Control Store is written": {"content/objects/one", "raft/stable", "restore-online-key"},
		"killed before the key is removed":           {"advertise", "peer/key.pem", "restore-online-key", "server-id", "snapshots/1-1-1/state.bin"},
	} {
		t.Run(name, func(t *testing.T) {
			n := h.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			for _, f := range files {
				path := filepath.Join(n.dir, filepath.FromSlash(f))
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("kept"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := start(t.Context(), n.options(), io.Discard)
			if exitOf(err) != ExitRefused || !strings.Contains(err.Error(), n.dir+" holds restore-online-key, the online key of an unfinished restore") {
				t.Errorf("start = %v, want a refusal naming the unfinished restore", err)
			}
			var got []string
			err = filepath.WalkDir(n.dir, func(path string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() {
					return err
				}
				rel, err := filepath.Rel(n.dir, path)
				got = append(got, filepath.ToSlash(rel))
				return err
			})
			if err != nil || !slices.Equal(got, files) {
				t.Errorf("the refused start left %v, %v, want %v", got, err, files)
			}
			if n.peerLn != nil {
				_ = n.peerLn.Close()
			}
		})
	}
}

// TestJoinAndRenewal: a joined replica starts from the directory join
// wrote, becomes a voter, gets its 8091 and 8090 certificates from the
// leader over the status class, and both replicas renew every
// certificate at two thirds of its validity.
func TestJoinAndRenewal(t *testing.T) {
	h := newGroup(t)
	n1 := h.firstServe("")
	tok, err := n1.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n1.advertise()})
	if err != nil {
		t.Fatal(err)
	}
	n2 := h.newNode("")
	res, err := join.Client{Clock: h.clk}.JoinDir(t.Context(), replicadir.Dir{Root: n2.dir}, tok.String(), "", n2.advertise())
	if err != nil {
		t.Fatal(err)
	}
	n2.start()
	if n2.r.id != res.ServerID {
		t.Errorf("the joined replica runs as %s, want %s", n2.r.id, res.ServerID)
	}
	waitFor(t, "the joined replica to vote and hold its certificates", func() bool {
		h.walk(controlstore.ReportInterval)
		voter := false
		_ = n1.r.store.View(func(v controlstore.View) {
			for _, m := range v.Members() {
				voter = voter || (string(m.ServerID) == res.ServerID && m.Voter)
			}
		})
		return voter && n2.issued()
	})
	if !n2.hasAudit(audit.ActionReplicaJoined, "") {
		t.Error("the join was not audited")
	}
	waitFor(t, "the joined replica's configuration audit entry", func() bool {
		h.walk(controlstore.ReportInterval)
		return n1.hasAudit(audit.ActionConfigApplied, n2.r.cfg.Load().Digest) && countAudit(n1, audit.ActionConfigApplied) >= 2
	})
	before := map[*node]time.Time{n1: n1.r.creds.server.leaf().NotBefore, n2: n2.r.creds.server.leaf().NotBefore}
	peerBefore := n2.r.creds.peer.leaf().NotBefore
	h.clk.Advance(pki.LeafLifetime * 2 / 3)
	waitFor(t, "every certificate renewed", func() bool {
		h.walk(controlstore.ReportInterval)
		for n, nb := range before {
			if !n.r.creds.server.leaf().NotBefore.After(nb) || !n.r.creds.api.leaf().NotBefore.After(nb) {
				return false
			}
		}
		return n2.r.creds.peer.leaf().NotBefore.After(peerBefore)
	})
	n1.r.creds.refreshPools(n1.r.ca)
	if err := checkPeerLeaf(n2.r.creds.peer.leaf(), res.ServerID, "127.0.0.1"); err != nil {
		t.Errorf("the renewed peer certificate: %v", err)
	}
	put := controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "t", Key: "after-renewal", Value: []byte("1")}}}
	waitFor(t, "a write after renewal to reach the joined replica", func() bool {
		if _, err := n1.r.store.Propose(t.Context(), put); err != nil && !errors.Is(err, controlstore.ErrRejected) {
			return false
		}
		found := false
		_ = n2.r.store.View(func(v controlstore.View) { _, found = v.Record("t", "after-renewal") })
		return found
	})
}

// countAudit counts the committed entries of action.
func countAudit(n *node, action string) int {
	c := 0
	for _, e := range n.audits() {
		if e.Action == action {
			c++
		}
	}
	return c
}

// TestReload: SIGHUP applies a changed file and audits its digest; an
// invalid file is refused once and keeps the previous settings; a change
// to a setting that applies at restart is logged.
func TestReload(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("audit:\n  retentionDays: 30\n")
	first := n.r.cfg.Load().Digest
	waitFor(t, "the start's audit entry", func() bool { return n.hasAudit(audit.ActionConfigApplied, first) })
	n.writeConfig("audit:\n  retentionDays: 60\ncontrolStore:\n  finalizeAfter: 1h\n")
	n.sigs <- syscall.SIGHUP
	waitFor(t, "the reload", func() bool { return n.r.cfg.Load().Digest != first })
	second := n.r.cfg.Load().Digest
	if n.r.cfg.Load().AuditRetentionDays() != 60 {
		t.Error("the reload did not apply audit.retentionDays")
	}
	waitFor(t, "the reload's audit entry", func() bool { return n.hasAudit(audit.ActionConfigApplied, second) })
	n.writeConfig("unknownSetting: 1\n")
	n.sigs <- syscall.SIGHUP
	waitFor(t, "the refusal", func() bool { return strings.Contains(n.out.String(), "process configuration refused") })
	n.sigs <- syscall.SIGHUP
	h.clk.Advance(DefaultReloadInterval)
	h.clk.Advance(time.Second)
	_, body := n.admin(t, "/metrics", true)
	for _, want := range []string{`ruralz_control_config_reloads_total{result="applied"} 1`, `ruralz_control_config_reloads_total{result="refused"} 1`, second} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	if n.r.cfg.Load().Digest != second {
		t.Error("an invalid file replaced the settings")
	}
	n.writeConfig("audit:\n  retentionDays: 60\nsigner:\n  driver: local\n")
	h.clk.Advance(DefaultReloadInterval)
	waitFor(t, "the restart-only change to be logged", func() bool {
		return strings.Contains(n.out.String(), "settings that apply at restart changed") && strings.Contains(n.out.String(), `"signer"`)
	})
}

// TestAbortOfALeader: what a start began ends although the replica leads by
// then, as when its last step fails, which no transfer of the leadership comes
// before.
func TestAbortOfALeader(t *testing.T) {
	n := newHarness(t).newNode("")
	n.env[EnvAdvertise] = n.advertise()
	r, err := start(t.Context(), n.options(), n.out)
	if err != nil {
		t.Fatal(err)
	}
	n.r = r
	if !r.up.Load() {
		// The Control Store is in a database, and serve has the replica begin.
		select {
		case <-r.store.Ready():
		case <-time.After(waitBound):
			t.Fatal("the Control Store does not load")
		}
		if err := r.begin(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the certificates, which a leader issues", n.issued)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.abort(t.Context())
	}()
	select {
	case <-ended:
	case <-time.After(waitBound):
		t.Fatal("a replica that leads does not end")
	}
}

// TestStopTransfersLeadership: SIGTERM to the leader of three voters
// fails its /readyz, hands leadership to another voter and exits 0.
func TestStopTransfersLeadership(t *testing.T) {
	h := newGroup(t)
	n1 := h.firstServe("")
	nodes := []*node{n1, h.another(t, n1, ""), h.another(t, n1, "")}
	waitFor(t, "three voters", func() bool {
		h.walk(controlstore.ReportInterval)
		return n1.votes(nodes[1]) && n1.votes(nodes[2])
	})
	r := n1.r
	n1.sigs <- syscall.SIGTERM
	select {
	case code := <-n1.exit:
		if code != ExitOK {
			t.Errorf("exit = %d, want 0", code)
		}
	case <-time.After(waitBound):
		t.Fatal("the leader did not stop")
	}
	n1.r = nil
	if !r.draining.Load() {
		t.Error("the stopping replica was not draining")
	}
	waitFor(t, "another leader", func() bool { return nodes[1].leads() || nodes[2].leads() })
}

// TestStopEndsForwardedRequests: a follower that stops takes no request any
// more, and a request in flight that it forwards to the leader still goes
// through.
func TestStopEndsForwardedRequests(t *testing.T) {
	h := newGroup(t)
	leader := h.firstServe("")
	b := h.bootstrap(t, leader)
	follower := h.joined(t, leader, "")
	if follower.leads() {
		t.Fatal("the replica that joined leads")
	}
	c := follower.client(t)
	c.http.Transport.(*http.Transport).ExpectContinueTimeout = waitBound
	const body = `{"name": "late", "grants": [{"role": "viewer", "scope": {"kind": "global"}}]}`
	rd, wr := io.Pipe()
	// The follower asks for the body once it forwards the request.
	forwarded := make(chan struct{})
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got100Continue: sync.OnceFunc(func() { close(forwarded) })})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+follower.r.lns[PortAPI].Addr().String()+"/api/v1/access/users", rd)
	if err != nil {
		t.Fatal(err)
	}
	h.nextStep()
	req.ContentLength = int64(len(body))
	for k, v := range with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI), "Expect", "100-continue") {
		req.Header.Set(k, v)
	}
	closing := make(chan struct{})
	follower.r.api.RegisterOnShutdown(sync.OnceFunc(func() { close(closing) }))
	type answer struct {
		status int
		body   string
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := c.http.Do(req)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		answered <- answer{status: resp.StatusCode, body: string(raw), err: err}
	}()
	bounded := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case a := <-answered:
			t.Fatalf("the request ended before %s: %+v", what, a)
		case <-time.After(waitBound):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	bounded("the follower forwarded it", forwarded)
	if _, err := io.WriteString(wr, body[:10]); err != nil {
		t.Fatal(err)
	}
	follower.sigs <- syscall.SIGTERM
	bounded("the follower closed 8090", closing)
	if _, err := io.WriteString(wr, body[10:]); err != nil {
		t.Fatal(err)
	}
	_ = wr.Close()
	if a := <-answered; a.err != nil || a.status != http.StatusCreated {
		t.Errorf("the request in flight = %d %s, %v, want 201", a.status, a.body, a.err)
	}
	select {
	case code := <-follower.exit:
		if code != ExitOK {
			t.Errorf("exit = %d, want 0", code)
		}
	case <-time.After(waitBound):
		t.Fatal("the follower did not stop")
	}
	follower.r = nil
}

// TestStopContext: a second stop signal cancels the leadership transfer
// wait; SIGHUP does not.
func TestStopContext(t *testing.T) {
	r := &replica{log: slog.New(slog.DiscardHandler)}
	sigs := make(chan os.Signal, 2)
	ctx, release := r.stopContext(t.Context(), sigs)
	defer release()
	sigs <- syscall.SIGHUP
	select {
	case <-ctx.Done():
		t.Fatal("SIGHUP canceled the stop")
	case <-time.After(20 * time.Millisecond):
	}
	sigs <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(waitBound):
		t.Fatal("a second SIGTERM did not cancel the wait")
	}
}

// TestConfigAuditFromAReplicaIsRebuilt: the leader takes only a
// well-formed digest from a replica's configuration application and
// builds the audit entry itself, so a replica cannot choose its time,
// target, source or result.
func TestConfigAuditFromAReplicaIsRebuilt(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	from := controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "01JRBPNC0000000000000000AA"}
	digest := "sha256:" + strings.Repeat("ab", 32)
	forged := `{"time":"2001-01-01T00:00:00Z","actor":{"kind":"replica","name":"01JRBPNC0000000000000000AA"},"action":"control.config.applied","target":"replica other","digests":["` + digest + `"],"source":"forged","result":"failure"}`
	for name, payload := range map[string]string{
		"a whole entry": forged,
		"a bad digest":  `{"digest":"sha256:XYZ"}`,
		"no digest":     `{}`,
	} {
		if _, err := n.r.handleStatus(t.Context(), from, statusConfigApplied, json.RawMessage(payload)); err == nil {
			t.Errorf("%s: handleStatus accepted it", name)
		}
	}
	if _, err := n.r.handleStatus(t.Context(), from, statusConfigApplied, json.RawMessage(`{"digest":"`+digest+`"}`)); err != nil {
		t.Fatal(err)
	}
	var got audit.Entry
	for _, e := range n.audits() {
		if e.Action == audit.ActionConfigApplied && e.Actor.Name == string(from.ServerID) {
			got = e
		}
	}
	if got.Target != "replica "+string(from.ServerID) || got.Result != audit.ResultSuccess || !got.Time.Equal(h.clk.Now()) ||
		len(got.Digests) != 1 || got.Digests[0] != digest || got.Source == "forged" {
		t.Errorf("the committed entry = %+v", got)
	}
}
