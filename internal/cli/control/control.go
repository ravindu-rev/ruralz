// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package control is the ruralz control noun
// (docs/reference/01-cli-and-api-surface.md "Ruralz Control replica
// verbs"): ruralz control serve launches ruralz-control on a data directory, as
// the replica or the regional relay that the directory belongs to, ruralz
// control join gets the peer certificate of a new replica or relay before its
// first serve, which a replica under the postgres Control Store driver does not
// need, and ruralz control restore restores a backup into an empty data
// directory, or into a database without a Control Store; the three run where
// ruralz-control is built. ruralz control backup, finalize, confirm and allow
// call the REST API.
package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// Environment variables the verbs read.
const (
	// EnvDataDir is the default --data-dir, which serve sets for the
	// replica.
	EnvDataDir = "RURALZ_DATA_DIR"
	// EnvConfig names the replica's process configuration file, which says
	// where the Control Store is and whose key-encryption keys restore reads.
	EnvConfig = "RURALZ_CONFIG"
)

// binary is the replica binary serve launches.
const binary = "ruralz-control"

// maxTokenFile bounds --join-token-file.
const maxTokenFile = 64 << 10

// Options are the verbs' dependencies; the zero value is the real
// machine.
type Options struct {
	// Clock checks the leader's certificate in join and the REST API's in
	// backup, finalize, confirm and allow, and times a restore; nil is
	// clock.Real().
	Clock clock.Clock
	// Executable returns the running ruralz, beside which serve looks for
	// ruralz-control first; nil is os.Executable.
	Executable func() (string, error)
	// Notify and StopNotify register the signals serve forwards; nil is
	// os/signal.
	Notify     func(c chan<- os.Signal, sig ...os.Signal)
	StopNotify func(c chan<- os.Signal)
	// Dial opens join's connections; nil is a net.Dialer.
	Dial join.Dialer
	// Prompt asks for a step-up TOTP code; nil prompts on a terminal.
	Prompt func(ctx context.Context, prompt string) (string, error)
	// Serving is what the build serves, which decides the settings that the
	// process configuration may hold, and whether a regional relay joins; nil is
	// milestone.Current().
	Serving *milestone.Serving
}

// processConfig reads the replica's process configuration, which the
// environment variable RURALZ_CONFIG names; ok is false when it names none.
func (o Options) processConfig(ctx context.Context, sio command.IO) (cfg *config.Config, ok bool, err error) {
	path, ok := sio.LookupEnv(EnvConfig)
	if !ok || path == "" {
		return nil, false, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the process configuration file the operator names.
	if err != nil {
		return nil, true, err
	}
	serving := milestone.Current()
	if o.Serving != nil {
		serving = *o.Serving
	}
	cfg, err = config.ParseFor(ctx, data, path, serving)
	return cfg, true, err
}

// notify returns the configured signal registration.
func (o Options) notify() (func(c chan<- os.Signal, sig ...os.Signal), func(c chan<- os.Signal)) {
	n, s := o.Notify, o.StopNotify
	if n == nil {
		n = signal.Notify
	}
	if s == nil {
		s = signal.Stop
	}
	return n, s
}

// notPlanned refuses the platforms without a ruralz-control build.
func notPlanned() func(goos string) error {
	return command.NotPlannedOn(map[string]string{"windows": "there is no ruralz-control build"})
}

// Specs returns the rows of the control noun for the root's command
// table.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"control"}, Summary: "Run, join, back up and restore Ruralz Control"},
		{
			Path: []string{"control", "serve"}, Summary: "Launch a ruralz-control replica", Help: serveHelp, Platform: notPlanned(),
			Args: []command.Arg{{Name: "ARG", Usage: "Passed to ruralz-control after --", Optional: true, Repeat: true}},
			New:  func() command.Command { return &serveCommand{opts: o} },
		},
		{
			Path: []string{"control", "join"}, Summary: "Get the peer certificate of a new replica or relay", Help: joinHelp, Platform: notPlanned(),
			New: func() command.Command { return &joinCommand{opts: o} },
		},
		{
			Path: []string{"control", "backup"}, Summary: "Snapshot the Control Store and Node revocation list", Help: backupHelp,
			New: func() command.Command { return &backupCommand{opts: o} },
		},
		{
			Path: []string{"control", "restore"}, Summary: "Restore into an empty deployment", Help: restoreHelp, Platform: notPlanned(),
			Args: []command.Arg{{Name: "FILE", Usage: "The backup", Complete: command.CompleteFile}},
			New:  func() command.Command { return &restoreCommand{opts: o} },
		},
		{
			Path: []string{"control", "finalize"}, Summary: "Finalize a Ruralz Control upgrade", Help: finalizeHelp,
			New: func() command.Command { return &finalizeCommand{opts: o} },
		},
		{
			Path: []string{"control", "confirm"}, Summary: "Confirm the restore hold", Help: confirmHelp,
			New: func() command.Command { return &confirmCommand{opts: o} },
		},
		{
			Path: []string{"control", "allow"}, Summary: "Change which Clusters a regional relay may serve", Help: allowHelp,
			Args: []command.Arg{
				{Name: "SERVER_ID", Usage: "The relay, as ruralz control join printed it"},
				{Name: "CLUSTER", Usage: "Every Cluster that the relay may serve from now on", Repeat: true},
			},
			Planned: controlstore.RelayMilestone(),
			New:     func() command.Command { return &allowCommand{opts: o} },
		},
	}
}

// serveHelp is ruralz control serve's help.
const serveHelp = `Runs ruralz-control, the one beside ruralz or else the first on PATH,
with RURALZ_DATA_DIR set to --data-dir. Its other settings are the
RURALZ_* environment variables and the RURALZ_CONFIG file. SIGTERM and
SIGINT reach it as SIGTERM, a second one skipping its leadership
transfer wait, and SIGHUP reloads its process configuration. The exit
code is the replica's.`

// joinHelp is ruralz control join's help.
const joinHelp = `Runs on the host of a new replica or regional relay before its first
ruralz control serve, on a data directory that holds neither of them nor
an unfinished restore. It generates the peer key there, redeems the
one-time join token from --join-token-file at --peer, the token's peer by
default, pinned to the token's peer CA fingerprint, and stores the
certificate chain, the peer CA and the server ID the leader assigned.

The token says what joins. --advertise of a replica is its own peer
address, HOST:8092, which its certificate names. --advertise of a
regional relay, Planned (M4: Multi-region), is the address of 8091 that
its Nodes dial, which several relays may share. The command then prints
the Clusters that the relay may serve.

Where the process configuration that RURALZ_CONFIG names keeps the Control
Store in PostgreSQL, no replica joins and the command refuses its token
with RZ-CP-007: start the new replica with ruralz control serve.`

// finalizeHelp is ruralz control finalize's help.
const finalizeHelp = `Commits the Control Store's version advance through POST
/api/v1/control-store/finalize once every replica and every regional
relay runs the new minor, the soak has passed and every replica reported
its snapshot; an admin action with step-up, for which it prompts for a
TOTP code on a terminal. Refused with RZ-CP-021, it exits 2 naming the
conditions that fail.`

// finalizeCommand is ruralz control finalize.
type finalizeCommand struct {
	opts Options
	api  restclient.Flags
}

// Flags binds the flags.
func (c *finalizeCommand) Flags(f *command.Flags) { c.api.Bind(f) }

// Run finalizes.
func (c *finalizeCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	client, err := c.api.Client(restclient.Options{Prompt: c.opts.Prompt, Stderr: sio.Stderr, Clock: c.opts.Clock})
	if err != nil {
		return err
	}
	var out struct {
		Version string `json:"version"`
	}
	if err := client.Call(ctx, http.MethodPost, "/api/v1/control-store/finalize", nil, &out); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(sio.Stdout, "finalized: the Control Store version is %s\n", command.Printable(out.Version))
	return nil
}

// dataDir returns --data-dir, else RURALZ_DATA_DIR, else the default,
// absolute.
func dataDir(sio command.IO, flag string) (string, error) {
	dir := flag
	if dir == "" {
		if v, ok := sio.LookupEnv(EnvDataDir); ok && v != "" {
			dir = v
		} else {
			dir = nodedir.DefaultRoot
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", command.NoResultf("--data-dir %s: %w", dir, err)
	}
	return abs, nil
}

// serveCommand is ruralz control serve.
type serveCommand struct {
	opts    Options
	dataDir string
}

// Flags binds the flags.
func (c *serveCommand) Flags(f *command.Flags) {
	f.String(&c.dataDir, "data-dir", "PATH", "", "The replica's data directory; default RURALZ_DATA_DIR", command.CompleteDir)
}

// Run launches the replica and waits for it.
func (c *serveCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	bin, err := launch.FindBinary(sio, binary, launch.Options{Executable: c.opts.Executable})
	if err != nil {
		return err
	}
	dir, err := dataDir(sio, c.dataDir)
	if err != nil {
		return err
	}
	env := slices.DeleteFunc(slices.Clone(sio.Environ), func(kv string) bool { return strings.HasPrefix(kv, EnvDataDir+"=") })
	env = append(env, EnvDataDir+"="+dir)
	// The replica never ends with ctx: a signal that ends ctx is forwarded
	// to it instead, which then stops on its own.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), bin, args...) //nolint:gosec // G204: the ruralz-control FindBinary chose, with the operator's arguments.
	cmd.Env, cmd.Stdout, cmd.Stderr = env, sio.Stdout, sio.Stderr
	// Its own process group, so the terminal's Ctrl-C reaches only ruralz,
	// which forwards it once.
	cmd.SysProcAttr = processGroup()
	notify, stop := c.opts.notify()
	sigs := make(chan os.Signal, 4)
	notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop(sigs)
	if err := cmd.Start(); err != nil {
		return command.NoResultf("start %s: %w", bin, err)
	}
	var waiting goroutine.Group
	exited := make(chan error, 1)
	waiting.Go(func() { exited <- cmd.Wait() })
	terms := 0
	for {
		select {
		case s := <-sigs:
			forward := syscall.SIGHUP
			if s != syscall.SIGHUP {
				// The replica needs two: the stop and the skip of its wait.
				if terms == 2 {
					continue
				}
				terms++
				forward = syscall.SIGTERM
			}
			if err := cmd.Process.Signal(forward); err != nil && !errors.Is(err, os.ErrProcessDone) {
				_, _ = fmt.Fprintf(sio.Stderr, "ruralz: forward %v to %s: %v\n", forward, binary, err)
			}
		case <-waiting.Done():
			waiting.Wait()
			return exitOf(<-exited)
		}
	}
}

// exitOf maps the replica's exit to the CLI's: its own code, 0 when it
// stopped on a signal that ruralz passed to it, or 1 when a signal ended it.
func exitOf(err error) error {
	if err == nil {
		return command.Pass(command.ExitOK)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if code := ee.ExitCode(); code >= 0 {
			return command.Pass(code)
		}
		return command.Pass(command.ExitNegative)
	}
	return command.NoResultf("%s: %w", binary, err)
}

// joinCommand is ruralz control join.
type joinCommand struct {
	opts      Options
	dataDir   string
	peer      string
	advertise string
	tokenFile string
}

// Flags binds the flags.
func (c *joinCommand) Flags(f *command.Flags) {
	f.String(&c.dataDir, "data-dir", "PATH", "", "The data directory of what joins; default RURALZ_DATA_DIR", command.CompleteDir)
	f.String(&c.peer, "peer", "HOST:8092", "", "The replica to redeem the token at; default the token's peer", command.CompleteNone)
	f.String(&c.advertise, "advertise", "HOST:PORT", "", "A replica's peer address, or the address that a relay's Nodes dial (required)", command.CompleteNone)
	f.String(&c.tokenFile, "join-token-file", "PATH", "", "The one-time join token (required)", command.CompleteFile)
}

// Run joins.
func (c *joinCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	if c.advertise == "" || c.tokenFile == "" {
		return command.Usagef("--advertise and --join-token-file are required")
	}
	token, err := readToken(c.tokenFile)
	if err != nil {
		return command.NoResultf("--join-token-file: %w", err)
	}
	parsed, err := join.ParseToken(token)
	if err != nil {
		return command.NoResultf("--join-token-file: %w", err)
	}
	// Nothing else of the process configuration matters to a join, which takes
	// none or a faulty one as well: serve refuses that.
	if cfg, ok, err := c.opts.processConfig(ctx, sio); err == nil && ok && cfg.ControlStore.Driver == config.DriverPostgres &&
		parsed.Joins() == controlstore.RoleReplica {
		return command.NoResult(join.ErrPostgres)
	}
	dir, err := dataDir(sio, c.dataDir)
	if err != nil {
		return err
	}
	client := join.Client{Dial: c.opts.Dial, Clock: c.opts.Clock, Serving: c.opts.Serving}
	res, err := client.JoinDir(ctx, replicadir.Dir{Root: dir}, token, c.peer, c.advertise)
	if err != nil {
		return command.NoResult(err)
	}
	as := "server " + res.ServerID
	if res.Role == controlstore.RoleRelay {
		as = "relay " + res.ServerID + " for " + controlstore.ClusterNames(res.Clusters)
	}
	_, _ = fmt.Fprintf(sio.Stdout, "joined as %s through %s, peer certificate in %s; start it with ruralz control serve\n",
		as, command.Printable(res.Peer), dir)
	return nil
}

// readToken reads a token file of at most maxTokenFile bytes.
func readToken(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the operator's --join-token-file.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxTokenFile {
		return "", fmt.Errorf("over %d bytes", maxTokenFile)
	}
	return strings.TrimSpace(string(b)), nil
}
