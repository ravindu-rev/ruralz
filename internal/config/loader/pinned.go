// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/overlay"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// PinnedFiles is the pinned.Source of a load: the files its Bundle pins by
// digest, each at its path under the root of a Bundle directory or, for a
// one-file Bundle, under the directory of that file
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
// It remembers which files the load looked for. It is safe for concurrent
// use.
type PinnedFiles struct {
	src Source

	mu     sync.Mutex
	looked map[string]Looked
}

var _ pinned.Source = (*PinnedFiles)(nil)

// Looked is a pinned file that a load looked for.
type Looked struct {
	// Path is the slash-separated path the pin names.
	Path string
	// Info describes the file as the load found it: the file itself in a
	// Bundle directory, where a symbolic link is an entry of its own, and
	// what a link leads to beside a one-file Bundle. It is nil for a file
	// the load did not find.
	Info fs.FileInfo
	// Err is why the load did not find it.
	Err error
}

// NewPinnedFiles returns the pinned files of the Bundle at src. Each Read
// opens src again: content that changed since the Bundle was read does not
// hash to its pin.
func NewPinnedFiles(src Source) *PinnedFiles {
	return &PinnedFiles{src: src, looked: map[string]Looked{}}
}

// Pinned returns the pinned files of the rendered Bundle, which no other
// result shares.
func (r *Result) Pinned() *PinnedFiles { return NewPinnedFiles(r.src) }

// SourceBytes returns how much of Limits.MaxSourceBytes the files the load
// read take up, overlays it did not select included; the pinned files share
// the rest.
func (r *Result) SourceBytes() int64 { return r.used }

// Key returns the path: files of one path hold the same bytes.
func (p *PinnedFiles) Key(file string, d revision.Digest) string {
	if p.src.Pinned != nil {
		return p.src.Pinned.Key(file, d)
	}
	return file
}

// Looked returns the files that Read looked for beside the Bundle's own, in
// path order.
func (p *PinnedFiles) Looked() []Looked {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Looked, 0, len(p.looked))
	for _, l := range p.looked {
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b Looked) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// look records what Read found at file.
func (p *PinnedFiles) look(file string, info fs.FileInfo, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.looked[file] = Looked{Path: file, Info: info, Err: err}
}

// Look looks for files, the paths of pinned files, in the Bundle at src as a
// load does, without reading them: a caller that kept what a load looked for
// (PinnedFiles.Looked) tells by it whether one changed since.
func Look(src Source, files []string) []Looked {
	if len(files) == 0 {
		return nil
	}
	out := make([]Looked, len(files))
	o, err := open(src)
	if err != nil {
		for i, f := range files {
			out[i] = Looked{Path: f, Err: err}
		}
		return out
	}
	defer o.close()
	for i, f := range files {
		_, _, info, err := o.pinned(f)
		out[i] = Looked{Path: f, Info: info, Err: err}
	}
	return out
}

// Read returns the content of file, a path that pinned.PathReason admits.
// A file that is missing, unreadable or no regular file is unavailable, as
// is one below a symbolic link or a Git submodule of a Bundle directory,
// which a Git tree holds without content.
func (p *PinnedFiles) Read(ctx context.Context, file string, d revision.Digest, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.src.Pinned != nil {
		return p.src.Pinned.Read(ctx, file, d, limit)
	}
	o, err := open(p.src)
	if err != nil {
		p.look(file, nil, err)
		return nil, pinned.Unavailable("cannot be read", "", err)
	}
	defer o.close()
	fsys, name, info, err := o.pinned(file)
	p.look(file, info, err)
	if err != nil {
		return nil, err
	}
	data, over, err := readFile(fsys, name, limit)
	switch {
	case errors.Is(err, errNotRegular):
		return nil, notRegular(fs.ModeIrregular)
	case errors.Is(err, fs.ErrNotExist):
		return nil, o.missing()
	case err != nil:
		return nil, pinned.Unavailable("cannot be read", "", err)
	case over:
		return nil, pinned.ErrLimit
	default:
		return data, nil
	}
}

// missing is the error of a pinned file that is not there.
func (o *opened) missing() error {
	if o.root != nil {
		return pinned.Unavailable("is not in the Bundle", "", nil)
	}
	return pinned.Unavailable("is not beside "+path.Base(o.name), "", nil)
}

// pinned finds the pinned file at a path in the source: the file system that
// holds it, its name there and what describes it. In a Bundle directory no
// part of the path may be a symbolic link or lie in a Git submodule; beside a
// one-file Bundle links are followed, so that a file mounted as one loads. A
// file that is no regular one has a description beside the error.
func (o *opened) pinned(file string) (fsys fs.FS, name string, info fs.FileInfo, err error) {
	of := fs.Stat
	fsys, name = o.fsys, path.Join(path.Dir(o.file), file)
	if o.root != nil {
		of, fsys, name = fs.Lstat, o.root, file
		for i := range len(name) {
			if name[i] != '/' {
				continue
			}
			if err := o.bundleDir(name[:i]); err != nil {
				return nil, "", nil, err
			}
		}
	}
	info, err = of(fsys, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "", nil, o.missing()
	case err != nil:
		return nil, "", nil, pinned.Unavailable("cannot be read", "", err)
	case !info.Mode().IsRegular():
		return nil, "", info, notRegular(info.Mode())
	default:
		return fsys, name, info, nil
	}
}

// bundleDir holds dir, a directory above a pinned file, against what a
// Bundle directory may hold.
func (o *opened) bundleDir(dir string) error {
	info, err := fs.Lstat(o.root, dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return o.missing()
	case err != nil:
		return pinned.Unavailable("cannot be read", "", err)
	case info.Mode()&fs.ModeSymlink != 0:
		return pinned.Unavailable("lies below "+strconv.Quote(dir)+", a symbolic link: a Bundle holds only regular files and directories", linkHint, nil)
	case !info.IsDir():
		return o.missing()
	}
	if _, err := fs.Lstat(o.root, dir+"/.git"); err == nil {
		return pinned.Unavailable("lies in "+strconv.Quote(dir)+", a Git submodule: a Bundle holds only regular files and directories", submoduleHint, nil)
	}
	return nil
}

// notRegular is the error of a pinned file of mode m.
func notRegular(m fs.FileMode) error {
	if m&fs.ModeSymlink != 0 {
		return pinned.Unavailable("is a symbolic link: a Bundle holds only regular files and directories", linkHint, nil)
	}
	return pinned.Unavailable("is no regular file", "", nil)
}

// PinnedPath is a path at which the documents of a Bundle pin a file.
type PinnedPath struct {
	// Path is slash-separated, under the Bundle root.
	Path string
	// Pins are the pins that name it, at least one: those of the base
	// documents, then those of each overlay.
	Pins []WrittenPin
}

// WrittenPin is the pin of a file as the documents of a Bundle write it.
type WrittenPin struct {
	// Digest is what the file has to hash to.
	Digest revision.Digest
	// Location, Resource and Path name the pin's field.
	Location diag.Location
	Resource *diag.ResourceID
	Path     diag.Path
}

// Diagnostic returns f as a finding of severity s at the pin's field.
func (p WrittenPin) Diagnostic(s diag.Severity, f hub.PinnedFinding) diag.Diagnostic {
	return diag.Diagnostic{Code: f.Code, Severity: s, Location: p.Location, Resource: p.Resource, Path: p.Path, Message: f.Message, Hint: f.Hint}
}

// PinnedPaths returns the paths at which the documents of b pin files, those
// of every overlay included, each once and in path order, with every pin of
// it: what the pinned files of a source tree that stands for every
// Environment are, and what each of them has to hash to. A pin whose path or
// digest a variable is part of is left out, as only a render knows it, and so
// is what an overlay that does not parse pins. The error is ctx's.
func (b *Bundle) PinnedPaths(ctx context.Context) ([]PinnedPath, error) {
	found := map[string][]WrittenPin{}
	collect := func(r, under *tree.Resource) {
		for _, f := range hub.PinnedFields() {
			if kind, at := f.Site(); r.ID.Kind == kind {
				if file, pin, ok := b.writtenPin(r, under, at); ok {
					found[file] = append(found[file], pin)
				}
			}
		}
	}
	base := make(map[tree.ID]*tree.Resource, len(b.base))
	for _, r := range b.base {
		collect(r, nil)
		base[r.ID] = r
	}
	for _, name := range b.overlayNames {
		// The overlay has what the base files left of the load's node
		// budget, as in a render of it.
		docs, _, _, err := b.l.parse(ctx, b.overlays[name].sources, newKeeper(b.l.limits.MaxDiagnostics), stepOverlayParse, b.l.limits.MaxNodes()-b.nodes, b.l.nodeMessage(bundleFiles))
		if err != nil {
			return nil, err
		}
		for _, p := range docs {
			for _, doc := range p.docs {
				r, _, ds := b.l.envelope(doc, b.files)
				if len(ds) > 0 {
					continue
				}
				switch patchOf(r) {
				case overlay.PatchDelete:
				case overlay.PatchReplace:
					collect(r, nil)
				default:
					collect(r, base[r.ID])
				}
			}
		}
	}
	out := make([]PinnedPath, 0, len(found))
	for _, file := range slices.Sorted(maps.Keys(found)) {
		out = append(out, PinnedPath{Path: file, Pins: found[file]})
	}
	return out, nil
}

// writtenPin returns the file pin that the field at of r has, once r patches
// under, the base resource of its identity if any: a member that r does not
// write is that of under, as the merge leaves it. ok is false for a field
// that r does not write or that pins no file, and for a pin that no render
// accepts or only a render knows.
func (b *Bundle) writtenPin(r, under *tree.Resource, at diag.Path) (file string, pin WrittenPin, ok bool) {
	field, _ := r.Root.At(at)
	if field == nil || field.Kind != tree.KindMap {
		return "", WrittenPin{}, false
	}
	var below *tree.Node
	if under != nil {
		below, _ = under.Root.At(at)
	}
	member := func(name string) *tree.Node {
		v, ok := field.Get(name)
		if !ok {
			v, _ = below.Get(name)
		}
		if v == nil || v.Kind == tree.KindNull {
			return nil
		}
		return v
	}
	text := func(name string) (string, bool) {
		v := member(name)
		if v == nil || v.Kind != tree.KindString {
			return "", false
		}
		return subst.Literal(v.Text)
	}
	file, ok = text("file")
	if !ok || pinned.PathReason(file) != "" || member("image") != nil {
		return "", WrittenPin{}, false
	}
	digest, _ := text("digest")
	d, err := revision.Parse(digest)
	if err != nil {
		return "", WrittenPin{}, false
	}
	return file, WrittenPin{Digest: d, Location: b.files.Location(field.Pos), Resource: resourceID(r.ID), Path: at}, true
}

// patchOf returns the text of the ruralz.io/patch annotation of an overlay
// document, "" without one.
func patchOf(r *tree.Resource) string {
	metadata, _ := r.Root.Get("metadata")
	annotations, _ := metadata.Get("annotations")
	if v, _ := annotations.Get(overlay.PatchAnnotation); v != nil && v.Kind == tree.KindString {
		return v.Text
	}
	return ""
}

// PinMismatch is the RZ-CFG-027 of the pinned file at a path, whose content
// data hashes to sum and not to want, the digest of its pin. Git keeps an LFS
// pointer in place of a file's content, which the finding tells apart.
func PinMismatch(file string, data []byte, sum, want revision.Digest) hub.PinnedFinding {
	subject := "file " + strconv.Quote(file)
	if lfsPointer(data) {
		return hub.PinnedFinding{Code: hub.CodePinnedDigest, Message: subject + " is a Git LFS pointer, not the content with the digest " + want.String(), Hint: lfsHint}
	}
	return hub.PinnedFinding{
		Code: hub.CodePinnedDigest, Message: subject + " has the digest " + sum.String() + ", not " + want.String(),
		Hint: "changed content needs a new pin: set digest to that of the file",
	}
}

// PinUnmet is the RZ-CFG-027 of the pinned file at a path, whose content data
// does not hash to a pin that the run did not render. It leaves out what the
// file hashes to: with that digest, whoever wrote the pin could pin a file
// that is not theirs to see, or tell which of the values they guess it holds.
// It has a hint only about a Git LFS pointer.
func PinUnmet(file string, data []byte) hub.PinnedFinding {
	subject := "file " + strconv.Quote(file)
	if lfsPointer(data) {
		return hub.PinnedFinding{Code: hub.CodePinnedDigest, Message: subject + " is a Git LFS pointer, not the content of its pin", Hint: lfsHint}
	}
	return hub.PinnedFinding{Code: hub.CodePinnedDigest, Message: subject + " does not hash to its pin"}
}
