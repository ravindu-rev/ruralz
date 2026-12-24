// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Help of the commands that call Ruralz Control's REST API.
const (
	// listHelp is the paragraph of ruralz node list --help.
	listHelp = `Lists the enrolled Nodes that the token may read, newest first, through
GET /api/v1/nodes: the Cluster, the state, the active and the
Last-Known-Good Revision, the version and when Ruralz Control last heard
from the Node. The state is connected, lagging, disconnected,
quarantined, expired once it has to enroll again, or revoked. What a
Node reports is missing until it reported to the current leader.`
	// tokenHelp is the paragraph of ruralz node token --help.
	//
	//nolint:gosec // G101: help text.
	tokenHelp = `Mints an Enrollment token that admits one Node into the Cluster, once and
for a limited time, through POST /api/v1/enrollment-tokens, a
security-admin action. The token pins the certificate authority and the
trust root of Ruralz Control for the Node's first connection. It is a
secret, shown once: a Node reads it from the file that
RURALZ_ENROLLMENT_TOKEN_FILE names, which --output-file writes for its
owner alone. It never belongs in a Bundle.`
	// revokeHelp is the paragraph of ruralz node revoke --help.
	revokeHelp = `Revokes a Node's identity through POST /api/v1/nodes/{nodeId}/revoke, a
security-admin action: Ruralz Control closes its stream and accepts its
certificate no more, nor a renewal. The Node goes on serving its active
Revision until it is stopped, and enrolls again only with a new token,
under a new node.id. A Node that is revoked already stays as it is.`
)

// REST collections.
const (
	nodesPath  = "/api/v1/nodes"
	tokensPath = "/api/v1/enrollment-tokens" //nolint:gosec // G101: a path of the REST API.
)

// ListSpec returns the ruralz node list command.
func ListSpec(o Options) command.Spec {
	return command.Spec{
		Path: []string{"node", "list"}, Summary: "Nodes with active and Last-Known-Good digests", Help: listHelp,
		New: func() command.Command { return &listCommand{opts: o} },
	}
}

// TokenSpec returns the ruralz node token command.
func TokenSpec(o Options) command.Spec {
	return command.Spec{
		Path: []string{"node", "token"}, Summary: "One-time Enrollment token", Help: tokenHelp,
		New: func() command.Command { return &tokenCommand{opts: o} },
	}
}

// RevokeSpec returns the ruralz node revoke command.
func RevokeSpec(o Options) command.Spec {
	return command.Spec{
		Path: []string{"node", "revoke"}, Summary: "Revoke an enrollment identity", Help: revokeHelp,
		Args: []command.Arg{{Name: "NODE_ID", Usage: "The Node, by its node.id"}},
		New:  func() command.Command { return &revokeCommand{opts: o} },
	}
}

// api returns the REST client's options of an invocation.
func (o Options) api(sio command.IO) restclient.Options {
	return restclient.Options{Stderr: sio.Stderr, Clock: o.Clock}
}

// enrolled is what the commands read of a Node the REST API answers.
type enrolled struct {
	NodeID    string    `json:"nodeId"`
	Cluster   string    `json:"cluster"`
	State     string    `json:"state"`
	RevokedAt time.Time `json:"revokedAt"`
	// Status is what the Node reported to the current leader, nil before.
	Status *struct {
		LastSeen      time.Time       `json:"lastSeen"`
		BinaryVersion string          `json:"binaryVersion"`
		ActiveDigest  revision.Digest `json:"activeDigest"`
		LKGDigest     revision.Digest `json:"lkgDigest"`
	} `json:"status"`
}

// listCommand is one run of ruralz node list.
type listCommand struct {
	opts            Options
	api             restclient.Flags
	cluster, output string
}

// Flags binds the flags.
func (c *listCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.String(&c.cluster, "cluster", "NAME", "", "Only the Nodes of this Cluster", command.CompleteNone)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run lists the Nodes.
func (c *listCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	query := url.Values{}
	if c.cluster != "" {
		query.Set("cluster", c.cluster)
	}
	items, err := restclient.List[json.RawMessage](ctx, client, nodesPath, query, "nodes")
	if err != nil {
		return err
	}
	if c.output == outputJSON {
		return written(command.WriteJSON(sio.Stdout, struct {
			Nodes []json.RawMessage `json:"nodes"`
		}{items}))
	}
	tw := tabwriter.NewWriter(sio.Stdout, 0, 8, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NODE\tCLUSTER\tSTATE\tACTIVE\tLAST-KNOWN-GOOD\tVERSION\tLAST SEEN")
	for _, raw := range items {
		var n enrolled
		if err := json.Unmarshal(raw, &n); err != nil {
			return command.NoResultf("GET %s: a Node of the answer: %w", nodesPath, err)
		}
		_, _ = fmt.Fprintln(tw, strings.Join(n.cells(), "\t"))
	}
	return written(tw.Flush())
}

// cells are the Node's cells in the table of ruralz node list, "-" for what
// is unknown.
func (n *enrolled) cells() []string {
	cells := []string{n.NodeID, n.Cluster, n.State, "-", "-", "-", "-"}
	if st := n.Status; st != nil {
		if !st.ActiveDigest.IsZero() {
			cells[3] = st.ActiveDigest.Short()
		}
		if !st.LKGDigest.IsZero() {
			cells[4] = st.LKGDigest.Short()
		}
		cells[5] = cmp.Or(st.BinaryVersion, "-")
		if !st.LastSeen.IsZero() {
			cells[6] = command.FormatTime(st.LastSeen)
		}
	}
	for i, c := range cells {
		cells[i] = command.Printable(c)
	}
	return cells
}

// tokenCommand is one run of ruralz node token.
type tokenCommand struct {
	opts                        Options
	api                         restclient.Flags
	cluster, outputFile, output string
}

// Flags binds the flags.
func (c *tokenCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.String(&c.cluster, "cluster", "NAME", "", "The Cluster the Node joins (required)", command.CompleteNone)
	f.OutputFile(&c.outputFile, "Write the token to PATH, for its owner alone, instead of standard output")
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// minted is the answer of enrollment-tokens.create; Token is missing in the
// output of a token written to a file.
type minted struct {
	ID                   string    `json:"id"`
	Cluster              string    `json:"cluster"`
	Token                string    `json:"token,omitempty"`
	Expires              time.Time `json:"expires"`
	ServerCAFingerprint  string    `json:"serverCaFingerprint"`
	TrustRootFingerprint string    `json:"trustRootFingerprint"`
}

// Run mints the token.
func (c *tokenCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	if c.cluster == "" {
		return command.Usagef("--cluster is required: name the Cluster the Node joins")
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	in := struct {
		Cluster string `json:"cluster"`
	}{c.cluster}
	var t minted
	if err := client.Call(ctx, http.MethodPost, tokensPath, in, &t); err != nil {
		return err
	}
	if t.Token == "" {
		return command.NoResultf("POST %s: the answer holds no token", tokensPath)
	}
	text := t.Token + "\n"
	if c.outputFile != "" {
		if err := command.WriteFileAtomic(c.outputFile, []byte(text), 0o600); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				err = fmt.Errorf("--output-file %s: parent directory does not exist", c.outputFile)
			}
			return command.NoResultf("nobody holds the Enrollment token %s, which was not written: %w", t.ID, err)
		}
		t.Token, text = "", ""
	}
	if c.output == outputJSON {
		return written(command.WriteJSON(sio.Stdout, t))
	}
	if _, err := sio.Stdout.Write([]byte(text)); err != nil {
		return written(err)
	}
	line := fmt.Sprintf("Enrollment token %s admits one Node into Cluster %s until %s", t.ID, t.Cluster, command.FormatTime(t.Expires))
	if c.outputFile != "" {
		line += ", in " + c.outputFile
	}
	_, _ = fmt.Fprintln(sio.Stderr, command.Printable(line))
	return nil
}

// revokeCommand is one run of ruralz node revoke.
type revokeCommand struct {
	opts   Options
	api    restclient.Flags
	output string
}

// Flags binds the flags.
func (c *revokeCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run revokes the Node.
func (c *revokeCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	id, err := ulid.Parse(args[0])
	if err != nil {
		return command.Usagef("%s is no node.id, a ULID: ruralz node list prints them", args[0])
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	var raw json.RawMessage
	path := nodesPath + "/" + id.String() + "/revoke"
	if err := client.Call(ctx, http.MethodPost, path, nil, &raw); err != nil {
		return err
	}
	if c.output == outputJSON {
		return written(command.WriteJSON(sio.Stdout, raw))
	}
	var n enrolled
	if err := json.Unmarshal(raw, &n); err != nil {
		return command.NoResultf("POST %s: the answer: %w", path, err)
	}
	_, _ = fmt.Fprintln(sio.Stdout, command.Printable(fmt.Sprintf("node %s of Cluster %s is revoked since %s", n.NodeID, n.Cluster, command.FormatTime(n.RevokedAt))))
	return nil
}

// written maps a failure to write the result to exit 2.
func written(err error) error {
	if err == nil {
		return nil
	}
	return command.NoResult(err)
}
