// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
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

// pushControl sends the source files of the Bundle dir names to Ruralz
// Control with the digest they render to for --env
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail"). The
// files are read once: what is sent is what was rendered. An invalid Bundle
// is not sent. Ruralz Control renders the files again, with its own
// Environment and the online stage, so its diagnostics stand in for the
// command's: a Bundle it finds invalid exits 1 as one the command does, and
// any other refusal exits 2.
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
	var digest revision.Digest
	for _, form := range b.forms {
		res, err := inv.p.Run(ctx, inv.request(form, &c.bundle))
		if err != nil {
			return sourceError(dir, err)
		}
		if res.Validated == nil || res.HasErrors() {
			return c.invalid(inv, res.Diagnostics)
		}
		digest = res.Validated.Revision.Digest
	}
	var answer struct {
		Source      json.RawMessage `json:"source"`
		At          string          `json:"at"`
		Diagnostics json.RawMessage `json:"diagnostics"`
	}
	err = api.Call(ctx, http.MethodPost, revisionsPath, struct {
		Environment string            `json:"environment"`
		Digest      string            `json:"digest"`
		Files       []sourcetree.File `json:"files"`
	}{c.bundle.Env, digest.String(), b.files}, &answer)
	if pe, ok := errors.AsType[*restclient.ProblemError](err); ok && inv.receivedDiagnostics(pe.Diagnostics).HasErrors() {
		return c.unvalidated(inv, pe.Diagnostics)
	}
	if err != nil {
		return err
	}
	inv.receivedDiagnostics(answer.Diagnostics)
	if c.output != outputJSON {
		return inv.writeStdout([]byte(digest.Short() + " " + digest.String() + "\n"))
	}
	out := sentRevision{Digest: digest.String(), Revision: digest.Short(), Environment: c.bundle.Env, Source: answer.Source, At: answer.At, Diagnostics: answer.Diagnostics}
	if len(out.Diagnostics) == 0 {
		out.Diagnostics = json.RawMessage("[]")
	}
	return inv.writeJSON(out)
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

// sentBundle is a Bundle read to be sent.
type sentBundle struct {
	files []sourcetree.File
	// forms are what the command renders before it sends files: files
	// themselves last, whose digest the push names, and before them a
	// one-file Bundle as it was given, whose findings name its own lines.
	forms []loader.Source
}

// newSentBundle returns the Bundle of the files of t, given in the form as
// unless that is t.
func newSentBundle(t *sourcetree.Tree, as ...loader.Source) sentBundle {
	return sentBundle{files: t.Files(), forms: append(as, loader.Source{FS: t, Path: "."})}
}

// readBundle reads the Bundle arg names once, so that what is sent is what
// is rendered: of a directory the files stages A to C read, every overlay
// included, and of a one-file Bundle or standard input that file, sent as
// the ruralz.yaml of a directory. That directory holds no overlay, so an
// Environment that names one refuses it (RZ-CFG-009), here as in Ruralz
// Control. A Bundle whose stages A to C find an error is not sent and
// returns their findings.
func (inv *invocation) readBundle(ctx context.Context, arg string) (sentBundle, diag.List, error) {
	if arg == stdinName {
		src, err := inv.source(arg)
		if err != nil {
			return sentBundle{}, nil, err
		}
		data, err := fs.ReadFile(src.FS, src.Path)
		return inv.oneFileBundle(ctx, arg, src, data, err)
	}
	fi, err := os.Stat(arg)
	if err == nil && fi.IsDir() {
		return inv.directoryBundle(ctx, arg)
	}
	if err == nil && !fi.Mode().IsRegular() {
		err = errors.New("neither a directory nor a regular file")
	}
	var data []byte
	if err == nil {
		data, err = readFileLimited(arg, inv.p.Limits().MaxSourceBytes)
	}
	name := filepath.Base(arg)
	return inv.oneFileBundle(ctx, arg, loader.Source{FS: oneFile{name: name, data: data}, Path: name}, data, err)
}

// directoryBundle reads the Bundle directory dir.
func (inv *invocation) directoryBundle(ctx context.Context, dir string) (sentBundle, diag.List, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return sentBundle{}, nil, command.NoResultf("cannot read %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	read := sourcetree.Record(root.FS())
	b, err := inv.p.Parse(ctx, loader.Source{FS: read, Path: "."})
	if err != nil {
		return sentBundle{}, nil, sourceError(dir, err)
	}
	if ds := b.Diagnostics(); b.Stopped() || ds.HasErrors() {
		return sentBundle{}, ds, nil
	}
	files, err := read.Tree()
	if err != nil {
		return sentBundle{}, nil, command.NoResultf("cannot read %s: %w", dir, err)
	}
	return newSentBundle(files), nil, nil
}

// oneFileBundle returns the one-file Bundle src, which arg names and whose
// bytes are data, unless reading them failed with err. A .json file is sent
// as the YAML of the same document, since the root file of a directory is
// YAML.
func (inv *invocation) oneFileBundle(ctx context.Context, arg string, src loader.Source, data []byte, err error) (sentBundle, diag.List, error) {
	if err != nil {
		return sentBundle{}, nil, command.NoResultf("cannot read %s: %w", arg, err)
	}
	if f, _ := profile.FormatOf(src.Path); f == profile.FormatJSON {
		b, err := inv.p.Parse(ctx, src)
		if err != nil {
			return sentBundle{}, nil, sourceError(arg, err)
		}
		if ds := b.Diagnostics(); b.Stopped() || ds.HasErrors() {
			return sentBundle{}, ds, nil
		}
		rs, _, err := b.ParseFile(ctx, src.Path)
		if err != nil {
			return sentBundle{}, nil, command.NoResult(err)
		}
		docs := make([]*tree.Node, 0, len(rs))
		for _, r := range rs {
			docs = append(docs, r.Root)
		}
		var buf bytes.Buffer
		if err := profile.EncodeWith(&buf, docs, profile.EncodeOptions{Verbatim: true}); err != nil {
			return sentBundle{}, nil, command.NoResultf("convert %s to YAML: %w", arg, err)
		}
		data = buf.Bytes()
	}
	files, err := sourcetree.New([]sourcetree.File{{Path: loader.RootFile, Data: data}})
	if err != nil {
		return sentBundle{}, nil, command.NoResult(err)
	}
	return newSentBundle(files, src), nil, nil
}
