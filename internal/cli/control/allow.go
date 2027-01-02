// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// allowHelp is ruralz control allow's help.
const allowHelp = `Changes which Clusters the regional relay SERVER_ID may serve, without
another join, through POST /api/v1/replicas/{serverId}/allow; an admin
action, and audited with the Clusters before and after.

The Clusters named take the place of all those that the relay had, so
name the ones that it keeps too. One that it gains has to be defined. The
Nodes of one that it loses go to another address.

A relay with relay.clusters[] in its process configuration serves only
what both lists name. Give it a Cluster here first and then in its file,
and take one out of its file first and then here: a relay does not start
with a Cluster in its file that it may not serve.`

// allowCommand is ruralz control allow.
type allowCommand struct {
	opts Options
	api  restclient.Flags
}

// Flags binds the flags.
func (c *allowCommand) Flags(f *command.Flags) { c.api.Bind(f) }

// Run has the relay args[0] serve the Clusters that follow it.
func (c *allowCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	client, err := c.api.Client(restclient.Options{Prompt: c.opts.Prompt, Stderr: sio.Stderr, Clock: c.opts.Clock})
	if err != nil {
		return err
	}
	in := struct {
		Clusters []string `json:"clusters"`
	}{args[1:]}
	var out struct {
		ServerID string   `json:"serverId"`
		Clusters []string `json:"clusters"`
		Before   []string `json:"before"`
	}
	path := "/api/v1/replicas/" + url.PathEscape(args[0]) + "/allow"
	if err := client.Call(ctx, http.MethodPost, path, in, &out); err != nil {
		return err
	}
	before := "; before: " + clusterNames(out.Before)
	if slices.Equal(out.Before, out.Clusters) {
		before = ", as before"
	}
	_, _ = fmt.Fprintf(sio.Stdout, "relay %s may serve %s%s\n", command.Printable(out.ServerID), clusterNames(out.Clusters), before)
	return nil
}

// clusterNames names the Clusters of an answer for a person.
func clusterNames(clusters []string) string {
	names := make([]string, len(clusters))
	for i, c := range clusters {
		names[i] = command.Printable(c)
	}
	return controlstore.ClusterNames(names)
}
