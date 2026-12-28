// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
)

// validateHelp is the paragraph of ruralz bundle validate --help.
const validateHelp = `Runs every offline stage of the configuration pipeline and prints each
diagnostic as one line, or with --output json as one JSON array; --online also
runs the online stage, which fetches each Plugin artifact, the policy artifact
of each authz.opa and authz.cedar Policy and each image the Bundle pins,
verified under the plugins policy of --trust-policy-file. With --environments
and no --env it runs once per Environment of the file, in file order. Exits 1
when a diagnostic is an error, 0 otherwise.`

// ValidateSpec returns the ruralz bundle validate command.
func ValidateSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"bundle", "validate"},
		Summary: "Offline validation, source-mapped diagnostics",
		Help:    validateHelp,
		Args:    []command.Arg{dirArg()},
		New:     func() command.Command { return &validateCommand{opts: o} },
	}
}

// validateCommand is one run of ruralz bundle validate.
type validateCommand struct {
	opts     Options
	bundle   envflags.Flags
	registry ociclient.Flags
	online   bool
	output   string
}

// Flags binds the Bundle flags, --online, the registry flags its online
// stage reads and --output text or json.
func (c *validateCommand) Flags(f *command.Flags) {
	c.bundle.Bind(f, envflags.Options{})
	c.registry.Bind(f)
	f.Bool(&c.online, "online", "Also run the online stage: the Plugin, policy artifact and pinned image checks")
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run validates the Bundle and prints its diagnostics as the data.
func (c *validateCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if err := c.bundle.Check(false); err != nil {
		return err
	}
	opts := c.opts
	if c.online {
		var err error
		if opts, err = opts.online(ctx, &c.registry); err != nil {
			return err
		}
	}
	inv, err := start(sio, opts)
	if err != nil {
		return err
	}
	ds, err := c.diagnostics(ctx, inv, args[0])
	if err != nil {
		return err
	}
	var out []byte
	if c.output == outputJSON {
		if out, err = diagnosticsJSON(ds); err != nil {
			return command.NoResult(err)
		}
	} else {
		out = diagnosticLines(ds, "", inv.colors(sio.Stdout))
	}
	if err := inv.writeStdout(out); err != nil {
		return err
	}
	if ds.HasErrors() {
		return command.Negative()
	}
	return nil
}

// diagnostics runs the Bundle that arg names: once per Environment of the
// --environments file without --env, the shared findings first and then
// each Environment's in file order, else once.
func (c *validateCommand) diagnostics(ctx context.Context, inv *invocation, arg string) (diag.List, error) {
	if err := inv.load(ctx, &c.bundle); err != nil {
		return nil, err
	}
	src, err := inv.source(arg)
	if err != nil {
		return nil, err
	}
	if c.bundle.File != "" && c.bundle.Env == "" {
		res, err := inv.p.RunEach(ctx, pipeline.EachRequest{Source: src, Environments: c.bundle.Source(""), Online: c.online})
		if err != nil {
			return nil, sourceError(arg, err)
		}
		out := append(diag.List(nil), res.Shared...)
		for _, run := range res.Runs {
			out = append(out, run.Diagnostics...)
		}
		return out, nil
	}
	req := inv.request(src, &c.bundle)
	req.Online = c.online
	res, err := inv.p.Run(ctx, req)
	if err != nil {
		return nil, sourceError(arg, err)
	}
	return res.Diagnostics, nil
}
