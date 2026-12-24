// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
)

// confirmHelp is ruralz control confirm's help.
const confirmHelp = `Ends the restore hold of a restored or rebuilt deployment through POST
/api/v1/control-store/confirm, so deliveries resume; an admin action with
step-up, for which it prompts for a TOTP code on a terminal, and audited.
Check first that each Cluster's Nodes report one active digest. It prints
the hold it ended with what each Cluster's Nodes run and which digest the
Cluster adopted. Without a hold it changes nothing and exits 0.`

// confirmCommand is ruralz control confirm.
type confirmCommand struct {
	opts Options
	api  restclient.Flags
}

// Flags binds the flags.
func (c *confirmCommand) Flags(f *command.Flags) { c.api.Bind(f) }

// endedHold is the answer of control-store.confirm: the restore hold it
// ended, as it was then, or Confirmed false without one.
type endedHold struct {
	Confirmed bool `json:"confirmed"`
	Hold      struct {
		Since    time.Time       `json:"since"`
		Reason   string          `json:"reason"`
		Clusters []heldOnCluster `json:"clusters"`
	} `json:"hold"`
}

// heldOnCluster is what the connected Nodes of one Cluster ran, and the
// digest the Cluster continues with, empty when none ran a Revision.
type heldOnCluster struct {
	Cluster  string `json:"cluster"`
	Adopted  string `json:"adopted"`
	Reported []struct {
		Digest   string `json:"digest"`
		Nodes    int    `json:"nodes"`
		Recorded bool   `json:"recorded"`
	} `json:"reported"`
	Idle int `json:"idle"`
}

// Run confirms the hold.
func (c *confirmCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	client, err := c.api.Client(restclient.Options{Prompt: c.opts.Prompt, Stderr: sio.Stderr, Clock: c.opts.Clock})
	if err != nil {
		return err
	}
	var out endedHold
	if err := client.Call(ctx, http.MethodPost, "/api/v1/control-store/confirm", nil, &out); err != nil {
		return err
	}
	if !out.Confirmed {
		_, _ = fmt.Fprintln(sio.Stdout, "no restore hold: nothing to confirm")
		return nil
	}
	_, _ = fmt.Fprintf(sio.Stdout, "confirmed: the %s hold of %s ended, deliveries resume\n",
		command.Printable(out.Hold.Reason), out.Hold.Since.UTC().Format(time.RFC3339))
	for _, cl := range out.Hold.Clusters {
		cl.print(sio.Stdout)
	}
	return nil
}

// print writes one line: the active digests the Cluster's Nodes reported,
// the adopted one first and named so.
func (c *heldOnCluster) print(w io.Writer) {
	var parts []string
	for _, r := range c.Reported {
		p := nodes(r.Nodes) + " on " + command.Printable(r.Digest)
		if r.Digest == c.Adopted {
			p += ", adopted"
		}
		if !r.Recorded {
			p += ", a Revision Ruralz Control does not hold"
		}
		parts = append(parts, p)
	}
	if c.Idle > 0 {
		parts = append(parts, nodes(c.Idle)+" without a Revision")
	}
	if len(parts) == 0 {
		parts = append(parts, "no connected Node")
	}
	_, _ = fmt.Fprintf(w, "%s: %s\n", command.Printable(c.Cluster), strings.Join(parts, "; "))
}

// nodes counts Nodes.
func nodes(n int) string {
	if n == 1 {
		return "1 Node"
	}
	return fmt.Sprintf("%d Nodes", n)
}
