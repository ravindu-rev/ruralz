// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
)

// Reader runs the one Bundle or Revision that a command of another noun
// reads, such as ruralz ai models, as the commands of this package run
// theirs: through the same pipeline, offline, with the same Environments,
// Ruralz Control and exit codes, its diagnostics printed the same way
// (docs/reference/01-cli-and-api-surface.md "Global flags").
type Reader struct {
	inv   *invocation
	flags *envflags.Flags
}

// NewReader returns the Reader of one run, whose Bundle flags b the command
// has checked. A pipeline that cannot be built exits 2.
func NewReader(sio command.IO, o Options, b *envflags.Flags) (*Reader, error) {
	inv, err := start(sio, o)
	if err != nil {
		return nil, err
	}
	return &Reader{inv: inv, flags: b}, nil
}

// Dir runs the Bundle at path, a directory or a one-file Bundle, for the
// Environment of --env, or without one with the process environment's
// ${VAR} values. A source that cannot be read exits 2; what is wrong with
// the Bundle is in the result's diagnostics.
func (r *Reader) Dir(ctx context.Context, path string) (*pipeline.Result, error) {
	return r.dir(ctx, path, false)
}

// Rendered is Dir for a command that prints resources for the Bundle, such as
// ruralz ai calibrate: the result also holds the Bundle's own, each in the
// apiVersion it is written in (pipeline.Result.Rendered).
func (r *Reader) Rendered(ctx context.Context, path string) (*pipeline.Result, error) {
	return r.dir(ctx, path, true)
}

// dir is Dir, or with render Rendered.
func (r *Reader) dir(ctx context.Context, path string, render bool) (*pipeline.Result, error) {
	if err := r.inv.load(ctx, r.flags); err != nil {
		return nil, err
	}
	req := r.inv.request(loader.Source{Path: path}, r.flags)
	req.Render = render
	res, err := r.inv.p.Run(ctx, req)
	if err != nil {
		return nil, sourceError(path, err)
	}
	return res, nil
}

// Revision runs the Revision arg, sha256:<64 hex> or rev-<12 hex>, of the
// Ruralz Control that the flags name: one that the Environment of --env
// recorded, or without the flag any. A Revision that cannot be read exits
// 2, and content that does not hash to the digest is RZ-CFG-027 in the
// result's diagnostics. The files the Revision pins stay unread: Ruralz
// Control held them against their pins when it recorded it.
func (r *Reader) Revision(ctx context.Context, arg string) (*pipeline.Result, error) {
	api, err := r.flags.Client(r.inv.opts.api(r.inv.sio))
	if err != nil {
		return nil, err
	}
	digest, err := resolveRevision(ctx, api, arg, r.flags.Env)
	if err != nil {
		return nil, err
	}
	content, err := r.inv.revisionContent(ctx, api, digest, r.flags.Env)
	if err != nil {
		return nil, err
	}
	return r.inv.p.FromCanonical(ctx, pipeline.CanonicalRequest{Content: content, Digest: digest, Name: arg, Pinned: pinned.Unread()})
}

// Diagnostics prints ds, errors and warnings alike, as text lines on
// standard error, colored on a terminal.
func (r *Reader) Diagnostics(ds diag.List) { r.inv.stderrDiagnostics(ds, "") }
