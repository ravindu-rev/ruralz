// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package rollout is the ruralz rollout noun
// (docs/reference/01-cli-and-api-surface.md "Rollout, promotion and Node
// verbs"), which acts on Rollouts and promotions through Ruralz Control's
// REST API: start begins a revert, status shows where a Rollout stands and
// waits for its end, pause, resume and rollback steer one, and approve and
// reject decide on a promotion or a held revert.
//
// Specs returns the rows of the noun; the root's command table
// (cli.Registry) appends them and command.Execute dispatches them. The
// package holds no state. With --output json every command prints the REST
// resource as Ruralz Control answered it, its text output the parts of it a
// person needs. What a server or an author chose, such as a commit's title,
// prints without control characters (command.Printable).
package rollout

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Options are the commands' dependencies; the zero value is the real
// machine.
type Options struct {
	// Clock runs the polls of status --wait and its --timeout; nil is
	// clock.Real().
	Clock clock.Clock
	// Prompt asks a person for a line, a step-up TOTP code or the
	// confirmation of a reject; nil prompts on a terminal.
	Prompt func(ctx context.Context, prompt string) (string, error)
	// Terminal reports whether a stream is a terminal; nil is
	// command.IsTerminal.
	Terminal func(io.Writer) bool
}

// timer returns the configured clock.
func (o Options) timer() clock.Clock {
	if o.Clock == nil {
		return clock.Real()
	}
	return o.Clock
}

// api returns the client's options of an invocation.
func (o Options) api(sio command.IO) restclient.Options {
	return restclient.Options{Prompt: o.Prompt, Stderr: sio.Stderr, Clock: o.Clock}
}

// person reports whether someone sees what the command prints on standard
// error and answers on standard input.
func (o Options) person(sio command.IO) bool {
	terminal := o.Terminal
	if terminal == nil {
		terminal = command.IsTerminal
	}
	return terminal(os.Stdin) && terminal(sio.Stderr)
}

// Specs returns the rows of the rollout noun for the root's command table.
func Specs(o Options) []command.Spec {
	id := command.Arg{Name: "ROLLOUT_ID", Usage: "The Rollout"}
	operate := func(verb, summary, help string) command.Spec {
		return command.Spec{
			Path: []string{"rollout", verb}, Summary: summary, Help: help, Args: []command.Arg{id},
			New: func() command.Command { return &operateCommand{opts: o, verb: verb} },
		}
	}
	decide := func(verb, summary, help string) command.Spec {
		return command.Spec{
			Path: []string{"rollout", verb}, Summary: summary, Help: help,
			New: func() command.Command { return &decideCommand{opts: o, verb: verb} },
		}
	}
	return []command.Spec{
		{Path: []string{"rollout"}, Summary: "Start, follow, steer and decide on Rollouts"},
		{
			Path: []string{"rollout", "start"}, Summary: "Start a revert Rollout, print its ID", Help: startHelp,
			New: func() command.Command { return &startCommand{opts: o} },
		},
		{
			Path: []string{"rollout", "status"}, Summary: "State, batches, ACKs, NACKs, lagging Nodes", Help: statusHelp,
			Args: []command.Arg{{Name: "CLUSTER|ROLLOUT_ID", Usage: "A Cluster, whose active or else latest Rollout is meant, or a Rollout"}},
			New:  func() command.Command { return &statusCommand{opts: o} },
		},
		operate("pause", "Enter paused", pauseHelp),
		operate("resume", "Continue its persisted plan", resumeHelp),
		operate("rollback", "Re-deliver the previous Revision", rollbackHelp),
		decide("approve", "Approve a queued promotion or held revert", approveHelp),
		decide("reject", "Discard a queued promotion or held revert", rejectHelp),
	}
}

// Output formats.
const (
	outputText = "text"
	outputJSON = "json"
)

// REST collections.
const (
	rolloutsPath   = "/api/v1/rollouts"
	promotionsPath = "/api/v1/promotions"
)

// isID reports whether s is a Rollout ID in the form Ruralz Control writes,
// which no Cluster name can be: a ULID is upper-case, a name lower-case.
func isID(s string) bool {
	u, err := ulid.Parse(s)
	return err == nil && u.String() == s
}

// parseDigest reads the full digest a flag names.
func parseDigest(flag, value string) (revision.Digest, error) {
	d, err := revision.Parse(value)
	if err != nil {
		return d, command.Usagef("--%s %s: name the Revision by its full digest, sha256:<64 hex>, which no other Revision shares", flag, value)
	}
	return d, nil
}

// call sends one request and decodes the answer into view, returning it as
// it was received too.
func call(ctx context.Context, c *restclient.Client, method, path string, in, view any) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, method, path, in, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, view); err != nil {
		return nil, command.NoResultf("%s %s: the answer: %w", method, path, err)
	}
	return raw, nil
}

// get reads the item id of the collection at path.
func get(ctx context.Context, c *restclient.Client, path, id string, view any) (json.RawMessage, error) {
	return call(ctx, c, http.MethodGet, path+"/"+url.PathEscape(id), nil, view)
}

// writeJSON prints a REST resource as it was received.
func writeJSON(sio command.IO, v any) error {
	if err := command.WriteJSON(sio.Stdout, v); err != nil {
		return command.NoResult(err)
	}
	return nil
}
