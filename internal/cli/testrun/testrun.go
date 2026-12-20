// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package testrun is the test noun of the ruralz CLI: ruralz test run
// (docs/reference/01-cli-and-api-surface.md "Test case format"), which
// sends declarative request and expected-response cases to a target URL
// or to a local ruralzd it launches on a Bundle.
//
// # Cases
//
// CASES are files and directories: a directory is read recursively for
// *.yaml and *.yml files in lexical path order, taking those whose
// top-level format is ruralz.test.v1, and a named file must be one. Each
// file holds format, name and a non-empty cases list; a case holds name,
// request (method, path, headers, an optional body or json) and expect
// (any of status, headers, json and bodyContains), unknown fields refused.
// A header value is a string or {file: PATH}, PATH a path inside the
// case file's directory, read when the case runs, through an os.Root so
// no symbolic link leaves the directory, with one final newline removed. Every
// problem of the case files prints as <file>:<line>:<column>: <message>
// and exits 2 before any case runs.
//
// # Running
//
// Cases run one at a time, in file and case order, each within
// RequestTimeout. The request URL is the case path joined with the
// target's path; a host header sets the Host field; a json body sets
// Content-Type: application/json unless a header sets it. Redirects are
// never followed, and https is verified against the system roots. A case
// passes when the status equals expect.status, each expected header
// equals the field's values joined by ", " (names compared without
// regard to case), expect.json is a subset of the decoded body (an
// object holds each expected member, an array has the expected length,
// element by element, numbers compare by value) and the body contains
// expect.bodyContains.
//
// With --target URL, an http or https URL, the cases go there, through
// the proxy variables. With --bundle DIR the command renders DIR for
// --env, rewrites every listener port and admin.port to free loopback
// ports, launches ruralzd on that test render as ruralz dev run does,
// awaits its readiness within --ready-timeout and sends the cases to its
// first http listener, then stops it; a Bundle without an http listener
// exits 2, since TLS targets are OQ-cli-and-api-surface-13.
//
// # Output
//
// Each case prints one line, "PASS <file>: <case>" or "FAIL <file>:
// <case>: <failure>; ...", then "<passed>/<total> cases passed"; with
// --output json, one NDJSON object per case, with file, name, case,
// passed and failures, and revision and testDigest with --bundle. The
// command exits 0 when every case passed, 1 when any failed, and 2 when
// it could not run them.
package testrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock"
)

// help is the paragraph of ruralz test run --help.
const help = `Sends the request and expected-response cases of CASES, files and
directories of ruralz.test.v1 case files, to --target URL, or to a local
ruralzd launched on the Bundle --bundle DIR renders, on its first http
listener. Prints one line per case and a summary; exits 0 when every case
passed and 1 when any failed.`

// Options are the dependencies of ruralz test run. The zero value is the
// real machine.
type Options struct {
	// Clock runs the launch's polls, deadlines and exit bound; nil is
	// clock.Real().
	Clock clock.Clock
	// Rand supplies the launch's operator token and the admin client's
	// traceparent IDs; nil is crypto/rand.Reader.
	Rand io.Reader
	// Version is the CLI's build version, which ruralzd's holder.json
	// must carry; empty is buildinfo.Get().Version.
	Version string
	// Launch holds the launcher's own dependencies; its Clock, Rand and
	// Version are taken from these Options.
	Launch launch.Options
	// Notify and StopNotify register and unregister the channel of the
	// SIGINT and SIGTERM signals forwarded to ruralzd; nil is os/signal's.
	Notify     func(c chan<- os.Signal, sig ...os.Signal)
	StopNotify func(c chan<- os.Signal)
}

// launchOptions returns the launcher's options with this package's
// clock, randomness and version.
func (o Options) launchOptions() launch.Options {
	l := o.Launch
	l.Clock, l.Rand, l.Version = o.Clock, o.Rand, o.Version
	if l.Clock == nil {
		l.Clock = clock.Real()
	}
	if l.Version == "" {
		l.Version = buildinfo.Get().Version
	}
	return l
}

// notify returns the configured signal registration, or os/signal's.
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

// Specs returns the rows of the test noun: the noun and ruralz test run.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"test"}, Summary: "Run end-to-end test cases"},
		RunSpec(o),
	}
}

// RunSpec returns the ruralz test run command.
func RunSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"test", "run"},
		Summary: "Run request and expected-response cases",
		Help:    help,
		Args: []command.Arg{{
			Name: "CASES", Usage: "Case files and directories", Repeat: true, Complete: command.CompleteFile,
		}},
		New: func() command.Command { return &runCommand{opts: o} },
	}
}

// runCommand is one run of ruralz test run.
type runCommand struct {
	opts         Options
	flags        *command.Flags
	bundle       string
	target       string
	env          string
	environments string
	overrides    string
	ruralzd      string
	output       string
	readyTimeout time.Duration
}

// Flags binds the target, Bundle and launcher flags.
func (c *runCommand) Flags(f *command.Flags) {
	c.flags = f
	f.String(&c.bundle, "bundle", "DIR", "", "Launch a local ruralzd on this Bundle and send the cases to its first http listener", command.CompleteFile)
	f.String(&c.target, "target", "URL", "", "Send the cases to this http or https URL", command.CompleteNone)
	f.String(&c.env, "env", "NAME", "",
		"Render with this Environment's overlay and variables, read from --environments (with --bundle)", command.CompleteNone)
	f.String(&c.environments, "environments", "FILE", "", "Local Environment resources (with --bundle)", command.CompleteFile)
	f.String(&c.overrides, "secret-overrides", "FILE", "",
		"Local files replacing secretRefs: provider:name keys, file path values (with --bundle)", command.CompleteFile)
	f.Duration(&c.readyTimeout, "ready-timeout", launch.DefaultReadyTimeout,
		"How long to wait for /readyz after the launch (with --bundle)")
	f.String(&c.ruralzd, "ruralzd", "PATH", "", "The ruralzd to launch (default: beside ruralz, else on PATH)", command.CompleteFile)
	f.Output(&c.output, "text", "text", "json")
}

// Run loads the cases and sends them to the target or a launched
// ruralzd.
func (c *runCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if err := c.check(sio); err != nil {
		return err
	}
	files, err := loadCases(ctx, sio, args)
	if err != nil {
		return err
	}
	out := newPrinter(sio, c.output == "json")
	if c.target != "" {
		base, _ := url.Parse(c.target)
		failed, err := newTarget(base, true).run(ctx, files, out.report)
		if err != nil {
			return err
		}
		return out.finish(failed)
	}
	return c.runBundle(ctx, sio, files, out)
}

// check refuses flag values the command cannot run with: none or both of
// --bundle and --target, a --target that is no http or https URL, the
// launch flags without --bundle, --env without --environments and the
// reverse, empty file flags, and --bundle on a platform without ruralzd.
func (c *runCommand) check(sio command.IO) error {
	switch {
	case c.bundle == "" && c.target == "":
		return command.Usagef("one of --bundle and --target is required")
	case c.bundle != "" && c.target != "":
		return command.Usagef("--bundle and --target exclude each other")
	case c.flags.IsSet("bundle") && c.bundle == "":
		return command.Usagef("--bundle needs a directory")
	}
	if c.target != "" {
		u, err := url.Parse(c.target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return command.Usagef("--target %q is not an http or https URL without query or fragment", c.target)
		}
		for _, name := range []string{"env", "environments", "secret-overrides", "ready-timeout", "ruralzd"} {
			if c.flags.IsSet(name) {
				return command.Usagef("--%s needs --bundle", name)
			}
		}
		return nil
	}
	if sio.GOOS == "windows" {
		return command.NoResultf("--bundle is not planned on windows: there is no ruralzd build; use --target URL or WSL")
	}
	if c.flags.IsSet("environments") && c.environments == "" {
		return command.Usagef("--environments needs a file")
	}
	if c.flags.IsSet("env") && c.env == "" {
		return command.Usagef("--env needs an Environment name")
	}
	if c.env != "" && c.environments == "" {
		return command.Usagef("--env needs --environments: fetching Environments from Ruralz Control is Planned (M2)")
	}
	if c.environments != "" && c.env == "" {
		return command.Usagef("--environments needs --env: ruralz test run renders one Environment")
	}
	if c.flags.IsSet("secret-overrides") && c.overrides == "" {
		return command.Usagef("--secret-overrides needs a file")
	}
	if c.flags.IsSet("ruralzd") && c.ruralzd == "" {
		return command.Usagef("--ruralzd needs a path")
	}
	return nil
}

// printer prints the cases' results.
type printer struct {
	out    *command.LineWriter
	json   bool
	total  int
	passed int
	// revision and testDigest tag every JSON result with --bundle.
	revision, testDigest string
}

func newPrinter(sio command.IO, json bool) *printer {
	return &printer{out: command.NewLineWriter(sio.Stdout), json: json}
}

// report prints one case's result.
func (p *printer) report(r result) error {
	p.total++
	if r.Passed {
		p.passed++
	}
	if p.json {
		r.Revision, r.TestDigest = p.revision, p.testDigest
		return p.out.Object(r)
	}
	if r.Passed {
		return p.out.Line("PASS " + r.File + ": " + r.Case)
	}
	line := "FAIL " + r.File + ": " + r.Case + ": " + r.Failures[0]
	for _, f := range r.Failures[1:] {
		line += "; " + f
	}
	return p.out.Line(line)
}

// finish prints the summary line and returns the exit: 0 when every case
// passed, 1 otherwise.
func (p *printer) finish(failed int) error {
	if !p.json {
		if err := p.out.Line(fmt.Sprintf("%d/%d cases passed", p.passed, p.total)); err != nil {
			return err
		}
	}
	if failed > 0 {
		return command.Exit(command.ExitNegative)
	}
	return nil
}

// errNoHTTPListener is a Bundle without an http listener to send to.
var errNoHTTPListener = errors.New("the Bundle has no http listener to send the cases to (TLS targets are OQ-cli-and-api-surface-13)")
