// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package launch is the local ruralzd launcher of the ruralz CLI
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by the
// CLI"): it finds the ruralzd binary, renders a Bundle into a private test
// render, runs ruralzd on it, awaits its readiness and each activation, and
// stops it. ruralz dev run and ruralz test run --bundle drive it, each
// child under a Supervisor.
//
// # Binary
//
// FindRuralzd returns --ruralzd PATH when given, else the ruralzd beside the
// running ruralz, else the first ruralzd on PATH; none exits 2 naming both
// places. Once ruralzd runs, a holder.json in its data directory whose
// version differs from the CLI's own exits 2. That is too late for a child that
// must read no topic of its Bundle (Settings.TestMessages), since a ruralzd that
// does not know RURALZ_TEST_MESSAGES has connected to the brokers by then. So
// Supervisor.Start asks for the usage text of the binary first, which has a line
// for each setting, and exits 2 when there is none for that one.
//
// # Workspace
//
// NewWorkspace creates the private directory of one launch, mode 0700, with
// symbolic links resolved so every path the child sees lies under it as
// written: the test render RURALZ_CONFIG names (config/bundle.yaml, replaced
// by atomic rename) with the files that it pins beside it, each at the path
// its pin names below config/, RURALZ_DATA_DIR (data/), RURALZ_SECRET_ROOT
// when secret overrides exist (secrets/), and the file
// RURALZ_ADMIN_TOKEN_FILE names (admin-token), which holds a generated
// operator token. The secret root is a sibling of the data directory and the
// token file, so it contains neither, as ruralzd requires. Remove deletes the
// directory once the child has exited.
//
// # Rendering
//
// A Renderer renders the source for --env, or from the process
// environment, through the configuration pipeline facade, and rewrites the
// rendered Bundle into the test render: with ephemeral ports every listener
// port and admin.port becomes a free loopback port, kept across re-renders,
// a listener added later getting a new one; with secret overrides every
// secretRef an override names becomes a provider file reference to a copy,
// mode 0600, under the private RURALZ_SECRET_ROOT, keeping its key, and
// every file reference must have an override; with the memory State Store
// the Gateway's stateStore becomes driver memory. A rewritten file is a test
// render whose digest, the test digest, is reported beside the unmodified
// Revision digest; with nothing rewritten the two are equal. A render that
// fails returns its diagnostics.
//
// A test render pins what its source pins. A Supervisor's Swap copies the
// pinned files that the render verified beside it, and removes those it no
// longer pins, before it replaces the test render, so ruralzd finds them when
// it loads it. A pin whose file would lie at the test render's own path fails
// the render, RZ-CFG-063.
//
// Two Revisions can have the same test render, as when only a port that is
// rewritten differs. The child has nothing to load then: a Supervisor's Refresh
// takes the newer one and only copies its secret files again.
//
// # Child
//
// Supervisor.Start runs ruralzd with no arguments in its own process group, its
// standard output and standard error copied to the CLI's standard error:
// each JSON log line compacted to "<time> <level> <message> key=value..."
// without the Node, Revision, trace and span IDs when that stream is a
// terminal and JSON output is off, every byte passed unchanged otherwise.
// The child inherits the CLI's environment with RURALZ_CONFIG,
// RURALZ_DATA_DIR, RURALZ_ADMIN_TOKEN_FILE and RURALZ_BIND_LOOPBACK=true set,
// RURALZ_SECRET_ROOT set when overrides exist, RURALZ_FETCH_ALLOW set to
// 127.0.0.0/8,::1 when the CLI's environment leaves it unset or empty, and
// RURALZ_ADMIN_TLS_DIR and RURALZ_ADMIN_METRICS_TOKEN_FILE removed, so its
// admin port serves plain HTTP on loopback, where the generated token works.
// RURALZ_TEST_MESSAGES=true is set for ruralz test run on a Bundle with event
// sources, whose messages are then those of the cases (Admin.TestMessage), and
// removed for every other child.
//
// A Supervisor's AwaitReady polls /readyz every 0.5 s (target) until it
// answers 200, within the ready timeout counted from the launch; when the
// timeout passes first it returns the last answer's reasons, and a child
// that exits first ends the wait at once. So does one that refused the Bundle
// and does not try it again, as lastRejected of /debug/snapshots tells: the
// error is then a RefusedError. One that tries it again keeps its wait.
//
// The child's admin API moves: it listens on the admin port of the test render
// that the child serves, and says where in the admin.json of its data
// directory, for as long as it listens there. A Supervisor's Admin goes by
// that, for the readiness wait, for what ruralz dev run asks after a swap
// (Served, LastRejected), for the messages that ruralz test run sends
// (TestMessage) and for the URL that ruralz dev run prints. Another process may
// have such a port before the child or after it, so an Admin that has connected
// reads admin.json again and sends nothing unless it says the same. The
// operator token therefore goes to the child alone.
//
// Terminate sends the child SIGTERM, which starts a Drain; a second call
// sends a second SIGTERM, which jumps the Drain to its deadline; the child
// gets SIGKILL once it outlives the 30 s exit bound (target) counted from
// the first SIGTERM. A Supervisor's ShutdownAtOnce sends both to a child that
// no client uses any more. Two SIGTERMs sent together can arrive as one, so
// it polls /readyz every 50 ms (target) and sends the second once the answer
// shows the Drain, or after 5 s (target) without that answer.
package launch

import (
	"context"
	"io"
	"net"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Targets of docs/reference/01-cli-and-api-surface.md "Local ruralzd
// launched by the CLI".
const (
	// PollInterval is how often ruralz dev run polls its sources.
	PollInterval = 500 * time.Millisecond
	// SettleTime is how long a change must stay unchanged before a
	// re-render.
	SettleTime = 250 * time.Millisecond
	// ReadyInterval is how often /readyz is polled.
	ReadyInterval = 500 * time.Millisecond
	// DefaultReadyTimeout bounds readiness from the launch, and each
	// activation from its swap, unless --ready-timeout replaces it.
	DefaultReadyTimeout = 30 * time.Second
	// ExitBound is how long the child may run after the first SIGTERM
	// before it gets SIGKILL.
	ExitBound = 30 * time.Second
	// DrainInterval is how often ShutdownAtOnce polls /readyz for the
	// Drain that the first SIGTERM starts.
	DrainInterval = 50 * time.Millisecond
	// DrainBound is how long ShutdownAtOnce waits for that answer before it
	// sends the second SIGTERM without it.
	DrainBound = 5 * time.Second
	// UsageBound is how long a ruralzd may take for its usage text.
	UsageBound = 10 * time.Second
)

// Names in the private directory.
const (
	// ConfigDir holds the test render and the files that it pins, and
	// nothing else.
	ConfigDir = "config"
	// ConfigFile is the test render RURALZ_CONFIG names, in ConfigDir.
	ConfigFile = "bundle.yaml"
	// DataDir is RURALZ_DATA_DIR.
	DataDir = "data"
	// SecretDir is RURALZ_SECRET_ROOT when secret overrides exist.
	SecretDir = "secrets"
	// TokenFile is the file RURALZ_ADMIN_TOKEN_FILE names.
	TokenFile = "admin-token"
	// TrustPolicyFile is the trust policy file ruralz dev run gives the
	// child, its Plugin trust policy in mode warn.
	TrustPolicyFile = "trust-policy.json"
)

// Options are the launcher's dependencies. The zero value is the real
// machine.
type Options struct {
	// Clock runs every poll, deadline and the exit bound; nil is
	// clock.Real().
	Clock clock.Clock
	// Rand supplies the generated operator token and the admin client's
	// traceparent IDs; nil is crypto/rand.Reader.
	Rand io.Reader
	// Version is the CLI's build version, which holder.json must carry;
	// empty is buildinfo.Get().Version.
	Version string
	// Executable returns the path of the running ruralz, beside which
	// FindRuralzd looks first; nil is os.Executable.
	Executable func() (string, error)
	// ExtraFiles are inherited by the child as file descriptors 3 and up:
	// the clock command socket of the controllable-clock ruralzd test build
	// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
	// scope"). Supervisor.Start hands them over: it closes them once the child
	// holds its own copies, so the child's exit ends their peers' streams. The
	// CLI passes none.
	ExtraFiles []*os.File
	// Dial opens the connections to the child's admin API; nil is the
	// system's network, which the CLI uses. Tests give the child a loopback
	// of their own (launchtest.Loopback).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// timer returns the configured clock, or the real one.
func (o Options) timer() clock.Clock {
	if o.Clock == nil {
		return clock.Real()
	}
	return o.Clock
}

// version returns the configured build version, or the binary's.
func (o Options) version() string {
	if o.Version == "" {
		return buildinfo.Get().Version
	}
	return o.Version
}

// executable returns the path of the running ruralz.
func (o Options) executable() (string, error) {
	if o.Executable == nil {
		return os.Executable()
	}
	return o.Executable()
}
