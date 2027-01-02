// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/gateway"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// operatorToken is the admin token of every instance.
const operatorToken = "operator-token-0123456789"

// logTail is how many lines of an instance's log a failed test prints.
const logTail = 60

// TestMain makes one Plugin engine before the instances of the tests, which share this
// process. wazero sets its own version on first use, in a variable without a lock, so
// the engines of two Nodes that start first would race. A ruralzd has one engine.
func TestMain(m *testing.M) {
	pluginhost.NewEngine(pluginhost.Options{})
	os.Exit(m.Run())
}

// logBuffer is the standard output of an instance: its JSON log.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write appends to the log.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// String returns the log.
func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// replica is one Ruralz Control replica, or one regional relay: what
// internal/control runs for ruralz-control, with its own data directory,
// configuration file, ports and network.
type replica struct {
	d    *deployment
	name string
	dir  string
	// config is the configuration file, and env the RURALZ_* variables.
	config string
	env    map[string]string
	// urlFile holds the connection string of the deployment's database, ""
	// over Raft.
	urlFile string
	// ports are the ports on 127.0.0.1 that stand for the replica's own. A relay
	// has PortStream and PortAdmin alone.
	ports map[int]int
	log   *logBuffer
	link  *link

	// sigs takes the signals of the process, and exit its exit code; exit is
	// nil without a process.
	sigs chan<- os.Signal
	exit chan int
	// member is whether the replica was ever started, which it only is with a
	// place in the membership, and running whether it serves: it was started,
	// and neither stopped nor killed since. elected is whether its Control
	// Store made it the leader.
	member           bool
	running, elected atomic.Bool
}

// address is the replica's address in place of the one with its own port.
func (r *replica) address(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(r.ports[port]))
}

// advertise is the address by which the other replicas know this one: that of
// its Pod in a Kubernetes cluster.
func (r *replica) advertise() string {
	if k := r.d.kubernetes; k != nil {
		return k.pod(r)
	}
	return r.address(control.PortPeer)
}

// dial opens a connection of the replica.
func (r *replica) dial(ctx context.Context, network, address string) (net.Conn, error) {
	address, err := r.d.resolve(address) //nolint:contextcheck // the harness asks the pods on the test's context.
	if err != nil {
		return nil, err
	}
	return r.link.dial(ctx, network, address)
}

// start starts the replica's process, or starts it again.
func (r *replica) start(t *testing.T) {
	t.Helper()
	if r.running.Load() {
		t.Fatalf("replica %s runs already", r.name)
	}
	r.ended(t)
	r.link.mend()
	r.elected.Store(false)
	registered := make(chan chan<- os.Signal, 1)
	exit := make(chan int, 1)
	runs := r.d.runs
	o := control.Options{
		Getenv: func(k string) string { return r.env[k] },
		Clock:  r.d.clk,
		Listen: func(ctx context.Context, port int, _ bool) (net.Listener, error) {
			var lc net.ListenConfig
			ln, err := lc.Listen(ctx, "tcp", r.address(port))
			if err != nil {
				return nil, err
			}
			return r.link.listen(ln), nil
		},
		Notify:     func(c chan<- os.Signal, _ ...os.Signal) { registered <- c },
		StopNotify: func(chan<- os.Signal) {},
		Raft: func(c *raft.Config) {
			c.HeartbeatTimeout, c.ElectionTimeout, c.LeaderLeaseTimeout = electionTimeout, electionTimeout, electionTimeout
			c.CommitTimeout = 5 * time.Millisecond
			c.Dial = r.dial
			c.Logger = slog.New(elections{Handler: c.Logger.Handler(), elected: &r.elected})
			if runs.version != "" {
				c.BinaryVersion = runs.version
			}
		},
		Postgres: func(c *postgres.Config) {
			c.Lease = leaseTime
			c.Logger = slog.New(elections{Handler: c.Logger.Handler(), elected: &r.elected})
		},
		Relay: func(c *regional.StoreConfig) {
			c.Dial = r.dial
			if runs.version != "" {
				c.BinaryVersion = runs.version
			}
		},
		Stream:             r.d.tap.wrap(r),
		Embedded:           true,
		PasswordIterations: passwordIterations,
		RegistryCAs:        r.d.registryCAs,
		Dial:               r.dial,
		Serving:            runs.serving,
		Releases:           runs.releases,
		ObjectVersions:     runs.objects,
	}
	if r.d.kubernetes != nil {
		o.ServiceAccountDir = r.d.kubernetes.account
	}
	go func() { exit <- control.RunWith(context.Background(), nil, r.log, r.log, o) }()
	r.sigs, r.exit, r.member = <-registered, exit, true
	r.running.Store(true)
}

// electionTimeout is hashicorp/raft's heartbeat, election and lease timeout:
// a lost leader is replaced within a second or two, and one that a busy
// machine holds up for less stays.
const electionTimeout = time.Second

// leaseTime is how long the lease of a leader in a database lasts without a
// renewal: a lost leader is replaced within it, and one that a busy machine
// holds up for half of it stays.
const leaseTime = 3 * time.Second

// passwordIterations is the PBKDF2 cost of the suite's passwords. Every
// deployment signs its people in, and under the race detector one hash of
// the cost Ruralz Control asks of a password takes seconds.
const passwordIterations = 1000

// elections is the slog.Handler of a replica's Control Store. It notes when
// the replica begins and ceases to lead as raft says so, or the postgres
// driver: ruralz_control_leader_info tells it with the next page of /metrics,
// and while the clock stands still there is none.
type elections struct {
	slog.Handler
	elected *atomic.Bool
}

// Handle passes a record on.
func (h elections) Handle(ctx context.Context, r slog.Record) error {
	switch r.Message {
	case "entering leader state", "leader services start":
		h.elected.Store(true)
	case "entering follower state", "entering candidate state", "leader services stop":
		h.elected.Store(false)
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs returns the handler with attributes.
func (h elections) WithAttrs(attrs []slog.Attr) slog.Handler {
	return elections{Handler: h.Handler.WithAttrs(attrs), elected: h.elected}
}

// WithGroup returns the handler with a group.
func (h elections) WithGroup(name string) slog.Handler {
	return elections{Handler: h.Handler.WithGroup(name), elected: h.elected}
}

// ended waits for the end of the process, moving the clock meanwhile.
func (r *replica) ended(t *testing.T) {
	t.Helper()
	r.endedWith(t, control.ExitOK)
}

// endedWith is ended for a process that ends with the exit code want.
func (r *replica) endedWith(t *testing.T, want int) {
	t.Helper()
	if r.exit == nil {
		return
	}
	code := waitExit(t, r.d.clk, "replica "+r.name, r.exit)
	r.exit = nil
	if code != want {
		t.Errorf("replica %s ended with exit code %d, want %d", r.name, code, want)
	}
}

// waitExit waits for the exit code of an instance, moving the clock.
func waitExit(t *testing.T, clk *driver, what string, exit <-chan int) int {
	t.Helper()
	code, ended := 0, false
	clk.until(t, what+" to end", 0, func() bool {
		select {
		case code = <-exit:
			ended = true
		default:
		}
		return ended
	})
	return code
}

// stop stops the replica as its service manager does, with SIGTERM: it
// sends its Nodes elsewhere and hands over its leadership first.
func (r *replica) stop(t *testing.T) {
	t.Helper()
	r.sigs <- syscall.SIGTERM
	r.ended(t)
	r.running.Store(false)
}

// kill ends the replica as the loss of its machine does: its connections
// end at once, and neither its Nodes nor the other replicas hear from it
// again. What is left of the process ends by itself, cut off: a second
// signal has it skip the transfer of its leadership.
func (r *replica) kill() {
	r.link.sever()
	r.running.Store(false)
	r.sigs <- syscall.SIGTERM
	r.sigs <- syscall.SIGTERM
}

// ready reports whether the replica's /readyz answers 200, which is what a
// load balancer goes by.
func (r *replica) ready() bool {
	code, _ := r.admin("/readyz")
	return code == http.StatusOK
}

// admin gets path of the replica's port 9902.
func (r *replica) admin(path string) (int, string) {
	return get("http://"+r.address(control.PortAdmin)+path, operatorToken)
}

// metrics returns the replica's /metrics, none when it does not answer. The
// page may be from before what a case just did (driver.fresh): that serves a
// condition that is looked at again, and counter collects a new one.
func (r *replica) metrics() promtext.Set {
	_, body := r.admin("/metrics")
	set, err := promtext.ParseBytes([]byte(body))
	if err != nil {
		return promtext.Set{}
	}
	return set
}

// leads reports whether the replica leads.
func (r *replica) leads() bool {
	v, err := r.metrics().Value(catalog.ControlLeaderInfo, nil)
	return err == nil && v == 1
}

// id returns the server ID in the data directory.
func (r *replica) id(t *testing.T) string {
	t.Helper()
	id, ok, err := replicadir.Dir{Root: r.dir}.ServerID()
	if err != nil || !ok {
		t.Fatalf("the data directory of %s names no server: %v", r.name, err)
	}
	return id
}

// node is one Node: what internal/gateway runs for ruralzd, with its own
// data directory, addresses and environment.
type node struct {
	s *site
	// name names the Node in messages, host is the address it serves on,
	// and dir its data directory.
	name, host, dir string
	cluster         string
	env             map[string]string
	front           *front
	log             *logBuffer
	// tokenFile is RURALZ_ENROLLMENT_TOKEN_FILE.
	tokenFile string

	// cancel ends the context of the process, and exit takes its exit code;
	// exit is nil without a process.
	cancel context.CancelFunc
	exit   chan int
}

// start starts the Node's process, or starts it again.
func (n *node) start(t *testing.T) {
	t.Helper()
	if n.exit != nil {
		t.Fatalf("Node %s runs already", n.name)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	exit := make(chan int, 1)
	o := gateway.Options{
		Clock:     n.s.clk,
		LookupEnv: func(k string) (string, bool) { v, ok := n.env[k]; return v, ok },
		Hosts:     []string{n.host},
		RootCAs:   n.s.nodeCAs,
		Embedded:  true,
		Serving:   n.s.serving,
	}
	go func() { exit <- gateway.RunWith(ctx, nil, n.log, n.log, o) }()
	n.cancel, n.exit = cancel, exit
}

// stop stops the Node with a Drain, as SIGTERM does.
func (n *node) stop(t *testing.T) {
	t.Helper()
	n.cancel()
	n.ended(t)
}

// ended waits for the end of the process, moving the clock meanwhile.
func (n *node) ended(t *testing.T) {
	t.Helper()
	if n.exit == nil {
		return
	}
	code := waitExit(t, n.s.clk, "Node "+n.name, n.exit)
	n.exit = nil
	if code != gateway.ExitOK {
		t.Errorf("Node %s ended with exit code %d, want %d", n.name, code, gateway.ExitOK)
	}
}

// id returns the node.id of the Node's identity, "" before it enrolled.
func (n *node) id() string {
	b, err := os.ReadFile(filepath.Join(n.dir, filepath.FromSlash(nodedir.IdentityFile)))
	if err != nil {
		return ""
	}
	var v struct {
		NodeID string `json:"nodeId"`
	}
	_ = json.Unmarshal(b, &v)
	return v.NodeID
}

// certificate returns the certificate of the Node's identity with its key,
// as the Node presents it.
func (n *node) certificate(t *testing.T) *tls.Certificate {
	t.Helper()
	var v struct {
		PrivateKey       []byte   `json:"privateKey"`
		CertificateChain [][]byte `json:"certificateChain"`
	}
	if err := json.Unmarshal(readFile(t, filepath.Join(n.dir, filepath.FromSlash(nodedir.IdentityFile))), &v); err != nil || len(v.CertificateChain) == 0 {
		t.Fatalf("the identity of Node %s holds no certificate: %v", n.name, err)
	}
	key, err := x509.ParsePKCS8PrivateKey(v.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(v.CertificateChain[0])
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: v.CertificateChain, PrivateKey: key, Leaf: leaf}
}

// serial returns the serial number of a certificate in hex.
func serial(c *tls.Certificate) string { return c.Leaf.SerialNumber.Text(16) }

// admin gets path of the Node's admin port.
func (n *node) admin(path string) (int, string) {
	return get("http://"+net.JoinHostPort(n.host, strconv.Itoa(n.s.adminPort))+path, operatorToken)
}

// ready reports whether the Node's /readyz answers 200.
func (n *node) ready() bool {
	code, _ := n.admin(admin.PathReadyz)
	return code == http.StatusOK
}

// metrics returns the Node's /metrics, none when it does not answer. The
// page may be from before what a case just did (driver.fresh): that serves a
// condition that is looked at again, and activations collects a new one.
func (n *node) metrics() promtext.Set {
	_, body := n.admin(admin.PathMetrics)
	set, err := promtext.ParseBytes([]byte(body))
	if err != nil {
		return promtext.Set{}
	}
	return set
}

// activations returns how many Revisions the Node activated so far, whatever
// became of them for "".
func (n *node) activations(result string) float64 {
	n.s.clk.fresh()
	var match promtext.Labels
	if result != "" {
		match = promtext.L("result", result)
	}
	return n.metrics().Sum(catalog.ConfigActivationsTotal, match)
}

// degraded reports whether the Node shows itself degraded for a reason.
func (n *node) degraded(reason string) bool {
	v, err := n.metrics().Value(catalog.NodeDegradedInfo, promtext.L("reason", reason))
	return err == nil && v == 1
}

// lastKnownGood returns the digest of the Node's Last-Known-Good, "" for
// none.
func (n *node) lastKnownGood() string {
	_, body := n.admin(admin.PathSnapshots)
	var v struct {
		LastKnownGood string `json:"lastKnownGood"`
	}
	_ = json.Unmarshal([]byte(body), &v)
	return v.LastKnownGood
}

// reply is a Node's answer to a request.
type reply struct {
	status int
	// release is the header by which a Revision of the suite's Bundle names
	// itself, and code the RZ code of an error.
	release, code string
	body          string
}

// request sends the Node a request with the headers of kv, in pairs.
func (n *node) request(path string, kv ...string) reply {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+net.JoinHostPort(n.host, strconv.Itoa(n.s.webPort))+path, nil)
	if err != nil {
		return reply{body: err.Error()}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		req.Header.Set(kv[i], kv[i+1])
	}
	return ask(req, nil)
}

// ask sends a request on a connection of its own.
func ask(req *http.Request, conf *tls.Config) reply {
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: conf}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: realBound}).Do(req)
	if err != nil {
		return reply{body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{body: err.Error()}
	}
	out := reply{status: resp.StatusCode, release: resp.Header.Get(releaseHeader), body: string(b)}
	var e struct {
		Code  string `json:"code"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil {
		out.code = e.Code + e.Error.Code
	}
	return out
}

// get gets a URL with a bearer token.
func get(url, token string) (int, string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	r := ask(req, nil)
	return r.status, r.body
}

// writeFile writes a file only its owner reads.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readFile reads a file of the test.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test.
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// exists reports whether a file is there.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// nodeEnv returns the variables of a Node that dials Ruralz Control at
// address.
func nodeEnv(dir, address, adminToken, enrollmentToken string) map[string]string {
	return map[string]string{
		setting.EnvConfig:              "ruralz-control://" + address,
		setting.EnvDataDir:             dir,
		setting.EnvAdminTokenFile:      adminToken,
		setting.EnvEnrollmentTokenFile: enrollmentToken,
		setting.EnvFetchAllow:          "127.0.0.0/8",
	}
}
