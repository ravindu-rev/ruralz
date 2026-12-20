// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"errors"
	"net/url"
	"os"
	"runtime"
	"syscall"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
)

// workspacePrefix starts the name of test run's private directory.
const workspacePrefix = "ruralz-test-"

// runBundle renders --bundle into a test render with every port
// rewritten, launches ruralzd on it, awaits its readiness, sends the cases
// to its first http listener and stops it (package documentation
// "Running"). A render that fails prints its diagnostics and exits 1.
// The private directory is removed once the child has exited.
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
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: cc, Workers: runtime.GOMAXPROCS(0), Now: lo.Clock.Now,
	})
	if err != nil {
		return command.NoResultf("build the configuration pipeline: %w", err)
	}
	if c.environments != "" {
		if err := readEnvironments(ctx, p, c.environments); err != nil {
			return err
		}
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
		Source: c.bundle, Environments: c.environments, Environment: c.env,
		Variables: subst.Environ(sio.Environ), EphemeralPorts: true, Overrides: c.overrides,
	})
	err = c.launched(ctx, sio, launchParts{errw: errw, sup: sup, renderer: renderer, ws: ws, bin: bin, lo: lo}, files, out)
	sup.Close()
	if sup.Child != nil && !sup.Child.Exited() {
		sup.Shutdown()
	}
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
// on standard error and runs the cases; the caller stops the child.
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
		_ = errw.Line(w)
	}
	var listener *launch.Listener
	for i := range rend.Listeners {
		if rend.Listeners[i].Protocol == "http" {
			listener = &rend.Listeners[i]
			break
		}
	}
	if listener == nil {
		return command.NoResultf("%w", errNoHTTPListener)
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
	base, err := url.Parse(listener.URL())
	if err != nil {
		return command.NoResultf("listener %s: %w", listener.Name, err)
	}
	failed, err := newTarget(base, false).run(ctx, files, out.report)
	if err != nil {
		if ctx.Err() != nil {
			return sup.Stop(ctx)
		}
		return err
	}
	return out.finish(failed)
}

// printDiagnostics prints ds on standard error, one line each.
func printDiagnostics(errw *command.LineWriter, ds diag.List) {
	for _, d := range ds {
		_ = errw.Raw(d.AppendText(nil))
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

// readEnvironments reads the --environments file, refusing one that
// cannot be read or declares no Environment, exit 2.
func readEnvironments(ctx context.Context, p *pipeline.Pipeline, file string) error {
	envs, err := p.ReadEnvironments(ctx, loader.Source{Path: file})
	if err != nil {
		if errors.Is(err, loader.ErrSource) {
			return command.NoResultf("cannot read --environments %s: %w", file, err)
		}
		return err
	}
	if len(envs.FileOrder()) == 0 && !envs.Diagnostics().HasErrors() {
		return command.NoResultf("no Environment in %s", file)
	}
	return nil
}
