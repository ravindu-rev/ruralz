// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	_ "embed"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// outputYAML is the --output format of ruralz ai calibrate for a Bundle.
const outputYAML = "yaml"

// maxPromptsBytes is the longest text that --prompts takes (target).
const maxPromptsBytes = 1 << 20

// sample is what ruralz ai calibrate measures with unless --prompts names
// another text: prose, code and other languages, short enough for the
// smallest default context of an ollama server.
//
//go:embed sample.txt
var sample string

// calibrateHelp is the text of ruralz ai calibrate --help.
const calibrateHelp = `Has the AIProvider of every candidate count the tokens of a text for the
candidate's model, divides by the count of the Node's own estimator, and prints
the tokenEstimate to paste into the AIProvider: per model, that ratio rounded up
to two decimals. No file changes. Until a Bundle holds the ratios, a Node
estimates every model as one of OpenAI's, so a Token Budget can overshoot.

The text is a sample of prose, code and several languages, or that of --prompts,
which then goes to every provider measured. A count endpoint generates nothing;
an ollama server has none, so it generates one token.

Each provider is called at its baseUrl with its credentials. Their secretRefs
resolve as on a Node, from RURALZ_SECRET_* variables, files below
RURALZ_SECRET_ROOT and the Vault of the RURALZ_VAULT_* settings, unless
--secret-overrides names a local file for them, as a kubernetes one needs.
ruralz cannot sign for credentials.sigv4: measure such a provider with --env and
an overlay that gives it an Amazon Bedrock API key and a baseUrl.

A model that cannot be measured prints its cause on standard error. The others
are still measured, and the command exits 2, as it does for an invalid Bundle.`

// CalibrateSpec returns the ruralz ai calibrate command.
func CalibrateSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"ai", "calibrate"},
		Summary: "Measure tokenEstimate ratios with each provider's own token counts",
		Help:    calibrateHelp,
		Args: []command.Arg{{
			Name: "DIR", Usage: "Bundle directory or one-file Bundle", Optional: true, Default: ".",
			Complete: command.CompleteFile,
		}},
		Planned: planned(),
		New:     func() command.Command { return &calibrateCommand{opts: o} },
	}
}

// calibrateCommand is one run of ruralz ai calibrate.
type calibrateCommand struct {
	opts      Options
	f         *command.Flags
	bundle    envflags.Flags
	overrides string
	prompts   string
	output    string
}

// Flags binds the Bundle flags, --secret-overrides, --prompts and --output
// yaml or json.
func (c *calibrateCommand) Flags(f *command.Flags) {
	c.f = f
	c.bundle.Bind(f, envflags.Options{})
	f.String(&c.overrides, "secret-overrides", "FILE", "",
		"Local files replacing secretRefs: provider:name keys, file path values", command.CompleteFile)
	f.String(&c.prompts, "prompts", "FILE", "",
		"Your own text to measure with, sent to every provider: UTF-8 of at most 1 MiB", command.CompleteFile)
	f.Output(&c.output, outputYAML, outputYAML, outputJSON)
}

// Run measures every AIProvider and model that a candidate names and prints
// the ratios. An invalid Bundle names none: it prints its diagnostics and
// exits 2.
func (c *calibrateCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if err := c.check(); err != nil {
		return err
	}
	text, err := c.text()
	if err != nil {
		return err
	}
	var overrides *launch.Overrides
	if c.overrides != "" {
		if overrides, err = launch.ReadOverrides(ctx, c.overrides); err != nil {
			return err
		}
	}
	guard, err := egress.ParseAllow(launch.FetchAllow(sio.LookupEnv))
	if err != nil {
		return command.NoResult(err)
	}
	r, err := bundle.NewReader(sio, bundle.Options{Clock: c.opts.Clock, Pipeline: c.opts.Pipeline, Serving: c.opts.Serving}, &c.bundle)
	if err != nil {
		return err
	}
	res, err := r.Rendered(ctx, args[0])
	if err != nil {
		return err
	}
	r.Diagnostics(res.Diagnostics)
	if res.HasErrors() || res.Validated == nil {
		return command.Exit(command.ExitNoResult)
	}
	accounts := accountsOf(res)
	from, err := newSecrets(sio, c.opts.clock(), accounts, res.Validated.Secrets, overrides)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		_, _ = fmt.Fprintln(sio.Stderr, "the Bundle has no AIModel, so there is nothing to measure")
	} else {
		m := &meter{clock: c.opts.clock(), text: text, guard: guard, tls: c.opts.tls(), secrets: from}
		if err := m.measure(ctx, accounts); err != nil {
			return err
		}
	}
	return c.print(sio, accounts, text)
}

// check refuses the Bundle flags that name no one Environment and a flag
// that names a file given empty.
func (c *calibrateCommand) check() error {
	if err := c.bundle.Check(false); err != nil {
		return err
	}
	if err := c.bundle.One("ruralz ai calibrate"); err != nil {
		return err
	}
	for _, f := range []struct{ name, value string }{{"secret-overrides", c.overrides}, {"prompts", c.prompts}} {
		if c.f.IsSet(f.name) && f.value == "" {
			return command.Usagef("--%s needs a file", f.name)
		}
	}
	return nil
}

// text returns the text to measure with: that of --prompts, without a byte
// order mark, or the sample. One that no provider could count, or that is
// longer than the command takes, is a usage error, which repeats nothing of
// it.
func (c *calibrateCommand) text() (string, error) {
	if c.prompts == "" {
		return sample, nil
	}
	f, err := os.Open(c.prompts)
	if err != nil {
		return "", unreadable(c.prompts, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxPromptsBytes+1))
	if err != nil {
		return "", unreadable(c.prompts, err)
	}
	refuse := func(why string) (string, error) { return "", command.Usagef("--prompts %s: %s", c.prompts, why) }
	switch text, _ := bytes.CutPrefix(b, []byte("\xef\xbb\xbf")); {
	case len(b) > maxPromptsBytes:
		return refuse("it is longer than 1 MiB")
	case bytes.HasPrefix(b, []byte("\xff\xfe")), bytes.HasPrefix(b, []byte("\xfe\xff")):
		return refuse("it is UTF-16 text: convert it to UTF-8 first")
	case !utf8.Valid(text):
		return refuse("it is not UTF-8 text")
	case len(bytes.TrimSpace(text)) == 0:
		return refuse("it holds no text")
	default:
		return string(text), nil
	}
}

// account is an AIProvider that a candidate names, and what it is measured
// for.
type account struct {
	name string
	// apiVersion is the one the Bundle writes the AIProvider in.
	apiVersion string
	spec       *v1alpha1.AIProviderSpec
	// models are the models that candidates have it serve, each once, in the
	// order of their names, and measured what became of each.
	models   []string
	measured []measurement
	// secrets say where the values of its credentials come from.
	secrets []source
}

// measurement is the count of a provider for one of its models, or why there
// is none.
type measurement struct {
	tokens int64
	err    error
}

// accountsOf returns the AIProviders that the candidates of the Bundle of res
// name, in the order of their names.
func accountsOf(res *pipeline.Result) []*account {
	b, versions := res.Validated.Bundle, map[string]string{}
	for _, r := range res.Rendered {
		if r.ID.Kind == v1alpha1.KindAIProvider {
			versions[r.ID.Name] = r.APIVersion
		}
	}
	models := map[string][]string{}
	for _, r := range b.Resources() {
		if m, ok := hub.Object[v1alpha1.AIModel](r); ok && m != nil {
			for _, c := range m.Spec.Candidates {
				models[c.Provider] = append(models[c.Provider], c.Model)
			}
		}
	}
	var out []*account
	for _, name := range slices.Sorted(maps.Keys(models)) {
		found, _ := b.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: name})
		// Validation refuses a candidate whose AIProvider the Bundle lacks.
		if p, ok := hub.Object[v1alpha1.AIProvider](found); ok && p != nil {
			a := &account{name: name, apiVersion: versions[name], spec: &p.Spec, models: slices.Compact(slices.Sorted(slices.Values(models[name])))}
			a.measured = make([]measurement, len(a.models))
			out = append(out, a)
		}
	}
	return out
}

// print writes the ratios of the models that were counted to standard output
// and why the others were not to standard error, and exits 2 when there are
// any.
func (c *calibrateCommand) print(sio command.IO, accounts []*account, text string) error {
	failed := false
	for _, a := range accounts {
		for i, r := range a.measured {
			if r.err != nil {
				failed = true
				_, _ = fmt.Fprintln(sio.Stderr, command.Printable(
					fmt.Sprintf("ruralz ai calibrate: AIProvider %s, model %s: %v", a.name, a.models[i], r.err)))
			}
		}
	}
	rows, err := ratios(accounts, text, c.opts.clock())
	if err != nil {
		return command.NoResultf("count the tokens of the text: %w", err)
	}
	var out bytes.Buffer
	if c.output == outputJSON {
		err = command.WriteJSON(&out, rows)
	} else {
		err = writeEstimates(&out, rows)
	}
	if err == nil {
		_, err = sio.Stdout.Write(out.Bytes())
	}
	if err != nil {
		return command.NoResultf("write standard output: %w", err)
	}
	if failed {
		return command.Exit(command.ExitNoResult)
	}
	return nil
}

// ratioRow is the ratio of one AIProvider and model, an object of --output
// json.
type ratioRow struct {
	// Provider is the metadata.name of the AIProvider and Model its model
	// identifier.
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Ratio is the ratio of a tokenEstimate, a decimal.
	Ratio string `json:"ratio"`
	// apiVersion is that of the AIProvider, for its YAML document alone.
	apiVersion string
}

// ratios returns a row per model of accounts that was counted.
func ratios(accounts []*account, text string, clk clock.Clock) ([]ratioRow, error) {
	rows := []ratioRow{}
	own := int64(0)
	for _, a := range accounts {
		for i, r := range a.measured {
			if r.err != nil {
				continue
			}
			if own == 0 {
				// Loading the encoding takes time and memory, so it is loaded
				// for the first count alone.
				e, err := estimate.New(clk)
				if err != nil {
					return nil, err
				}
				own = max(e.Count([]byte(text)), 1)
			}
			rows = append(rows, ratioRow{Provider: a.name, Model: a.models[i], Ratio: ratio(r.tokens, own), apiVersion: a.apiVersion})
		}
	}
	return rows, nil
}

// ratio returns how many tokens of a provider that counted tokens one of the
// own tokens of the estimator stands for, as a decimal with one or two places.
// It is rounded up, as an estimate that is too low overshoots a Token Budget.
func ratio(tokens, own int64) string {
	hundredths := tokens / own * 100
	if rest := tokens % own; rest > 0 {
		hundredths += (rest*100 + own - 1) / own
	}
	places := strconv.FormatInt(hundredths%100+100, 10)[1:]
	return strconv.FormatInt(hundredths/100, 10) + "." + places[:1] + strings.TrimSuffix(places[1:], "0")
}

// writeEstimates writes rows as YAML, one AIProvider per provider that holds
// its tokenEstimate alone: the lines below spec are those to paste, and a
// whole document is an overlay of an Environment, so it has the apiVersion
// that the Bundle writes the AIProvider in, as an overlay must (RZ-CFG-030).
func writeEstimates(w io.Writer, rows []ratioRow) error {
	var docs []*tree.Node
	var models *tree.Node
	for i, r := range rows {
		if i == 0 || r.Provider != rows[i-1].Provider {
			models = &tree.Node{Kind: tree.KindList}
			docs = append(docs, object(
				member{"apiVersion", scalar(r.apiVersion)},
				member{"kind", scalar(string(v1alpha1.KindAIProvider))},
				member{"metadata", object(member{"name", scalar(r.Provider)})},
				member{"spec", object(member{"tokenEstimate", object(member{"models", models})})},
			))
		}
		models.Items = append(models.Items, object(member{"model", scalar(r.Model)}, member{"ratio", scalar(r.Ratio)}))
	}
	if len(docs) == 0 {
		return nil
	}
	return render.Encode(w, docs, render.FormatYAML)
}

// member is one member of an object.
type member struct {
	key   string
	value *tree.Node
}

// object returns the node of an object with the members ms.
func object(ms ...member) *tree.Node {
	n := &tree.Node{Kind: tree.KindMap}
	for _, m := range ms {
		n.Set(m.key, tree.Pos{}, m.value)
	}
	return n
}

// scalar returns the node of the string s.
func scalar(s string) *tree.Node { return &tree.Node{Kind: tree.KindString, Text: s} }

// clock returns the configured clock, or the real one.
func (o Options) clock() clock.Clock {
	if o.Clock == nil {
		return clock.Real()
	}
	return o.Clock
}

// tls returns the client configuration of the calls to providers and token
// endpoints, whose certificates are valid by the configured clock.
func (o Options) tls() *tls.Config {
	c := cmp.Or(o.TLS, tlsconf.IdentityProvider()).Clone()
	c.Time = o.clock().Now
	return c
}
