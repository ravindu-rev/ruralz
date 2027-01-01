// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package chart is ruralz-control-kube, the helper program of the Helm
// chart deploy/helm (docs/operations/01-deployment-topologies.md "T4"). It
// ships only in the ruralz-control image, which has no shell, and runs as
// the two init containers of each ruralz-control pod and in the chart's
// Jobs:
//
//   - volume decides whether the pod's replica serves or joins, and reports
//     it with the fingerprint of the public key its port 8090 will serve;
//   - join redeems the pod's join token as ruralz control join does;
//   - bootstrap brings up the install: it publishes the fingerprints that
//     pin the Nodes' first dial, mints the join tokens of the further
//     replicas with the bootstrap credential and writes the install marker;
//   - replace, run every minute, keeps the fingerprints current and gives a
//     replica that lost its volume a new join token;
//   - replace-relays does the same for a release of relays, at the REST API of
//     the home Region;
//   - cleanup, run once the release is uninstalled, takes its conversion
//     webhook out of the CustomResourceDefinitions that stay.
//
// With the Control Store in PostgreSQL no replica joins: each one serves from
// the database by itself. The pods then have no join container, both Jobs get
// no --join-secret and mint nothing, and replace removes the member that a pod
// without its volume left behind, where a new replica serves already.
//
// In a release of relays (docs/operations/01-deployment-topologies.md "T9")
// volume and join get --role=relay. Every relay joins, the first one too, at the
// replicas that the process configuration names. Relays advertise one address
// together, so a server ID alone says which relay a pod runs: both containers
// report it, and replace-relays writes it down, to remove the relay of a volume
// that is gone.
//
// Every object name, address and path comes from a flag the chart's
// templates set, so the templates alone name them; the process settings
// RURALZ_CONFIG, RURALZ_DATA_DIR, RURALZ_ADVERTISE and RURALZ_LOG_LEVEL are
// those of the ruralz-control container.
//
// # What a Job trusts
//
// Each Job verifies the API server and authenticates to it with its service
// account; cleanup calls nobody else. bootstrap and replace list the
// ruralz-control pods through it and dial a pod's 8090 at its address over TLS
// 1.3. They accept the peer only when the certificate's public key has the
// fingerprint the pod's volume container reported, which the API server serves
// in the pod's status, or when the chain holds the server CA the fingerprint
// ConfigMap pins. replace-relays dials the one address of the home Region, whose
// certificate has to name that and to be issued by the authority that the
// operator put beside the API token. Only then do they send their credential,
// and a redirect takes it nowhere else.
package chart

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

// Exit codes of ruralz-control-kube; they never change once released.
const (
	// ExitOK is a command that did its work or had none to do.
	ExitOK = 0
	// ExitFailure is a command that failed; Kubernetes runs it again.
	ExitFailure = 1
	// ExitUsage is an unknown command, flag or setting.
	ExitUsage = 2
)

// Process settings the helper reads (docs/_meta/foundation-pack.md
// section 2), the same as the ruralz-control container's.
const (
	envConfig    = "RURALZ_CONFIG"
	envDataDir   = "RURALZ_DATA_DIR"
	envAdvertise = "RURALZ_ADVERTISE"
	envLogLevel  = "RURALZ_LOG_LEVEL"
)

// Variables the templates set from the pod's own metadata.
const (
	envPodName = "POD_NAME"
	envPodUID  = "POD_UID"
	envPodIPs  = "POD_IPS"
)

// Ports of a replica (docs/_meta/foundation-pack.md section 2).
const (
	portAPI  = "8090"
	portPeer = "8092"
)

// Times (targets).
const (
	// pollInterval is how often a waiting init container looks at the
	// files the kubelet mounts.
	pollInterval = 2 * time.Second
	// watchInterval is how often the bootstrap Job looks at the pods.
	watchInterval = 5 * time.Second
	// retryFirst and retryMax bound the delay before a failed call is made
	// again, doubling from one to the other.
	retryFirst = time.Second
	retryMax   = 30 * time.Second
	// dialTimeout bounds a TCP dial of a replica.
	dialTimeout = 2 * time.Second
	// stopTimeout bounds writing the last log lines.
	stopTimeout = 2 * time.Second
)

// terminationLog is where a container leaves its termination message.
const terminationLog = "/dev/termination-log"

// userAgent names the helper to the Kubernetes API server.
const userAgent = "ruralz-control-kube"

// usage is the text written with a usage error.
const usage = `usage: ruralz-control-kube COMMAND [flags]

The helper program of the Ruralz Helm chart, which runs it; it is no
operator command. Commands:

  volume          decide whether this pod's replica or relay serves or joins
  join            redeem this pod's join token
  bootstrap       bring up the install's further replicas
  replace         replace the replicas that lost their volume
  replace-relays  give the relays join tokens, and replace those that lost
                  their volume
  cleanup         take the conversion webhook of a release that is gone out of
                  the CustomResourceDefinitions
`

// environment is what a command takes from its process and the network;
// tests replace it.
type environment struct {
	getenv func(string) string
	clock  clock.Clock
	// lookup resolves a host name to its addresses.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// dial opens a TCP connection to a replica.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	// redeem redeems a join token at a peer, or without one at the peer that the
	// token names, into a data directory; nil is the client of ruralz control
	// join over dial.
	redeem func(ctx context.Context, dir replicadir.Dir, token, peer, advertise string) (join.Result, error)
	// kube are the Kubernetes client's options; its UserAgent, Clock and
	// Logger are set here.
	kube kube.Options
}

// program is one run of a command.
type program struct {
	environment
	log *slog.Logger
}

// Run is the command ruralz-control-kube: it runs the command args names
// until it is done, fails or ctx ends, as SIGTERM and SIGINT end it, and
// returns the exit code. Logs are JSON lines on stdout, usage errors go to
// stderr.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()
	signal.Ignore(syscall.SIGPIPE)
	return run(ctx, args, stdout, stderr, environment{
		getenv: os.Getenv,
		clock:  clock.Real(),
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: (&net.Dialer{}).DialContext,
	})
}

// run runs one command in env. A command that panics, on whatever goroutine, is
// one that failed. A panic beside it, such as of the worker of the log, ends the
// command too and goes to stderr.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, env environment) (code int) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		_, _ = fmt.Fprintf(stderr, "ruralz-control-kube: %v\n", f)
		code = ExitFailure
	})
	p := &program{environment: env}
	if p.redeem == nil {
		p.redeem = join.Client{Dial: join.Dialer(p.dial), Clock: p.clock}.JoinDir
	}
	commands := map[string]func(context.Context, []string) error{
		"volume": p.volume, "join": p.join, "bootstrap": p.bootstrap, "replace": p.replace, "replace-relays": p.replaceRelays, "cleanup": p.cleanup,
	}
	var command func(context.Context, []string) error
	if len(args) > 0 {
		command = commands[args[0]]
	}
	if command == nil {
		_, _ = io.WriteString(stderr, usage)
		return ExitUsage
	}
	ctx, stopLogs, err := p.startLogs(ctx, args[0], stdout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ruralz-control-kube: %v\n", err)
		return ExitUsage
	}
	defer stopLogs()
	err = goroutine.Try(func() error { return command(ctx, args[1:]) })
	var bad *usageError
	switch {
	case err == nil:
		return ExitOK
	case errors.As(err, &bad):
		_, _ = fmt.Fprintf(stderr, "ruralz-control-kube %s: %v\n", args[0], err)
		return ExitUsage
	default:
		p.log.ErrorContext(ctx, "command failed", append([]any{catalog.KeyError, err.Error()}, faultlog.Of(err)...)...)
		return ExitFailure
	}
}

// startLogs starts the process log, JSON lines on stdout. The context that it
// returns is the command's: it ends with ctx, and when the worker of the log
// panics, after which nobody reads what the command does. stop writes the lines
// still queued, and panics when the worker did.
func (p *program) startLogs(ctx context.Context, component string, stdout io.Writer) (command context.Context, stop func(), err error) {
	level, err := logsink.ParseLevel(p.getenv(envLogLevel))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", envLogLevel, err)
	}
	sink, err := logsink.New(logsink.Options{Stdout: stdout, Level: level, Clock: p.clock})
	if err != nil {
		return nil, nil, err
	}
	p.log = slog.New(sink.Handler(component))
	// The worker outlives ctx, so the lines a stop logs are written.
	running, end := context.WithCancel(context.WithoutCancel(ctx))
	worker, working := goroutine.NewGroup(running)
	worker.Go(func() { _ = sink.Run(working) })
	command, cancel := context.WithCancel(ctx)
	context.AfterFunc(working, cancel)
	return command, func() {
		end()
		// A write blocked on stdout cannot be interrupted.
		t := p.clock.NewTimer(stopTimeout)
		defer t.Stop()
		select {
		case <-worker.Done():
			worker.Wait()
		case <-t.C():
		}
	}, nil
}

// inCluster returns the client of the Kubernetes API that a Job calls as its
// pod's service account.
func (p *program) inCluster() (*kube.Client, error) {
	opts := p.kube
	opts.UserAgent, opts.Clock, opts.Logger = userAgent, p.clock, p.log
	return kube.NewInCluster(opts)
}

// dialReplica opens a TCP connection to a replica within dialTimeout.
func (p *program) dialReplica(ctx context.Context, network, address string) (net.Conn, error) {
	return p.dialWithin(ctx, dialTimeout, network, address)
}

// dialWithin opens a TCP connection within limit.
func (p *program) dialWithin(ctx context.Context, limit time.Duration, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return p.dial(ctx, network, address)
}

// usageError is a missing or malformed flag or setting.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// usagef returns a usage error.
func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

// parse parses args into the flags define declares, each of which needs a
// value but those that optional, which the flags are parsed for, names; nil
// names none.
func parse(args []string, define func(*flag.FlagSet), optional func() []string) error {
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	define(fs)
	if err := fs.Parse(args); err != nil {
		return usagef("%w", err)
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
	}
	var without, missing []string
	if optional != nil {
		without = optional()
	}
	fs.VisitAll(func(f *flag.Flag) {
		if f.Value.String() == "" && !slices.Contains(without, f.Name) {
			missing = append(missing, "--"+f.Name)
		}
	})
	if len(missing) > 0 {
		return usagef("%s needs a value", strings.Join(missing, ", "))
	}
	return nil
}

// need returns the value of an environment variable the command cannot do
// without.
func (p *program) need(name string) (string, error) {
	v := p.getenv(name)
	if v == "" {
		return "", usagef("%s is not set", name)
	}
	return v, nil
}

// report leaves v, one line of JSON, as the container's termination
// message, which Kubernetes keeps in the pod's status.
func report(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// The kubelet mounts the file alone, so it is written in place, not
	// replaced by a rename.
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("termination message: %w", err)
	}
	return nil
}

// failed leaves cause as the termination message of a container that ends
// with it and returns it.
func failed(path string, cause error) error {
	return errors.Join(cause, report(path, struct {
		Error string `json:"error"`
	}{cause.Error()}))
}

// fingerprint returns sha256: and the hex SHA-256 of b.
func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ordinalOf returns the ordinal of a StatefulSet's pod: the number after
// the last hyphen of its name.
func ordinalOf(pod string) (int, error) {
	i := strings.LastIndexByte(pod, '-')
	n, err := strconv.Atoi(pod[i+1:])
	if i < 1 || err != nil || n < 0 || strconv.Itoa(n) != pod[i+1:] {
		return 0, fmt.Errorf("%q is not the name of a StatefulSet's pod", pod)
	}
	return n, nil
}

// backoff is the delay before the next try: retryFirst, doubling to
// retryMax.
type backoff struct{ next time.Duration }

// wait sleeps the delay; it returns ctx's error when that ends first.
func (b *backoff) wait(ctx context.Context, clk clock.Clock) error {
	if b.next == 0 {
		b.next = retryFirst
	}
	d := b.next
	b.next = min(2*b.next, retryMax)
	return clk.Sleep(ctx, d)
}

// condition is the text of what a loop waits for or met last, so the loop
// logs what it sees again and again once for each change.
type condition string

// changed records text and reports whether it is another one than before.
func (c *condition) changed(text string) bool {
	if string(*c) == text {
		return false
	}
	*c = condition(text)
	return true
}
