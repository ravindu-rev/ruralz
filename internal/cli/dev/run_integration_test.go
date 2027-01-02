// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package dev

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Tests for ruralz dev run with the real ruralzd: the controllable-clock
// build of internal/testkit/binaries, whose clock the test advances beside
// the CLI's fake clock (docs/engineering/03-testing-and-quality-strategy.md
// "Hermetic rule scope"); the launcher hands it its clock command socket as
// file descriptor 3 (launch.Options.ExtraFiles).

// buildTimeout bounds the build of ruralzd.
const buildTimeout = 10 * time.Minute

// builtRuralzd holds the ruralzd TestMain built, or took from
// RURALZ_TEST_BIN_DIR.
var builtRuralzd binaries.Set

// TestMain builds ruralzd once per test binary as the controllable-clock
// build, and removes it when the tests end.
func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-dev-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "dev: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	root, err := binaries.RepoRoot(".")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "dev: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	builtRuralzd, err = binaries.Build(ctx, root, dir, binaries.BuildOptions{TestClock: true, Commands: []string{binaries.Ruralzd}})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "dev: %v\n", err)
		return 2
	}
	return m.Run()
}

// devRun is one ruralz dev run with the real ruralzd.
type devRun struct {
	t     *testing.T
	clk   *clocktest.Fake
	node  *launchtest.NodeClock
	inv   *invocation
	sigs  chan (chan<- os.Signal)
	tmp   string
	sigCh chan<- os.Signal
}

// startDevRun runs ruralz dev run --ruralzd <built> args... with an empty
// environment; mutate adjusts the options.
func startDevRun(t *testing.T, mutate func(*Options), args ...string) *devRun {
	t.Helper()
	return startDevRunIn(t, nil, mutate, args...)
}

// startDevRunIn is startDevRun in the environment environ.
func startDevRunIn(t *testing.T, environ []string, mutate func(*Options), args ...string) *devRun {
	t.Helper()
	if !builtRuralzd.TestClock {
		t.Skip("the ruralzd under test is not the controllable-clock build")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	clk := clocktest.New(epoch())
	node, child := launchtest.CommandSocket(t)
	d := &devRun{t: t, clk: clk, node: node, tmp: tmp, sigs: make(chan (chan<- os.Signal), 1)}
	o := testOptions(clk)
	o.Version = launchtest.BinaryVersion(t, builtRuralzd.Ruralzd)
	o.Launch.ExtraFiles = []*os.File{child}
	o.Notify = func(c chan<- os.Signal, _ ...os.Signal) { d.sigs <- c }
	o.StopNotify = func(chan<- os.Signal) {}
	if mutate != nil {
		mutate(&o)
	}
	d.inv = start(t, o, environ, append([]string{"dev", "run", "--ruralzd", builtRuralzd.Ruralzd}, args...)...)
	select {
	case d.sigCh = <-d.sigs:
	case <-time.After(30 * time.Second):
		t.Fatal("dev run registered no signal channel")
	}
	return d
}

// step is how far one step of drive and expire moves both clocks.
const step = 100 * time.Millisecond

// The Drain of ruralzd (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Drain timeline defaults").
const (
	// oneSignalDeadline is the Drain deadline of one SIGTERM, counted from
	// it: the 5 s accept window, then 20 s from the stop of accepting.
	oneSignalDeadline = 25 * time.Second
	// drainRecord is the message of the record ruralzd logs as its Drain
	// starts, and jumpRecord of the one it logs once a second stop signal
	// has jumped the Drain to its deadline.
	drainRecord = "drain started"
	jumpRecord  = "drain jumped to its deadline"
)

// drive walks the CLI's clock and the child's with real time until cond
// holds, under a real-time deadline. It never walks faster: what the CLI
// waits for meanwhile, such as an activation, has the time the ready
// timeout gives it.
func (d *devRun) drive(what string, cond func() bool) {
	d.t.Helper()
	d.advanceEvery(step, what, cond)
}

// expire moves both clocks 50 times faster than real time until cond
// holds, for a timeout of the CLI that has to pass: how far the child came
// by then changes nothing.
func (d *devRun) expire(what string, cond func() bool) {
	d.t.Helper()
	d.advanceEvery(step/50, what, cond)
}

// advanceEvery moves both clocks by step, then waits every of real time,
// until cond holds, under a real-time deadline.
func (d *devRun) advanceEvery(every time.Duration, what string, cond func() bool) {
	d.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			d.t.Fatalf("timed out waiting for %s\n--- stdout ---\n%s\n--- stderr ---\n%s", what, d.inv.stdout, d.inv.stderr)
		}
		d.clk.Advance(step)
		d.node.Advance(d.t, step)
		time.Sleep(every)
	}
}

// driveNode advances the child's clock alone, 1 s at a time, until cond
// holds, under a real-time deadline, and returns how far it moved it: the
// advances the child answered, so once the child has exited, the polls
// that wait for the command to end add nothing. The child answers every
// advance while it works in real time, so the result can exceed the clock
// the child needed; driveNodeBelow bounds that need from above.
func (d *devRun) driveNode(what string, cond func() bool) time.Duration {
	d.t.Helper()
	return d.driveNodeBelow(what, math.MaxInt64, cond)
}

// driveNodeBelow is driveNode with the child's clock held short of limit:
// once the next step would reach limit, it waits for cond in real time
// without moving the clock. cond holding then shows that the child needed
// less than limit of its clock, however long its real-time work took; a
// child that needs limit fails the test at the real-time deadline.
func (d *devRun) driveNodeBelow(what string, limit time.Duration, cond func() bool) time.Duration {
	d.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var moved time.Duration
	for !cond() {
		if time.Now().After(deadline) {
			d.t.Fatalf("timed out waiting for %s, the child's clock moved %v\n--- stdout ---\n%s\n--- stderr ---\n%s",
				what, moved, d.inv.stdout, d.inv.stderr)
		}
		if moved+time.Second < limit && d.node.Advance(d.t, time.Second) {
			moved += time.Second
		}
		time.Sleep(10 * time.Millisecond)
	}
	return moved
}

// awaitLog waits in real time, moving neither clock, until the child logs
// a line holding text, which the CLI copies to its standard error; the
// command's end fails the test first.
func (d *devRun) awaitLog(what, text string) {
	d.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		// Read the end first: a command that has ended wrote all its
		// output, so a line missing then never comes.
		ended := d.exited()
		if strings.Contains(d.inv.stderr.String(), text) {
			return
		}
		if ended || time.Now().After(deadline) {
			d.t.Fatalf("the child did not log %s\n--- stdout ---\n%s\n--- stderr ---\n%s", what, d.inv.stdout, d.inv.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitServing waits in real time, moving neither clock, until the child
// logs its first Revision active and a listener serving, in the JSON or
// the short form. Its start is real work the command's ready timeout
// bounds, so the clocks stand still until then, however long a loaded
// machine takes.
func (d *devRun) waitServing() {
	d.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		s := d.inv.stderr.String()
		if strings.Contains(s, "revision activated") && strings.Contains(s, "listener serving") {
			return
		}
		if d.exited() || time.Now().After(deadline) {
			d.t.Fatalf("the child did not start serving\n--- stdout ---\n%s\n--- stderr ---\n%s", d.inv.stdout, d.inv.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// exited reports whether the command has ended.
func (d *devRun) exited() bool {
	select {
	case code := <-d.inv.done:
		d.inv.done <- code
		return true
	default:
		return false
	}
}

// signal delivers a signal to the command, as the terminal or kill does.
func (d *devRun) signal(s os.Signal) { d.sigCh <- s }

// ready is the readiness block ruralz dev run prints.
type ready struct {
	revision, digest, testDigest, admin, tokenFile string
	listeners                                      map[string]string
	mapping                                        []string
	tap                                            string
}

// readyBlock waits for the readiness block and parses it.
func (d *devRun) readyBlock() ready {
	d.t.Helper()
	d.waitServing()
	d.drive("the readiness block", func() bool { return strings.Contains(d.inv.stdout.String(), "ruralz dev tap --admin ") })
	r := ready{listeners: map[string]string{}}
	for _, l := range lines(d.inv.stdout.String()) {
		key, value, _ := strings.Cut(l, ": ")
		switch {
		case key == "revision":
			r.revision, r.digest, _ = strings.Cut(value, " ")
		case key == "testDigest":
			r.testDigest = value
		case key == "admin" && strings.HasPrefix(value, "http"):
			r.admin = value
		case key == "adminTokenFile":
			r.tokenFile = value
		case strings.HasPrefix(key, "listener "):
			r.listeners[strings.TrimPrefix(key, "listener ")] = value
		case strings.HasPrefix(l, "ruralz dev tap "):
			r.tap = l
		case strings.Contains(value, " -> "):
			r.mapping = append(r.mapping, l)
		}
	}
	return r
}

// upstream starts a mock Upstream on loopback that answers 200 "hello".
func upstream(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// devBundle is a one-file Bundle routing every request to the Upstream at
// address, with a headers Policy setting x-dev to value.
func devBundle(address, value string) string {
	return `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: dev
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: hello
spec:
  protocol: http
  endpoints:
    - address: "` + address + `"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata:
  name: mark
spec:
  type: headers
  config:
    response:
      set: [{name: x-dev, value: ` + value + `}]
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: hello
spec:
  match:
    path: {prefix: /}
  policies:
    - name: mark
  upstreams:
    - name: hello
`
}

// get sends GET url and returns the status, the x-dev header and the body.
func get(t *testing.T, client *http.Client, url string) (int, string, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("X-Dev"), string(body)
}

// TestRunServesAndHotReloads covers the main path with --ephemeral-ports:
// the readiness block (Revision, test digest, admin URL, token file,
// listener, mapping, dev tap line), traffic through the Filter Chain, a
// source edit swapped in and reported active with the same ports, then
// Ctrl-C draining ruralzd: exit 130 and the private directory removed.
func TestRunServesAndHotReloads(t *testing.T) {
	up := upstream(t)
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", devBundle(up, "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports")
	r := d.readyBlock()
	if !regexp.MustCompile(`^rev-[0-9a-f]{12}$`).MatchString(r.revision) || !strings.HasPrefix(r.digest, "sha256:") ||
		r.revision[4:] != r.digest[7:19] || !strings.HasPrefix(r.testDigest, "sha256:") || r.testDigest == r.digest {
		t.Errorf("readiness block %+v", r)
	}
	listener := r.listeners["http"]
	if !strings.HasPrefix(listener, "http://127.0.0.1:") || strings.HasSuffix(listener, ":8080") || len(r.mapping) != 2 ||
		!strings.HasPrefix(r.mapping[0], "http: 8080 -> ") || !strings.HasPrefix(r.mapping[1], "admin: 9901 -> ") {
		t.Errorf("listener %q, mapping %q", listener, r.mapping)
	}
	if r.tap != "ruralz dev tap --admin "+r.admin+" --admin-token-file "+r.tokenFile {
		t.Errorf("dev tap line %q", r.tap)
	}
	if !strings.HasPrefix(r.tokenFile, d.tmp) {
		t.Errorf("token file %s outside the private directory under %s", r.tokenFile, d.tmp)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	if code, mark, body := get(t, client, listener+"/"); code != http.StatusOK || mark != "one" || body != "hello" {
		t.Fatalf("GET %s = %d, x-dev %q, %q", listener, code, mark, body)
	}
	if code, _, _ := get(t, client, r.admin+"/readyz"); code != http.StatusOK {
		t.Errorf("GET %s/readyz = %d", r.admin, code)
	}

	writeFile(t, dir, "bundle.yaml", devBundle(up, "two"))
	before := d.inv.stdout.String()
	d.drive("the activation", func() bool { return strings.Contains(strings.TrimPrefix(d.inv.stdout.String(), before), "active rev-") })
	if added := strings.TrimPrefix(d.inv.stdout.String(), before); !regexp.MustCompile(`^active rev-[0-9a-f]{12}\n$`).MatchString(added) {
		t.Errorf("after the edit: %q, want one active line and no mapping", added)
	}
	if code, mark, _ := get(t, client, listener+"/"); code != http.StatusOK || mark != "two" {
		t.Errorf("after the reload: GET = %d, x-dev %q", code, mark)
	}

	client.CloseIdleConnections()
	d.signal(os.Interrupt)
	if took := d.driveNode("the Drain", d.exited); took < 20*time.Second {
		t.Errorf("one SIGTERM ended ruralzd after %v of its clock, before its Drain deadline", took)
	}
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130\n%s", code, d.inv.stderr)
	}
	if entries, _ := os.ReadDir(d.tmp); len(entries) != 0 {
		t.Errorf("the private directory stays: %v", entries)
	}
}

// TestRunPinnedFiles: ruralzd finds the files that the Bundle pins beside the
// test render, at the start and after a change of one, and keeps in its
// artifact cache what its Revision pins.
func TestRunPinnedFiles(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL})
	up := upstream(t)
	dir := t.TempDir()
	bundle := func(mark, content string) {
		writeFile(t, dir, "pb/cart.pb", content)
		writeFile(t, dir, "ruralz.yaml", devBundle(up, mark)+pinnedUpstream("pb/cart.pb", content))
	}
	first, second := descriptortest.Named("cart"), descriptortest.Named("changed cart")
	bundle("one", first)
	d := startDevRun(t, nil, dir, "--ephemeral-ports")
	r := d.readyBlock()
	client := &http.Client{Timeout: 10 * time.Second}
	serves := func(mark, content string) {
		t.Helper()
		if code, got, _ := get(t, client, r.listeners["http"]+"/"); code != http.StatusOK || got != mark {
			t.Errorf("GET = %d, x-dev %q, want %q", code, got, mark)
		}
		// ruralzd fills its artifact cache once the Revision is active
		// (docs/architecture/03-data-plane.md "Activation", step 6).
		file := filepath.Join(d.tmp, "*", "data", "cache", "oci", "sha256", revision.Sum([]byte(content)).Hex())
		waitFor(t, "the descriptors of Bundle "+mark+" in the artifact cache", func() bool {
			held, err := filepath.Glob(file)
			return err == nil && len(held) == 1
		})
	}
	serves("one", first)
	before := d.inv.stdout.String()
	bundle("two", second)
	d.drive("the activation", func() bool { return strings.Contains(strings.TrimPrefix(d.inv.stdout.String(), before), "active rev-") })
	serves("two", second)
	client.CloseIdleConnections()
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130\n%s", code, d.inv.stderr)
	}
}

// fipsMode is the environment of a ruralzd in FIPS 140-3 mode, which serves no
// HTTP/3 in any release.
func fipsMode() []string { return []string{"GODEBUG=fips140=on"} }

// quicUpstream is an Upstream that the CLI renders and that a ruralzd in
// fipsMode refuses for good.
const quicUpstream = `---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: quic
spec:
  protocol: http
  httpVersion: http3
  endpoints:
    - address: "127.0.0.1:9443"
  tls: {}
`

// quicMessage is what that ruralzd says of quicUpstream.
const quicMessage = `HTTP/3 is not served in FIPS 140-3 mode`

// TestRunJSONEvents covers --output json: a ready event, then an active
// event after a reload, each one NDJSON object with every member, and a
// rejected event after a change that ruralzd refuses, with its cause beside the
// test render ruralzd still serves.
func TestRunJSONEvents(t *testing.T) {
	up := upstream(t)
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", devBundle(up, "one"))
	d := startDevRunIn(t, fipsMode(), nil, src, "--ephemeral-ports", "--output", "json")
	d.waitServing()
	d.drive("the ready event", func() bool { return strings.Contains(d.inv.stdout.String(), `"event":"ready"`) })
	writeFile(t, dir, "bundle.yaml", devBundle(up, "two"))
	d.drive("the active event", func() bool { return strings.Contains(d.inv.stdout.String(), `"event":"active"`) })
	got := lines(d.inv.stdout.String())
	member := regexp.MustCompile(`^\{"event":"(ready|active)","revision":"rev-[0-9a-f]{12}","digest":"sha256:[0-9a-f]{64}",` +
		`"testDigest":"sha256:[0-9a-f]{64}","admin":"http://127\.0\.0\.1:\d+","adminTokenFile":"[^"]+",` +
		`"listeners":\[\{"name":"http","url":"http://127\.0\.0\.1:\d+"\}\],` +
		`"ports":\[\{"name":"http","port":8080,"testPort":\d+\},\{"name":"admin","port":9901,"testPort":\d+\}\]\}$`)
	if len(got) != 2 || !member.MatchString(got[0]) || !member.MatchString(got[1]) {
		t.Fatalf("events:\n%s", d.inv.stdout)
	}
	writeFile(t, dir, "bundle.yaml", devBundle(up, "three")+quicUpstream)
	d.drive("the rejected event", func() bool { return strings.Contains(d.inv.stdout.String(), `"event":"rejected"`) })
	want := strings.TrimSuffix(strings.Replace(got[1], `"event":"active"`, `"event":"rejected"`, 1), "}") +
		`,"code":"RZ-CFG-040","message":` + strconv.Quote(quicMessage) + "}"
	if got := lines(d.inv.stdout.String()); len(got) != 3 || got[2] != want {
		t.Errorf("events:\n%s\nwant the last one to be\n%s", d.inv.stdout, want)
	}
	d.signal(syscall.SIGTERM)
	d.driveNode("the Drain", d.exited)
	if code := d.inv.wait(t); code != command.ExitTerminated {
		t.Errorf("dev run = exit %d, want 143", code)
	}
}

// TestRunRefusedReload: a change that ruralzd refuses for good, here one that
// asks for HTTP/3 in FIPS 140-3 mode, is printed with its cause at once, though
// the ready timeout is far away, and the active Revision keeps serving. The
// change back is active again.
func TestRunRefusedReload(t *testing.T) {
	up := upstream(t)
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", devBundle(up, "one"))
	d := startDevRunIn(t, fipsMode(), nil, src, "--ephemeral-ports", "--ready-timeout", "10h")
	r := d.readyBlock()
	change := func(content, want string) {
		t.Helper()
		before := d.inv.stdout.String()
		added := func() string { return strings.TrimPrefix(d.inv.stdout.String(), before) }
		writeFile(t, dir, "bundle.yaml", content)
		d.drive("what became of the change", func() bool { return strings.HasSuffix(added(), "\n") })
		if got := added(); got != want {
			t.Errorf("after the change: %q, want %q", got, want)
		}
	}
	change(devBundle(up, "two")+quicUpstream, "rejected, still serving "+r.revision+": RZ-CFG-040 "+quicMessage+"\n")
	client := &http.Client{Timeout: 10 * time.Second}
	if code, mark, _ := get(t, client, r.listeners["http"]+"/"); code != http.StatusOK || mark != "one" {
		t.Errorf("after the refused change: GET = %d, x-dev %q", code, mark)
	}
	change(devBundle(up, "one"), "active "+r.revision+"\n")
	client.CloseIdleConnections()
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130", code)
	}
}

// TestRunRefusedBundle: a first Bundle that ruralzd refuses for good, here one
// that asks for HTTP/3 in FIPS 140-3 mode, ends the command at once, though the
// ready timeout is far away: exit 2 with the cause, ruralzd stopped and the
// private directory removed. --output json has one rejected event with the
// cause, which names no test render.
func TestRunRefusedBundle(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle("127.0.0.1:9000", "one")+quicUpstream)
	for name, tc := range map[string]struct {
		args   []string
		stdout string
	}{
		"text": {},
		"JSON": {args: []string{"--output", "json"}, stdout: `{"event":"rejected","revision":"","digest":"","testDigest":"","admin":"","adminTokenFile":"",` +
			`"listeners":[],"ports":[],"code":"RZ-CFG-040","message":` + strconv.Quote(quicMessage) + "}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			d := startDevRunIn(t, fipsMode(), nil, append([]string{src, "--ephemeral-ports", "--ready-timeout", "10h"}, tc.args...)...)
			d.awaitLog("the refusal", "revision rejected")
			d.drive("the command to stop ruralzd", func() bool { return strings.Contains(d.inv.stderr.String(), drainRecord) })
			d.driveNode("the stop", d.exited)
			code, stdout, stderr := d.inv.wait(t), d.inv.stdout.String(), d.inv.stderr.String()
			if code != command.ExitNoResult || stdout != tc.stdout || !strings.HasSuffix(stderr, "\nruralz dev run: ruralzd refused the Bundle: RZ-CFG-040 "+quicMessage+"\n") {
				t.Errorf("dev run = exit %d, want 2\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
			}
			if entries, _ := os.ReadDir(d.tmp); len(entries) != 0 {
				t.Errorf("the private directory stays: %v", entries)
			}
		})
	}
}

// TestRunRejectedReload: a render ruralzd cannot activate and tries again, here
// one whose env secret is unset, keeps the active Revision: only once the ready
// timeout passes the command prints that it still serves it, and why.
func TestRunRejectedReload(t *testing.T) {
	up := upstream(t)
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", devBundle(up, "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports", "--ready-timeout", "2m")
	r := d.readyBlock()
	broken := strings.Replace(devBundle(up, "one"), "      port: 8080\n",
		"      port: 8080\n  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET_IN_TEST}}\n", 1)
	writeFile(t, dir, "bundle.yaml", broken)
	before := d.inv.stdout.String()
	d.drive("ruralzd to refuse the render", func() bool { return strings.Contains(d.inv.stderr.String(), "RZ-CFG-026") })
	polls := d.clk.Now().Add(3 * launch.ReadyInterval)
	d.drive("a few polls", func() bool { return d.clk.Now().After(polls) })
	if added := strings.TrimPrefix(d.inv.stdout.String(), before); added != "" {
		t.Errorf("before the ready timeout: %q, want nothing, since ruralzd tries again", added)
	}
	d.expire("the rejection", func() bool { return strings.HasSuffix(strings.TrimPrefix(d.inv.stdout.String(), before), "\n") })
	want := "rejected, still serving " + r.revision + ": RZ-CFG-026 "
	if added := strings.TrimPrefix(d.inv.stdout.String(), before); !strings.HasPrefix(added, want) || !strings.Contains(added, "RURALZ_SECRET_UNSET_IN_TEST") || strings.Count(added, "\n") != 1 {
		t.Errorf("after the broken edit: %q", added)
	}
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130", code)
	}
}

// TestRunFollowsTheAdminPort: without --ephemeral-ports an edit of admin.port
// moves ruralzd's admin API, and the command goes with it: it reports the edit
// active with the new admin URL. While another process has the port, ruralzd
// refuses the edit and the command stays at the port before; once the port is
// free, after the ready timeout, ruralzd takes it and the command follows.
func TestRunFollowsTheAdminPort(t *testing.T) {
	up := upstream(t)
	listener, first, second, third := proc.FreePort(t), proc.FreePort(t), proc.FreePort(t), proc.FreePort(t)
	bundle := func(admin int) string {
		return strings.Replace(devBundle(up, "one"), "      port: 8080\n", fmt.Sprintf("      port: %d\n  admin: {port: %d}\n", listener, admin), 1)
	}
	at := func(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", bundle(first))
	d := startDevRun(t, nil, src, "--ready-timeout", "2m")
	r := d.readyBlock()
	if r.admin != at(first) || r.listeners["http"] != at(listener) || r.mapping != nil {
		t.Fatalf("readiness block %+v, want the ports of the Bundle and no mapping", r)
	}
	// ruralzd goes on serving the connections that it holds on a port that it
	// left, so each request takes a new one.
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	// answers fails unless ruralzd's admin API answers at port, and nothing at
	// the ports left.
	answers := func(port int, left ...int) {
		t.Helper()
		if code, _, _ := get(t, client, at(port)+"/readyz"); code != http.StatusOK {
			t.Errorf("GET %s/readyz = %d", at(port), code)
		}
		for _, p := range left {
			if code, _, _ := get(t, client, at(p)+"/readyz"); code != 0 {
				t.Errorf("GET %s/readyz = %d, want no answer", at(p), code)
			}
		}
	}
	before := d.inv.stdout.String()
	added := func() string { return strings.TrimPrefix(d.inv.stdout.String(), before) }
	// moved fails unless the command has printed that ruralzd serves an edit
	// with its admin API at port, and returns the Revision.
	moved := func(port int) string {
		t.Helper()
		form := regexp.MustCompile(`^active (rev-[0-9a-f]{12})\nadmin: ` + regexp.QuoteMeta(at(port)) +
			`\nruralz dev tap --admin ` + regexp.QuoteMeta(at(port)) + ` --admin-token-file ` + regexp.QuoteMeta(r.tokenFile) + `\n$`)
		parts := form.FindStringSubmatch(added())
		if parts == nil {
			t.Fatalf("after the edit of admin.port to %d: %q", port, added())
		}
		before = d.inv.stdout.String()
		return parts[1]
	}
	told := func() bool { return strings.Contains(added(), "ruralz dev tap ") }

	writeFile(t, dir, "bundle.yaml", bundle(second))
	d.drive("the activation", told)
	rev := moved(second)
	answers(second, first)

	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:"+strconv.Itoa(third))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	writeFile(t, dir, "bundle.yaml", bundle(third))
	d.drive("ruralzd to refuse the busy port", func() bool { return strings.Contains(d.inv.stderr.String(), "RZ-CFG-039") })
	polls := d.clk.Now().Add(3 * launch.ReadyInterval)
	d.drive("a few polls", func() bool { return d.clk.Now().After(polls) })
	if out := added(); out != "" {
		t.Errorf("before the ready timeout: %q, want nothing, since ruralzd tries again", out)
	}
	d.expire("the ready timeout", func() bool { return strings.HasSuffix(added(), "\n") })
	if out := added(); !strings.HasPrefix(out, "rejected, still serving "+rev+": RZ-CFG-039 ") || strings.Count(out, "\n") != 1 {
		t.Errorf("once the ready timeout has passed: %q", out)
	}
	answers(second)
	before = d.inv.stdout.String()
	_ = busy.Close()
	d.expire("ruralzd to take the port", told)
	moved(third)
	answers(third, second)

	writeFile(t, dir, "bundle.yaml", bundle(first))
	d.drive("the change back", told)
	if rev := moved(first); rev != r.revision {
		t.Errorf("the change back activated %s, want %s", rev, r.revision)
	}
	answers(first, third)
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130\n%s", code, d.inv.stderr)
	}
}

// TestRunFollowsTheListenerPort: an edit of only a listener's port is reported
// active with the URL that serves the listener from then on. With
// --ephemeral-ports that is the URL before, as the port in ruralzd stays, so
// ruralzd loads nothing; without them ruralzd moves the listener.
func TestRunFollowsTheListenerPort(t *testing.T) {
	up := upstream(t)
	// ruralzd goes on serving the connections that it holds on a port that it
	// left, so each request takes a new one.
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	first, second, admin := proc.FreePort(t), proc.FreePort(t), proc.FreePort(t)
	for _, tc := range []struct {
		name string
		args []string
		// loads is how many Revisions ruralzd activates.
		loads int
		// url and mapping are what serves the listener after the edit, of what
		// served it before.
		url     func(before string) string
		mapping func(before []string) string
	}{
		{
			name: "rewritten", args: []string{"--ephemeral-ports"}, loads: 1,
			url: func(before string) string { return before },
			mapping: func(before []string) string {
				return strings.Replace(strings.Join(before, "\n")+"\n", strconv.Itoa(first), strconv.Itoa(second), 1)
			},
		},
		{
			name: "as in the Bundle", loads: 2,
			url:     func(string) string { return "http://127.0.0.1:" + strconv.Itoa(second) },
			mapping: func([]string) string { return "" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := func(port int) string {
				return strings.Replace(devBundle(up, "one"), "      port: 8080\n", fmt.Sprintf("      port: %d\n  admin: {port: %d}\n", port, admin), 1)
			}
			dir := t.TempDir()
			src := writeFile(t, dir, "bundle.yaml", bundle(first))
			d := startDevRun(t, nil, append([]string{src}, tc.args...)...)
			r := d.readyBlock()
			before := d.inv.stdout.String()
			added := func() string { return strings.TrimPrefix(d.inv.stdout.String(), before) }

			writeFile(t, dir, "bundle.yaml", bundle(second))
			want := "listener http: " + tc.url(r.listeners["http"]) + "\n" + tc.mapping(r.mapping)
			d.drive("the activation", func() bool { return strings.HasSuffix(added(), want) })
			active, _, _ := strings.Cut(added(), "\n")
			if !regexp.MustCompile(`^active rev-[0-9a-f]{12}$`).MatchString(active) || active == "active "+r.revision || added() != active+"\n"+want {
				t.Errorf("after the edit: %q, want an active line with another Revision than %s, then %q", added(), r.revision, want)
			}
			if code, mark, _ := get(t, client, tc.url(r.listeners["http"])+"/"); code != http.StatusOK || mark != "one" {
				t.Errorf("GET %s = %d, x-dev %q", tc.url(r.listeners["http"]), code, mark)
			}
			d.signal(os.Interrupt)
			d.signal(os.Interrupt)
			d.driveNode("the Drain", d.exited)
			if code := d.inv.wait(t); code != command.ExitInterrupted {
				t.Errorf("dev run = exit %d, want 130\n%s", code, d.inv.stderr)
			}
			if got := strings.Count(d.inv.stderr.String(), "revision activated"); got != tc.loads {
				t.Errorf("ruralzd activated %d Revisions, want %d\n%s", got, tc.loads, d.inv.stderr)
			}
		})
	}
}

// TestRunSecretOverrides: a TLS listener whose certificate and key come
// from --secret-overrides serves with them.
func TestRunSecretOverrides(t *testing.T) {
	up := upstream(t)
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, dir, "local/tls.crt", string(leaf.CertPEM))
	writeFile(t, dir, "local/tls.key", string(leaf.KeyPEM))
	overrides := writeFile(t, dir, "overrides.yaml", "file:/etc/ruralz/tls/tls.crt: local/tls.crt\nfile:/etc/ruralz/tls/tls.key: local/tls.key\n")
	bundle := strings.Replace(devBundle(up, "tls"), "    - name: http\n      protocol: http\n      port: 8080\n",
		"    - name: https\n      protocol: https\n      port: 8443\n      tls:\n        certificates:\n          - name: main\n"+
			"            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}\n"+
			"            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}\n", 1)
	src := writeFile(t, dir, "bundle.yaml", bundle)
	d := startDevRun(t, nil, src, "--ephemeral-ports", "--secret-overrides", overrides)
	r := d.readyBlock()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS13}}}
	if code, mark, body := get(t, client, r.listeners["https"]+"/"); code != http.StatusOK || mark != "tls" || body != "hello" {
		t.Fatalf("GET %s = %d, %q, %q", r.listeners["https"], code, mark, body)
	}
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	d.inv.wait(t)
}

// TestRunReadyTimeout: an unresolvable reference keeps /readyz at 503;
// when the ready timeout passes the command prints the reasons, stops
// ruralzd and exits 2.
func TestRunReadyTimeout(t *testing.T) {
	up := upstream(t)
	broken := strings.Replace(devBundle(up, "one"), "      port: 8080\n",
		"      port: 8080\n  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET_IN_TEST}}\n", 1)
	src := writeFile(t, t.TempDir(), "bundle.yaml", broken)
	d := startDevRun(t, nil, src, "--ephemeral-ports", "--ready-timeout", "3s")
	// The Node rejects the source with RZ-CFG-026 at its first load, which
	// needs no clock; wait for it in real time before driving the CLI's
	// clock past the timeout, which a slow machine would otherwise reach
	// before the Node logs it.
	waitFor(t, "the rejection", func() bool { return strings.Contains(d.inv.stderr.String(), "RZ-CFG-026") })
	d.expire("the timeout", func() bool {
		return strings.Contains(d.inv.stderr.String(), "ruralzd is not ready after 3s: ") || d.exited()
	})
	d.driveNode("the stop", d.exited)
	if code := d.inv.wait(t); code != command.ExitNoResult || !strings.Contains(d.inv.stderr.String(), "RZ-CFG-026") {
		t.Errorf("dev run = exit %d\n%s", code, d.inv.stderr)
	}
	if entries, _ := os.ReadDir(d.tmp); len(entries) != 0 {
		t.Errorf("the private directory stays: %v", entries)
	}
}

// TestRunChildExitsOnItsOwn: a ruralzd that exits on its own, here killed
// from outside, ends the command with exit 2 naming its status.
func TestRunChildExitsOnItsOwn(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports")
	r := d.readyBlock()
	h, err := nodedir.ReadHolderAt(filepath.Join(filepath.Dir(r.tokenFile), "data"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(h.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if code := d.inv.wait(t); code != command.ExitNoResult || !strings.Contains(d.inv.stderr.String(), "ruralz dev run: ruralzd exited: signal: killed\n") {
		t.Errorf("dev run = exit %d\n%s", code, d.inv.stderr)
	}
}

// TestRunFault: a panic of the command while ruralzd serves ends it as an internal
// error, once ruralzd has drained and the private directory is gone.
func TestRunFault(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, func(o *Options) {
		o.Clock = goroutinetest.OnUse(o.Clock, goroutinetest.PanicIn("(*runner).serve("))
	}, src, "--ephemeral-ports")
	d.waitServing()
	d.drive("the Drain", func() bool { return strings.Contains(d.inv.stderr.String(), drainRecord) })
	d.driveNode("the stop", d.exited)
	code, stderr := d.inv.wait(t), d.inv.stderr.String()
	if code != command.ExitNoResult || !strings.Contains(stderr, "\nruralz dev run: internal error: "+goroutinetest.Value+"\n") || !strings.Contains(stderr, goroutinetest.Place) {
		t.Errorf("dev run = exit %d, want 2 with the internal error\n%s", code, stderr)
	}
	if entries, _ := os.ReadDir(d.tmp); len(entries) != 0 {
		t.Errorf("the private directory stays: %v", entries)
	}
}

// TestRunExitBound: a ruralzd that outlives the 30 s exit bound after
// SIGTERM, its clock held still mid-Drain, gets SIGKILL.
func TestRunExitBound(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports")
	d.readyBlock()
	d.signal(os.Interrupt)
	deadline := time.Now().Add(60 * time.Second)
	for !d.exited() && time.Now().Before(deadline) {
		d.clk.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130", code)
	}
}

// TestRunVersionMismatch: a ruralzd of another release exits 2 naming
// both versions.
func TestRunVersionMismatch(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, func(o *Options) { o.Version = "9.9.9" }, src, "--ephemeral-ports")
	d.waitServing()
	d.drive("the refusal", func() bool { return strings.Contains(d.inv.stderr.String(), drainRecord) })
	d.driveNode("the stop", d.exited)
	want := "is version " + launchtest.BinaryVersion(t, builtRuralzd.Ruralzd) + ", but this ruralz is 9.9.9"
	if code := d.inv.wait(t); code != command.ExitNoResult || !strings.Contains(d.inv.stderr.String(), want) {
		t.Errorf("dev run = exit %d\n%s", code, d.inv.stderr)
	}
}

// TestRunBusyPort: without --ephemeral-ports a busy port exits 2 before
// the launch, naming the listener.
func TestRunBusyPort(t *testing.T) {
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	port := strconv.Itoa(busy.Addr().(*net.TCPAddr).Port)
	src := writeFile(t, t.TempDir(), "bundle.yaml", strings.Replace(devBundle(upstream(t), "one"), "port: 8080", "port: "+port, 1))
	d := startDevRun(t, nil, src)
	if code := d.inv.wait(t); code != command.ExitNoResult || !strings.Contains(d.inv.stderr.String(), "listener http: port "+port+" is busy") {
		t.Errorf("dev run = exit %d\n%s", code, d.inv.stderr)
	}
}

// TestRunMemoryStateStore: a Bundle naming a redis State Store runs on
// --memory-state-store without its URL or server.
func TestRunMemoryStateStore(t *testing.T) {
	bundle := strings.Replace(devBundle(upstream(t), "one"), "      port: 8080\n",
		"      port: 8080\n  stateStore:\n    driver: redis\n    url: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET_IN_TEST}}\n", 1)
	src := writeFile(t, t.TempDir(), "bundle.yaml", bundle)
	d := startDevRun(t, nil, src, "--ephemeral-ports", "--memory-state-store")
	r := d.readyBlock()
	if r.testDigest == r.digest {
		t.Error("the memory State Store kept the Revision digest")
	}
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	d.inv.wait(t)
}

// TestRunSecondSignal: a second Ctrl-C sends a second SIGTERM, which jumps
// ruralzd's Drain to its deadline, so it exits long before the deadline
// of one SIGTERM. Each SIGTERM reaches ruralzd through the CLI and the
// kernel in real time, and ruralzd shuts down in real time after the jump,
// answering every advance meanwhile, so how far a drive moves its clock
// until the exit measures real time. Its clock therefore stays where the
// Drain started until it logs the jump, then moves short of the deadline
// of one SIGTERM and holds there, where only the jump lets it exit.
func TestRunSecondSignal(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports")
	r := d.readyBlock()
	d.signal(os.Interrupt)
	client := &http.Client{Timeout: 10 * time.Second}
	// /readyz answers 503 from the Drain's start: ruralzd has received the
	// first SIGTERM, which the second can no longer merge with as a pending
	// signal. A failed request shows nothing.
	waitFor(t, "the Drain to start", func() bool {
		code, _, _ := get(t, client, r.admin+"/readyz")
		return code == http.StatusServiceUnavailable
	})
	d.signal(os.Interrupt)
	d.awaitLog("the jump", jumpRecord)
	d.driveNodeBelow("two SIGTERMs to end ruralzd before its Drain deadline", oneSignalDeadline, d.exited)
	if code := d.inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130", code)
	}
}

// TestRunCompactLogs: on a terminal, without --output json, each JSON log
// line of ruralzd becomes its short form, without the Node and Revision
// IDs.
func TestRunCompactLogs(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, func(o *Options) { o.terminal = func(io.Writer) bool { return true } }, src, "--ephemeral-ports")
	d.readyBlock()
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	d.inv.wait(t)
	activated := regexp.MustCompile(`(?m)^\S+ INFO revision activated component=reload `)
	if logs := d.inv.stderr.String(); !activated.MatchString(logs) || strings.Contains(logs, `"msg":`) ||
		strings.Contains(logs, "node_id=") || strings.Contains(logs, " revision=rev-") {
		t.Errorf("stderr is not in the short form:\n%s", logs)
	}
}

// TestTapRealNode runs ruralz dev tap against the /tap of the ruralzd dev
// run launched, with the token file the readiness block names: an exchange
// prints with its credential header redacted, and with four subscribers
// at the Node's limit a fifth exits 2 with 503 RZ-RT-019.
func TestTapRealNode(t *testing.T) {
	src := writeFile(t, t.TempDir(), "bundle.yaml", devBundle(upstream(t), "one"))
	d := startDevRun(t, nil, src, "--ephemeral-ports")
	r := d.readyBlock()
	tapArgs := []string{"dev", "tap", "--admin", r.admin, "--admin-token-file", r.tokenFile}
	var taps []*invocation
	for range 4 {
		taps = append(taps, start(t, testOptions(clocktest.New(epoch())), nil, tapArgs...))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	line := regexp.MustCompile(`(?m)^\S+ 200 GET 127\.0\.0\.1/orders route=hello upstream=hello [0-9.]+ms\n(  [<>] .*\n)*  > authorization: \[REDACTED\]\n`)
	waitFor(t, "every subscriber to print an exchange", func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.listeners["http"]+"/orders", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer canary-4fQ9x2LmZ7rT1vB8nK3sW6yH")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		for _, tap := range taps {
			if !line.MatchString(tap.stdout.String()) {
				return false
			}
		}
		return true
	})
	fifth := execute(t, testOptions(clocktest.New(epoch())), nil, tapArgs...)
	if fifth.code != command.ExitNoResult || fifth.stdout != "" || !strings.Contains(fifth.stderr, "ruralz dev tap: 503 RZ-RT-019 ") {
		t.Errorf("the fifth dev tap = exit %d, stdout %q, stderr %q; want 2 and 503 RZ-RT-019", fifth.code, fifth.stdout, fifth.stderr)
	}
	for _, tap := range taps {
		if strings.Contains(tap.stdout.String(), "canary-4fQ9") {
			t.Errorf("the token reached ruralz dev tap's output:\n%s", tap.stdout)
		}
		tap.interrupt(os.Interrupt)
		if code := tap.wait(t); code != command.ExitInterrupted {
			t.Errorf("dev tap = exit %d, want 130\n%s", code, tap.stderr)
		}
	}
	client.CloseIdleConnections()
	d.signal(os.Interrupt)
	d.signal(os.Interrupt)
	d.driveNode("the Drain", d.exited)
	d.inv.wait(t)
}

// commandedChild returns a devRun without a command whose child is the
// commanded clock a controllable-clock ruralzd runs (clock.OpenCommanded),
// here in the test process on the child's end of a command socket. Unless
// exitAt is zero, the socket shuts down once an advance reaches exitAt,
// before that advance is answered, as when the child exits then.
func commandedChild(t *testing.T, exitAt time.Duration) (*devRun, *clock.Commanded) {
	t.Helper()
	node, child := launchtest.CommandSocket(t)
	raw, err := child.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var fd int
	var dupErr error
	syscall.ForkLock.RLock()
	err = raw.Control(func(f uintptr) {
		if fd, dupErr = syscall.Dup(int(f)); dupErr == nil {
			syscall.CloseOnExec(fd)
		}
	})
	syscall.ForkLock.RUnlock()
	if err == nil {
		err = dupErr
	}
	// The clock holds its own copy from now on, as a launched child does.
	_ = child.Close()
	if err != nil {
		t.Fatal(err)
	}
	c, err := clock.OpenCommanded(uintptr(fd))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if exitAt > 0 {
		c.AfterFunc(exitAt, func() { _ = syscall.Shutdown(fd, syscall.SHUT_RDWR) })
	}
	inv := &invocation{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	return &devRun{t: t, node: node, inv: inv}, c
}

// TestDriveNodeCountsAnsweredAdvances: driveNode counts the advances the
// child answered. Here the child exits as its clock reaches 3 s, leaving
// that advance unanswered, and the command ends five polls after the
// child's clock stopped, as the CLI reaps ruralzd and removes its private
// directory in real time: the result is 2 s, not a second more per poll.
func TestDriveNodeCountsAnsweredAdvances(t *testing.T) {
	d, c := commandedChild(t, 3*time.Second)
	polls := 0
	took := d.driveNode("the command's end", func() bool {
		select {
		case <-c.Done():
			polls++
		default:
		}
		return polls >= 5
	})
	if took != 2*time.Second {
		t.Errorf("driveNode = %v, want 2s, the advances the child answered", took)
	}
}

// TestDriveNodeBelowHoldsClock: driveNodeBelow moves the child's clock
// short of its limit and holds it there while it waits. Here the child
// answers every advance and the command ends five polls after its clock
// reached 4 s, as ruralzd shutting down in real time after a jump does:
// the clock stops at 4 s, short of the 5 s limit, not a second more per
// poll.
func TestDriveNodeBelowHoldsClock(t *testing.T) {
	d, c := commandedChild(t, 0)
	start := c.Now()
	polls := 0
	took := d.driveNodeBelow("the command's end", 5*time.Second, func() bool {
		if c.Since(start) >= 4*time.Second {
			polls++
		}
		return polls >= 5
	})
	if moved := c.Since(start); took != 4*time.Second || moved != 4*time.Second {
		t.Errorf("driveNodeBelow = %v and the child's clock moved %v, want 4s, short of the 5s limit", took, moved)
	}
}
