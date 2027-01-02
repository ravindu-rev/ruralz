// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"errors"
	"net/url"
	"os"
	"runtime"
	"slices"
	"syscall"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// workspacePrefix starts the name of test run's private directory.
const workspacePrefix = "ruralz-test-"

// runBundle renders --bundle into a test render with every port
// rewritten, launches ruralzd on it, awaits its readiness, sends the cases
// to its first http listener, and those with tls to its first https one, and
// stops it at once, as only the cases used it (package documentation
// "Running"). A render that fails prints its diagnostics and exits 1. The
// private directory is removed once the child has exited.
func (c *runCommand) runBundle(ctx context.Context, sio command.IO, files []*caseFile, out *printer) error {
	if err := checkSource(c.bundle); err != nil {
		return err
	}
	lo := c.opts.launchOptions()
	cc, err := cel.New()
	if err != nil {
		return command.NoResultf("build the configuration pipeline: %w", err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: cc, Workers: runtime.GOMAXPROCS(0), Now: lo.Clock.Now,
		Serving: c.opts.Serving,
	})
	if err != nil {
		return command.NoResultf("build the configuration pipeline: %w", err)
	}
	if err := c.render.Load(ctx, p, restclient.Options{Stderr: sio.Stderr, Clock: lo.Clock}, c.render.Env); err != nil {
		return err
	}
	if c.overrides != "" {
		if err := launch.CheckOverrides(ctx, c.overrides); err != nil {
			return err
		}
	}
	bin, err := launch.FindRuralzd(sio, c.ruralzd, lo)
	if err != nil {
		return err
	}
	ws, err := launch.NewWorkspace(workspacePrefix, lo.Rand)
	if err != nil {
		return err
	}
	errw := command.NewLineWriter(sio.Stderr)
	sigs := make(chan os.Signal, 4)
	notify, stopNotify := c.opts.notify()
	notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer stopNotify(sigs)
	sup := launch.NewSupervisor(ws, bin, lo, sigs, func(err error) { _ = errw.Line("ruralz test run: " + err.Error()) })
	renderer := launch.NewRenderer(p, ws, launch.Request{
		Source: c.bundle, Environments: c.render.Source(c.render.Env), Environment: c.render.Env,
		Variables: subst.Environ(sio.Environ), EphemeralPorts: true, Overrides: c.overrides, MemoryStateStore: c.memory,
	})
	// However the launch ends, with a panic too, its child and then its private
	// directory go.
	defer func() {
		if err := ws.Remove(); err != nil {
			_ = errw.Line("warning: " + err.Error())
		}
	}()
	defer sup.ShutdownAtOnce(ctx)
	return c.launched(ctx, sio, launchParts{errw: errw, sup: sup, renderer: renderer, ws: ws, lo: lo}, files, out)
}

// launchParts are the parts of one launch.
type launchParts struct {
	errw     *command.LineWriter
	sup      *launch.Supervisor
	renderer *launch.Renderer
	ws       *launch.Workspace
	lo       launch.Options
}

// launched renders, launches, awaits readiness, prints the port mapping
// on standard error and runs the cases. A stop request, as Ctrl-C is, stops
// the child through its Drain; otherwise the caller stops it.
func (c *runCommand) launched(ctx context.Context, sio command.IO, lp launchParts, files []*caseFile, out *printer) error {
	errw, sup := lp.errw, lp.sup
	rend, err := lp.renderer.Render(ctx)
	if err != nil {
		var f *launch.Failure
		if errors.As(err, &f) {
			printDiagnostics(errw, f.Diagnostics)
			return command.Exit(command.ExitNegative)
		}
		return err
	}
	printDiagnostics(errw, rend.Diagnostics)
	for _, w := range rend.Warnings {
		_ = errw.Line(command.Printable(w))
	}
	sources := eventSources(rend.Bundle)
	if err := address(files, sources).exit(sio); err != nil {
		return err
	}
	at, err := listenersFor(files, rend.Listeners, c.opts.serves())
	if err != nil {
		return err
	}
	pins, err := pinsFor(files, rend.Bundle, sio)
	if err != nil {
		return err
	}
	if err := sup.Swap(lp.renderer, rend); err != nil {
		return err
	}
	settings := c.settings(sources)
	if err := sup.Start(ctx, launch.StartOptions{Environ: sio.Environ, Settings: settings, Logs: sio.Stderr}); err != nil {
		return err
	}
	if err := sup.AwaitReady(ctx, c.readyTimeout); err != nil {
		return err
	}
	for _, line := range rend.Mapping() {
		_ = errw.Line(line)
	}
	if settings.TestMessages {
		_ = errw.Line(command.Printable("event sources connected to no broker, which take the messages of the cases alone: " + sourceNames(sources)))
	}
	out.revision, out.testDigest = rend.Revision.String(), rend.TestDigest.String()
	t := newTarget(at, lp.lo.Clock, lp.lo.Rand)
	t.deliver = sup.Admin.TestMessage
	t.pinned = pinnedContent{bundle: c.bundle, data: lp.ws.DataDir()}.sets(ctx, pins)
	failed, err := t.run(ctx, files, out.report)
	if err != nil {
		if ctx.Err() != nil {
			return sup.Stop(ctx)
		}
		return err
	}
	return out.finish(failed)
}

// settings returns the settings of the child for a Bundle with the event sources
// sources: wherever there is one, they connect to no broker and take the messages
// of the cases. What this build of the command serves does not matter, since the
// ruralzd can be another one, and no message is to be taken from a broker for a
// test. A ruralzd that serves no event source refuses the Bundle, and one that does
// not know the setting does not start (launch.Supervisor.Start).
func (c *runCommand) settings(sources []eventSource) launch.Settings {
	return launch.Settings{SecretRoot: c.overrides != "", TestMessages: len(sources) > 0}
}

// listenersFor returns the addresses of the listeners that the cases of files
// go to: the first http listener for those without tls, and the first https one
// for those with it, or for mqtt cases the first mqtt and the first mqtts one. A
// Bundle without a listener that a case needs exits 2. A message case needs none.
func listenersFor(files []*caseFile, listeners []launch.Listener, serves func(milestone.Item) bool) (addresses, error) {
	web := func(tls bool) func(*testCase) bool {
		return func(c *testCase) bool { return c.protocol.web() && (c.tls != nil) == tls }
	}
	device := func(tls bool) func(*testCase) bool {
		return func(c *testCase) bool { return c.protocol == protocolMQTT && (c.tls != nil) == tls }
	}
	var at addresses
	for _, l := range []struct {
		url      **url.URL
		protocol v1alpha1.ListenerProtocol
		needs    func(*testCase) bool
		missing  error
	}{
		{&at.plain, v1alpha1.ListenerProtocolHTTP, web(false), noHTTPListener(serves)},
		{&at.secure, v1alpha1.ListenerProtocolHTTPS, web(true), command.NoResultf("the Bundle has no https listener to send the cases with tls to")},
		{&at.mqtt, v1alpha1.ListenerProtocolMQTT, device(false), command.NoResultf("the Bundle has no mqtt listener to send the mqtt cases without tls to")},
		{&at.mqtts, v1alpha1.ListenerProtocolMQTTS, device(true), command.NoResultf("the Bundle has no mqtts listener to send the mqtt cases with tls to")},
	} {
		if !needed(files, l.needs) {
			continue
		}
		i := slices.IndexFunc(listeners, func(have launch.Listener) bool { return have.Protocol == string(l.protocol) })
		if i < 0 {
			return addresses{}, l.missing
		}
		u, err := url.Parse(listeners[i].URL())
		if err != nil {
			return addresses{}, err
		}
		*l.url = u
	}
	return at, nil
}

// noHTTPListener is the error of a Bundle without an http listener for the
// cases that need one.
func noHTTPListener(serves func(milestone.Item) bool) error {
	if item := memberItems()["tls"]; !serves(item) {
		return command.NoResultf("the Bundle has no http listener to send the cases to; cases over TLS are %s", item.Tag())
	}
	return command.NoResultf("the Bundle has no http listener to send the cases without tls to")
}

// needed reports whether any case of files is one that is says.
func needed(files []*caseFile, is func(*testCase) bool) bool {
	return slices.ContainsFunc(files, func(f *caseFile) bool { return slices.ContainsFunc(f.cases, is) })
}

// pinsFor returns the descriptor sets that the Upstreams of b pin when a case
// of files needs one, for messages without descriptors of their own. With no
// set at all each such case is a problem, which exits 2.
func pinsFor(files []*caseFile, b *hub.Bundle, sio command.IO) ([]descriptorPin, error) {
	if !needed(files, (*testCase).undescribed) {
		return nil, nil
	}
	pins := descriptorPins(b)
	if len(pins) > 0 {
		return pins, nil
	}
	return nil, describe(files, "messages need descriptors: no Upstream of the Bundle pins a descriptor set").exit(sio)
}

// describe returns a problem, reason, for each case of files whose messages
// have no descriptors.
func describe(files []*caseFile, reason string) problems {
	var probs problems
	for _, f := range files {
		for _, c := range f.cases {
			if c.undescribed() {
				probs.add(f.path, c.req.pos, "%s", reason)
			}
		}
	}
	return probs
}

// printDiagnostics prints ds on standard error, one line each, which may quote
// the Bundle and an artifact it pins.
func printDiagnostics(errw *command.LineWriter, ds diag.List) {
	for _, d := range ds {
		_ = errw.Line(command.Printable(string(d.AppendText(nil))))
	}
}

// checkSource refuses a source that is missing, unreadable or neither a
// directory nor a regular file, exit 2.
func checkSource(src string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return command.NoResultf("cannot read %s: %w", src, err)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return command.NoResultf("cannot read %s: neither a directory nor a regular file", src)
	}
	return nil
}
