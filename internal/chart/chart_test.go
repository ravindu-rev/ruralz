// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// epoch is when the tests start.
func epoch() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// output is a buffer a command writes while its test reads.
type output struct {
	mu      sync.Mutex
	b       bytes.Buffer
	written chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.written != nil {
		close(o.written)
		o.written = nil
	}
	return o.b.Write(p)
}

// next returns the text written so far and a channel closed at the next
// write.
func (o *output) next() (string, <-chan struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.written == nil {
		o.written = make(chan struct{})
	}
	return o.b.String(), o.written
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// command is a command that runs beside its test.
type command struct {
	t      *testing.T
	stop   context.CancelFunc
	done   chan int
	stdout *output
	stderr *output
}

// start runs the command args name in env. One that still runs at the end of the test is
// stopped and has ended before the directories of its pod go, since it writes to them until then.
func start(t *testing.T, env environment, args ...string) *command {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	c := &command{t: t, stop: cancel, done: make(chan int, 1), stdout: &output{}, stderr: &output{}}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		c.done <- run(ctx, args, c.stdout, c.stderr, env)
	}()
	t.Cleanup(func() {
		cancel()
		<-ended
	})
	return c
}

// wait returns the command's exit code once it ended.
func (c *command) wait() int {
	c.t.Helper()
	select {
	case code := <-c.done:
		return code
	case <-c.t.Context().Done():
		c.t.Fatalf("the command did not end; its log:\n%s%s", c.stdout, c.stderr)
		return -1
	}
}

// ends checks the command's exit code.
func (c *command) ends(want int) {
	c.t.Helper()
	if code := c.wait(); code != want {
		c.t.Errorf("the exit code is %d, want %d; the log:\n%s%s", code, want, c.stdout, c.stderr)
	}
}

// logs waits until the command logged text: a worker writes the log, some
// time after the command went on.
func (c *command) logs(text string) {
	c.t.Helper()
	for {
		log, written := c.stdout.next()
		if strings.Contains(log, text) {
			return
		}
		select {
		case <-written:
		case <-c.t.Context().Done():
			c.t.Fatalf("the command does not log %q; its log:\n%s", text, log)
		}
	}
}

// pod is what the init containers of one ruralz-control pod see: the
// mounted directories, the volume and the environment.
type pod struct {
	t   *testing.T
	clk *clocktest.Fake
	env map[string]string

	marker, state, tokens, files string
	data, config, message        string

	mu     sync.Mutex
	lookup func(host string) ([]netip.Addr, error)
	dial   func(address string) (net.Conn, error)
	dialed []string
}

// newPod returns the pod named name with an empty volume, no optional
// object and no other replica.
func newPod(t *testing.T, name string) *pod {
	t.Helper()
	root := t.TempDir()
	p := &pod{
		t: t, clk: clocktest.New(epoch()),
		marker: filepath.Join(root, "installed"), state: filepath.Join(root, "state"), tokens: filepath.Join(root, "join"),
		files: filepath.Join(root, "files"), data: filepath.Join(root, "data"),
		config: filepath.Join(root, "ruralz-control.json"), message: filepath.Join(root, "termination-log"),
		lookup: func(string) ([]netip.Addr, error) { return nil, &net.DNSError{Err: "no such host", IsNotFound: true} },
		dial:   func(string) (net.Conn, error) { return nil, refusedDial() },
	}
	for _, d := range []string{p.marker, p.state, p.tokens, p.files} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	p.write(p.message, "")
	p.write(p.config, "{}")
	p.env = map[string]string{
		envPodName: name, envPodUID: "uid-" + name, envPodIPs: "10.0.0.1", envConfig: p.config, envDataDir: p.data,
		envAdvertise: name + ".peers.edge.svc:8092",
	}
	return p
}

// refusedDial is the error of a dial of a port nothing listens on.
func refusedDial() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
}

// write writes a file.
func (p *pod) write(path, text string) {
	p.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// environment returns the commands' environment.
func (p *pod) environment() environment {
	return environment{
		getenv: func(n string) string { return p.env[n] },
		clock:  p.clk,
		lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.lookup(host)
		},
		dial: func(_ context.Context, _, address string) (net.Conn, error) {
			p.mu.Lock()
			p.dialed = append(p.dialed, address)
			dial := p.dial
			p.mu.Unlock()
			return dial(address)
		},
	}
}

// set changes the network under the lock its users take.
func (p *pod) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// dials returns the addresses dialed so far.
func (p *pod) dials() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.dialed...)
}

// volumeArgs is the command of the pod's first init container.
func (p *pod) volumeArgs() []string {
	return []string{"volume", "--marker", p.marker, "--peers", "peers.edge.svc", "--state", p.state, "--termination-log", p.message}
}

// volume and join start the pod's init containers.
func (p *pod) volume() *command { return start(p.t, p.environment(), p.volumeArgs()...) }

func (p *pod) join() *command {
	return start(p.t, p.environment(), "join", "--tokens", p.tokens, "--state", p.state, "--termination-log", p.message)
}

// report returns the termination message decoded into v.
func (p *pod) report(v any) string {
	p.t.Helper()
	b, err := os.ReadFile(p.message)
	if err != nil {
		p.t.Fatal(err)
	}
	if len(b) == 0 {
		return ""
	}
	if err := json.Unmarshal(b, v); err != nil || bytes.ContainsRune(b, '\n') {
		p.t.Fatalf("the termination message %q is not one line of JSON: %v", b, err)
	}
	return string(b)
}

// asleep waits until the command sleeps for d.
func asleep(t *testing.T, clk *clocktest.Fake, d time.Duration) {
	t.Helper()
	if err := clk.BlockUntilDue(t.Context(), clk.Now().Add(d)); err != nil {
		t.Fatalf("the command does not sleep for %v: %v", d, err)
	}
}

// TestRunUsage: an unknown command, flag or log level, a missing flag or
// variable and a malformed one end with the usage exit code, before
// anything is done.
func TestRunUsage(t *testing.T) {
	volume := []string{"volume", "--marker", "/m", "--peers", "p", "--state", "/s"}
	join := []string{"join", "--tokens", "/t", "--state", "/s"}
	job := []string{
		"--statefulset", "c", "--selector", "a=b", "--labels", "a=b", "--join-secret", "j", "--pins", "p", "--marker", "m",
		"--credential", "/c", "--replacement-secret", "r",
	}
	bootstrap := append(append([]string{"bootstrap"}, job...), "--replicas", "3")
	replace := append(append([]string{"replace"}, job...), "--peers", "p")
	relays := []string{
		"replace-relays", "--statefulset", "c", "--selector", "a=b", "--labels", "a=b", "--join-secret", "j", "--pins", "p", "--credential", "/c",
		"--replacement-secret", "r", "--record", "v", "--advertise", "a:1", "--ca-file", "/ca", "--clusters", "prod", "--home", "https://control.shop.example:8090",
	}
	relay := func(home string) []string { return append(relays[:len(relays)-1:len(relays)-1], home) }
	without := func(flag string) []string {
		i := slices.Index(relays, flag)
		return append(relays[:i:i], relays[i+2:]...)
	}
	env := map[string]string{envPodName: "c-0", envPodUID: "u", envPodIPs: "10.0.0.1", envConfig: "/c.json", envDataDir: "/d", envAdvertise: "a:1"}
	for name, tc := range map[string]struct {
		args   []string
		env    map[string]string
		stderr string
	}{
		"no command":                 {args: nil, stderr: "usage: ruralz-control-kube COMMAND"},
		"unknown command":            {args: []string{"serve"}, stderr: "usage: ruralz-control-kube COMMAND"},
		"unknown log level":          {args: volume, env: map[string]string{envLogLevel: "loud"}, stderr: envLogLevel},
		"unknown flag":               {args: append(volume[:len(volume):len(volume)], "--force"), stderr: "force"},
		"an argument":                {args: append(volume[:len(volume):len(volume)], "now"), stderr: `unexpected argument "now"`},
		"missing flags":              {args: volume[:3], stderr: "--peers, --state needs a value"},
		"volume without a pod name":  {args: volume, env: map[string]string{envPodName: ""}, stderr: "POD_NAME is not set"},
		"volume outside a set":       {args: volume, env: map[string]string{envPodName: "control"}, stderr: "is not the name of a StatefulSet's pod"},
		"volume without addresses":   {args: volume, env: map[string]string{envPodIPs: ""}, stderr: "POD_IPS is not set"},
		"volume with a bad address":  {args: volume, env: map[string]string{envPodIPs: "10.0.0.1,x"}, stderr: "POD_IPS"},
		"volume without a config":    {args: volume, env: map[string]string{envConfig: ""}, stderr: "RURALZ_CONFIG is not set"},
		"volume without a directory": {args: volume, env: map[string]string{envDataDir: ""}, stderr: "RURALZ_DATA_DIR is not set"},
		"join without a UID":         {args: join, env: map[string]string{envPodUID: ""}, stderr: "POD_UID is not set"},
		"join without an address":    {args: join, env: map[string]string{envAdvertise: ""}, stderr: "RURALZ_ADVERTISE is not set"},
		"bootstrap without a flag":   {args: bootstrap[:len(bootstrap)-4], stderr: "--replacement-secret needs a value"},
		"bootstrap of no replica":    {args: append(bootstrap[:len(bootstrap)-1:len(bootstrap)-1], "0"), stderr: "--replicas must be at least 1"},
		"replace without the peers":  {args: replace[:len(replace)-2], stderr: "--peers needs a value"},
		"a malformed label":          {args: append(replace[:len(replace):len(replace)], "--labels", "a=b,c"), stderr: `"c" is not KEY=VALUE`},
		"an unknown role":            {args: append(volume[:len(volume):len(volume)], "--role=voter"), stderr: "want replica or relay"},
		"a role to join as":          {args: append(join[:len(join):len(join)], "--role="), stderr: "want replica or relay"},
		"a relay without a state":    {args: []string{"volume", "--role=relay"}, stderr: "volume: --state needs a value"},
		"a relay without a config":   {args: append(join[:len(join):len(join)], "--role=relay"), env: map[string]string{envConfig: ""}, stderr: "RURALZ_CONFIG is not set"},
		"relays without a Secret":    {args: without("--join-secret"), stderr: "--join-secret needs a value"},
		"relays without Clusters":    {args: without("--clusters"), stderr: "--clusters needs a value"},
		"relays with a marker":       {args: append(relays[:len(relays):len(relays)], "--marker", "m"), stderr: "marker"},
		"relays over cleartext":      {args: relay("http://control.shop.example:8090"), stderr: "--home: want https://HOST or https://HOST:PORT"},
		"relays at a path":           {args: relay("https://control.shop.example/api"), stderr: "--home: want https://HOST or https://HOST:PORT"},
		"cleanup without a flag":     {args: []string{"cleanup", "--service", "edge/webhook"}, stderr: "--definitions needs a value"},
		"cleanup of no Service":      {args: []string{"cleanup", "--service", "webhook", "--definitions", "d"}, stderr: `--service: "webhook" is not NAMESPACE/NAME`},
		"cleanup without a Service":  {args: []string{"cleanup", "--service", "edge/", "--definitions", "d"}, stderr: `--service: "edge/" is not NAMESPACE/NAME`},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr output
			code := run(t.Context(), tc.args, &stdout, &stderr, environment{clock: clocktest.New(epoch()), getenv: func(n string) string {
				if v, ok := tc.env[n]; ok {
					return v
				}
				return env[n]
			}})
			if code != ExitUsage || !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("exit code %d, stderr %q; want %d and %q", code, stderr.String(), ExitUsage, tc.stderr)
			}
			if stdout.String() != "" {
				t.Errorf("a usage error logged %q", stdout.String())
			}
		})
	}
}

// TestRunOutsideKubernetes: a Job outside a pod fails and says so in its
// log.
func TestRunOutsideKubernetes(t *testing.T) {
	var stdout, stderr output
	env := environment{clock: clocktest.New(epoch()), getenv: func(string) string { return "" }}
	env.kube.LookupEnv = func(string) (string, bool) { return "", false }
	code := run(t.Context(), []string{
		"replace", "--statefulset", "c", "--selector", "a=b", "--labels", "a=b", "--join-secret", "j", "--pins", "p", "--marker", "m",
		"--credential", "/c", "--replacement-secret", "r", "--peers", "p",
	}, &stdout, &stderr, env)
	if code != ExitFailure || !strings.Contains(stdout.String(), "not running in a Kubernetes Pod") || stderr.String() != "" {
		t.Errorf("exit code %d, log %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

// brokenOutput is a standard output whose writes panic.
type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) {
	goroutinetest.Panic()
	return 0, nil
}

// TestCommandFault: a command that panics is one that failed, with the type and the
// stack of the panic in its log. A panic of the worker of the log ends the command that
// runs, and a panic before the log starts ends it at once: both go to stderr. Neither
// has the value of the panic, which may hold a part of a secret.
func TestCommandFault(t *testing.T) {
	t.Run("the command", func(t *testing.T) {
		p := newPod(t, "control-0")
		p.lookup = func(string) ([]netip.Addr, error) {
			goroutinetest.Panic()
			return nil, nil
		}
		c := p.volume()
		c.ends(ExitFailure)
		for _, want := range []string{`"msg":"command failed"`, `"error":"panicked with a value of type string"`, `"panic_type":"string"`, goroutinetest.Place} {
			if got := strings.Count(c.stdout.String(), want); got != 1 {
				t.Errorf("the log holds %s %d times, want once:\n%s", want, got, c.stdout)
			}
		}
		goroutinetest.NoValue(t, "the log", c.stdout.String())
		if got := c.stderr.String(); got != "" {
			t.Errorf("stderr is %q, want nothing beside the log", got)
		}
	})

	t.Run("the worker of the log", func(t *testing.T) {
		p := newPod(t, "control-0")
		// The command logs that it waits for this file, and waits.
		config, err := json.Marshal(map[string]string{"keyEncryptionKeyFile": filepath.Join(p.files, "key")})
		if err != nil {
			t.Fatal(err)
		}
		p.write(p.config, string(config))
		var stderr output
		code := ExitOK
		ended := goroutinetest.Run(t, "the command", func() {
			code = run(t.Context(), p.volumeArgs(), brokenOutput{}, &stderr, p.environment())
		})
		if fault := ended(); fault != nil {
			t.Fatalf("the panic went on outside the command: %v", fault)
		}
		got := stderr.String()
		if code != ExitFailure || strings.Count(got, "ruralz-control-kube: panicked with a value of type string\n") != 1 || !strings.Contains(got, goroutinetest.Place) {
			t.Errorf("exit code %d, stderr %q; want %d and the panic with its stack, once", code, got, ExitFailure)
		}
		goroutinetest.NoValue(t, "stderr", got)
	})

	t.Run("before the log", func(t *testing.T) {
		p := newPod(t, "control-0")
		env := p.environment()
		env.getenv = func(string) string {
			goroutinetest.Panic()
			return ""
		}
		c := start(t, env, p.volumeArgs()...)
		c.ends(ExitFailure)
		if got := c.stderr.String(); !strings.Contains(got, goroutinetest.Place) || c.stdout.String() != "" {
			t.Errorf("stderr %q, log %q; want the stack of the panic on stderr", got, c.stdout)
		}
	})
}

// TestRunProcess: Run reads the process's own environment.
func TestRunProcess(t *testing.T) {
	t.Setenv(envPodName, "")
	var stderr bytes.Buffer
	if code := Run(t.Context(), []string{"volume", "--marker", "/m", "--peers", "p", "--state", "/s"}, io.Discard, &stderr); code != ExitUsage || !strings.Contains(stderr.String(), "POD_NAME is not set") {
		t.Errorf("Run = %d, %q", code, stderr.String())
	}
}

// TestOrdinalOf reads the number a StatefulSet gives its pods.
func TestOrdinalOf(t *testing.T) {
	for name, want := range map[string]int{"ruralz-control-0": 0, "a-b-12": 12, "x-1": 1} {
		if got, err := ordinalOf(name); err != nil || got != want {
			t.Errorf("ordinalOf(%q) = %d, %v; want %d", name, got, err, want)
		}
	}
	for _, name := range []string{"", "control", "control-", "control-x", "control-01", "-1", "control-+1", "control-99999999999999999999"} {
		if got, err := ordinalOf(name); err == nil {
			t.Errorf("ordinalOf(%q) = %d, want an error", name, got)
		}
	}
}

// TestBackoff: the delay doubles from retryFirst to retryMax and a stop
// ends it.
func TestBackoff(t *testing.T) {
	clk := clocktest.New(epoch())
	b := &backoff{}
	for _, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		done := make(chan error, 1)
		go func() { done <- b.wait(t.Context(), clk) }()
		asleep(t, clk, want*time.Second)
		clk.Advance(want * time.Second)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.wait(ctx, clk); !errors.Is(err, context.Canceled) {
		t.Errorf("a stopped wait = %v", err)
	}
}
