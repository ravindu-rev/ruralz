// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ai implements the ruralz ai commands of
// docs/reference/01-cli-and-api-surface.md ("Plugin, AI and development
// verbs"): ruralz ai calibrate, which measures the token estimates of the
// AIProviders, ruralz ai cost, which adds up usage and cost from access
// logs, and ruralz ai models, which lists the candidates of every AIModel.
//
// # Registration
//
// The package holds no state. Specs returns the rows of the ai noun for the
// root's command table (cli.Registry), and Options the dependencies of its
// commands; the zero value is the real machine.
//
// # ruralz ai calibrate
//
// Renders a Bundle and has the AIProvider of every candidate count the
// tokens of one text for the candidate's model, each provider and model once:
// the sample that the package embeds, or the text of --prompts. It prints
// that count divided by the one of the Node's own estimator as the
// tokenEstimate to author, YAML or with --output json one JSON array.
//
// It is the one command that resolves secretRefs, those of the credentials
// of the providers it measures: from the files of --secret-overrides, else by
// the rules and settings of a Node, but without a Kubernetes client. They go
// to the origin of the provider's baseUrl alone, and those of
// credentials.oauth2 to its token endpoint, through the client that guards a
// Node's own fetches (internal/egress), which follows no redirect. The
// command cannot sign for credentials.sigv4, whose signer the CLI does not
// link.
//
// A model that is not counted prints a cause of fixed text on standard error,
// which never repeats what a provider wrote, and the command then exits 2
// after it has measured the others. No call is retried.
//
// # ruralz ai cost
//
// Reads access logs, JSON lines or OTLP exports, from files or standard
// input, and prints one row per currency, or with --group-by per currency and
// Consumer, Tier, Route, AIModel or AIProvider: the requests, the tokens and
// the cost that the records of internal/ai/usage hold. It sums exactly and
// never across currencies, and holds one row per group in memory, however
// long the logs are. The rows are tables, or with --output csv or json one
// CSV document or JSON array.
//
// The log file that a kubelet keeps of a container has a prefix before each
// line, and a long line in parts. Both are taken off as the log is read, for
// each stream of the container apart, so a record in parts takes no more
// memory than a whole one. A log that is compressed with gzip is unpacked as
// it is read. The content of a log tells what it is, never its name.
//
// What a log holds besides access records is skipped. A damaged record is
// left out with a warning, and the command still exits 0. A log that cannot
// be read exits 2 without any row, and so does gzip data that breaks off, is
// damaged or unpacks to far more than a log does.
//
// # ruralz ai models
//
// Reads a Bundle, or with --revision a Revision of Ruralz Control, as every
// Bundle reader of the CLI does (bundle.Reader), and prints one row per
// candidate: the AIModels in canonical order, the candidates of each in the
// order the AIModel lists them. The rows are a table, or with --output json
// one JSON array whose objects also hold the provider's whole price entry
// for the model. A Bundle without an AIModel prints the table's header
// alone, or [].
//
// The diagnostics of a Bundle print on standard error, errors and warnings
// alike. An invalid one has no list and nothing to measure, so ruralz ai
// models and ruralz ai calibrate exit 2, as they do for a source that cannot
// be read.
package ai

import (
	"crypto/tls"
	"io"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Options are the dependencies of the ai commands. The zero value is the
// real machine.
type Options struct {
	// Clock runs the deadlines of the calls to Ruralz Control and to
	// providers and the pipeline's yield timer; nil is clock.Real().
	Clock clock.Clock
	// Pipeline is the configuration pipeline of every run, for a process
	// that runs many commands; nil compiles one per run
	// (bundle.NewPipeline).
	Pipeline *pipeline.Pipeline
	// Serving is what the build serves, which decides the apiVersions and the
	// Policy types of a pipeline that a run compiles; nil is milestone.Current().
	Serving *milestone.Serving
	// Stdin is what ruralz ai cost reads without a FILE and for "-"; nil is
	// os.Stdin.
	Stdin io.Reader
	// TLS is the client configuration of the calls of ruralz ai calibrate, to
	// providers and to the token endpoints of credentials.oauth2; nil is
	// tlsconf.IdentityProvider().
	TLS *tls.Config
}

// stdin returns the configured standard input, or the process's.
func (o Options) stdin() io.Reader {
	if o.Stdin == nil {
		return os.Stdin
	}
	return o.Stdin
}

// Specs returns the rows of the ai noun for the root's command table: the
// noun description and its commands.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"ai"}, Summary: "Calibrate token estimates, add up AI cost and list AIModels"},
		CalibrateSpec(o),
		CostSpec(o),
		ModelsSpec(o),
	}
}

// planned is what delivers the ai commands.
func planned() milestone.Item { return milestone.Item{Milestone: 3, Track: milestone.AI} }
