// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// pinnedRun is what the pins of a run came to.
type pinnedRun struct {
	// locate are the files of the run, for the findings.
	locate *tree.FileTable
	// ds are the findings, and unanswered counts those about content whose
	// place did not answer.
	ds         diag.List
	unanswered int
	// limit is the source limit, and limited reports content past it, which
	// ends the run of a file and leaves an image without a value.
	limit   int64
	limited bool
	// files are the verified files, once per digest and in order of the
	// digests.
	files []hub.PinnedFile
	// values are what the hooks made of the content.
	values map[hub.PinnedKey]any
}

// report adds the finding f of pin p, at the pin's field.
func (r *pinnedRun) report(p hub.Pin, f hub.PinnedFinding) {
	r.ds = append(r.ds, diag.Diagnostic{
		Code: f.Code, Severity: diag.SeverityError, Location: locatePath(r.locate, p.Resource, p.Path), Resource: p.Resource.ResourceID(),
		Path: p.Path, Message: f.Message, Hint: f.Hint,
	})
}

// failed adds the finding of err, for which the content that subject names is
// not at hand. An error without a code is a place that did not answer:
// RZ-CFG-063, and asking again may find the content.
func (r *pinnedRun) failed(p hub.Pin, subject string, err error) {
	code, lasting := errcode.CodeOf(err)
	f := hub.PinnedFinding{Code: code, Message: pinned.Describe(subject, err), Hint: pinned.HintOf(err)}
	if !lasting {
		f.Code, f.Message = hub.CodePinnedContent, subject+" is unavailable: "+err.Error()
		r.unanswered++
	}
	r.report(p, f)
	r.ds[len(r.ds)-1].SignatureFailed = hub.SignatureFailed(err)
}

// passes adds the finding of content that takes what past the source limit.
func (r *pinnedRun) passes(p hub.Pin, subject, what string) {
	r.limited = true
	r.report(p, hub.PinnedFinding{Code: CodeLimit, Message: subject + " takes " + what + " past the limit of " + strconv.FormatInt(r.limit, 10) + " bytes"})
}

// size returns the bytes of the verified files.
func (r *pinnedRun) size() int64 {
	var n int64
	for _, f := range r.files {
		n += int64(len(f.Data))
	}
	return n
}

// readFile is one file of a source of pinned files, read once however many
// pins name it.
type readFile struct {
	// key names the file in its source; path and digest are the first pin's.
	key, path string
	digest    revision.Digest
	pins      []hub.Pin
	// data and err are what the read returned, and sum is the digest of
	// data.
	data []byte
	sum  revision.Digest
	err  error
}

// hookRun is content verified against its pins, all of one field, with what
// the hook of the field made of it.
type hookRun struct {
	key      hub.PinnedKey
	pins     []hub.Pin
	value    any
	findings []hub.PinnedFinding
	// read is false for a field without a hook.
	read bool
	err  error
}

// hook runs the hook of h's field on data, unless a Bundle of this process
// still holds what it made of the same content before.
func (p *Pipeline) hook(ctx context.Context, h *hookRun, data []byte) {
	fn := p.pinnedHooks[h.key.Field]
	if fn == nil {
		return
	}
	h.read = true
	if value, ok := p.pinnedValues.Get(h.key); ok {
		h.value = value
		return
	}
	h.value, h.findings, h.err = fn(ctx, data)
}

// take adds what h came to: its findings at every pin, or its value.
func (r *pinnedRun) take(h *hookRun) error {
	switch {
	case h.err != nil:
		return h.err
	case !h.read:
	case len(h.findings) > 0:
		for _, pin := range h.pins {
			for _, f := range h.findings {
				r.report(pin, f)
			}
		}
	default:
		if r.values == nil {
			r.values = map[hub.PinnedKey]any{}
		}
		r.values[h.key] = h.value
	}
	return nil
}

// pinnedFiles is the part of stage H on which its rules and stage I's build
// (docs/architecture/02-configuration-model.md "Content pinned by digest"):
// it reads the files that b pins from in.pinned, each once, holds them
// against their pins and hands them to the hook of the field. A path that
// names no file below the Bundle root is left to the validator, RZ-CFG-005.
//
// A file that the source of the run does not have is RZ-CFG-063, one that
// does not hash to its pin RZ-CFG-027, and the one that passes the source
// limit RZ-CFG-001, each at the pin's field. The error is ctx's or a fault of
// the release.
func (p *Pipeline) pinnedFiles(ctx context.Context, b *hub.Bundle, in input) (*pinnedRun, error) {
	run := &pinnedRun{locate: in.files, limit: p.limits.MaxSourceBytes}
	src := in.pinned
	if src == nil {
		src = pinned.None("cannot be read: this run has no place to read it from")
	}
	fs, err := p.readPinned(ctx, src, filesOf(b, src), max(p.limits.MaxSourceBytes-in.used, 0), in.isCanonical)
	if err != nil {
		return nil, err
	}
	var hooked []*hookRun
	byKey := map[hub.PinnedKey]*hookRun{}
	content := map[hub.PinnedKey][]byte{}
	verified := map[revision.Digest]hub.PinnedFile{}
	for _, f := range fs {
		for _, pin := range f.pins {
			path, d, _ := pin.File()
			subject := "file " + strconv.Quote(path)
			switch {
			case errors.Is(f.err, pinned.ErrUnread):
			case errors.Is(f.err, pinned.ErrLimit):
				run.passes(pin, subject, in.budgetName())
			case f.err != nil:
				run.failed(pin, subject, f.err)
			case f.sum != d:
				run.report(pin, loader.PinMismatch(path, f.data, f.sum, d))
			default:
				if first, ok := verified[d]; !ok || path < first.Path {
					verified[d] = hub.PinnedFile{Digest: d, Path: path, Data: f.data}
				}
				key := hub.PinnedKey{Field: pin.Field, Name: hub.PinnedName(pin.Content)}
				h := byKey[key]
				if h == nil {
					h = &hookRun{key: key}
					byKey[key], content[key] = h, f.data
					hooked = append(hooked, h)
				}
				h.pins = append(h.pins, pin)
			}
		}
	}
	if run.limited {
		return run, nil
	}
	run.files = slices.SortedFunc(maps.Values(verified), func(a, b hub.PinnedFile) int { return pinned.Compare(a.Digest, b.Digest) })
	if err := p.parallel(ctx, len(hooked), func(_ *worker, i int) {
		p.hook(ctx, hooked[i], content[hooked[i].key])
	}); err != nil {
		return nil, err
	}
	for _, h := range hooked {
		if err := run.take(h); err != nil {
			return nil, err
		}
	}
	return run, nil
}

// budgetName names what shares the source limit with the pinned files, for a
// message.
func (in *input) budgetName() string {
	if in.isCanonical {
		return "the content of the Revision"
	}
	return "the source text"
}

// filesOf returns the files that b pins, in the order of the keys they have
// in src.
func filesOf(b *hub.Bundle, src pinned.Source) []*readFile {
	byKey := map[string]*readFile{}
	for _, pin := range b.Pins() {
		path, d, ok := pin.File()
		if !ok || pinned.PathReason(path) != "" {
			continue
		}
		key := src.Key(path, d)
		f := byKey[key]
		if f == nil {
			f = &readFile{key: key, path: path, digest: d}
			byKey[key] = f
		}
		f.pins = append(f.pins, pin)
	}
	return slices.SortedFunc(maps.Values(byKey), func(a, b *readFile) int { return strings.Compare(a.key, b.key) })
}

// readPinned reads and hashes fs, which together may take budget bytes, and
// returns those it read: up to the one that passes the budget, whose error is
// pinned.ErrLimit.
//
// The files of a source Bundle are read one after another, so a run never
// holds more of them than the budget. What a Revision pins may have to be
// fetched, and its producer held it against the same limit, so together
// reads it at most Workers files at a time. Which file a shared budget stops
// depends on the schedule, so past it the files are read again in order.
func (p *Pipeline) readPinned(ctx context.Context, src pinned.Source, fs []*readFile, budget int64, together bool) ([]*readFile, error) {
	read := func(f *readFile, limit int64) (n int64) {
		if f.data, f.err = src.Read(ctx, f.path, f.digest, limit); f.err != nil {
			f.data = nil
			return 0
		}
		f.sum = revision.Sum(f.data)
		return int64(len(f.data))
	}
	if together {
		var left atomic.Int64
		var passed atomic.Bool
		left.Store(budget)
		if err := p.parallel(ctx, len(fs), func(_ *worker, i int) {
			if passed.Load() {
				return
			}
			n := read(fs[i], max(left.Load(), 0))
			if errors.Is(fs[i].err, pinned.ErrLimit) || left.Add(-n) < 0 {
				passed.Store(true)
			}
		}); err != nil || !passed.Load() {
			return fs, err
		}
	}
	w := p.newWorker()
	for i, f := range fs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		budget -= read(f, budget)
		if errors.Is(f.err, pinned.ErrLimit) {
			return fs[:i+1], nil
		}
		w.yield()
	}
	return fs, ctx.Err()
}

// FetchPinned fetches every image that the Bundle of v pins through images,
// each once, and hands it to the hook of its field: what the online stage and
// a Node's activation do with a pinned image
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
// v.Bundle then holds the values, and the checks stages H, I and K run on a
// file run on them. v.ImageBytes holds the sizes.
//
// An image that cannot be fetched, of another layout or without a valid
// signature is RZ-CFG-063 at the pin's field, one whose bytes do not hash to
// their digest RZ-CFG-027, and without images each is RZ-CFG-063. The images
// share the source limit with the canonical bytes and the pinned files of v:
// the one that passes it, in the order of their first pins, is RZ-CFG-001, and
// the Bundle then gets no value of any. unanswered reports findings that are
// all of a registry, or a relay, that did not answer, so that asking again may
// not find them. files locates the findings; nil locates them by each
// resource's own source. The error is ctx's or a fault of the release.
func (p *Pipeline) FetchPinned(ctx context.Context, v *hub.Validated, images hub.PinnedImages, files *tree.FileTable) (ds diag.List, unanswered bool, err error) {
	return p.fetchPinned(ctx, v, images, files, nil)
}

// fetchPinned is FetchPinned with the bytes of the files of the run, which
// place a finding within a field.
func (p *Pipeline) fetchPinned(ctx context.Context, v *hub.Validated, images hub.PinnedImages, files *tree.FileTable, text func(tree.FileID) ([]byte, bool)) (ds diag.List, unanswered bool, err error) {
	byName := map[string]*pinnedImage{}
	var order []*pinnedImage
	for _, pin := range v.Bundle.Pins() {
		if pin.Image() == "" {
			continue
		}
		name := hub.PinnedName(pin.Content)
		f := byName[name]
		if f == nil {
			f = &pinnedImage{name: name, ref: pin.Image()}
			byName[name] = f
			order = append(order, f)
		}
		key := hub.PinnedKey{Field: pin.Field, Name: name}
		i := slices.IndexFunc(f.hooked, func(h *hookRun) bool { return h.key == key })
		if i < 0 {
			i = len(f.hooked)
			f.hooked = append(f.hooked, &hookRun{key: key})
		}
		f.hooked[i].pins = append(f.hooked[i].pins, pin)
	}
	if len(order) == 0 {
		return nil, false, ctx.Err()
	}
	budget := p.limits.MaxSourceBytes - int64(len(v.Revision.Content))
	for _, f := range v.PinnedFiles {
		budget -= int64(len(f.Data))
	}
	order, fits, err := p.fetchImages(ctx, images, order, max(budget, 0))
	if err != nil {
		return nil, false, err
	}
	run := &pinnedRun{locate: files, limit: p.limits.MaxSourceBytes}
	v.ImageBytes = make(map[string]int64, len(order))
	for _, f := range order {
		if f.err == nil {
			v.ImageBytes[f.name] = f.size
		}
		for _, h := range f.hooked {
			switch {
			case f.passes():
				for _, pin := range h.pins {
					run.passes(pin, "image "+pin.Image(), "the content of the Revision")
				}
			case f.err != nil:
				for _, pin := range h.pins {
					run.failed(pin, "image "+pin.Image(), f.err)
				}
			case fits:
				if err := run.take(h); err != nil {
					return nil, false, err
				}
			default:
			}
		}
	}
	if len(run.values) > 0 {
		v.Bundle = p.pinnedValues.Hold(v.Bundle, run.values)
		found, err := p.recheck(ctx, v.Bundle, files, text)
		if err != nil {
			return nil, false, err
		}
		run.ds = append(run.ds, found...)
	}
	return run.ds, run.unanswered > 0 && run.unanswered == len(run.ds), nil
}

// pinnedImage is one image of a run, fetched once however many pins name it.
type pinnedImage struct {
	// name is the content's PinnedName, ref the reference of the first pin,
	// and hooked has the pins by field.
	name, ref string
	hooked    []*hookRun
	// asked reports a fetch: size is how many bytes the image has, or err why
	// they are not at hand.
	asked bool
	size  int64
	err   error
}

// passes reports an image with more bytes than its fetch took.
func (f *pinnedImage) passes() bool {
	code, _ := errcode.CodeOf(f.err)
	return code == hub.CodePinnedLimit
}

// fetchImages fetches fs, which together may take budget bytes, at most
// Workers at a time, and hands each to the hooks of its pins, after which its
// bytes go. fits is false when they pass the budget: the images it returns then
// end at the one that passes it, and what the hooks made of the others counts
// for nothing.
//
// Which image a shared budget stops depends on the schedule, so past it the
// images are counted again in order, and one of unknown size is fetched again.
func (p *Pipeline) fetchImages(ctx context.Context, images hub.PinnedImages, fs []*pinnedImage, budget int64) (_ []*pinnedImage, fits bool, _ error) {
	fetch := func(f *pinnedImage, limit int64) []byte {
		f.asked, f.size = true, 0
		if images == nil {
			f.err = pinned.Unavailable("cannot be fetched: this run has no registry access", "", nil)
			return nil
		}
		var data []byte
		if data, f.err = images.Fetch(ctx, f.ref, limit); f.err != nil {
			return nil
		}
		f.size = int64(len(data))
		return data
	}
	var left atomic.Int64
	var passed atomic.Bool
	left.Store(budget)
	if err := p.parallel(ctx, len(fs), func(_ *worker, i int) {
		if passed.Load() {
			return
		}
		f := fs[i]
		data := fetch(f, max(left.Load(), 0))
		if f.passes() || left.Add(-f.size) < 0 {
			passed.Store(true)
			return
		}
		if f.err != nil {
			return
		}
		for _, h := range f.hooked {
			p.hook(ctx, h, data)
		}
	}); err != nil || !passed.Load() {
		return fs, true, err
	}
	for i, f := range fs {
		if !f.asked || f.passes() {
			fetch(f, budget)
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if f.size > budget {
			f.err = errcode.Wrap(hub.CodePinnedLimit, pinned.ErrLimit)
		}
		if f.passes() {
			return fs[:i+1], false, nil
		}
		budget -= f.size
	}
	return fs, false, nil
}

// recheck runs stages H and I and, for the GraphQL documents, K on b, which
// passed them without the content that is at hand now, and returns the errors
// they find with it. The warnings are those of the first run, which reported
// them; the one kind that the content of an image can add, about the calls that a
// mirror misses, is that of the online stage (missedCalls).
func (p *Pipeline) recheck(ctx context.Context, b *hub.Bundle, files *tree.FileTable, text func(tree.FileID) ([]byte, bool)) (diag.List, error) {
	_, hds, err := p.validator.Run(ctx, b, files, p.workers)
	if err != nil {
		return nil, err
	}
	chains, ids, err := p.resolver.Run(ctx, b, files, p.workers)
	if err != nil {
		return nil, err
	}
	gds, err := p.graphQLRules(ctx, b, chains, files, text)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Concat(hds, ids, gds), func(d diag.Diagnostic) bool { return d.Severity == diag.SeverityWarning }), nil
}
