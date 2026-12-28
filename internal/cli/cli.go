// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package cli is the root of the ruralz command-line interface
// (docs/reference/01-cli-and-api-surface.md "CLI command tree"): Run wires
// one process to the command table that Registry builds, whose commands
// take the form ruralz <noun> <verb>, ruralz version and ruralz completion
// being the only exceptions. The table holds every noun and verb of the
// CLI command registry (docs/_meta/foundation-pack.md section 9) and the
// reference's command table: the commands this build runs, from the noun
// packages ai, bundle, control, dev, node, plugin, rollout, testrun and
// trust, version and completion, and every command this build does not
// serve (internal/milestone) as a Planned row, which exits 2 naming its
// milestone and track and stays out of help and completion.
//
// The package holds no state: Registry builds the table per call, and Run
// builds the invocation's streams, environment snapshot and clock, and a
// signal context whose first SIGINT or SIGTERM cancels the command, which
// then exits 130 or 143.
package cli

import (
	"context"
	"io"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli/ai"
	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/completion"
	"github.com/ravindu-rev/ruralz/internal/cli/control"
	"github.com/ravindu-rev/ruralz/internal/cli/dev"
	"github.com/ravindu-rev/ruralz/internal/cli/node"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin"
	"github.com/ravindu-rev/ruralz/internal/cli/rollout"
	"github.com/ravindu-rev/ruralz/internal/cli/testrun"
	"github.com/ravindu-rev/ruralz/internal/cli/trust"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Program is the name of the CLI binary, the first word of every command.
const Program = "ruralz"

// Exit codes of docs/reference/01-cli-and-api-surface.md "Exit codes".
// They never change once released.
const (
	// ExitOK is success with nothing to report.
	ExitOK = command.ExitOK
	// ExitNegative is a negative result, such as an invalid Bundle.
	ExitNegative = command.ExitNegative
	// ExitNoResult is no result: a usage error, unreadable input, an admin
	// error, an unsupported platform.
	ExitNoResult = command.ExitNoResult
	// ExitWaiting is waiting on a person.
	ExitWaiting = command.ExitWaiting
	// ExitInterrupted is an invocation SIGINT ended, 128 plus its number.
	ExitInterrupted = command.ExitInterrupted
	// ExitTerminated is an invocation SIGTERM ended, 128 plus its number.
	ExitTerminated = command.ExitTerminated
)

// Options are the dependencies of the CLI's commands. The zero value is
// the real machine.
type Options struct {
	// Clock runs every deadline, poll and backoff; nil is clock.Real().
	Clock clock.Clock
	// Rand supplies the admin client's traceparent IDs and ruralz dev
	// run's operator token; nil is crypto/rand.Reader.
	Rand io.Reader
	// Version is the CLI's build version; empty is
	// buildinfo.Get().Version.
	Version string
	// Stdin is what a Bundle source "-" reads; nil is os.Stdin.
	Stdin io.Reader
	// Dev holds the launcher's and the signals' dependencies of ruralz dev
	// run; its Clock, Rand and Version come from these Options.
	Dev dev.Options
	// Test holds those of ruralz test run --bundle; its Clock, Rand and
	// Version come from these Options.
	Test testrun.Options
	// Plugin holds those of the plugin commands; its Clock comes from these
	// Options, its Serves from what the build serves.
	Plugin plugin.Options
	// Control holds those of ruralz control serve and join; its Clock
	// comes from these Options.
	Control control.Options
}

// Registry returns the command table of ruralz: the rows of every noun,
// version and completion, with o's dependencies, each summary the purpose
// the reference's command table gives it. A command this build does not
// serve is a Planned row.
func Registry(o Options) []command.Spec { return registry(o, milestone.Current()) }

// registry returns the command table of a build that serves what s says.
func registry(o Options, s milestone.Serving) []command.Spec {
	var specs []command.Spec
	specs = append(specs, bundle.Specs(bundle.Options{Clock: o.Clock, Rand: o.Rand, Version: o.Version, Stdin: o.Stdin})...)
	d := o.Dev
	d.Clock, d.Rand, d.Version = o.Clock, o.Rand, o.Version
	specs = append(specs, dev.Specs(d)...)
	specs = append(specs, node.Specs(node.Options{Clock: o.Clock, Rand: o.Rand, Version: o.Version})...)
	tr := o.Test
	tr.Clock, tr.Rand, tr.Version = o.Clock, o.Rand, o.Version
	tr.Serves = s.Serves
	specs = append(specs, testrun.Specs(tr)...)
	po := o.Plugin
	po.Clock, po.Serves = o.Clock, s.Serves
	specs = append(specs, plugin.Specs(po)...)
	specs = append(specs, trust.Specs(trust.Options{Clock: o.Clock})...)
	co := o.Control
	co.Clock = o.Clock
	specs = append(specs, control.Specs(co)...)
	specs = append(specs, rollout.Specs(rollout.Options{Clock: o.Clock})...)
	specs = append(specs, ai.Specs(ai.Options{Clock: o.Clock})...)
	specs = append(specs, plannedSpecs()...)
	specs = append(specs, versionSpec(o))
	comp := completion.Spec(Program, func() []command.Spec { return registry(o, s) })
	comp.Summary = "Shell completion script"
	return command.Serve(append(specs, comp), s)
}

// Run executes the ruralz CLI with args (without the program name) and
// returns the process exit code. Data goes to stdout; progress, warnings,
// usage and errors go to stderr. The first SIGINT or SIGTERM cancels the
// command, which exits 130 after SIGINT and 143 after SIGTERM; a second
// SIGINT restores the default handling, so a third Ctrl-C kills the
// process.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	ctx, stop := command.SignalContext(ctx)
	defer stop()
	sio := command.NewIO(stdout, stderr, os.Environ(), clock.Real().Now, "")
	return command.Execute(ctx, sio, Program, Registry(Options{}), args)
}

// plannedSpecs returns the commands no noun package has, each a Planned row
// (docs/reference/01-cli-and-api-surface.md "Command table").
func plannedSpecs() []command.Spec {
	gateway := milestone.Item{Milestone: 3, Track: milestone.AI}
	return []command.Spec{
		{Path: []string{"ai", "cost"}, Summary: "Cost attribution from provider-reported usage", Planned: gateway},
		{Path: []string{"ai", "calibrate"}, Summary: "Measure tokenEstimate ratios with each provider's own token counts", Planned: gateway},
	}
}
