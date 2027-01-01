// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// buildTimeout bounds the build of ruralzd.
const buildTimeout = 10 * time.Minute

// step is how far runCases moves both clocks at a time, and the real time
// between two moves.
const step = 100 * time.Millisecond

// builtRuralzd holds the ruralzd TestMain built, or took from
// RURALZ_TEST_BIN_DIR.
var builtRuralzd binaries.Set

// TestMain builds ruralzd once per test binary as the controllable-clock
// build, and removes it when the tests end.
func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-test-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "testrun: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	root, err := binaries.RepoRoot(".")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "testrun: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	builtRuralzd, err = binaries.Build(ctx, root, dir, binaries.BuildOptions{TestClock: true, Commands: []string{binaries.Ruralzd}})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "testrun: %v\n", err)
		return 2
	}
	return m.Run()
}

// lockedBuffer is a buffer safe for concurrent use.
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

// bundleYAML is a Bundle whose one Route redirects /old to /new.
const bundleYAML = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: moved
spec:
  match:
    path: {prefix: /old}
  redirect: {status: 308, prefix: /new}
`

// bundleCases pass against bundleYAML but the last.
const bundleCases = `format: ruralz.test.v1
name: redirects
cases:
  - name: redirects old paths
    request:
      method: GET
      path: /old/orders
      headers: {host: api.shop.example}
    expect:
      status: 308
      headers: {location: http://api.shop.example/new/orders}
  - name: unknown paths are not found
    request: {method: GET, path: /elsewhere}
    expect: {status: 200}
`

// runBundle is runCases for a directory of bundleYAML and files, and for
// bundleCases behind the case files among args.
func runBundle(t *testing.T, files map[string]string, args ...string) (int, string, string) {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", bundleYAML)
	for name, content := range files {
		write(t, dir, "bundle/"+name, content)
	}
	cases := write(t, dir, "redirects.yaml", bundleCases)
	return runCases(t, nil, filepath.Join(dir, "bundle"), append(slices.Clone(args), cases)...)
}

// runCases runs ruralz test run --bundle on the Bundle at dir, with the
// environment environ and with args, the last of which are the case files, to
// its end, and returns its exit code and its output.
func runCases(t *testing.T, environ []string, dir string, args ...string) (int, string, string) {
	t.Helper()
	return startCases(t, nil, environ, dir, args...).end()
}

// caseRun is one ruralz test run --bundle with the built ruralzd.
type caseRun struct {
	t    *testing.T
	clk  *clocktest.Fake
	node *launchtest.NodeClock
	// stop ends the command's context, as a signal does.
	stop           context.CancelCauseFunc
	done           chan int
	stdout, stderr *lockedBuffer
}

// The records of ruralzd that say how far it has come.
const (
	activatedRecord = "revision activated"
	servingRecord   = "listener serving"
	drainRecord     = "drain started"
	jumpRecord      = "drain jumped to its deadline"
	deadlineRecord  = "drain deadline reached"
)

// startCases starts what runCases runs; mutate adjusts the options.
func startCases(t *testing.T, mutate func(*Options), environ []string, dir string, args ...string) *caseRun {
	t.Helper()
	if !builtRuralzd.TestClock {
		t.Skip("the ruralzd under test is not the controllable-clock build")
	}
	t.Setenv("TMPDIR", t.TempDir())
	node, child := launchtest.CommandSocket(t)
	ctx, stop := context.WithCancelCause(context.Background())
	r := &caseRun{t: t, clk: clocktest.New(epoch()), node: node, stop: stop, done: make(chan int, 1), stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	o := Options{Clock: r.clk, Version: launchtest.BinaryVersion(t, builtRuralzd.Ruralzd), Serves: servesRelease}
	o.Launch.ExtraFiles = []*os.File{child}
	o.Notify = func(chan<- os.Signal, ...os.Signal) {}
	o.StopNotify = func(chan<- os.Signal) {}
	if mutate != nil {
		mutate(&o)
	}
	sio := command.NewIO(r.stdout, r.stderr, environ, epoch, "linux")
	all := append([]string{"test", "run", "--bundle", dir, "--ruralzd", builtRuralzd.Ruralzd}, args...)
	go func() { r.done <- command.Execute(ctx, sio, "ruralz", Specs(o), all) }()
	return r
}

// logged reports whether ruralzd has logged record.
func (r *caseRun) logged(record string) bool { return strings.Contains(r.stderr.String(), record) }

// walk moves the clocks as far as the child has come. Both stand still until it
// serves, however long that takes, then go on with real time until its Drain
// starts, so what the command waits for has the time that it has in
// production. From there on the clock of the child stands still, so only a
// second SIGTERM takes the Drain to its deadline, and that of the command goes
// on each time that it waits for its next look at /readyz. Past the deadline
// the clock of the child alone runs, so the command's exit bound does not end a
// child still shutting down.
func (r *caseRun) walk() {
	pause := 10 * time.Millisecond
	switch {
	case r.logged(deadlineRecord):
		r.node.Advance(r.t, time.Second)
	case r.logged(drainRecord):
		now, cancel := context.WithCancel(context.Background())
		cancel()
		if r.clk.BlockUntilDue(now, r.clk.Now().Add(launch.DrainInterval)) == nil {
			r.clk.Advance(launch.DrainInterval)
		}
	case r.logged(activatedRecord) && r.logged(servingRecord):
		r.clk.Advance(step)
		r.node.Advance(r.t, step)
		pause = step
	}
	time.Sleep(pause)
}

// until moves the clocks by move until cond holds, under a real-time deadline.
func (r *caseRun) until(what string, move func(), cond func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(90 * time.Second); !cond(); move() {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s\n--- stdout ---\n%s\n--- stderr ---\n%s", what, r.stdout, r.stderr)
		}
	}
}

// ended reports whether the command has ended.
func (r *caseRun) ended() bool { return len(r.done) > 0 }

// end walks the clocks until the command has ended.
func (r *caseRun) end() (int, string, string) {
	r.t.Helper()
	r.until("the command to end", r.walk, r.ended)
	return <-r.done, r.stdout.String(), r.stderr.String()
}

// TestBundleRun launches ruralzd on the Bundle with every port rewritten,
// sends the cases to its http listener, prints the port mapping on
// standard error, reports each case and the summary, stops the child and
// exits 1 for the failing case.
func TestBundleRun(t *testing.T) {
	code, stdout, stderr := runBundle(t, nil)
	if code != command.ExitNegative {
		t.Fatalf("exit %d, want 1\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		": redirects old paths\n",
		"FAIL ", ": unknown paths are not found: status 404, want 200",
		"1/2 cases passed\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "http: 8080 -> ") || !strings.Contains(stderr, "admin: 9901 -> ") {
		t.Errorf("stderr lacks the port mapping:\n%s", stderr)
	}
}

// TestBundleRunStopsAtOnce: once the command is done with the ruralzd that it
// launched, after the last case, an exit 2 or a panic, the second SIGTERM takes the
// Drain to its deadline, though the clock of ruralzd stands still from its start on,
// and its private directory goes.
func TestBundleRunStopsAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Options)
		code   int
		stderr string
	}{
		"after the cases": {code: command.ExitNegative},
		"after a ruralzd of another release": {
			mutate: func(o *Options) { o.Version = "9.9.9" }, code: command.ExitNoResult,
		},
		"after a panic": {
			mutate: func(o *Options) { o.Clock = goroutinetest.OnUse(o.Clock, goroutinetest.PanicIn("(*target).runCase(")) },
			code:   command.ExitNoResult, stderr: "\nruralz test run: internal error: " + goroutinetest.Value + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "bundle/ruralz.yaml", bundleYAML)
			code, stdout, stderr := startCases(t, tc.mutate, nil, filepath.Join(dir, "bundle"), write(t, dir, "redirects.yaml", bundleCases)).end()
			if code != tc.code || !strings.Contains(stderr, jumpRecord) || !strings.Contains(stderr, tc.stderr) {
				t.Errorf("exit %d, want %d, the record %q and %q\n--- stdout ---\n%s\n--- stderr ---\n%s", code, tc.code, jumpRecord, tc.stderr, stdout, stderr)
			}
			if entries, _ := os.ReadDir(os.TempDir()); len(entries) != 0 {
				t.Errorf("the private directory stays: %v", entries)
			}
		})
	}
}

// TestBundleRunRefused: a Bundle that ruralzd refuses for good, here one with an
// Upstream that asks for HTTP/3, which no release serves in FIPS 140-3 mode, ends
// the command at once, though the ready timeout is far away: no case runs, and it
// exits 2 with the cause on standard error, in both forms of the output.
func TestBundleRunRefused(t *testing.T) {
	const cause = `RZ-CFG-040 HTTP/3 is not served in FIPS 140-3 mode`
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", bundleYAML+"---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: quic}\n"+
		"spec:\n  protocol: http\n  httpVersion: http3\n  endpoints: [{address: \"127.0.0.1:9443\"}]\n  tls: {}\n")
	cases := write(t, dir, "redirects.yaml", bundleCases)
	for _, output := range []string{"text", "json"} {
		t.Run(output, func(t *testing.T) {
			r := startCases(t, nil, []string{"GODEBUG=fips140=on"}, filepath.Join(dir, "bundle"), "--ready-timeout", "10h", "--output", output, cases)
			r.until("ruralzd to refuse the Bundle", func() { time.Sleep(10 * time.Millisecond) }, func() bool { return r.logged("revision rejected") })
			// The clock of ruralzd stands still, so it tries nothing again.
			r.until("the command to stop ruralzd", func() { r.clk.Advance(step); time.Sleep(step) }, func() bool { return r.logged(drainRecord) })
			code, stdout, stderr := r.end()
			if code != command.ExitNoResult || stdout != "" || !strings.HasSuffix(stderr, "\nruralz test run: ruralzd refused the Bundle: "+cause+"\n") {
				t.Errorf("exit %d, want 2 with the cause\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
			}
			if entries, _ := os.ReadDir(os.TempDir()); len(entries) != 0 {
				t.Errorf("the private directory stays: %v", entries)
			}
		})
	}
}

// TestBundleRunInterrupted: a Ctrl-C while a case waits for its answer sends one
// SIGTERM, so ruralzd keeps the whole time of its Drain, and exits 130.
func TestBundleRunInterrupted(t *testing.T) {
	called := make(chan struct{}, 1)
	orders := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		called <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(orders.Close)
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", bundleYAML+routeTo("orders", "http", strings.TrimPrefix(orders.URL, "http://"), "", "{path: {prefix: /orders}}", ""))
	r := startCases(t, nil, nil, filepath.Join(dir, "bundle"), write(t, dir, "orders.yaml", `format: ruralz.test.v1
name: orders
cases:
  - name: has no answer
    request: {method: GET, path: /orders/42}
    expect: {status: 200}
`))
	r.until("the request of the case", r.walk, func() bool { return len(called) > 0 })
	r.stop(command.Interrupted{Signal: os.Interrupt})
	r.until("the Drain to start", r.walk, func() bool { return r.logged(drainRecord) })
	// The command waits for the exit alone: no look at /readyz is due, after
	// which it would send another SIGTERM.
	r.clk.Advance(2 * launch.DrainBound)
	var drained time.Duration
	r.until("the command to end", func() {
		if r.node.Advance(t, time.Second) {
			drained += time.Second
		}
		time.Sleep(10 * time.Millisecond)
	}, r.ended)
	if code := <-r.done; code != command.ExitInterrupted || drained < 20*time.Second || r.logged(jumpRecord) || !r.logged(deadlineRecord) {
		t.Errorf("exit %d after %v of the Drain, want 130 after the whole Drain\n--- stdout ---\n%s\n--- stderr ---\n%s", code, drained, r.stdout, r.stderr)
	}
}

// TestBundleRunPinnedFiles: ruralzd finds the file that the Bundle pins
// beside the test render, so it becomes ready and the cases run.
func TestBundleRunPinnedFiles(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL})
	descriptors := descriptortest.Named("cart")
	code, stdout, stderr := runBundle(t, map[string]string{
		"pb/cart.pb": descriptors,
		"cart.yaml": "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: cart}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"cart:9090\"}]\n" +
			"  grpc: {descriptors: {file: pb/cart.pb, digest: \"" + revision.Sum([]byte(descriptors)).String() + "\"}}\n",
	})
	if code != command.ExitNegative || !strings.Contains(stdout, "1/2 cases passed\n") {
		t.Errorf("exit %d, want 1 with both cases run\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
}

// TestBundleRunMemoryStateStore: with --memory-state-store the cases of a
// Bundle that names a redis State Store run without its URL or server, against
// a State Store that works: the shared counter of a Rate Limit that refuses
// requests without one admits two of them and refuses the third.
func TestBundleRunMemoryStateStore(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "bundle/ruralz.yaml", strings.Replace(bundleYAML, "      port: 8080\n",
		"      port: 8080\n  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET_IN_TEST}}\n", 1)+
		"  policies: [{name: two}]\n---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: two}\nspec:\n  type: ratelimit\n"+
		"  failureMode: closed\n  config: {limits: [{requests: 2, window: 1h}]}\n")
	cases := write(t, dir, "limit.yaml", `format: ruralz.test.v1
name: limit
cases:
  - name: uses up the Rate Limit
    repeat: 2
    request: {method: GET, path: /old/orders}
    expect: {status: 308}
  - name: is refused after that
    request: {method: GET, path: /old/orders}
    expect: {status: 429}
`)
	code, stdout, stderr := runCases(t, nil, filepath.Join(dir, "bundle"), "--memory-state-store", cases)
	if code != command.ExitOK || !strings.Contains(stdout, "2/2 cases passed\n") {
		t.Errorf("exit %d, want 0 with both cases passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
}

// TestBundleRunJSON tags each result with the Revision and the test
// digest.
func TestBundleRunJSON(t *testing.T) {
	code, stdout, stderr := runBundle(t, nil, "--output", "json")
	if code != command.ExitNegative {
		t.Fatalf("exit %d, want 1\n%s%s", code, stdout, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout = %q, want two results", stdout)
	}
	var r result
	if err := json.Unmarshal([]byte(lines[0]), &r); err != nil {
		t.Fatal(err)
	}
	if !r.Passed || !strings.HasPrefix(r.Revision, "sha256:") || !strings.HasPrefix(r.TestDigest, "sha256:") || r.Revision == r.TestDigest {
		t.Errorf("result = %+v, want a passed case with distinct Revision and test digests", r)
	}
}
