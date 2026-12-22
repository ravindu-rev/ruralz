// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
)

// Help of the verbs that steer a Rollout.
const (
	// pauseHelp is ruralz rollout pause's help.
	pauseHelp = `Pauses an active Rollout through POST /api/v1/rollouts/{id}/pause, an
operator action: no further batch receives the Revision, and the Nodes
that have it keep it, until ruralz rollout resume or rollback. It prints
the Rollout's ID and state.`
	// resumeHelp is ruralz rollout resume's help.
	resumeHelp = `Continues a paused Rollout where it stopped, by its persisted plan,
through POST /api/v1/rollouts/{id}/resume, an operator action. It prints
the Rollout's ID and state.`
	// rollbackHelp is ruralz rollout rollback's help.
	rollbackHelp = `Returns every Node of an active Rollout to the previous Revision, all at
once, through POST /api/v1/rollouts/{id}/rollback, an operator action. It
prints the Rollout's ID and state, which changes to rolled-back once they
returned: ruralz rollout status --wait awaits that.`
)

// operateCommand is ruralz rollout pause, resume and rollback.
type operateCommand struct {
	opts   Options
	verb   string
	api    restclient.Flags
	output string
}

// Flags binds the flags.
func (c *operateCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run acts on the Rollout.
func (c *operateCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	id := args[0]
	if !isID(id) {
		return notID(id)
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	var r rollout
	raw, err := call(ctx, client, http.MethodPost, rolloutsPath+"/"+id+"/"+c.verb, nil, &r)
	if err != nil {
		return err
	}
	if c.output == outputJSON {
		return writeJSON(sio, raw)
	}
	_, _ = fmt.Fprintln(sio.Stdout, r.line())
	return nil
}

// notID refuses an argument that is no Rollout ID.
func notID(s string) error {
	return command.Usagef("%s is no Rollout ID, a ULID such as 01J9ZK3M7Q8R2T4V6X8Y0A1B2C: ruralz rollout status CLUSTER prints a Cluster's", s)
}
