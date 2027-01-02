// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package gateway is Ruralz Gateway, the data plane ruralzd runs: Run
// composes one Node from its parts and serves until its Drain ends
// (docs/architecture/03-data-plane.md). It is the L7 root of
// docs/engineering/02-repository-layout-and-conventions.md "Package
// layers": it wires the packages of layers L0 to L6 and injects what an
// import would climb for, such as the admin server's /metrics,
// /config/dump, /debug/snapshots, /debug/upstreams, /debug/event-sources, /tap
// and /test/messages handlers, the openers of the State Store drivers and of the
// clients that publish to message brokers and read from them, the offline Policy
// checks (checks.Table()), the built-in Filter tables and the CEL compiler.
//
// # Start
//
// Run takes the process clock first (clock.Process), before anything
// opens a descriptor: a controllable-clock test build started without its
// command socket exits 2. It then snapshots the environment for ${VAR}
// substitution and removes every OTEL_* variable, reads the RURALZ_*
// process settings (internal/gateway/setting) and refuses start, exit 2,
// on any invalid one, naming each on standard error; it opens the data
// directory (identity/ and lkg/ created 0700) and the Node's node.id, and
// starts the telemetry runtime, whose process logs go to standard output
// as JSON lines. Where GOMEMLIMIT is unset it then gives the Go runtime 90%
// of the memory limit of the process's cgroups (internal/cgroup) and logs the
// value. An admin token file, admin TLS directory or secret root
// it cannot use refuses start too, exit 2, as does a Control-mode Node that
// holds no identity and has no Enrollment token file to get one with.
//
// # Parts
//
// One process holds one instance of each Node-wide part: the secret
// resolver, the configuration pipeline with the CEL compiler and the
// offline checks, the revocation list every auth Filter asks, which a Node
// in file mode reads from RURALZ_REVOCATION_FILE (refusing start, exit 2,
// on a file it cannot use) and a Control-mode Node from its Cluster's
// signed feed, the built-in Filter tables and their Components, the
// State Store manager with the memory and redis openers and the Node's
// RURALZ_ZONE, the Upstream manager, the composition engine, the in-flight
// unit and connection ceilings, the buffer budget, the pool of the requests'
// state and the snapshot compiler, both with the Node's RURALZ_REGION, the
// registry of the long-lived streams and sessions, which a retiring snapshot
// and the Drain ask to end (internal/gateway/stream), the retirer, the
// request handler with the Response Cache replayer, the event sources, whose
// messages it takes as requests (internal/gateway/eventsource), the client
// listeners, the readiness tracker, the admin server and its sockets, the /tap hub,
// Last-Known-Good, the source watcher, the activation loader, sd_notify
// with its watchdog, and the Drain. A Control-mode Node
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream") has
// the Control Stream session (internal/gateway/session) as its source, and
// beside it its identity and trust (internal/gateway/enrollment), the
// published Node count (internal/gateway/nodecount), from which the Rate
// Limits and the State Store manager derive their per-Node bounds, and the
// per-Rollout request counters its Heartbeats report
// (internal/gateway/rollout); its Plugin artifacts come through Ruralz
// Control's pull relay under the Plugin trust policy of its anchor set. An
// Enrollment renames the Node for all of them: telemetry, holder.json, the
// Plugins' Environment namespace and the AWS STS session names follow the
// identity it returns. Socket deadlines the Go runtime enforces
// (connection, response-controller and pre-routing write deadlines) are
// dated on the real clock in every build; every timer, TTL, backoff and
// timeline runs on the process clock
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope"). With RURALZ_BIND_LOOPBACK=true every client listener and the
// admin port bind 127.0.0.1 and, where the host has IPv6, ::1, one socket
// per address (listener.LoopbackHosts). With RURALZ_TEST_MESSAGES=true, which
// ruralz test run sets, the event sources connect to no broker: their messages
// come at /test/messages of the admin port, and the answers there have their
// dead letters (internal/gateway/testmessage). A record at level warn says at
// start that the setting is on.
//
// # Boot
//
// The Drain runs before the Node boots, so a stop signal during the boot
// drains at once: SIGTERM and SIGINT go to it (drain.Notify), SIGHUP to the
// source (source.NotifySIGHUP), until the process ends, and SIGPIPE is
// ignored. The process then
// tries the data-directory lock. The lock holder writes holder.json, binds
// the admin port of the Bundle it boots when that Bundle's Gateway parses,
// else Last-Known-Good's, else 9901 (probe-bound, listening and pinned at
// once, so /healthz and /readyz answer during the boot), records in
// admin.json that it listens there, as each time that a Hot Reload moves the
// port, serves the handover socket, boots by the file-mode order (the source,
// else Last-Known-Good, else not ready), starts its watchdog when its
// environment enables one and sends READY=1 after its first boot attempt,
// ready or not. In Control mode the source is the first Revision the
// Control Stream delivers, awaited for session.BootWait at most: the admin
// port is bound once that wait ended, and a Drain that starts during it
// ends the boot. A process that finds a live lock holder is a handover
// successor (Linux): it binds the admin port of the holder's candidate
// without listening, boots that candidate with its sockets bound and not
// listening, then runs the handover gate (internal/gateway/handover). It
// listens and starts its event sources once the holder accepted it. Once
// it has taken the lock and sent MAINPID=, it records its admin port and
// starts its watchdog, with its own interval when its environment enables
// one, else with the interval its holder's accepted message carried, since
// systemd gives the ExecReload= helper's child none; it then watches the
// source and serves the handover socket in its turn, passing that interval on. In Control mode the
// successor also takes the published Node count from its holder before it
// listens, and dials Ruralz Control only once it holds the lock, with the
// identity its holder left. A refused or lost handover ends the process
// with exit 1. A boot that cannot bind its admin port exits 1.
//
// # Supervision
//
// Every background part runs on a goroutine the Node owns: the telemetry
// runtime, the State Store manager, the listeners, the retirer, the Upstream
// manager, the mirror legs, the secret resolver's poller, the revocation list,
// each Filter Component, the Control Stream session, the activation loop, the
// handover socket and the watchdog. One that returns, or panics, before the
// Node stops it, like an admin server whose Serve fails outside shutdown, is
// logged at error and starts a Drain on the stop-signal timeline that ends with
// exit 1, so the process manager restarts the Node; so does a panic of the boot
// or of what hears the signals. A part starts goroutines of its own with
// internal/goroutine: a panic in one goes on in the part, unless it ends no more
// than a request, a connection or a try (docs/architecture/03-data-plane.md
// "Goroutines"). The watchdog sends WATCHDOG=1 as soon as the admin
// server, the retirer and the activation loop each answered its probe, then
// every half interval while each answered within the interval: the admin
// server's probe is a GET /healthz over the admin socket.
//
// # Stop
//
// Run returns the Drain's exit code (internal/gateway/drain): 0 after a
// stop signal or an accepted handover, 1 after a failed part. The end of
// Run's context counts as a stop signal. The event sources take no further
// message from the start of the Drain on. After its deadline it stops,
// in order, the Filter Components (once the last snapshot retired) and the
// admin server, waits for the event sources, which have left their brokers by
// then, and for the clients of message brokers, each of which closes
// once its last message is confirmed, then stops the State Store manager with
// its post-commit queue, and the telemetry runtime with its final flush, which
// wait 2 s at most for what comes before them; Run then stops every remaining
// goroutine before it returns. A step that panics keeps none of the later ones
// from running and makes the exit code 1; one after the Drain, with which the
// process log ends, writes its panic to standard error as well.
//
// # Several Nodes in one process
//
// Run is RunWith on the process ruralzd runs in, so
// test/integration/control, which runs several Nodes in one process with a
// clock, an environment and addresses of their own (Options), runs what
// the binary runs.
package gateway

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"runtime/debug"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/kafka"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/nats"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Process exit codes of ruralzd (internal/gateway/setting).
const (
	// ExitOK follows a completed Drain after a stop signal or an
	// accepted handover.
	ExitOK = setting.ExitOK
	// ExitRuntime is a fatal runtime error: a part that stopped or panicked,
	// an admin port that cannot be bound, a refused or lost handover.
	ExitRuntime = setting.ExitRuntime
	// ExitUsage refuses start: an argument, an invalid process setting,
	// an unusable data directory, admin credential or secret root, or a
	// controllable-clock test build started without its clock commands.
	ExitUsage = setting.ExitUsage
)

// Run starts a Node from the process's settings and serves until its
// Drain ends, returning the process exit code. args are the command-line
// arguments, of which ruralzd takes none; process logs go to stdout and
// errors before the telemetry runtime starts to stderr. The end of ctx
// starts a Drain as a stop signal does.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return RunWith(ctx, args, stdout, stderr, Options{})
}

// RunWith is Run with what the Node takes from its process replaced, for a
// process that runs several Nodes.
func RunWith(ctx context.Context, args []string, stdout, stderr io.Writer, o Options) int {
	return run(ctx, args, stdout, stderr, o.process())
}

// Options are what a Node takes from its process; the zero value is the
// process of the ruralzd binary, with one Node in it.
type Options struct {
	// Clock is the process clock; nil is clock.Process's.
	Clock clock.Clock
	// LookupEnv reads the environment: the process settings, the ${VAR}
	// values of a file-mode Node, its secrets and the service manager's
	// variables; nil is the process's own.
	LookupEnv func(string) (string, bool)
	// Hosts are the addresses every client listener and the admin port
	// bind, in place of those RURALZ_BIND_LOOPBACK decides. The Nodes of a
	// Cluster serve one Revision, hence the same ports, so on one machine
	// each needs an address of its own.
	Hosts []string
	// RootCAs verify the certificates of the OCI registries, the identity
	// providers, the AWS STS endpoints and, for a Policy, the LLM providers the
	// Node calls; nil is the system roots. A process reads those once, so it
	// cannot give each Node its own through SSL_CERT_FILE.
	RootCAs *x509.CertPool
	// Embedded marks a Node that shares its process with others: it
	// registers no process signal, so the end of its context is what stops
	// it, and leaves alone what the whole process has one of: the
	// OpenTelemetry SDK's error handler and the memory limit of the Go
	// runtime.
	Embedded bool
	// Serving is what the Node serves of the roadmap; nil is what this build
	// serves. A test passes milestone.Preview() to reach the items of the
	// milestone in progress (docs/engineering/03-testing-and-quality-strategy.md
	// "Preview builds").
	Serving *milestone.Serving
}

// lookup is a function that reads variables, as a subst.Source.
type lookup func(string) (string, bool)

// Lookup returns the value of name and whether it is set.
func (l lookup) Lookup(name string) (string, bool) { return l(name) }

// process returns the process o describes.
func (o Options) process() process {
	p := osProcess()
	if o.Clock != nil {
		p.clock = func() (clock.Clock, error) { return o.Clock, nil }
	}
	if o.LookupEnv != nil {
		p.lookupEnv = o.LookupEnv
		p.variables = func() subst.Source {
			// The OpenTelemetry constructors read the real environment
			// whatever the Node's settings come from.
			telemetry.ScrubOTELEnvironment()
			return lookup(o.LookupEnv)
		}
	}
	if o.Embedded {
		p.signals, p.libraryErrors, p.setMemoryLimit = nil, false, nil
	}
	p.hosts, p.roots, p.serving = o.Hosts, o.RootCAs, o.Serving
	return p
}

// process is what a Node takes from the operating system process, every
// part decided; the tests of this package replace each.
type process struct {
	// clock returns the process clock (clock.Process).
	clock func() (clock.Clock, error)
	// wall is the real clock socket deadlines are dated on.
	wall clock.Clock
	// lookupEnv reads the process environment once the OTEL_* variables
	// are gone: the settings, secrets and the service manager's variables.
	lookupEnv func(string) (string, bool)
	// variables returns the ${VAR} values: the environment as it was
	// before the OTEL_* variables were removed.
	variables func() subst.Source
	// pid is the process ID holder.json, the handover and MAINPID= name.
	pid int
	// signals forwards the stop signals of the process to d and SIGHUP to r
	// until the process ends; faulted hears of a panic that ends the forwarding.
	// nil forwards none, as tests stop a Node through its context instead.
	signals func(d *drain.Drainer, r source.Reloader, faulted func(goroutine.Fault))
	// libraryErrors routes the OpenTelemetry SDK's errors to the process
	// log, a library global set once per process.
	libraryErrors bool
	// hosts are the addresses the listeners and the admin port bind; none
	// are those RURALZ_BIND_LOOPBACK decides.
	hosts []string
	// fileLimit returns the soft RLIMIT_NOFILE; nil reads the process's.
	fileLimit func() (uint64, bool)
	// files is the root directory of the process, which has the files of its
	// cgroups, and setMemoryLimit sets the memory limit of the Go runtime
	// (debug.SetMemoryLimit), one for the whole process; nil leaves it alone.
	files          fs.FS
	setMemoryLimit func(int64) int64
	// rand draws the Drain jitter, of the server shards and of the long-lived
	// streams, the retry hints, the retry backoffs and the sampling of the
	// Routes' mirrors; it is safe for concurrent use. nil means the
	// math/rand/v2 runtime generator.
	rand rand.Source
	// start is when the process started: a handover successor's gate
	// counts from it. Zero means the process clock's reading at start.
	start time.Time
	// roots verify the certificates of the OCI registries, the identity
	// providers, the AWS STS endpoints and, for a Policy, the LLM providers
	// the Node calls; nil means the system roots, which SSL_CERT_FILE and
	// SSL_CERT_DIR extend.
	roots *x509.CertPool
	// serviceAccountDir is where the kubelet projects the service account
	// of the Node's Pod; "" means kube.ServiceAccountDir. Tests set it for
	// an API server of their own.
	serviceAccountDir string
	// serving is what the Node serves; nil means milestone.Current().
	serving *milestone.Serving
	// brokers opens the clients that publish to message brokers, by the protocol
	// of their Upstreams. The Node serves no Upstream of a broker protocol that has
	// none.
	brokers map[v1alpha1.UpstreamProtocol]messaging.Open
	// consumers opens the clients that read the event sources from message brokers, by
	// the protocol of their Upstreams. The Node serves no event source of a protocol
	// that has none.
	consumers map[v1alpha1.UpstreamProtocol]ingress.Open
}

// osProcess returns the process of the ruralzd binary.
func osProcess() process {
	return process{
		clock: clock.Process,
		wall:  clock.Real(),
		// Snapshot the environment, then remove every OTEL_* variable
		// before any OpenTelemetry constructor runs (ADR-0018).
		variables:      func() subst.Source { return telemetry.ScrubOTELEnvironment() },
		lookupEnv:      os.LookupEnv,
		pid:            os.Getpid(),
		signals:        forwardSignals,
		libraryErrors:  true,
		files:          os.DirFS("/"),
		setMemoryLimit: debug.SetMemoryLimit,
		brokers: map[v1alpha1.UpstreamProtocol]messaging.Open{
			v1alpha1.UpstreamProtocolKafka: kafka.Open,
			v1alpha1.UpstreamProtocolNATS:  nats.Open,
			v1alpha1.UpstreamProtocolMQTT:  mqtt.Open,
		},
		consumers: map[v1alpha1.UpstreamProtocol]ingress.Open{
			v1alpha1.UpstreamProtocolKafka: kafka.OpenConsumer,
			v1alpha1.UpstreamProtocolNATS:  nats.OpenConsumer,
			v1alpha1.UpstreamProtocolMQTT:  mqtt.OpenConsumer,
		},
	}
}

// forwardSignals is the signals of the ruralzd binary. Nothing takes the signals back:
// Go's default action would end the process by one that comes after the Drain, while the
// Node closes what it opened, in place of the Drain's exit code and before the last log
// lines are written.
func forwardSignals(d *drain.Drainer, r source.Reloader, faulted func(goroutine.Fault)) {
	drain.Notify(d, faulted)
	source.NotifySIGHUP(r, faulted)
}

// run is Run over p. It refuses an argument before it opens the process clock, so that a
// controllable-clock build writes its usage text too.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, p process) int {
	if err := setting.Arguments(args); err != nil {
		reportSettings(stderr, err)
		return setting.ExitCode(err)
	}
	clk, err := p.clock()
	if err != nil {
		if errors.Is(err, clock.ErrNoCommandDescriptor) {
			_, _ = fmt.Fprintf(stderr, "ruralzd: %v: this controllable-clock test build runs only under the test harness\n", err)
			return ExitUsage
		}
		_, _ = fmt.Fprintf(stderr, "ruralzd: process clock: %v\n", err)
		return ExitRuntime
	}
	vars := p.variables()
	s, err := setting.Load(ctx, args, p.lookupEnv)
	if err != nil {
		reportSettings(stderr, err)
		return setting.ExitCode(err)
	}
	if p.start.IsZero() {
		p.start = clk.Now()
	}
	n, code := start(ctx, p, clk, s, vars, stdout, stderr)
	if n == nil {
		return code
	}
	return n.serve(ctx)
}

// reportSettings writes each settings error of setting.Load to stderr, one
// line each, and the usage text after a command-line argument.
func reportSettings(stderr io.Writer, err error) {
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	usage := false
	for _, e := range errs {
		_, _ = fmt.Fprintf(stderr, "ruralzd: %v\n", e)
		usage = usage || errors.Is(e, setting.ErrUsage)
	}
	if usage {
		_, _ = io.WriteString(stderr, setting.Usage)
	}
}
