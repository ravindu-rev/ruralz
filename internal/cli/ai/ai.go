// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ai implements the ruralz ai commands of
// docs/reference/01-cli-and-api-surface.md ("Plugin, AI and development
// verbs"): ruralz ai models, which lists the candidates of every AIModel.
//
// # Registration
//
// The package holds no state. Specs returns the rows of the ai noun for the
// root's command table (cli.Registry), and Options the dependencies of its
// commands; the zero value is the real machine.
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
// The diagnostics of the run print on standard error, errors and warnings
// alike. An invalid Bundle has no list, so it exits 2, as do a source and a
// Revision that cannot be read; everything else exits 0.
package ai

import (
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Options are the dependencies of the ai commands. The zero value is the
// real machine.
type Options struct {
	// Clock runs the deadlines of the REST API's client and the pipeline's
	// yield timer; nil is clock.Real().
	Clock clock.Clock
	// Pipeline is the configuration pipeline of every run, for a process
	// that runs many commands; nil compiles one per run
	// (bundle.NewPipeline).
	Pipeline *pipeline.Pipeline
}

// Specs returns the rows of the ai noun for the root's command table: the
// noun description and ruralz ai models.
func Specs(o Options) []command.Spec {
	return []command.Spec{
		{Path: []string{"ai"}, Summary: "List the AIModels of a Bundle and their candidates"},
		ModelsSpec(o),
	}
}

// planned is what delivers the ai commands.
func planned() milestone.Item { return milestone.Item{Milestone: 3, Track: milestone.AI} }
