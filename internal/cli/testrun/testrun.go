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
// request and expect, and the members of "Protocol cases", "Device cases" and
// "Message cases" there: protocol, repeat, tls and steps. What request, steps
// and expect hold depends on the protocol, and unknown fields are refused. A
// header value is a string or {file: PATH}, as a certificate, a key or a
// descriptor set is: PATH is a path inside the case file's directory, read
// when the case runs, through an os.Root so no symbolic link leaves the
// directory, a header's with one final newline removed. A member or a protocol
// that the build does not serve is refused with its tag. Every problem of the
// case files prints as <file>:<line>:<column>: <message> and exits 2 before
// any case runs.
//
// # Running
//
// Cases run one at a time, in file and case order, and a case with repeat as
// often as it says, until a run does not meet its expectations. Each run, its
// request and response or its whole gRPC call, event stream or WebSocket
// session, ends within RequestTimeout, and holds at most maxHeld bytes of what
// the target sends at a time. The request URL is the case path joined with the
// target's path; a host header sets the Host field; a json body sets
// Content-Type: application/json unless a header sets it. Redirects are never
// followed. https is verified against the system roots, and a case with tls
// against its caCertificate; nothing turns the check off.
//
// A case passes when the status equals expect.status, each expected header
// equals the field's values joined by ", " (names compared without regard to
// case) and what its protocol adds holds. A json expectation is a subset of
// the decoded value: an object holds each expected member, an array has the
// expected length, element by element, and numbers compare by value.
//
//   - http: expect.json matches the body, which contains expect.bodyContains.
//   - sse: the stream starts with events, each compared as it comes.
//   - grpc: one call over HTTP/2, with prior knowledge without TLS, sends
//     every message, encoded by a descriptor set; the answer has grpcStatus,
//     as many messages as expected, each a subset match, and trailers.
//   - websocket: the steps send and await messages in order; then the target
//     closes the session with closeCode, or the case does with 1000.
//
// Two protocols have no response but what becomes of a message:
//
//   - mqtt: a device connects to an MQTT listener, publishes one message and says
//     goodbye. The codes of the listener's CONNACK, and of its PUBACK or its
//     DISCONNECT, are the expected ones, or the connection closes without one.
//   - message: an event source of the launched ruralzd takes the message in the
//     place of one of its broker, and ends with it as expected: done, as a dead
//     letter, skipped or at a pause.
//
// What a case reads from files never shows, nor does the password of a device: a
// failure that repeats a value names the file, or {password}, instead.
//
// With --target URL, an http or https URL, the cases go there, through the
// proxy variables: http and sse cases without tls as any HTTP client sends
// them, the others through a tunnel (CONNECT). An mqtt or mqtts URL takes the
// mqtt cases, which go through no proxy, and no others. With --bundle DIR the
// command renders DIR for --env, an Environment of --environments or one read
// from Ruralz Control (internal/cli/envflags), rewrites every listener port and
// admin.port to free loopback ports, launches ruralzd on that test render as
// ruralz dev run does, awaits its readiness within --ready-timeout and sends
// the cases to its first http listener and those with tls to its first https
// one, those of mqtt to its first mqtt or mqtts one, and those of message
// through its admin port to its event sources, which connect to no broker. Then
// it stops ruralzd at once, cutting its Drain short, since nobody else uses it;
// Ctrl-C lets it drain, as under ruralz dev run. A Bundle that ruralzd refuses
// and does not try again exits 2 at once with the first error of the load, and
// one without a listener that its cases need exits 2 too. A gRPC case without
// descriptors of its own takes those that the Bundle's Upstreams pin. With
// --memory-state-store the test render holds the driver memory in place of the
// Gateway's stateStore, so the cases need no server of a State Store.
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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// help returns the paragraph of ruralz test run --help, for a build that
// sends cases over TLS, and those that are messages, or not.
func help(serves func(milestone.Item) bool) string {
	switch {
	case servesMessages(serves):
		return `Sends the request and expected-response cases of CASES, files and
directories of ruralz.test.v1 case files, to --target URL, or to a local
ruralzd launched on the Bundle --bundle DIR renders: to its first http
listener, and those with tls to its first https one, the devices of mqtt
cases to its first mqtt or mqtts one, and the messages of message cases to
its event sources, which then connect to no broker. Prints one line per
case and a summary; exits 0 when every case passed and 1 when any failed.`
	case servesTLS(serves):
		return `Sends the request and expected-response cases of CASES, files and
directories of ruralz.test.v1 case files, to --target URL, or to a local
ruralzd launched on the Bundle --bundle DIR renders, on its first http
listener, and those with tls on its first https one. Prints one line per
case and a summary; exits 0 when every case passed and 1 when any failed.`
	}
	return `Sends the request and expected-response cases of CASES, files and
directories of ruralz.test.v1 case files, to --target URL, or to a local
ruralzd launched on the Bundle --bundle DIR renders, on its first http
listener. Prints one line per case and a summary; exits 0 when every case
passed and 1 when any failed.`
}

// Options are the dependencies of ruralz test run. The zero value is the
// real machine.
type Options struct {
	// Clock runs the launch's polls, deadlines and exit bound; nil is
	// clock.Real().
	Clock clock.Clock
	// Rand supplies the launch's operator token, the admin client's
	// traceparent IDs and the names of the devices of mqtt cases; nil is
	// crypto/rand.Reader.
	Rand io.Reader
	// Version is the CLI's build version, which ruralzd's holder.json
	// must carry; empty is buildinfo.Get().Version.
	Version string
	// Serves reports the roadmap items that the build serves; nil is
	// milestone.Current().Serves.
	Serves func(milestone.Item) bool
	// Serving is what the build serves, which decides the apiVersions and the
	// Policy types of the Bundle that --bundle renders; nil is milestone.Current().
	Serving *milestone.Serving
	// Launch holds the launcher's own dependencies; its Clock, Rand and
	// Version are taken from these Options.
	Launch launch.Options
	// Notify and StopNotify register and unregister the channel of the
	// SIGINT and SIGTERM signals forwarded to ruralzd; nil is os/signal's.
	Notify     func(c chan<- os.Signal, sig ...os.Signal)
	StopNotify func(c chan<- os.Signal)
}

// serves returns what the build serves.
func (o Options) serves() func(milestone.Item) bool {
	if o.Serves == nil {
		return milestone.Current().Serves
	}
	return o.Serves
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
		Help:    help(o.serves()),
		Args: []command.Arg{{
			Name: "CASES", Usage: "Case files and directories", Repeat: true, Complete: command.CompleteFile,
		}},
		New: func() command.Command { return &runCommand{opts: o} },
	}
}

// runCommand is one run of ruralz test run.
type runCommand struct {
	opts   Options
	flags  *command.Flags
	bundle string
	target string
	// render says how --bundle is rendered.
	render       envflags.Flags
	overrides    string
	memory       bool
	ruralzd      string
	output       string
	readyTimeout time.Duration
}

// Flags binds the target, Bundle and launcher flags.
func (c *runCommand) Flags(f *command.Flags) {
	c.flags = f
	usage, target := "Launch a local ruralzd on this Bundle and send the cases to its first http listener", "Send the cases to this http or https URL"
	if servesTLS(c.opts.serves()) {
		usage += ", those with tls to its first https one"
	}
	if servesMessages(c.opts.serves()) {
		usage += ", and messages to its first mqtt or mqtts one or its event sources"
		target += ", or mqtt cases to this mqtt or mqtts one"
	}
	f.String(&c.bundle, "bundle", "DIR", "", usage, command.CompleteFile)
	f.String(&c.target, "target", "URL", "", target, command.CompleteNone)
	c.render.Bind(f, envflags.Options{Note: " (with --bundle)"})
	f.String(&c.overrides, "secret-overrides", "FILE", "",
		"Local files replacing secretRefs: provider:name keys, file path values (with --bundle)", command.CompleteFile)
	f.Bool(&c.memory, "memory-state-store", "Replace the Gateway's stateStore with driver memory (with --bundle)")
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
	files, err := loadCases(ctx, sio, args, c.opts.serves())
	if err != nil {
		return err
	}
	out := newPrinter(sio, c.output == "json")
	if c.target != "" {
		base, _ := url.Parse(c.target)
		if err := misfits(files, base).exit(sio); err != nil {
			return err
		}
		at := addresses{plain: base, secure: base}
		if isMQTT(base) {
			at = addresses{mqtt: base, mqtts: base}
		}
		t := newTarget(at, c.opts.launchOptions().Clock, c.opts.Rand)
		t.proxy = http.ProxyFromEnvironment
		failed, err := t.run(ctx, files, out.report)
		if err != nil {
			return err
		}
		return out.finish(failed)
	}
	return c.runBundle(ctx, sio, files, out)
}

// misfits returns the problems of the cases that --target base cannot take:
// the messages of event sources, which only a launched ruralzd takes, cases
// that speak another protocol than the URL, tls where the URL has none, and
// messages of gRPC that nothing describes, since only a Bundle names descriptor
// sets of its own.
func misfits(files []*caseFile, base *url.URL) problems {
	device := isMQTT(base)
	var probs problems
	if !device {
		probs = describe(files, "messages need descriptors with --target")
	}
	for _, f := range files {
		for _, c := range f.cases {
			switch {
			case c.protocol == protocolMessage:
				probs.add(f.path, c.pos, "protocol message needs --bundle: no --target has an event source that takes its message")
			case device && c.protocol != protocolMQTT:
				probs.add(f.path, c.pos, "protocol %s needs an http or https --target", c.protocol)
			case !device && c.protocol == protocolMQTT:
				probs.add(f.path, c.pos, "protocol mqtt needs an mqtt or mqtts --target")
			case c.tls != nil && base.Scheme != "https" && base.Scheme != schemeMQTTS:
				probs.add(f.path, c.tls.pos, "tls needs an %s --target", map[bool]string{false: "https", true: schemeMQTTS}[device])
			}
		}
	}
	return probs
}

// check refuses flag values the command cannot run with: none or both of
// --bundle and --target, a --target that is no URL of a protocol it speaks, the
// Bundle and launch flags without --bundle, Bundle flags that name no one
// Environment (envflags.Flags.Check, One), empty file flags, and --bundle
// on a platform without ruralzd.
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
		if err := c.checkTarget(); err != nil {
			return err
		}
		for _, name := range []string{"env", "environments", "control", "token-file", "ca-file", "secret-overrides", "memory-state-store", "ready-timeout", "ruralzd"} {
			if c.flags.IsSet(name) {
				return command.Usagef("--%s needs --bundle", name)
			}
		}
		return nil
	}
	if sio.GOOS == "windows" {
		return command.NoResultf("--bundle is not planned on windows: there is no ruralzd build; use --target URL or WSL")
	}
	if err := c.render.Check(false); err != nil {
		return err
	}
	if err := c.render.One("ruralz test run"); err != nil {
		return err
	}
	if c.flags.IsSet("secret-overrides") && c.overrides == "" {
		return command.Usagef("--secret-overrides needs a file")
	}
	if c.flags.IsSet("ruralzd") && c.ruralzd == "" {
		return command.Usagef("--ruralzd needs a path")
	}
	return nil
}

// checkTarget refuses a --target that is neither an http or https URL nor, in
// a build that sends cases that are messages, an mqtt or mqtts one.
func (c *runCommand) checkTarget() error {
	u, err := url.Parse(c.target)
	messages := servesMessages(c.opts.serves())
	switch {
	case err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.RawQuery == "" && u.Fragment == "":
		return nil
	case err == nil && isMQTT(u) && messages:
		return nil
	case err == nil && isMQTT(u):
		return command.Usagef("--target %q: an mqtt or mqtts URL is %s", c.target, protocolItems()[protocolMQTT].Tag())
	case messages:
		return command.Usagef("--target %q is neither an http or https URL without query or fragment nor mqtt://HOST[:PORT] or mqtts://HOST[:PORT]", c.target)
	default:
		return command.Usagef("--target %q is not an http or https URL without query or fragment", c.target)
	}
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

// report prints one case's result. A line of text passes through
// command.Printable: a failure repeats what the target sent.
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
		return p.out.Line(command.Printable("PASS " + r.File + ": " + r.Case))
	}
	line := "FAIL " + r.File + ": " + r.Case + ": " + r.Failures[0]
	for _, f := range r.Failures[1:] {
		line += "; " + f
	}
	return p.out.Line(command.Printable(line))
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
