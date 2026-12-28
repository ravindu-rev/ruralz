// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/envflags"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
)

// sentBundle is a Bundle read to be sent to Ruralz Control: a directory, or
// one file, which is sent as the ruralz.yaml of a directory. Every file is
// read once, so what is sent is what was rendered.
type sentBundle struct {
	// files are the Bundle's own files, configuration and .ruralzignore.
	files []sourcetree.File
	// pinned holds the files it pins, as they are read.
	pinned *heldFiles
	// given is a one-file Bundle as it was given, whose findings name its own
	// lines; the zero Source for a directory.
	given loader.Source
	// unmet are the pins in the documents of a directory whose file is not
	// at hand or does not hash to them.
	unmet []unmetPin
}

// unmetPin is a pin of the file at a path with the finding about it.
type unmetPin struct {
	file    string
	finding diag.Diagnostic
}

// oneFileIgnore is the .ruralzignore that a one-file Bundle is sent with when
// it pins files. In a directory, discovery would read a pinned .json or .yaml
// file as configuration, and one below overlays/ as an overlay's.
const oneFileIgnore = "/*\n!/" + loader.RootFile + "\n"

// unmetHint is the hint about a pin that no render of the push read and that
// its file does not hash to.
const unmetHint = "ruralz bundle validate with an Environment that uses this pin reports it in full"

// tree returns the files to send: the Bundle's own and, of those that were
// read for a pin so far, the ones that hash to it. An overlay that no render
// of the push reads may name any file below the root, whose content is nobody
// else's to see.
func (b *sentBundle) tree() (*sourcetree.Tree, error) {
	held := b.pinned.files()
	files := append(append([]sourcetree.File(nil), b.files...), held...)
	if !b.given.IsZero() && len(held) > 0 {
		for _, f := range held {
			if first, _, _ := strings.Cut(f.Path, "/"); first == loader.RootFile || first == loader.IgnoreFile {
				return nil, errors.New("a one-file Bundle is sent as the " + loader.RootFile + " of a directory, beside a " + loader.IgnoreFile +
					": it cannot pin " + strconv.Quote(f.Path))
			}
		}
		files = append(files, sourcetree.File{Path: loader.IgnoreFile, Data: []byte(oneFileIgnore)})
	}
	return sourcetree.New(files)
}

// warnings returns the findings about the pins that no render of the push
// read: with t, the files to send, no Environment that such a pin belongs to
// can be built. A pin that this Environment does not use stops no push of it,
// as a finding in the overlay of another Environment stops no render. Nor
// does a warning say what the file hashes to instead (loader.PinUnmet).
func (b *sentBundle) warnings(t *sourcetree.Tree) diag.List {
	sent := map[string]bool{}
	for _, f := range t.Files() {
		sent[f.Path] = true
	}
	var out diag.List
	for _, u := range b.unmet {
		d := u.finding
		if d.Code == hub.CodePinnedDigest && !sent[u.file] {
			d.Message += ", so it is not sent"
		}
		out = append(out, d)
	}
	out.Sort()
	return out
}

// renderSent renders the Bundle as Ruralz Control will and returns what to
// send: a one-file Bundle first as it was given, then the tree, whose digest
// the push names. It renders the tree again while a render verifies a pinned
// file the tree lacks, one whose path or digest a variable is part of: what
// the last render read is what is sent. A Bundle that does not validate
// returns its result and no tree.
func (inv *invocation) renderSent(ctx context.Context, b *sentBundle, flags *envflags.Flags, arg string) (*sourcetree.Tree, *pipeline.Result, error) {
	run := func(src loader.Source) (*pipeline.Result, bool, error) {
		res, err := inv.p.Run(ctx, inv.request(src, flags))
		if err != nil {
			return nil, false, sourceError(arg, err)
		}
		if res.Validated == nil || res.HasErrors() {
			return res, false, nil
		}
		for _, f := range res.Validated.PinnedPaths() {
			b.pinned.pin(f.Path, f.Digest)
		}
		return res, true, nil
	}
	tree := func() (*sourcetree.Tree, error) {
		t, err := b.tree()
		if err != nil {
			return nil, command.NoResultf("cannot send %s: %w", arg, err)
		}
		return t, nil
	}
	if !b.given.IsZero() {
		if res, ok, err := run(b.given); err != nil || !ok {
			return nil, res, err
		}
	}
	t, err := tree()
	if err != nil {
		return nil, nil, err
	}
	for {
		res, ok, err := run(loader.Source{FS: t, Path: ".", Pinned: b.pinned})
		if err != nil || !ok {
			return nil, res, err
		}
		next, err := tree()
		if err != nil {
			return nil, nil, err
		}
		if len(next.Files()) == len(t.Files()) {
			return t, res, nil
		}
		t = next
	}
}

// readBundle reads the Bundle arg names once, so that what is sent is what
// is rendered: of a directory the files stages A to C read, every overlay
// included, with the files that its documents pin, and of a one-file Bundle or
// standard input that file, sent as the ruralz.yaml of a directory. That
// directory holds no overlay, so an Environment that names one refuses it
// (RZ-CFG-009), here as in Ruralz Control. A Bundle whose stages A to C find
// an error, or that pins more than the source limit holds, is not sent and
// returns the findings.
func (inv *invocation) readBundle(ctx context.Context, arg string) (*sentBundle, diag.List, error) {
	if arg == stdinName {
		src, err := inv.source(arg)
		if err != nil {
			return nil, nil, err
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
	src := loader.Source{FS: oneFile{name: name, data: data}, Path: name, Pinned: loader.NewPinnedFiles(loader.Source{Path: arg})}
	return inv.oneFileBundle(ctx, arg, src, data, err)
}

// directoryBundle reads the Bundle directory dir.
func (inv *invocation) directoryBundle(ctx context.Context, dir string) (*sentBundle, diag.List, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, command.NoResultf("cannot read %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	read := sourcetree.Record(root.FS())
	b, err := inv.p.Parse(ctx, loader.Source{FS: read, Path: "."})
	if err != nil {
		return nil, nil, sourceError(dir, err)
	}
	if ds := b.Diagnostics(); b.Stopped() || ds.HasErrors() {
		return nil, ds, nil
	}
	t, err := read.Tree()
	if err != nil {
		return nil, nil, command.NoResultf("cannot read %s: %w", dir, err)
	}
	paths, err := b.PinnedPaths(ctx)
	if err != nil {
		return nil, nil, err
	}
	limit := inv.p.Limits().MaxSourceBytes
	out := &sentBundle{files: t.Files(), pinned: newHeldFiles(loader.NewPinnedFiles(loader.Source{Path: dir}), t.Files(), limit-t.Size())}
	if ds, err := out.readPinned(ctx, paths, limit); err != nil || len(ds) > 0 {
		return nil, ds, err
	}
	return out, nil, nil
}

// readPinned reads the files at paths, which the documents of a Bundle
// directory pin, and holds each that hashes to one of its pins. What a pin
// finds otherwise is a finding about it (warnings), and the content of a file
// that meets no pin takes none of the source limit. The one that passes that
// limit is an error, RZ-CFG-001, since the files that every overlay pins are
// sent together.
func (b *sentBundle) readPinned(ctx context.Context, paths []loader.PinnedPath, limit int64) (diag.List, error) {
	for _, p := range paths {
		subject := "file " + strconv.Quote(p.Path)
		data, err := b.pinned.Read(ctx, p.Path, revision.Digest{}, math.MaxInt64)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, pinned.ErrLimit) {
			return diag.List{p.Pins[0].Diagnostic(diag.SeverityError, hub.PinnedFinding{
				Code:    loader.CodeLimit,
				Message: subject + " takes the source text past the limit of " + strconv.FormatInt(limit, 10) + " bytes: a push sends the files that every overlay pins",
			})}, nil
		}
		sum, met := revision.Sum(data), false
		for _, pin := range p.Pins {
			b.pinned.pin(p.Path, pin.Digest)
			f := hub.PinnedFinding{Code: hub.CodePinnedContent}
			switch {
			case err != nil:
				f.Message, f.Hint = pinned.Describe(subject, err), pinned.HintOf(err)
			case sum != pin.Digest:
				if f = loader.PinUnmet(p.Path, data); f.Hint == "" {
					f.Hint = unmetHint
				}
			default:
				met = true
				continue
			}
			b.unmet = append(b.unmet, unmetPin{file: p.Path, finding: pin.Diagnostic(diag.SeverityWarning, f)})
		}
		if !met {
			b.pinned.release(p.Path)
		}
	}
	return nil, nil
}

// oneFileBundle returns the one-file Bundle src, which arg names and whose
// bytes are data, unless reading them failed with err. A .json file is sent
// as the YAML of the same document, since the root file of a directory is
// YAML.
func (inv *invocation) oneFileBundle(ctx context.Context, arg string, src loader.Source, data []byte, err error) (*sentBundle, diag.List, error) {
	if err != nil {
		return nil, nil, command.NoResultf("cannot read %s: %w", arg, err)
	}
	if f, _ := profile.FormatOf(src.Path); f == profile.FormatJSON {
		b, err := inv.p.Parse(ctx, src)
		if err != nil {
			return nil, nil, sourceError(arg, err)
		}
		if ds := b.Diagnostics(); b.Stopped() || ds.HasErrors() {
			return nil, ds, nil
		}
		rs, _, err := b.ParseFile(ctx, src.Path)
		if err != nil {
			return nil, nil, command.NoResult(err)
		}
		docs := make([]*tree.Node, 0, len(rs))
		for _, r := range rs {
			docs = append(docs, r.Root)
		}
		var buf bytes.Buffer
		if err := profile.EncodeWith(&buf, docs, profile.EncodeOptions{Verbatim: true}); err != nil {
			return nil, nil, command.NoResultf("convert %s to YAML: %w", arg, err)
		}
		data = buf.Bytes()
	}
	held := newHeldFiles(src.Pinned, nil, inv.p.Limits().MaxSourceBytes-int64(len(data)))
	src.Pinned = held
	return &sentBundle{files: []sourcetree.File{{Path: loader.RootFile, Data: data}}, pinned: held, given: src}, nil, nil
}

// heldFiles is the pinned.Source of a Bundle read to be sent: it reads each
// pinned file from where it lies once, and holds what it found there.
type heldFiles struct {
	src pinned.Source

	mu   sync.Mutex
	held map[string]heldFile
	// pins are the pins that let a file be sent.
	pins map[filePin]bool
	// left is what the files held leave of the source limit.
	left int64
}

// filePin pins the file at a path to a digest.
type filePin struct {
	file   string
	digest revision.Digest
}

// heldFile is a pinned file, or why it is not at hand.
type heldFile struct {
	data []byte
	err  error
	// own marks a file of the Bundle that a pin may name too.
	own bool
}

var _ pinned.Source = (*heldFiles)(nil)

// newHeldFiles returns the pinned files of a Bundle: own, the files of a
// Bundle directory that were read already, and those that src has, which may
// take left bytes together.
func newHeldFiles(src pinned.Source, own []sourcetree.File, left int64) *heldFiles {
	h := &heldFiles{src: src, held: make(map[string]heldFile, len(own)), pins: map[filePin]bool{}, left: left}
	for _, f := range own {
		h.held[f.Path] = heldFile{data: f.Data, own: true}
	}
	return h
}

// Key returns the path: files of one path hold the same bytes.
func (h *heldFiles) Key(file string, _ revision.Digest) string { return file }

// Read returns the content of file, from where it lies at the first call. A
// read that passes a limit, or that ctx ended, holds nothing.
func (h *heldFiles) Read(ctx context.Context, file string, d revision.Digest, limit int64) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, ok := h.held[file]
	if !ok {
		f.data, f.err = h.src.Read(ctx, file, d, max(min(limit, h.left), 0))
		if errors.Is(f.err, pinned.ErrLimit) || ctx.Err() != nil {
			return nil, f.err
		}
		h.held[file] = f
		h.left -= int64(len(f.data))
	}
	if int64(len(f.data)) > limit {
		return nil, pinned.ErrLimit
	}
	return f.data, f.err
}

// release forgets the content of file, which a Read reads anew, unless it is
// one of the Bundle's own.
func (h *heldFiles) release(file string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f, ok := h.held[file]; ok && !f.own {
		h.left += int64(len(f.data))
		delete(h.held, file)
	}
}

// pin records a pin of the Bundle: the file at a path may be sent when it
// hashes to d.
func (h *heldFiles) pin(file string, d revision.Digest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pins[filePin{file: file, digest: d}] = true
}

// files returns the files held beside the Bundle's own that hash to a pin of
// theirs. It hashes what it returns, whatever the read of a file was for.
func (h *heldFiles) files() []sourcetree.File {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []sourcetree.File
	for path, f := range h.held {
		if f.err == nil && !f.own && h.pins[filePin{file: path, digest: revision.Sum(f.data)}] {
			out = append(out, sourcetree.File{Path: path, Data: f.data})
		}
	}
	return out
}
