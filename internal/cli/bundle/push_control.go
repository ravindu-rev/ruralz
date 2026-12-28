// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
)

// sentRevision is the JSON output of ruralz bundle push to Ruralz Control:
// a Bundle that does not validate leaves out what the push would have
// recorded.
type sentRevision struct {
	Digest      string          `json:"digest,omitempty"`
	Revision    string          `json:"revision,omitempty"`
	Environment string          `json:"environment"`
	Source      json.RawMessage `json:"source,omitempty"`
	At          string          `json:"at,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics"`
}

// pushControl sends the source files of the Bundle dir names, with those it
// pins, to Ruralz Control with the digest they render to for --env
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail"). The
// files are read once: what is sent is what was rendered (sentBundle). An
// invalid Bundle is not sent, and a pinned file only when it hashes to its pin.
// Ruralz Control renders the files again, with its own Environment and the
// online stage, so its diagnostics stand in for those of the command's
// render: a Bundle it finds invalid exits 1 as one the command does, and any
// other refusal exits 2. It knows nothing of a pin whose file was not sent,
// about which the command warns.
func (c *pushCommand) pushControl(ctx context.Context, sio command.IO, dir string) error {
	// The client checks the command line and reads the token before the
	// Bundle is read; the answer to a push begins once the Bundle is
	// rendered and its artifacts are checked.
	o := c.opts.api(sio)
	o.AnswerTimeout = restclient.DefaultTimeout
	api, err := c.bundle.Client(o)
	if err != nil {
		return err
	}
	inv, err := start(sio, c.opts)
	if err != nil {
		return err
	}
	if err := inv.load(ctx, &c.bundle); err != nil {
		return err
	}
	b, ds, err := inv.readBundle(ctx, dir)
	if err != nil {
		return err
	}
	if ds.HasErrors() {
		return c.invalid(inv, ds)
	}
	sent, res, err := inv.renderSent(ctx, b, &c.bundle, dir)
	if err != nil {
		return err
	}
	if sent == nil {
		return c.invalid(inv, res.Diagnostics)
	}
	unmet := b.warnings(sent)
	inv.stderrDiagnostics(unmet, "")
	digest := res.Validated.Revision.Digest
	var answer struct {
		Source      json.RawMessage `json:"source"`
		At          string          `json:"at"`
		Diagnostics json.RawMessage `json:"diagnostics"`
	}
	err = api.Call(ctx, http.MethodPost, revisionsPath, struct {
		Environment string            `json:"environment"`
		Digest      string            `json:"digest"`
		Files       []sourcetree.File `json:"files"`
	}{c.bundle.Env, digest.String(), sent.Files()}, &answer)
	if pe, ok := errors.AsType[*restclient.ProblemError](err); ok && inv.receivedDiagnostics(pe.Diagnostics).HasErrors() {
		all, err := joinDiagnostics(unmet, pe.Diagnostics)
		if err != nil {
			return command.NoResult(err)
		}
		return c.unvalidated(inv, all)
	}
	if err != nil {
		return err
	}
	inv.receivedDiagnostics(answer.Diagnostics)
	if c.output != outputJSON {
		return inv.writeStdout([]byte(digest.Short() + " " + digest.String() + "\n"))
	}
	out := sentRevision{Digest: digest.String(), Revision: digest.Short(), Environment: c.bundle.Env, Source: answer.Source, At: answer.At}
	if out.Diagnostics, err = joinDiagnostics(unmet, answer.Diagnostics); err != nil {
		return command.NoResult(err)
	}
	return inv.writeJSON(out)
}

// joinDiagnostics returns one JSON array of ds and then the diagnostics that
// Ruralz Control answered, received, each as it came. An answer whose
// diagnostics are no array (receivedDiagnostics) leaves ds alone.
func joinDiagnostics(ds diag.List, received json.RawMessage) (json.RawMessage, error) {
	if len(ds) == 0 && len(received) > 0 {
		return received, nil
	}
	own, err := diagnosticsJSON(ds)
	if err != nil {
		return nil, err
	}
	var all, more []json.RawMessage
	if err := json.Unmarshal(own, &all); err != nil {
		return nil, fmt.Errorf("decode diagnostics: %w", err)
	}
	if len(received) > 0 && json.Unmarshal(received, &more) == nil {
		all = append(all, more...)
	}
	out := []byte{'['}
	for i, d := range all {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, d...)
	}
	return append(out, ']'), nil
}

// invalid prints the diagnostics of a Bundle that cannot be sent and exits
// 1.
func (c *pushCommand) invalid(inv *invocation, ds diag.List) error {
	inv.stderrDiagnostics(ds, "")
	raw, err := diagnosticsJSON(ds)
	if err != nil {
		return command.NoResult(err)
	}
	return c.unvalidated(inv, raw)
}

// unvalidated exits 1 for a Bundle whose diagnostics are printed already,
// which --output json prints too.
func (c *pushCommand) unvalidated(inv *invocation, diagnostics json.RawMessage) error {
	if c.output == outputJSON {
		if err := inv.writeJSON(sentRevision{Environment: c.bundle.Env, Diagnostics: diagnostics}); err != nil {
			return err
		}
	}
	return command.Negative()
}

// receivedDiagnostics prints the diagnostics Ruralz Control answered, a
// JSON array, as text lines on standard error and returns them.
func (inv *invocation) receivedDiagnostics(raw json.RawMessage) diag.List {
	var ds diag.List
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, &ds); err != nil {
		_, _ = inv.sio.Stderr.Write([]byte("warning: the diagnostics of the answer: " + command.Printable(err.Error()) + "\n"))
		return nil
	}
	inv.stderrDiagnostics(ds, "")
	return ds
}
