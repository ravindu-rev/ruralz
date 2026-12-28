// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// autobahnImage is the published image of the Autobahn test suite
// (docs/engineering/01-tech-stack-and-libraries.md "CI tooling"), release
// 25.10.1, pinned by the digest of its manifest, its version tag kept beside it.
const autobahnImage = "crossbario/autobahn-testsuite:25.10.1@sha256:519915fb568b04c9383f70a1c405ae3ff44ab9e35835b085239c258b6fac3074"

const (
	// autobahnTimeout bounds all runs together, the image pull included; it only
	// ends a broken test.
	autobahnTimeout = 25 * time.Minute
	// autobahnSpec and autobahnReports are where a container has the
	// specification of its run and leaves its reports.
	autobahnSpec, autobahnReports = "/spec.json", "/reports"
	// autobahnAgent is the Node's name in the reports.
	autobahnAgent = "ruralzd"
	// fuzzerPort is the port of the fuzzing server, which the Host of a handshake
	// has to name.
	fuzzerPort = "9001"
	// autobahnMain is what a container runs in the place of wstest, the command of
	// the suite, with the same arguments: wstest, whose interpreter also collects
	// garbage once a second. The interpreter does not count the memory of a
	// compressor, of which each message without context takeover has one, and
	// left to itself collects none before a run holds gigabytes.
	autobahnMain = `import gc
from autobahntestsuite.wstest import run
from twisted.internet.task import LoopingCall
LoopingCall(gc.collect).start(1)
run()`
)

// autobahnRun is one run of the suite against a hop: some of its cases, for an
// Upstream with compression or one without.
type autobahnRun struct {
	name       string
	compressed bool
	// cases and without are the groups of cases it plays and leaves out, in the
	// terms of the suite, and count is how many cases that makes.
	cases, without []string
	count          int
}

// quickRuns returns the runs of the cases that take no time to speak of: all 517
// of the suite without compression, and those that are not about compression with
// it.
func quickRuns() []autobahnRun {
	return []autobahnRun{
		{name: "plain", cases: []string{"*"}, count: 517},
		{name: "compressed", compressed: true, cases: []string{"*"}, without: []string{"12.*", "13.*"}, count: 301},
	}
}

// longRuns returns the runs of the 216 cases about compression, each of which
// echoes a thousand messages one after the other. They are of one size, and go
// side by side.
func longRuns() []autobahnRun {
	// Each of these groups has 18 cases.
	groups := []string{
		"12.1.*", "12.2.*", "12.3.*", "12.4.*", "12.5.*",
		"13.1.*", "13.2.*", "13.3.*", "13.4.*", "13.5.*", "13.6.*", "13.7.*",
	}
	var runs []autobahnRun
	for cases := range slices.Chunk(groups, 3) {
		runs = append(runs, autobahnRun{name: "deflate-" + strconv.Itoa(len(runs)+1), compressed: true, cases: cases, count: 18 * len(cases)})
	}
	return runs
}

// host is the host of the Route to the fuzzing server of the run.
func (r autobahnRun) host() string { return r.name + ".autobahn.test" }

// echoPath is the path of the Route to the Upstream that echoes, with the run's
// compression.
func echoPath(compressed bool) string { return "/echo/" + strconv.FormatBool(compressed) }

// TestAutobahn runs every case of the Autobahn test suite against each hop of a
// session, without and with compression
// (docs/engineering/03-testing-and-quality-strategy.md "Autobahn cases"). The
// suite's fuzzing client opens sessions on the listener of a Node in front of an
// Upstream that echoes: the hop of the client is under test. Its fuzzing server
// is the Upstream of the Node, whose client echoes: the hop of the Upstream is.
// The peer that echoes speaks no compression, so the extension is under test on
// that hop alone.
//
// Some of the quick cases give an echo a second. The long ones, which have a
// minute or more, wait until those are over and then take every processor.
func TestAutobahn(t *testing.T) {
	needsAutobahn(t)
	node.NeedServed(t, webSockets())
	ctx := guard(t, autobahnTimeout)
	servers := map[string]*fuzzingServer{}
	for _, r := range slices.Concat(quickRuns(), longRuns()) {
		servers[r.name] = startFuzzingServer(ctx, t, r)
	}
	top := newTopology(t)
	nodes, err := top.AddNodes(ctx, 1, topology.NodeOptions{Bundle: autobahnBundle(startEcho(t), servers)})
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{top: top, node: nodes[0]}
	_ = advancing(ctx, top, func() error {
		for _, runs := range []struct {
			name string
			of   []autobahnRun
		}{{"quick", quickRuns()}, {"long", longRuns()}} {
			t.Run(runs.name, func(t *testing.T) {
				for _, r := range runs.of {
					t.Run("the client, "+r.name, func(t *testing.T) {
						t.Parallel()
						judge(t, r, fuzz(ctx, t, r, "ws://"+g.addr(h1)+echoPath(r.compressed))) //nolint:contextcheck // the reports are read on the test's context.
					})
					t.Run("the Upstream, "+r.name, func(t *testing.T) {
						t.Parallel()
						judge(t, r, servers[r.name].run(ctx, t, g.addr(h1), r.host())) //nolint:contextcheck // the reports are read on the test's context.
					})
				}
			})
		}
		return nil
	})
}

// needsAutobahn skips t unless redisserver.EnvStateStore selects the container
// flavor of the integration tests, one of whose kinds the suite's image is
// (docs/engineering/03-testing-and-quality-strategy.md "Integration tests").
func needsAutobahn(t *testing.T) {
	t.Helper()
	f, err := redisserver.ParseFlavor(os.Getenv(redisserver.EnvStateStore))
	if err != nil {
		t.Fatal(err)
	}
	if f&redisserver.FlavorContainer == 0 {
		t.Skipf("%s does not select the container flavor; set it to container (Docker) to run the Autobahn cases", redisserver.EnvStateStore)
	}
}

// autobahnBundle renders the Bundle of the runs: a Route by path to the Upstream
// at echo without compression and one with it, and for each of servers one by
// host, since it takes what it is asked for from the path.
func autobahnBundle(echo string, servers map[string]*fuzzingServer) []byte {
	var b strings.Builder
	b.WriteString(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: autobahn}
spec:
  admin:
    port: 9901
  listeners:
    - {name: web, protocol: http, port: 8080}
`)
	route := func(name, match, address string, compressed bool) {
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: %[1]s}
spec:
  protocol: websocket
  connectTimeout: %[2]s
  endpoints: [{address: "%[3]s"}]
  websocket: {compression: %[4]t}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: %[1]s}
spec:
  match: %[5]s
  timeout: %[6]s
  upstreams: [{name: %[1]s}]
`, name, originConnectTimeout, address, compressed, match, liveTimeout)
	}
	for _, compressed := range []bool{false, true} {
		route("echo-"+strconv.FormatBool(compressed), "{path: {exact: "+echoPath(compressed)+"}}", echo, compressed)
	}
	for _, r := range slices.Concat(quickRuns(), longRuns()) {
		route("fuzzer-"+r.name, `{hosts: ["`+r.host()+`"]}`, servers[r.name].addr, r.compressed)
	}
	return []byte(b.String())
}

// startEcho starts an Upstream that echoes every session until t ends and returns
// its address.
func startEcho(t *testing.T) string {
	t.Helper()
	var sessions sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions.Add(1)
		defer sessions.Done()
		echo(wspeer.Upgrade(t, w, r, nil))
	}))
	t.Cleanup(func() {
		srv.Close()
		sessions.Wait()
	})
	return srv.Listener.Addr().String()
}

// echo sends back what p gets until the session is over, however it ends: what
// the suite makes of the other hop is what counts.
func echo(p *wspeer.Peer) {
	defer p.Leave()
	_ = p.Echo()
}

// start starts a container of the suite that plays the cases of r in mode with
// what spec says besides, which ends with t.
func (r autobahnRun) start(ctx context.Context, t *testing.T, mode string, spec map[string]any, opts ...testcontainers.ContainerCustomizer) *testcontainers.DockerContainer {
	t.Helper()
	spec["outdir"] = autobahnReports
	spec["cases"], spec["exclude-cases"], spec["exclude-agent-cases"] = r.cases, append([]string{}, r.without...), map[string]any{}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := testcontainers.Run(ctx, autobahnImage, append([]testcontainers.ContainerCustomizer{
		testcontainers.WithLogger(redisserver.NewTestLog(t)),
		testcontainers.WithCmd("pypy", "-c", autobahnMain, "--mode", mode, "--spec", autobahnSpec, "--webport", "0"),
		testcontainers.WithFiles(testcontainers.ContainerFile{Reader: bytes.NewReader(data), ContainerFilePath: autobahnSpec, FileMode: 0o644}),
	}, opts...)...)
	if ctr != nil {
		t.Cleanup(func() {
			if err := testcontainers.TerminateContainer(ctr); err != nil {
				t.Errorf("terminate the %s: %v", mode, err)
			}
		})
	}
	if err != nil {
		t.Fatalf("run the %s of %s: %v", mode, autobahnImage, err)
	}
	return ctr
}

// fuzz has the fuzzing client play the cases of r against target, one after the
// other, and returns the container with its reports.
func fuzz(ctx context.Context, t *testing.T, r autobahnRun, target string) *testcontainers.DockerContainer {
	t.Helper()
	return r.start(ctx, t, "fuzzingclient",
		map[string]any{"servers": []map[string]any{{"agent": autobahnAgent, "url": target}}},
		// The Node listens on the loopback addresses of the host. The option for the
		// host's configuration takes a type of a module this one does not import.
		testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
			req.NetworkMode = "host"
			return nil
		}),
		testcontainers.WithWaitStrategyAndDeadline(autobahnTimeout, wait.ForExit().WithPollInterval(time.Second)))
}

// fuzzingServer is a running fuzzing server.
type fuzzingServer struct {
	*testcontainers.DockerContainer
	// addr is its address: the IP of the container, which only a Linux host
	// reaches, since the Host that a Node sends is the address of the Endpoint and
	// has to name fuzzerPort.
	addr string
}

// startFuzzingServer starts the one that plays the cases of r, which ends with t.
func startFuzzingServer(ctx context.Context, t *testing.T, r autobahnRun) *fuzzingServer {
	t.Helper()
	const port = fuzzerPort + "/tcp"
	ctr := r.start(ctx, t, "fuzzingserver", map[string]any{"url": "ws://0.0.0.0:" + fuzzerPort},
		testcontainers.WithExposedPorts(port), testcontainers.WithWaitStrategy(wait.ForListeningPort(port)))
	ip, err := ctr.ContainerIP(ctx)
	if err != nil || ip == "" {
		t.Fatalf("the address of the fuzzing server: %q, %v", ip, err)
	}
	return &fuzzingServer{DockerContainer: ctr, addr: net.JoinHostPort(ip, fuzzerPort)}
}

// run plays every case of s, one after the other, through the Route for host of
// the Node at addr, whose client echoes, and returns the container with its
// reports.
func (s *fuzzingServer) run(ctx context.Context, t *testing.T, addr, host string) *testcontainers.DockerContainer {
	t.Helper()
	var n int
	s.ask(ctx, t, "/getCaseCount", nil, &n)
	for i := 1; i <= n; i++ {
		number := url.Values{"agent": {autobahnAgent}, "case": {strconv.Itoa(i)}}
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatalf("case %d of %d: %v", i, n, err)
		}
		p, res := wspeer.Open(t, conn, "/runCase?"+number.Encode(), http.Header{"Host": {host}})
		_ = res.Body.Close()
		if p == nil {
			t.Fatalf("case %d of %d: the handshake is answered with %d", i, n, res.StatusCode)
		}
		echo(p)
		// The answer waits until the case is over on the hop to the suite too.
		var status struct {
			Behavior string `json:"behavior"`
		}
		s.ask(ctx, t, "/getCaseStatus", number, &status)
	}
	s.ask(ctx, t, "/updateReports", url.Values{"agent": {autobahnAgent}}, nil)
	return s.DockerContainer
}

// ask opens path of s itself and reads the message it answers with into v, or
// none for nil.
func (s *fuzzingServer) ask(ctx context.Context, t *testing.T, path string, query url.Values, v any) {
	t.Helper()
	c, res, err := websocket.Dial(ctx, "ws://"+s.addr+path+"?"+query.Encode(), nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer func() { _ = c.CloseNow() }()
	if v != nil {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if err := json.Unmarshal(data, v); err != nil {
			t.Fatalf("%s answered %q: %v", path, data, err)
		}
	}
	if _, _, err := c.Read(ctx); websocket.CloseStatus(err) == -1 {
		t.Fatalf("%s: %v, want a close frame", path, err)
	}
}

// The outcomes of a case that the suite counts as passed.
const (
	// autobahnOK is what the case expects.
	autobahnOK = "OK"
	// autobahnNonStrict is within the protocol, but not what the suite would
	// rather see.
	autobahnNonStrict = "NON-STRICT"
	// autobahnInformational is noted and not judged.
	autobahnInformational = "INFORMATIONAL"
	// autobahnUnimplemented is a case of an extension the peers did not agree on.
	autobahnUnimplemented = "UNIMPLEMENTED"
)

// exception is what cases may come to that is not autobahnOK alone, and why.
type exception struct {
	// cases are IDs, or with a dot at the end groups of them.
	cases []string
	// behavior is what the peer may do in the case and end how it may close it.
	behavior, end []string
	reason        string
}

// exceptions returns those of the run.
func (r autobahnRun) exceptions() []exception {
	list := []exception{
		{
			cases:    []string{"3.2", "3.3", "3.4", "4.1.3", "4.1.4", "4.1.5", "4.2.3", "4.2.4", "4.2.5", "5.15"},
			behavior: []string{autobahnOK, autobahnNonStrict}, end: []string{autobahnOK},
			reason: "the peer breaks the protocol right behind a message: the Node fails the connection at once, while the echo may still be on its way over the other hop",
		},
		{
			cases:    []string{"7.1.6"},
			behavior: []string{autobahnInformational}, end: []string{autobahnInformational},
			reason: "the peer closes right behind a message, whose echo the protocol leaves open: the Node answers the close frame at once",
		},
		{
			cases:    []string{"7.13.1", "7.13.2"},
			behavior: []string{autobahnInformational}, end: []string{autobahnInformational},
			reason: "the peer closes with 5000 and 65535, codes the protocol does not define: the Node answers them as invalid ones",
		},
	}
	if !r.compressed {
		list = append(list, exception{
			cases:    []string{"12.", "13."},
			behavior: []string{autobahnUnimplemented}, end: []string{autobahnOK},
			reason: "the case is one of permessage-deflate, which the Node neither offers nor accepts for an Upstream without compression",
		})
	}
	return list
}

// covers reports whether the case id is one of e.
func (e exception) covers(id string) bool {
	return slices.ContainsFunc(e.cases, func(c string) bool { return c == id || strings.HasSuffix(c, ".") && strings.HasPrefix(id, c) })
}

// judge reads the reports that ctr left of the run r and fails t for every case
// that did not pass and is no exception.
func judge(t *testing.T, r autobahnRun, ctr *testcontainers.DockerContainer) {
	t.Helper()
	var index map[string]map[string]struct {
		Behavior      string `json:"behavior"`
		BehaviorClose string `json:"behaviorClose"`
		Reportfile    string `json:"reportfile"`
	}
	readReport(t, ctr, "index.json", &index)
	cases := index[autobahnAgent]
	if len(cases) != r.count {
		t.Errorf("the report has %d cases, want %d", len(cases), r.count)
	}
	exceptions := r.exceptions()
	noted := make([]map[string]int, len(exceptions))
	for id, got := range cases {
		behavior, end := []string{autobahnOK}, []string{autobahnOK}
		if i := slices.IndexFunc(exceptions, func(e exception) bool { return e.covers(id) }); i >= 0 {
			behavior, end = exceptions[i].behavior, exceptions[i].end
			if noted[i] == nil {
				noted[i] = map[string]int{}
			}
			noted[i][got.Behavior]++
		}
		if slices.Contains(behavior, got.Behavior) && slices.Contains(end, got.BehaviorClose) {
			continue
		}
		var detail map[string]any
		readReport(t, ctr, got.Reportfile, &detail)
		t.Errorf("case %s: %s, closed %s, want %v, closed %v", id, got.Behavior, got.BehaviorClose, behavior, end)
		for _, key := range []string{"description", "expectation", "expected", "received", "result", "resultClose", "localCloseCode", "remoteCloseCode", "remoteCloseReason", "wasNotCleanReason", "duration"} {
			t.Logf("case %s: %s: %.500v", id, key, detail[key])
		}
	}
	for i, e := range exceptions {
		if noted[i] != nil {
			t.Logf("cases %s: %v: %s", strings.Join(e.cases, ", "), noted[i], e.reason)
		}
	}
}

// readReport decodes the report name of ctr into v.
func readReport(t *testing.T, ctr *testcontainers.DockerContainer, name string, v any) {
	t.Helper()
	r, err := ctr.CopyFileFromContainer(t.Context(), autobahnReports+"/"+name)
	if err != nil {
		t.Fatalf("report %s: %v", name, err)
	}
	defer func() { _ = r.Close() }()
	if err := json.NewDecoder(r).Decode(v); err != nil {
		t.Fatalf("report %s: %v", name, err)
	}
}
