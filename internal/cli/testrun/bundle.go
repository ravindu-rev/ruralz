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
	err = c.launched(ctx, sio, launchParts{errw: errw, sup: sup, renderer: renderer, ws: ws, bin: bin, lo: lo}, files, out)
	sup.ShutdownAtOnce(ctx)
	sup.Close()
	if rmErr := ws.Remove(); rmErr != nil {
		_ = errw.Line("warning: " + rmErr.Error())
	}
	return err
}

// launchParts are the parts of one launch.
type launchParts struct {
	errw     *command.LineWriter
	sup      *launch.Supervisor
	renderer *launch.Renderer
	ws       *launch.Workspace
	bin      string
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
	plain, secure, err := listenersFor(files, rend.Listeners, c.opts.serves())
	if err != nil {
		return err
	}
	pins, err := pinsFor(files, rend.Bundle, sio)
	if err != nil {
		return err
	}
	if err := lp.renderer.Swap(rend); err != nil {
		return err
	}
	if sup.Admin, err = launch.NewAdmin(sio, rend.AdminURL(), lp.ws, lp.lo); err != nil {
		return err
	}
	if sup.Child, err = launch.Start(ctx, launch.StartOptions{
		Binary:  lp.bin,
		Environ: launch.Environ(sio.Environ, lp.ws, c.overrides != "", ""),
		Logs:    sio.Stderr,
	}, lp.lo); err != nil {
		return err
	}
	if err := sup.AwaitReady(ctx, c.readyTimeout); err != nil {
		return err
	}
	for _, line := range rend.Mapping() {
		_ = errw.Line(line)
	}
	out.revision, out.testDigest = rend.Revision.String(), rend.TestDigest.String()
	t := newTarget(plain, secure, lp.lo.Clock)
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

// listenersFor returns the URLs of the listeners that the cases of files go
// to: the first http listener for those without tls, and the first https one
// for those with it, each nil when no case needs it. A Bundle without a
// listener that a case needs exits 2.
func listenersFor(files []*caseFile, listeners []launch.Listener, serves func(milestone.Item) bool) (plain, secure *url.URL, err error) {
	first := func(protocol v1alpha1.ListenerProtocol) (*url.URL, error) {
		i := slices.IndexFunc(listeners, func(l launch.Listener) bool { return l.Protocol == string(protocol) })
		if i < 0 {
			return nil, nil
		}
		return url.Parse(listeners[i].URL())
	}
	if needed(files, func(c *testCase) bool { return c.tls == nil }) {
		if plain, err = first(v1alpha1.ListenerProtocolHTTP); err != nil {
			return nil, nil, err
		}
		if plain == nil {
			return nil, nil, noHTTPListener(serves)
		}
	}
	if needed(files, func(c *testCase) bool { return c.tls != nil }) {
		if secure, err = first(v1alpha1.ListenerProtocolHTTPS); err != nil {
			return nil, nil, err
		}
		if secure == nil {
			return nil, nil, command.NoResultf("the Bundle has no https listener to send the cases with tls to")
		}
	}
	return plain, secure, nil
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
