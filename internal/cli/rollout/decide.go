// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// Help of the verbs that decide.
const (
	// approveHelp is ruralz rollout approve's help.
	approveHelp = `Approves the Revision that waits to be promoted to an Environment, for
all its Clusters, or a held revert of one Cluster, through POST
/api/v1/promotions/{id}/approve or /api/v1/rollouts/{id}/approve; an
approver action with step-up, for which it prompts for a TOTP code on a
terminal. The token needs the viewer role too, to show what is approved.

It first prints the record on standard error: the source with its
authors, the digest and what the Revision changes in each Cluster. On a
terminal it approves the digest it printed; anywhere else --digest names
it. Ruralz Control refuses the digest of a record that a newer change
replaced, and an approver who authored the change (RZ-CP-007).`
	// rejectHelp is ruralz rollout reject's help.
	rejectHelp = `Discards the promotion of a Revision that did not start yet, for all
Clusters of its Environment, or a held revert of one Cluster, through
POST /api/v1/promotions/{id}/reject, an approver action, or
/api/v1/rollouts/{id}/reject, an operator action. The token needs the
viewer role too, to show what is discarded.

It first prints the record on standard error, as ruralz rollout approve
does. On a terminal it asks before it discards what it printed; with
--digest, which anything but a terminal needs, it does not ask. --reason
is kept with the record and in the audit log.`
)

// The verbs that decide.
const (
	verbApprove = "approve"
	verbReject  = "reject"
)

// decideCommand is ruralz rollout approve and reject.
type decideCommand struct {
	opts                 Options
	verb                 string
	api                  restclient.Flags
	env, rollout, digest string
	reason, output       string
}

// Flags binds the flags.
func (c *decideCommand) Flags(f *command.Flags) {
	c.api.Bind(f)
	f.String(&c.env, "env", "NAME", "", "The Environment whose promotion is meant (this or --rollout)", command.CompleteNone)
	f.String(&c.rollout, "rollout", "ROLLOUT_ID", "", "The held revert (this or --env)", command.CompleteNone)
	f.String(&c.digest, "digest", "sha256:DIGEST", "", "The Revision decided on, by its full digest; required unless a person sees it on a terminal", command.CompleteNone)
	if c.verb == verbReject {
		f.String(&c.reason, "reason", "TEXT", "", "Why, kept with the record", command.CompleteNone)
	}
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// record is a promotion or a held revert that waits for a decision.
type record struct {
	// name is the resource's noun, id its ID and path where the API has it.
	name, id, path string
	digest         revision.Digest
	// show prints what a person decides on.
	show func(io.Writer) error
	// decided words the answer to the decision, and discarded is that of an
	// API that answers a rejection without one.
	decided   func(json.RawMessage) (string, error)
	discarded any
}

// Run decides on the record.
func (c *decideCommand) Run(ctx context.Context, sio command.IO, _ []string) error {
	if (c.env == "") == (c.rollout == "") {
		return command.Usagef("name the Environment whose promotion is meant with --env, or a held revert with --rollout")
	}
	if c.rollout != "" && !isID(c.rollout) {
		return notID(c.rollout)
	}
	var named revision.Digest
	if c.digest != "" {
		var err error
		if named, err = parseDigest("digest", c.digest); err != nil {
			return err
		}
	} else if !c.opts.person(sio) {
		return command.Usagef("--digest is required where no person sees what is decided: name the Revision by its full digest")
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	find := c.heldRevert
	if c.env != "" {
		find = c.promotion
	}
	rec, err := find(ctx, client)
	if err != nil {
		return err
	}
	if err := rec.show(sio.Stderr); err != nil {
		return command.NoResult(err)
	}
	switch {
	case !named.IsZero() && named != rec.digest:
		return command.NoResultf("%s %s delivers %s, not %s of --digest: a newer change may have replaced it", rec.name, rec.id, rec.digest, named)
	case named.IsZero() && c.verb == verbReject:
		if err := c.confirm(ctx, sio, rec); err != nil {
			return err
		}
	}
	return c.decide(ctx, sio, client, rec)
}

// decide sends the decision and prints what the record is then.
func (c *decideCommand) decide(ctx context.Context, sio command.IO, client *restclient.Client, rec *record) error {
	in := struct {
		Digest revision.Digest `json:"digest"`
		Reason string          `json:"reason,omitempty"`
	}{rec.digest, c.reason}
	var raw json.RawMessage
	if err := client.Call(ctx, http.MethodPost, rec.path+"/"+c.verb, in, &raw); err != nil {
		return err
	}
	if len(raw) == 0 {
		if c.output == outputJSON {
			return writeJSON(sio, rec.discarded)
		}
		_, _ = fmt.Fprintf(sio.Stdout, "%s %s %s\n", rec.name, rec.id, stateRejected)
		return nil
	}
	if c.output == outputJSON {
		return writeJSON(sio, raw)
	}
	line, err := rec.decided(raw)
	if err != nil {
		return command.NoResultf("POST %s/%s: the answer: %w", rec.path, c.verb, err)
	}
	_, _ = fmt.Fprintln(sio.Stdout, line)
	return nil
}

// confirm asks the person who sees the record whether to discard it.
func (c *decideCommand) confirm(ctx context.Context, sio command.IO, rec *record) error {
	prompt := c.opts.Prompt
	if prompt == nil {
		prompt = restclient.TerminalPrompt(sio.Stderr)
	}
	answer, err := prompt(ctx, fmt.Sprintf("Reject %s %s of %s? [y/N] ", rec.name, rec.id, rec.digest.Short()))
	if err != nil {
		return command.NoResult(err)
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		return command.NoResultf("%s %s stays as it is", rec.name, rec.id)
	}
	return nil
}

// promotion finds the newest promotion of a Revision to the Environment that
// the verb can still decide on: one that awaits approval, or for a rejection
// one that did not start.
func (c *decideCommand) promotion(ctx context.Context, client *restclient.Client) (*record, error) {
	states := []string{promotionAwaiting}
	if c.verb == verbReject {
		states = append(states, promotionQueued)
	}
	definitions := ""
	for _, state := range states {
		all, err := restclient.List[promotion](ctx, client, promotionsPath, url.Values{"environment": {c.env}, "state": {state}}, "promotions")
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(all, func(p promotion) bool { return p.Kind == kindRevision }); i >= 0 {
			return promotionRecord(ctx, client, all[i].ID)
		}
		if definitions == "" && len(all) > 0 {
			definitions = all[0].ID
		}
	}
	if definitions != "" {
		return nil, command.NoResultf("promotion %s changes definitions of Environment %s and delivers no Revision, so no digest names what is decided: decide on it in Ruralz Console", definitions, c.env)
	}
	what := "awaits approval"
	if c.verb == verbReject {
		what = "waits to start"
	}
	return nil, command.NoResultf("no promotion to Environment %s %s that this token may read", c.env, what)
}

// promotionRecord reads one promotion.
func promotionRecord(ctx context.Context, client *restclient.Client, id string) (*record, error) {
	var p promotion
	if _, err := get(ctx, client, promotionsPath, id, &p); err != nil {
		return nil, err
	}
	return &record{
		name: "promotion", id: p.ID, path: promotionsPath + "/" + url.PathEscape(p.ID), digest: p.Digest,
		show: func(w io.Writer) error {
			writeRows(w, p.rows())
			return nil
		},
		decided: func(raw json.RawMessage) (string, error) {
			var p promotion
			err := json.Unmarshal(raw, &p)
			return p.line(), err
		},
	}, nil
}

// heldRevert reads the revert that --rollout names.
func (c *decideCommand) heldRevert(ctx context.Context, client *restclient.Client) (*record, error) {
	var r rollout
	if _, err := get(ctx, client, rolloutsPath, c.rollout, &r); err != nil {
		return nil, err
	}
	if !r.awaits() {
		return nil, command.NoResultf("rollout %s is %s and awaits no approval", r.ID, r.standing())
	}
	return &record{
		name: "rollout", id: r.ID, path: rolloutsPath + "/" + url.PathEscape(r.ID), digest: r.Digest,
		show: r.write,
		decided: func(raw json.RawMessage) (string, error) {
			var r rollout
			err := json.Unmarshal(raw, &r)
			return r.line(), err
		},
		discarded: struct {
			ID      string          `json:"id"`
			Cluster string          `json:"cluster"`
			Digest  revision.Digest `json:"digest"`
			State   string          `json:"state"`
		}{r.ID, r.Cluster, r.Digest, stateRejected},
	}, nil
}

// rows are what a person decides on: what the promotion delivers, who made
// it, and what it changes in each Cluster.
func (p *promotion) rows() [][2]string {
	rows := [][2]string{
		{"promotion", p.ID},
		{"environment", p.Environment},
		{"revision", p.Digest.Short()},
		{"digest", p.Digest.String()},
		{"source", p.Source.String()},
		{"authors", p.Source.authors()},
		{"retried by", p.RequestedBy},
	}
	if p.Needs > 0 {
		rows = append(rows, [2]string{"approvals", approvals(p.Approvals, p.Needs)})
	}
	for _, i := range p.Impact {
		was := "its first Revision"
		if !i.From.IsZero() {
			was = "replacing " + i.From.Short()
		}
		rows = append(rows, [2]string{"changes", i.Cluster + ": " + was + ", " + i.impact.String()})
	}
	return rows
}

// line is where the promotion stands on one line.
func (p *promotion) line() string {
	text := "promotion " + p.ID + " " + p.State + because("", p.Reason)
	if p.State == promotionAwaiting {
		text += ", " + approvals(p.Approvals, p.Needs)
	}
	return command.Printable(text)
}
