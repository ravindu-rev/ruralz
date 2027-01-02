// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore/postcommit"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// testToken is the admin operator token of the test Nodes.
//
//nolint:gosec // G101: a test canary, not a credential.
const testToken = "Zm9vYmFyYmF6cXV4cXV1eGNvcmdlZ3JhdWx0"

// testPID is the process ID the test Nodes take.
const testPID = 4242

// epoch is where the fake process clocks start.
func epoch() time.Time { return time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC) }

// syncBuffer is a bytes.Buffer safe for a Node's concurrent writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lockedSource is a rand.Source safe for the Node's concurrent draws.
type lockedSource struct {
	mu  sync.Mutex
	src rand.Source
}

func (s *lockedSource) Uint64() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.src.Uint64()
}

// testProcess returns the process of a test Node: the fake clock clk, the
// real clock for socket deadlines, the environment env and a seeded
// random source; it registers no signal and leaves the library globals
// alone.
func testProcess(clk clock.Clock, env map[string]string) process {
	return process{
		clock: func() (clock.Clock, error) { return clk, nil },
		wall:  clock.Real(),
		lookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
		variables: func() subst.Source { return subst.Map{} },
		pid:       testPID,
		fileLimit: func() (uint64, bool) { return 1 << 20, true },
		rand:      &lockedSource{src: rand.NewPCG(1, 2)},
	}
}

// writeFile writes data to path, mode 0600.
func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
}

func TestRunRefusesStart(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "ruralz.yaml")
	writeFile(t, bundle, "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec: {}\n")
	notDir := filepath.Join(dir, "file")
	writeFile(t, notDir, "x")
	revoked := filepath.Join(dir, "revoked.json")
	writeFile(t, revoked, `{"entries":[{"item":{"type":"jwt","issuer":"https://idp.example","exp":"2026-03-01T13:00:00Z"}}]}`)
	base := func(kv ...string) map[string]string {
		env := map[string]string{setting.EnvConfig: bundle, setting.EnvDataDir: filepath.Join(t.TempDir(), "data")}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "" {
				delete(env, kv[i])
				continue
			}
			env[kv[i]] = kv[i+1]
		}
		return env
	}
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want []string
	}{
		{"argument", []string{"--config"}, base(), []string{"accepts no arguments", "usage: ruralzd"}},
		{"no configuration source", nil, base(setting.EnvConfig, ""), []string{setting.EnvConfig}},
		{"invalid log level", nil, base(setting.EnvLogLevel, "loud"), []string{setting.EnvLogLevel}},
		{"invalid bind loopback", nil, base(setting.EnvBindLoopback, "yes"), []string{setting.EnvBindLoopback}},
		{"invalid region", nil, base(setting.EnvRegion, "EU"), []string{setting.EnvRegion, `region must be 1 to 63 characters from [a-z0-9-], got "EU"`}},
		{"data directory is a file", nil, base(setting.EnvDataDir, notDir), []string{setting.EnvDataDir}},
		{"admin token file missing", nil, base(setting.EnvAdminTokenFile, filepath.Join(dir, "absent")), []string{"admin credentials"}},
		{"admin token too short", nil, base(setting.EnvAdminTokenFile, writeToken(t, dir, "short")), []string{"admin credentials"}},
		{"revocation file missing", nil, base(setting.EnvRevocationFile, filepath.Join(dir, "absent.json")), []string{setting.EnvRevocationFile, "unusable revocation file"}},
		{"revocation file invalid", nil, base(setting.EnvRevocationFile, revoked), []string{setting.EnvRevocationFile, "entries[0]", "jti"}},
		{"no identity and no Enrollment token file", nil, base(setting.EnvConfig, "ruralz-control://127.0.0.1:8091"), []string{setting.EnvEnrollmentTokenFile, setting.ErrNoIdentity.Error()}},
		{"trust policy file in Control mode", nil, base(setting.EnvConfig, "ruralz-control://127.0.0.1:8091", setting.EnvTrustPolicyFile, filepath.Join(dir, "trust.yaml")), []string{setting.EnvTrustPolicyFile}},
		{"a second address before its track is served", nil, base(setting.EnvConfig, "ruralz-control://127.0.0.1:8091,127.0.0.2:8091"), []string{setting.EnvConfig, "a second ruralz-control:// address is Planned (M4: Multi-region) and not in this build"}},
		{"invalid test messages", nil, base(setting.EnvBindLoopback, "true", setting.EnvTestMessages, "yes"), []string{setting.EnvTestMessages, setting.ErrBool.Error()}},
		{"test messages on every interface", nil, base(setting.EnvTestMessages, "true"), []string{setting.EnvTestMessages, setting.ErrTestMessagesLoopback.Error()}},
		{"test messages in Control mode", nil, base(setting.EnvBindLoopback, "true", setting.EnvTestMessages, "true", setting.EnvConfig, "ruralz-control://127.0.0.1:8091"), []string{setting.EnvTestMessages, setting.ErrTestMessagesSource.Error()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr syncBuffer
			code := run(t.Context(), tt.args, &stdout, &stderr, testProcess(clocktest.New(epoch()), tt.env))
			if code != ExitUsage {
				t.Errorf("run() = %d, want %d; stderr:\n%s", code, ExitUsage, stderr.String())
			}
			for _, w := range tt.want {
				if !strings.Contains(stderr.String(), w) {
					t.Errorf("stderr does not name %q:\n%s", w, stderr.String())
				}
			}
		})
	}
}

// TestUsageTagsWhatIsPlanned: the usage text says of a second address of Ruralz
// Control and of RURALZ_TEST_MESSAGES that they are planned, each for as long as
// this build does not serve it.
func TestUsageTagsWhatIsPlanned(t *testing.T) {
	var usage strings.Builder
	if code := run(t.Context(), []string{"-h"}, io.Discard, &usage, testProcess(clocktest.New(epoch()), nil)); code != ExitUsage {
		t.Fatalf("run(-h) = %d, want %d", code, ExitUsage)
	}
	for name, i := range map[string]milestone.Item{"a second address": secondAddress(), setting.EnvTestMessages: testMessages()} {
		if tagged, serves := strings.Contains(usage.String(), i.Tag()), milestone.Current().Serves(i); tagged == serves {
			t.Errorf("the usage text holds the tag %q: %v; this build serves %s: %v", i.Tag(), tagged, name, serves)
		}
	}
}

// writeToken writes an admin token file holding tok and returns its path.
func writeToken(t *testing.T, dir, tok string) string {
	t.Helper()
	p := filepath.Join(dir, "token-"+tok)
	writeFile(t, p, tok+"\n")
	return p
}

// TestOptionsProcess: the zero Options are the process of the ruralzd
// binary, and each field replaces its own part of it.
func TestOptionsProcess(t *testing.T) {
	p := Options{}.process()
	if p.signals == nil || !p.libraryErrors || p.pid != os.Getpid() || p.hosts != nil {
		t.Errorf("the process of the zero Options: signals %v, library errors %v, pid %d, hosts %v; want true, true, %d and none", p.signals != nil, p.libraryErrors, p.pid, p.hosts, os.Getpid())
	}
	if p.files == nil || p.setMemoryLimit == nil {
		t.Errorf("the process of the zero Options reads its cgroups %v and sets the Go memory limit %v, want both", p.files != nil, p.setMemoryLimit != nil)
	}
	t.Setenv("RURALZ_TEST_OPTIONS", "the process's")
	if v, ok := p.lookupEnv("RURALZ_TEST_OPTIONS"); !ok || v != "the process's" {
		t.Errorf("lookupEnv of the zero Options = %q, %v; want the process environment's value", v, ok)
	}

	t.Setenv("OTEL_SERVICE_NAME", "from-the-environment")
	fake, roots := clocktest.New(epoch()), x509.NewCertPool()
	p = Options{
		Clock:     fake,
		LookupEnv: func(name string) (string, bool) { return "of " + name, name == "ORDERS_ADDR" },
		Hosts:     []string{"127.0.0.7"},
		RootCAs:   roots,
		Embedded:  true,
	}.process()
	if clk, err := p.clock(); err != nil || clk != clock.Clock(fake) {
		t.Errorf("clock = %v, %v; want the one of Options", clk, err)
	}
	if p.signals != nil || p.libraryErrors || p.setMemoryLimit != nil {
		t.Errorf("an embedded Node registers signals %v and library errors %v and sets the Go memory limit %v, want none of them", p.signals != nil, p.libraryErrors, p.setMemoryLimit != nil)
	}
	if !slices.Equal(p.hosts, []string{"127.0.0.7"}) {
		t.Errorf("hosts = %v, want 127.0.0.7", p.hosts)
	}
	if p.roots != roots {
		t.Error("the Node does not verify what it calls against the root CAs of Options")
	}
	vars := p.variables()
	for name, want := range map[string]bool{"ORDERS_ADDR": true, "RURALZ_TEST_OPTIONS": false} {
		if v, ok := p.lookupEnv(name); ok != want || (want && v != "of "+name) {
			t.Errorf("lookupEnv(%s) = %q, %v; want set %v", name, v, ok, want)
		}
		if v, ok := vars.Lookup(name); ok != want || (want && v != "of "+name) {
			t.Errorf("the ${VAR} value of %s = %q, %v; want set %v", name, v, ok, want)
		}
	}
	if v, ok := os.LookupEnv("OTEL_SERVICE_NAME"); ok {
		t.Errorf("OTEL_SERVICE_NAME = %q is still in the process environment, where the OpenTelemetry constructors read it", v)
	}
}

// TestRunAnswersAnArgument: any argument gets the usage text and exit 2 from every build and
// in every environment, before the Node takes anything from its process: a controllable-clock
// build without its command socket, which reads no setting, and a Node that could start alike.
func TestRunAnswersAnArgument(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "ruralz.yaml")
	writeFile(t, bundle, "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec: {}\n")
	p := testProcess(nil, map[string]string{setting.EnvConfig: bundle, setting.EnvDataDir: t.TempDir(), setting.EnvLogLevel: "loud"})
	p.clock = func() (clock.Clock, error) {
		t.Error("run opened the process clock")
		return nil, clock.ErrNoCommandDescriptor
	}
	p.variables = func() subst.Source { t.Error("run read the environment"); return subst.Map{} }
	p.lookupEnv = func(name string) (string, bool) { t.Errorf("run read %s", name); return "", false }
	for _, args := range [][]string{{"--help"}, {"-h"}, {"run", "--config", "x"}} {
		var stdout, stderr syncBuffer
		code := run(t.Context(), args, &stdout, &stderr, p)
		if want := "ruralzd: ruralzd accepts no arguments or flags (got \"" + args[0] + "\")\n" + setting.Usage; code != ExitUsage || stderr.String() != want || stdout.String() != "" {
			t.Errorf("run(%q) = %d, want %d; stdout %q; stderr\n%s\nwant\n%s", args, code, ExitUsage, stdout.String(), stderr.String(), want)
		}
	}
}

func TestRunClockErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code int
		want string
	}{
		{"test build without clock commands", clock.ErrNoCommandDescriptor, ExitUsage, "runs only under the test harness"},
		{"wrapped missing descriptor", fmt.Errorf("start: %w", clock.ErrNoCommandDescriptor), ExitUsage, "runs only under the test harness"},
		{"other clock failure", errors.New("clock socket closed"), ExitRuntime, "process clock: clock socket closed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testProcess(nil, map[string]string{})
			opened := false
			p.clock = func() (clock.Clock, error) { return nil, tt.err }
			p.variables = func() subst.Source { opened = true; return subst.Map{} }
			var stdout, stderr syncBuffer
			if code := run(t.Context(), nil, &stdout, &stderr, p); code != tt.code {
				t.Errorf("run() = %d, want %d", code, tt.code)
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want %q", stderr.String(), tt.want)
			}
			if opened {
				t.Error("run read the environment before the process clock")
			}
		})
	}
}

// TestNodeRegion: a Node hands its RURALZ_REGION to every request, whose
// CEL variable region it is, and to the snapshot compiler, which holds the
// allowedRegions of each AIModel against it.
func TestNodeRegion(t *testing.T) {
	rt, err := telemetry.New(telemetry.Options{
		Service: telemetry.ServiceGateway, NodeID: "01JNODE", Version: "0.0.0", Stdout: io.Discard, Clock: clocktest.New(epoch()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Shutdown(context.WithoutCancel(t.Context())) }()
	for _, region := range []string{"eu-central-1", ""} {
		n := &node{rt: rt, s: setting.Settings{Region: region, Zone: "eu-central-1a"}}
		if got := n.compileDeps(nil, nil, nil, compile.ModelDeps{}).Region; got != region {
			t.Errorf("the snapshot compiler of a Node in %q gets the Region %q", region, got)
		}
		x := exchange.NewPool(n.exchangeDeps(nil)).Get()
		x.Begin(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), &exchange.Start{Path: "/"})
		if got := x.Exchange().Vars().Region; got != region {
			t.Errorf("a request of a Node in %q reads the region %q", region, got)
		}
	}
}

// TestNodeModelDeps: the calls to LLM providers take their tokens from the registry that
// the Node's Filters run, which nothing else would refresh, and use its egress guard, its
// identity and its buffer budget; those of a Policy trust the roots of the Node. Without a
// MAC key nothing tags the IDs of the state that a provider stores.
func TestNodeModelDeps(t *testing.T) {
	filters, err := builtintest.New(builtin.Options{Clock: clocktest.New(epoch())})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := egress.ParseAllow("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	n := &node{filters: filters, clk: clocktest.New(epoch()), budget: body.NewBudget(1<<20, nil), nodeID: ulid.ULID{1}, p: process{roots: x509.NewCertPool()}}
	d, err := n.modelDeps(guard)
	if err != nil {
		t.Fatal(err)
	}
	c := d.Credentials
	if c.Registry == nil || !slices.Contains(filters.Components(), filter.Component(c.Registry)) {
		t.Error("the credentials of the AIProviders have no registry that the Node runs")
	}
	if c.Guard != guard || c.NodeID() != n.nodeID.String() || c.Clock != n.clk || d.Budget != n.budget {
		t.Errorf("the calls take %+v of the Node", d)
	}
	if c.TLS == nil || c.TLS.RootCAs != n.p.roots {
		t.Error("the calls of a Policy do not trust the roots of the Node")
	}
	if d.Keeper != nil {
		t.Error("a Node without a MAC key tags stored state")
	}
	n.p.roots = nil
	if d, err := n.modelDeps(guard); err != nil || d.Credentials.TLS != nil {
		t.Errorf("a Node with the system roots gives %+v, %v", d.Credentials.TLS, err)
	}
}

func TestReportSettings(t *testing.T) {
	var b strings.Builder
	reportSettings(&b, errors.Join(errors.New("RURALZ_LOG_LEVEL: bad"), fmt.Errorf("x: %w", setting.ErrUsage)))
	got := b.String()
	if !strings.HasPrefix(got, "ruralzd: RURALZ_LOG_LEVEL: bad\nruralzd: x: ") || !strings.HasSuffix(got, setting.Usage) {
		t.Errorf("reportSettings() wrote %q", got)
	}
	b.Reset()
	reportSettings(&b, errors.New("RURALZ_ZONE: bad"))
	if got := b.String(); got != "ruralzd: RURALZ_ZONE: bad\n" {
		t.Errorf("reportSettings() wrote %q without a usage error, want one line", got)
	}
}

// TestLastWritesEndWithinTheirShare: what the post-commit queue cannot write at a Drain is
// dropped and counted before the time of the State Store is over, so the last telemetry of
// the Node tells of it (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain
// timeline defaults").
func TestLastWritesEndWithinTheirShare(t *testing.T) {
	if flush := postcommit.DefaultLimits().Flush; flush != 1900*time.Millisecond || flush >= drain.StoreBound {
		t.Errorf("the queue flushes for %v of the %v of the State Store, want 1.9 s", flush, drain.StoreBound)
	}
	if left := drain.FlushBound - drain.EndBound - drain.StoreBound; left != time.Second {
		t.Errorf("telemetry has %v of its own, want 1 s", left)
	}
}

func TestSupervisor(t *testing.T) {
	tests := []struct {
		name     string
		start    func(s *supervisor)
		stop     bool
		wantFail string
	}{
		{"part returns before stop", func(s *supervisor) {
			s.goRun("retirer", func(context.Context) error { return nil })
		}, false, "retirer: returned before the Node stopped it"},
		{"part fails before stop", func(s *supervisor) {
			s.goRun("watchdog", func(context.Context) error { return errors.New("boom") })
		}, false, "watchdog: boom"},
		{"part panics", func(s *supervisor) {
			s.goRun("activation loop", func(context.Context) error { panic("bad state") })
		}, false, "activation loop: panicked with a value of type string"},
		{"part ended by the stop", func(s *supervisor) {
			s.goRun("retirer", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		}, true, ""},
		{"function returns", func(s *supervisor) {
			s.goFunc("boot", func(context.Context) {})
		}, false, ""},
		{"function panics", func(s *supervisor) {
			s.goFunc("boot", func(context.Context) { panic(errors.New("nil map")) })
		}, false, "boot: panicked with a value of type *errors.errorString"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			var mu sync.Mutex
			var fails []string
			var logs syncBuffer
			s := newSupervisor(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), func(err error) {
				mu.Lock()
				defer mu.Unlock()
				fails = append(fails, err.Error())
			})
			tt.start(s)
			if tt.stop {
				cancel()
			}
			if err := s.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			cancel()
			mu.Lock()
			defer mu.Unlock()
			switch {
			case tt.wantFail == "" && len(fails) > 0:
				t.Errorf("fail(%q), want none", fails)
			case tt.wantFail != "" && (len(fails) != 1 || fails[0] != tt.wantFail):
				t.Errorf("fail(%q), want %q", fails, tt.wantFail)
			case tt.wantFail != "" && !strings.Contains(logs.String(), `"level":"ERROR"`):
				t.Errorf("no error record:\n%s", logs.String())
			}
		})
	}
}

// TestSupervisorReportsAPanicOnce: wherever a panic of a part happened, in a
// goroutine that the part started, in a call of it or in a goroutine that the
// supervisor did not start, it is logged once, with the stack of its place and
// without its value, which may hold a part of a request or a secret, and fails the
// Node once.
func TestSupervisorReportsAPanicOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(s *supervisor)
	}{
		{"in a goroutine of the part", func(s *supervisor) {
			s.goRun("part", func(ctx context.Context) error {
				work, ctx := goroutine.NewGroup(ctx)
				defer work.Stop()
				work.Go(func() { <-ctx.Done() })
				work.Go(goroutinetest.Panic)
				work.Watch(ctx)
				return nil
			})
		}},
		{"in a call", func(s *supervisor) {
			if s.do("part", goroutinetest.Panic) {
				t.Error("do reports that the function returned")
			}
		}},
		{"in a goroutine elsewhere", func(s *supervisor) {
			heard := make(chan struct{})
			goroutine.Go(goroutinetest.Panic, func(f goroutine.Fault) {
				defer close(heard)
				s.faulted("part")(f)
			})
			<-heard
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fails := make(chan error, 2)
			var logs syncBuffer
			s := newSupervisor(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), func(err error) { fails <- err })
			tc.fault(s)
			if err := s.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			close(fails)
			if err := <-fails; err == nil || err.Error() != "part: panicked with a value of type string" {
				t.Errorf("the Node failed with %v, want the panic of the part", err)
			}
			if err := <-fails; err != nil {
				t.Errorf("the Node failed once more with %v", err)
			}
			record := logs.String()
			if strings.Count(record, "\n") != 1 || !strings.Contains(record, `"msg":"a part of the Node panicked","part":"part","panic_type":"string"`) ||
				!strings.Contains(record, goroutinetest.Place) {
				t.Errorf("want one record with the stack of the place, got:\n%s", record)
			}
			goroutinetest.NoValue(t, "the log", record)
		})
	}
}

// TestPanicOfACloser: a part whose close panics as the Node ends keeps none of
// the others from closing; standard error, which outlives the process log, tells
// of it with the stack, and the Node ends with exit 1.
func TestPanicOfACloser(t *testing.T) {
	var stderr syncBuffer
	n := &node{stderr: &stderr}
	var closed []string
	n.onClose("first", func() { closed = append(closed, "first") })
	n.onClose("second", goroutinetest.Panic)
	n.onClose("third", func() { closed = append(closed, "third") })
	if n.close(t.Context()) {
		t.Error("close() reports that every part closed")
	}
	if !slices.Equal(closed, []string{"third", "first"}) {
		t.Errorf("%q closed, want the other two, last added first", closed)
	}
	if text := stderr.String(); !strings.HasPrefix(text, "ruralzd: second: panicked with a value of type string\n") || !strings.Contains(text, goroutinetest.Place) {
		t.Errorf("standard error has %q, want the panic with its stack", text)
	}
	goroutinetest.NoValue(t, "standard error", stderr.String())
	if !n.close(t.Context()) {
		t.Error("a second close() ran something")
	}
}

func TestSupervisorWaitBounded(t *testing.T) {
	s := newSupervisor(t.Context(), slog.New(slog.DiscardHandler), func(error) {})
	release := make(chan struct{})
	s.goFunc("stuck", func(context.Context) { <-release })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("wait() = %v, want context.Canceled", err)
	}
	close(release)
	if err := s.wait(t.Context()); err != nil {
		t.Errorf("wait() = %v after the goroutine ended", err)
	}
}

// TestSupervisorStartsNothingOnceAwaited: a Drain waits for the parts while
// the boot may still start some; one that comes after the wait began does
// not start, so none outlives the wait.
func TestSupervisorStartsNothingOnceAwaited(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s := newSupervisor(ctx, slog.New(slog.DiscardHandler), func(err error) { t.Errorf("fail(%v)", err) })
	cancel()
	var boot sync.WaitGroup
	boot.Go(func() {
		for range 100 {
			s.goRun("component", func(ctx context.Context) error { return ctx.Err() })
		}
	})
	if err := s.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	boot.Wait()
	started := false
	s.goRun("late", func(ctx context.Context) error { started = true; return ctx.Err() })
	s.goFunc("late", func(context.Context) { started = true })
	if err := s.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if started {
		t.Error("a part started after the wait for the others")
	}
}

// TestSuccessorWatchdog checks the interval a handover successor's
// watchdog runs with once it took the lock: its own when its environment
// enables one, even beside its holder's; else the one its holder's
// accepted carried, as for a child of systemd's ExecReload= helper; none
// when neither gives one, as from a holder without a watchdog.
func TestSuccessorWatchdog(t *testing.T) {
	tests := []struct {
		name        string
		own, holder time.Duration
		want        time.Duration
		wantFrom    string
	}{
		{"own environment beside the holder's", 6 * time.Second, 30 * time.Second, 6 * time.Second, watchdogFromEnvironment},
		{"own environment alone", 6 * time.Second, 0, 6 * time.Second, watchdogFromEnvironment},
		{"the holder's for a child of ExecReload=", 0, 30 * time.Second, 30 * time.Second, watchdogFromHolder},
		{"neither", 0, 0, 0, watchdogFromHolder},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, from := successorWatchdog(tt.own, tt.holder)
			if got != tt.want || from != tt.wantFrom {
				t.Errorf("successorWatchdog(%v, %v) = %v, %q; want %v, %q", tt.own, tt.holder, got, from, tt.want, tt.wantFrom)
			}
		})
	}
}

// compiled is a reload.Compiled holding only a snapshot.
type compiled struct{ snap *snapshot.Snapshot }

func (c compiled) Snapshot() *snapshot.Snapshot { return c.snap }
func (compiled) Secrets() secret.Store          { return nil }
func (compiled) Warnings() []compile.Warning    { return nil }
func (compiled) UpstreamConnections() int       { return 0 }
func (compiled) Artifacts() compile.Artifacts   { return compile.Artifacts{} }
func (compiled) Activate()                      {}
func (compiled) Discard()                       {}

func TestBudgetPartSetsTotal(t *testing.T) {
	b := body.NewBudget(body.DefaultMaxBufferedBytes, nil)
	p := budgetPart{budget: b}
	snap := &snapshot.Snapshot{}
	snap.Gateway.Limits.MaxBufferedBytes = 64 << 20
	sw, err := p.Prepare(t.Context(), compiled{snap: snap})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Total(); got != body.DefaultMaxBufferedBytes {
		t.Errorf("Prepare changed the total to %d", got)
	}
	sw.Abort()
	if got := b.Total(); got != body.DefaultMaxBufferedBytes {
		t.Errorf("Abort changed the total to %d", got)
	}
	if err := sw.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := b.Total(); got != 64<<20 {
		t.Errorf("Total() = %d after Commit, want %d", got, 64<<20)
	}
}
