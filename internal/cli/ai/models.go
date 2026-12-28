// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"cmp"
	"context"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Output formats of the --output flag.
const (
	outputText = "text"
	outputJSON = "json"
)

// modelsHelp is the paragraph of ruralz ai models --help.
const modelsHelp = `Lists the candidates of every AIModel, one per line: the AIModel, whose name
clients send as the model, and its strategy; then the candidate, its AIProvider
with the dialect and region, the provider's model, the weight, the prices of a
million input and output tokens, and the when expression that admits it. The
candidates keep the order of their AIModel. Reads a Bundle, or with --revision a
Revision of the Ruralz Control that --control names, --env then naming the
Environment that recorded it. --output json adds the other prices. Exits 2 when
the Bundle is invalid.`

// ModelsSpec returns the ruralz ai models command.
func ModelsSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"ai", "models"},
		Summary: "List AIModel candidates",
		Help:    modelsHelp,
		Args: []command.Arg{{
			// No Default, which Run could not tell from a DIR given beside
			// --revision.
			Name: "DIR", Usage: "Bundle directory or one-file Bundle, in place of --revision (default .)",
			Optional: true, Complete: command.CompleteFile,
		}},
		Planned: planned(),
		New:     func() command.Command { return &modelsCommand{opts: o} },
	}
}

// modelsCommand is one run of ruralz ai models.
type modelsCommand struct {
	opts     Options
	f        *command.Flags
	bundle   envflags.Flags
	revision string
	output   string
}

// Flags binds the Bundle flags, --revision and --output text or json.
func (c *modelsCommand) Flags(f *command.Flags) {
	c.f = f
	c.bundle.Bind(f, envflags.Options{Control: "that --revision, and --env without --environments, are read from"})
	f.String(&c.revision, "revision", "sha256:DIGEST", "",
		"The Revision of --control to read in place of DIR, by its digest or as rev-<12 hex>", command.CompleteNone)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run lists the candidates. An invalid Bundle has none to list: it prints
// its diagnostics and exits 2.
func (c *modelsCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if err := c.check(args); err != nil {
		return err
	}
	r, err := bundle.NewReader(sio, bundle.Options{Clock: c.opts.Clock, Pipeline: c.opts.Pipeline, Serving: c.opts.Serving}, &c.bundle)
	if err != nil {
		return err
	}
	res, err := c.read(ctx, r, args)
	if err != nil {
		return err
	}
	r.Diagnostics(res.Diagnostics)
	if res.HasErrors() || res.Validated == nil {
		return command.Exit(command.ExitNoResult)
	}
	rows := candidates(res.Validated.Bundle)
	if c.output == outputJSON {
		err = command.WriteJSON(sio.Stdout, rows)
	} else {
		err = writeTable(sio.Stdout, rows)
	}
	if err != nil {
		return command.NoResultf("write standard output: %w", err)
	}
	return nil
}

// read runs the Bundle that args names, "." without one, or the Revision
// of --revision.
func (c *modelsCommand) read(ctx context.Context, r *bundle.Reader, args []string) (*pipeline.Result, error) {
	if c.f.IsSet("revision") {
		return r.Revision(ctx, c.revision)
	}
	dir := "."
	if len(args) > 0 {
		dir = args[0]
	}
	return r.Dir(ctx, dir)
}

// check refuses the flag combinations ruralz ai models does not take: a
// Bundle takes the flags of every reader that renders one Environment, and
// a Revision, rendered already, takes neither DIR nor --environments and
// comes from the Ruralz Control of --control.
func (c *modelsCommand) check(args []string) error {
	if !c.f.IsSet("revision") {
		if err := c.bundle.Check(true); err != nil {
			return err
		}
		if c.bundle.Env == "" || c.bundle.File != "" {
			if err := c.bundle.API.Unused("--revision, and --env without --environments"); err != nil {
				return err
			}
		}
		return c.bundle.One("ruralz ai models")
	}
	if _, err := revision.Parse(c.revision); err != nil {
		if _, err := revision.ParseDisplay(c.revision); err != nil {
			return command.Usagef("--revision %q: name the Revision by its digest, sha256:<64 hex>, or as rev-<12 hex>", c.revision)
		}
	}
	switch {
	case len(args) > 0:
		return command.Usagef("--revision takes the place of DIR: give it or %s, not both", args[0])
	case c.f.IsSet("environments"):
		return command.Usagef("--environments applies to DIR: a Revision is rendered already")
	case c.bundle.API.URL == "":
		return command.Usagef("--revision needs --control and --token-file: a Revision is read from Ruralz Control")
	}
	return c.bundle.CheckName("env", c.bundle.Env)
}

// row is one candidate of an AIModel, an object of --output json.
type row struct {
	// AIModel is the metadata.name of the AIModel, the model clients send.
	AIModel string `json:"aiModel"`
	// Strategy is the AIModel's.
	Strategy v1alpha1.AIModelStrategy `json:"strategy"`
	// Candidate is the candidate's name.
	Candidate string `json:"candidate"`
	// Provider is the metadata.name of its AIProvider, and Dialect and
	// Region that AIProvider's.
	Provider string             `json:"provider"`
	Dialect  v1alpha1.AIDialect `json:"dialect"`
	Region   string             `json:"region,omitempty"`
	// Model is the provider's model identifier.
	Model string `json:"model"`
	// Weight is the candidate's, absent when it sets none.
	Weight *int32 `json:"weight,omitempty"`
	// Price is what the AIProvider's pricing says of the model, absent when
	// it says nothing.
	Price *priceEntry `json:"price,omitempty"`
	// When is the expression that admits the candidate, absent when it has
	// none.
	When string `json:"when,omitempty"`
}

// priceEntry is the entry of an AIProvider's pricing for one model.
type priceEntry struct {
	// Currency and Version are the price table's.
	Currency string `json:"currency"`
	Version  string `json:"version"`
	// ModelPrice holds the prices, decimals in their canonical form.
	v1alpha1.ModelPrice
	// Model stands in front of ModelPrice's, which the row holds already,
	// and stays empty.
	Model string `json:"model,omitempty"`
}

// candidates returns the rows of the AIModels of b, which are in canonical
// order, and of each its candidates in the order it lists them.
func candidates(b *hub.Bundle) []row {
	rows := []row{}
	for _, r := range b.Resources() {
		m, ok := hub.Object[v1alpha1.AIModel](r)
		if !ok || m == nil {
			continue
		}
		for _, c := range m.Spec.Candidates {
			one := row{
				AIModel: r.Name, Strategy: m.Spec.Strategy, Candidate: c.Name,
				Provider: c.Provider, Model: c.Model, Weight: c.Weight, When: c.When,
			}
			res, _ := b.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: c.Provider})
			if p, ok := hub.Object[v1alpha1.AIProvider](res); ok && p != nil {
				one.Dialect, one.Region = p.Spec.Dialect, p.Spec.Region
				if e := provider.Price(&p.Spec, c.Model); e != nil {
					one.Price = &priceEntry{Currency: p.Spec.Pricing.Currency, Version: p.Spec.Pricing.Version, ModelPrice: *e}
				}
			}
			rows = append(rows, one)
		}
	}
	return rows
}

// writeTable writes rows as a table, its header alone without any. INPUT and
// OUTPUT are the prices of a million tokens.
func writeTable(w io.Writer, rows []row) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	line := func(cells ...string) { _, _ = io.WriteString(tw, strings.Join(cells, "\t")+"\n") }
	line("AIMODEL", "STRATEGY", "CANDIDATE", "PROVIDER", "DIALECT", "REGION", "MODEL", "WEIGHT", "INPUT", "OUTPUT", "CURRENCY", "WHEN")
	for _, r := range rows {
		weight, input, output, currency := "", "", "", ""
		if r.Weight != nil {
			weight = strconv.Itoa(int(*r.Weight))
		}
		if p := r.Price; p != nil {
			input, output, currency = decimal(p.InputPerMillionTokens), decimal(p.OutputPerMillionTokens), p.Currency
		}
		line(cell(r.AIModel), cell(string(r.Strategy)), cell(r.Candidate), cell(r.Provider), cell(string(r.Dialect)),
			cell(r.Region), cell(r.Model), cell(weight), cell(input), cell(output), cell(currency), cell(r.When))
	}
	return tw.Flush()
}

// cell is s as a table shows it: on one line, a run of white space as one
// space, and "-" when it is empty.
func cell(s string) string {
	return cmp.Or(command.Printable(strings.Join(strings.Fields(s), " ")), "-")
}

// decimal is the price d, empty for one the entry leaves out.
func decimal(d *v1alpha1.Decimal) string {
	if d == nil {
		return ""
	}
	return string(*d)
}
