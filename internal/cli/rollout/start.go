// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// startHelp is ruralz rollout start's help.
const startHelp = `Starts a Rollout that returns a Cluster to a Revision that was complete
there before, one of its last 10, through POST /api/v1/rollouts, and
prints the Rollout's ID; an operator action with step-up, for which it
prompts for a TOTP code on a terminal. --revision takes the full digest.

A revert to an older target than the Revision before, with security
impact or with a Capability grant waits for another person's approval
(RZ-CP-006): it is held, its ID printed all the same, and the exit code
is 3. ruralz rollout approve and reject decide on it with --rollout.`

// codeHeld refuses a revert that waits for an approval.
const codeHeld = "RZ-CP-006"

// startCommand is ruralz rollout start.
type startCommand struct {
	opts                      Options
	api                       restclient.Flags
	cluster, revision, output string
}

// Flags binds the flags.
func (c *startCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.String(&c.cluster, "cluster", "NAME", "", "The Cluster (required)", command.CompleteNone)
	f.String(&c.revision, "revision", "sha256:DIGEST", "", "The Revision to return to, by its full digest (required)", command.CompleteNone)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run starts the Rollout.
func (c *startCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	if c.cluster == "" || c.revision == "" {
		return command.Usagef("name the Cluster with --cluster and the Revision it returns to with --revision")
	}
	digest, err := parseDigest("revision", c.revision)
	if err != nil {
		return err
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	in := struct {
		Cluster string          `json:"cluster"`
		Digest  revision.Digest `json:"digest"`
	}{c.cluster, digest}
	var r rollout
	raw, err := call(ctx, client, http.MethodPost, rolloutsPath, in, &r)
	if pe, ok := errors.AsType[*restclient.ProblemError](err); ok && pe.Code == codeHeld && pe.Rollout != "" {
		if c.output == outputText {
			_, _ = fmt.Fprintln(sio.Stdout, command.Printable(pe.Rollout))
		}
		return &command.ExitError{Code: command.ExitWaiting, Err: pe}
	}
	if err != nil {
		return err
	}
	if c.output == outputJSON {
		return writeJSON(sio, raw)
	}
	_, _ = fmt.Fprintln(sio.Stdout, command.Printable(r.ID))
	return nil
}
