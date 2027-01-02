// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package control is Ruralz Control, the control plane ruralz-control runs
// (docs/architecture/04-control-plane-and-gitops.md). A replica reads its
// settings from RURALZ_* environment variables and the process
// configuration file RURALZ_CONFIG names, which it reloads on SIGHUP or
// when the file changes. Where GOMEMLIMIT is unset it gives the Go runtime
// 90% of the memory limit of the process's cgroups (internal/cgroup) and logs
// the value. It runs the Control Store, with the CAs the first serve of an
// empty one creates or loads and the renewal of the replicas' certificates:
// over Raft on 8092, where replicas join, or, as controlStore.driver postgres
// has it, in a PostgreSQL database, where a start waits for the database and a
// replica needs no join. Under either driver 8092 serves the regional relays,
// which join there. It serves the REST API on 8090, the Control Stream on 8091
// and port 9902, and, as a replica of the Helm chart whose build serves several
// apiVersions, the conversion webhook on 8093. SIGTERM fails /readyz, sends the
// Nodes to other replicas, transfers leadership and stops.
//
// On a data directory that it joined with a token for the role relay it is a
// regional relay instead (regional.go), Planned (M4: Multi-region): it serves the
// Nodes of its Clusters on 8091 what the replicas of the home Region feed it, and
// port 9902, and nothing else.
//
// Run is what ruralz-control calls. It is RunWith on the real machine, so
// test/integration/control, which runs several replicas in one process
// with a clock, listeners and registry roots of its own (Options), runs
// what the binary runs.
package control

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/sockbuf"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

// Exit codes of ruralz-control; they never change once released.
const (
	// ExitOK is a clean stop.
	ExitOK = 0
	// ExitFailure is a replica that failed or halted while serving.
	ExitFailure = 1
	// ExitRefused is a configuration or start refusal: an invalid process
	// configuration file or setting, an argument, a missing
	// RURALZ_ADVERTISE on a first serve, a data directory that does not
	// match it or belongs to what this release does not serve, a port another
	// process holds, or a Control Store that halts before the replica serves
	// from it.
	ExitRefused = 2
)

// Process settings of ruralz-control (docs/_meta/foundation-pack.md
// section 2), which takes no flags or arguments. The admin settings
// RURALZ_ADMIN_TOKEN_FILE, RURALZ_ADMIN_METRICS_TOKEN_FILE and
// RURALZ_ADMIN_TLS_DIR are internal/adminauth's.
const (
	EnvConfig       = "RURALZ_CONFIG"
	EnvDataDir      = "RURALZ_DATA_DIR"
	EnvLogLevel     = "RURALZ_LOG_LEVEL"
	EnvAdvertise    = "RURALZ_ADVERTISE"
	EnvBindLoopback = "RURALZ_BIND_LOOPBACK"
)

// Ports of a replica (docs/_meta/foundation-pack.md section 2). A regional relay
// has PortStream and PortAdmin alone.
const (
	PortAPI     = 8090
	PortStream  = 8091
	PortPeer    = 8092
	PortWebhook = conversion.Port
	PortAdmin   = 9902
)

// DefaultReloadInterval is how often a replica checks its process
// configuration file for a change.
const DefaultReloadInterval = time.Second

// settings are the process settings of one start.
type settings struct {
	configFile string
	dataDir    string
	level      slog.Level
	advertise  string
	loopback   bool
	admin      adminauth.Settings
}

// refusal is a start refusal, exit 2.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

// refuse wraps a start refusal.
func refuse(format string, args ...any) error { return &refusal{err: fmt.Errorf(format, args...)} }

// exitOf returns the exit code of a start error.
func exitOf(err error) int {
	var r *refusal
	if errors.As(err, &r) {
		return ExitRefused
	}
	return ExitFailure
}

// loadSettings reads the process settings.
func loadSettings(getenv func(string) string) (settings, error) {
	s := settings{configFile: getenv(EnvConfig), dataDir: getenv(EnvDataDir), advertise: getenv(EnvAdvertise)}
	if s.configFile == "" {
		return settings{}, refuse("%s names no process configuration file", EnvConfig)
	}
	if s.dataDir == "" {
		s.dataDir = nodedir.DefaultRoot
	}
	level, err := logsink.ParseLevel(getenv(EnvLogLevel))
	if err != nil {
		return settings{}, refuse("%s: %w", EnvLogLevel, err)
	}
	s.level = level
	switch v := getenv(EnvBindLoopback); v {
	case "", "false":
	case "true":
		s.loopback = true
	default:
		return settings{}, refuse("%s must be true or false, got %q", EnvBindLoopback, v)
	}
	if s.admin, err = adminauth.LoadSettings(getenv); err != nil {
		return settings{}, refuse("admin settings: %w", err)
	}
	return s, nil
}

// Options are the process's dependencies; the zero value is the real
// machine, with one replica in the process.
type Options struct {
	// Getenv reads the process settings; nil is os.Getenv.
	Getenv func(string) string
	// Clock runs the Control Store's times, certificate renewal and the
	// configuration checks; nil is clock.Real().
	Clock clock.Clock
	// Listen binds a replica port; nil binds it on every interface, or on
	// 127.0.0.1 with RURALZ_BIND_LOOPBACK=true.
	Listen func(ctx context.Context, port int, loopback bool) (net.Listener, error)
	// Notify and StopNotify register the process signals; nil is
	// os/signal.
	Notify     func(c chan<- os.Signal, sig ...os.Signal)
	StopNotify func(c chan<- os.Signal)
	// ReloadInterval is how often the configuration file is checked; zero
	// is DefaultReloadInterval.
	ReloadInterval time.Duration
	// Raft adjusts the Control Store configuration before it opens, such
	// as tests shortening raft's timing.
	Raft func(*raft.Config)
	// Postgres is Raft for the postgres driver.
	Postgres func(*postgres.Config)
	// Relay is Raft for a regional relay.
	Relay func(*regional.StoreConfig)
	// Stream wraps the handler of 8091, below TLS, for a test that watches
	// or faults what Nodes and the replica exchange; nil serves it as it
	// is.
	Stream func(http.Handler) http.Handler
	// Embedded marks a replica that shares its process with others: it
	// leaves alone what the whole process has one of. That is the memory limit
	// of the Go runtime and hashicorp/raft's metric sink, a library global that
	// every raft of the process reports to, so its
	// ruralz_control_raft_commit_duration_seconds counts no commit.
	Embedded bool
	// PasswordIterations replaces access.DefaultIterations, the PBKDF2
	// iteration count of new passwords, for a test that signs many people
	// in; zero keeps it.
	PasswordIterations int
	// ServiceAccountDir replaces kube.ServiceAccountDir, the service
	// account of the replica's Pod (tests).
	ServiceAccountDir string
	// RegistryCAs verify the certificates of registries[]; nil uses the
	// system roots.
	RegistryCAs *x509.CertPool
	// Dial reaches the Services of the Kubernetes cluster the replica runs
	// in; nil is a net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Serving is what the replica serves of the roadmap's apiVersions, kinds
	// and Policy types; nil is milestone.Current().
	Serving *milestone.Serving
	// Releases are builder.Options.Releases, for a test that upgrades to a
	// release that is not made yet; nil is those up to this one.
	Releases []builder.Release
	// ObjectVersions are the versions in which the replica reads the objects of
	// a Kubernetes cluster, such as v1beta1, for a test of a release that reads
	// them in one alone; nil is every one that it converts.
	ObjectVersions []string

	// files replaces the root directory of the process, which has the files of
	// its cgroups, and setMemoryLimit debug.SetMemoryLimit (tests).
	files          fs.FS
	setMemoryLimit func(int64) int64
	// fileLimit replaces fdlimit.Limit (tests).
	fileLimit func() (uint64, bool)
	// ceilings replaces ceilingOf (tests).
	ceilings func(port int) ceiling
	// store returns what a replica uses in place of the Control Store that it
	// opened (tests).
	store func(controlstore.Replica) controlstore.Replica
}

// getenv returns the configured settings reader.
func (o Options) getenv() func(string) string {
	if o.Getenv == nil {
		return os.Getenv
	}
	return o.Getenv
}

// memory returns the root directory of the process and what sets the memory limit
// of its Go runtime, nil for a replica that shares the process.
func (o Options) memory() (fs.FS, func(int64) int64) {
	files, set := o.files, o.setMemoryLimit
	if files == nil {
		files = os.DirFS("/")
	}
	if set == nil {
		set = debug.SetMemoryLimit
	}
	if o.Embedded {
		set = nil
	}
	return files, set
}

// clock returns the configured clock.
func (o Options) clock() clock.Clock {
	if o.Clock == nil {
		return clock.Real()
	}
	return o.Clock
}

// ceiling returns the ceiling of a port.
func (o Options) ceiling(port int) ceiling {
	if o.ceilings == nil {
		return ceilingOf(port)
	}
	return o.ceilings(port)
}

// listen binds a port.
func (o Options) listen(ctx context.Context, port int, loopback bool) (net.Listener, error) {
	if o.Listen != nil {
		return o.Listen(ctx, port, loopback)
	}
	host := ""
	if loopback {
		host = "127.0.0.1"
	}
	lc := listenConfig(port)
	return lc.Listen(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// listenConfig returns how a port is bound. Anybody may connect to 8090, 8091, 8093
// and 9902, so the kernel holds little for each connection there (internal/sockbuf).
// Only replicas and regional relays get past the handshake of 8092, over which a
// follower takes the whole Control Store at once, and a relay its part of it.
func listenConfig(port int) net.ListenConfig {
	var lc net.ListenConfig
	if port != PortPeer {
		lc.Control = sockbuf.Control
		// The bounds are those of TCP sockets, which multipath TCP passes on in part.
		lc.SetMultipathTCP(false)
	}
	return lc
}

// serving returns what the replica serves.
func (o Options) serving() milestone.Serving {
	if o.Serving == nil {
		return milestone.Current()
	}
	return *o.Serving
}

// reloadInterval returns the configuration check interval.
func (o Options) reloadInterval() time.Duration {
	if o.ReloadInterval <= 0 {
		return DefaultReloadInterval
	}
	return o.ReloadInterval
}

// stream wraps the handler of 8091.
func (o Options) stream(h http.Handler) http.Handler {
	if o.Stream == nil {
		return h
	}
	return o.Stream(h)
}

// Run starts a Ruralz Control replica and returns the process exit code
// once it stops: ExitOK after SIGTERM or SIGINT, ExitRefused when it
// refuses to start, ExitFailure when it fails while serving. The end of
// ctx stops it as SIGTERM does.
//
// It takes the process clock first (clock.Process), before anything opens a
// descriptor or reads the time. A controllable-clock test build started
// without the harness's command socket ends with ExitRefused, and one whose
// command stream ends before its start with ExitFailure
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope").
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runOnClock(ctx, args, stdout, stderr, clock.Process)
}

// runOnClock is Run on the clock that process returns.
func runOnClock(ctx context.Context, args []string, stdout, stderr io.Writer, process func() (clock.Clock, error)) int {
	clk, err := process()
	if err != nil {
		if errors.Is(err, clock.ErrNoCommandDescriptor) {
			_, _ = fmt.Fprintf(stderr, "ruralz-control: %v: this controllable-clock test build runs only under the test harness\n", err)
			return ExitRefused
		}
		_, _ = fmt.Fprintf(stderr, "ruralz-control: process clock: %v\n", err)
		return ExitFailure
	}
	return RunWith(ctx, args, stdout, stderr, Options{Clock: clk})
}

// RunWith is Run with the process's dependencies replaced, for a process
// that runs several replicas.
func RunWith(ctx context.Context, args []string, stdout, stderr io.Writer, o Options) (code int) {
	// A panic of a part stops the replica in order. What comes here is one of the
	// start, which took back what it had started, or one of the last step of a
	// stop, after which no log is left that could tell of it.
	defer goroutine.Catch(func(f goroutine.Fault) {
		_, _ = fmt.Fprintf(stderr, "ruralz-control: %v\n", f)
		code = ExitFailure
	})
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "ruralz-control takes no flags or arguments; its settings are the RURALZ_* environment variables and the %s file\n", EnvConfig)
		return ExitRefused
	}
	// Signals are caught before anything starts, so neither SIGHUP nor
	// an early SIGTERM ends the process by Go's default action.
	sigs, stop := o.signals()
	defer stop()
	r, err := start(ctx, o, stdout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ruralz-control: %v\n", err)
		return exitOf(err)
	}
	return r.serve(ctx, sigs)
}
