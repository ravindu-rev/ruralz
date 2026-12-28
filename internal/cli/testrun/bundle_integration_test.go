// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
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
// build that serves the milestone in progress, and removes it when the tests
// end.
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
	builtRuralzd, err = binaries.Build(ctx, root, dir, binaries.BuildOptions{TestClock: true, Preview: true, Commands: []string{binaries.Ruralzd}})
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
const bundleYAML = `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1alpha1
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
// environment environ and with args, the last of which are the case files. The
// built ruralzd runs until the command ends. Both clocks stand still until the
// child serves, then walk with real time until its Drain starts, so the
// command's ready timeout leaves the child the time it gives it in production;
// then the child's clock alone runs through the Drain, so the command's exit
// bound does not end a child still shutting down.
func runCases(t *testing.T, environ []string, dir string, args ...string) (int, string, string) {
	t.Helper()
	if !builtRuralzd.TestClock {
		t.Skip("the ruralzd under test is not the controllable-clock build")
	}
	t.Setenv("TMPDIR", t.TempDir())
	clk := clocktest.New(epoch())
	node, child := launchtest.CommandSocket(t)
	o := Options{Clock: clk, Version: launchtest.BinaryVersion(t, builtRuralzd.Ruralzd), Serves: servesPreview}
	o.Launch.ExtraFiles = []*os.File{child}
	o.Notify = func(chan<- os.Signal, ...os.Signal) {}
	o.StopNotify = func(chan<- os.Signal) {}
	stdout, stderr := &lockedBuffer{}, &lockedBuffer{}
	sio := command.NewIO(stdout, stderr, environ, epoch, "linux")
	done := make(chan int, 1)
	all := append([]string{"test", "run", "--bundle", dir, "--ruralzd", builtRuralzd.Ruralzd}, args...)
	go func() { done <- command.Execute(context.Background(), sio, "ruralz", Specs(o), all) }()
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case code := <-done:
			return code, stdout.String(), stderr.String()
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the command did not end\n--- stdout ---\n%s\n--- stderr ---\n%s", stdout, stderr)
		}
		pause := 10 * time.Millisecond
		switch s := stderr.String(); {
		case strings.Contains(s, "drain started"):
			node.Advance(t, time.Second)
		case strings.Contains(s, "revision activated") && strings.Contains(s, "listener serving"):
			clk.Advance(step)
			node.Advance(t, step)
			pause = step
		}
		time.Sleep(pause)
	}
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

// TestBundleRunPinnedFiles: ruralzd finds the file that the Bundle pins
// beside the test render, so it becomes ready and the cases run.
func TestBundleRunPinnedFiles(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL})
	descriptors := descriptortest.Named("cart")
	code, stdout, stderr := runBundle(t, map[string]string{
		"pb/cart.pb": descriptors,
		"cart.yaml": "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: cart}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"cart:9090\"}]\n" +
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
		"  policies: [{name: two}]\n---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: two}\nspec:\n  type: ratelimit\n"+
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
