// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pinned finds the content that a Bundle pins by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest"):
// the form of a pinned file's path, the places in which a load finds pinned
// files, and the pins of canonical content.
//
// The configuration pipeline is the one reader of pinned content: it reads
// each file through the Source of the load, holds its bytes against the pin
// and hands them to the hook of the field (hub.PinnedHook). The loader's
// Source reads files under a Bundle root or beside a one-file Bundle,
// Contents holds what traveled beside a Revision, and a Node's artifact
// cache is a Source of its own (internal/gateway/artifact).
package pinned

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Format is the format identifier of a pinned file that Ruralz Control
// records beside a Revision: the bytes as they are, whatever their field
// holds.
const Format = "ruralz.pinned.v1"

// PathReason says why file is not the path of a pinned file, RZ-CFG-005, or
// "": a path is relative to the Bundle root, with / separators and no empty,
// . or .. segment.
func PathReason(file string) string {
	if file == "" {
		return "it is empty"
	}
	if strings.HasPrefix(file, "/") {
		return "it is absolute"
	}
	if strings.Contains(file, `\`) {
		return "it holds a backslash"
	}
	for segment := range strings.SplitSeq(file, "/") {
		switch segment {
		case "":
			return "it holds an empty segment"
		case ".", "..":
			return "it holds a " + segment + " segment"
		default:
		}
	}
	return ""
}

// Source is the one place in which a load finds the files its Bundle pins.
// It is safe for concurrent use.
type Source interface {
	// Key names what the source holds for a pin: the pins of one key have
	// the same bytes there, which a load reads once.
	Key(file string, d revision.Digest) string
	// Read returns the bytes the source holds for a pin, which the caller
	// holds against d. More than limit bytes are ErrLimit. An error with a
	// code, such as Unavailable's, is lasting; any other but ErrUnread and
	// ctx's is a place that did not answer, which a Node asks again.
	Read(ctx context.Context, file string, d revision.Digest, limit int64) ([]byte, error)
}

// Errors of a Source.
var (
	// ErrLimit marks content of more bytes than Read may return.
	ErrLimit = errors.New("pinned: the content passes the limit")
	// ErrUnread marks the content of a run that compares pins by their
	// digests alone (Unread).
	ErrUnread = errors.New("pinned: the run reads no pinned content")
)

// unavailable is why a Source has no content for a pin.
type unavailable struct {
	reason, hint string
	err          error
}

// Error completes a message that starts with the pinned file.
func (e *unavailable) Error() string {
	if e.err == nil {
		return e.reason
	}
	return e.reason + ": " + e.err.Error()
}

// Unwrap returns the cause.
func (e *unavailable) Unwrap() error { return e.err }

// Unavailable is the RZ-CFG-063 of a pin whose content a Source does not
// have and will not have by asking again. reason completes a message that
// starts with the file, such as "is a symbolic link"; hint and the cause err
// are optional.
func Unavailable(reason, hint string, err error) error {
	return errcode.Wrap(hub.CodePinnedContent, &unavailable{reason: reason, hint: hint, err: err})
}

// Describe returns the message of a diagnostic about the content that subject
// names, such as `file "api.pb"`, for which a read returned err: the reason of
// Unavailable, or else the text of err, without the code that the diagnostic
// carries beside it.
func Describe(subject string, err error) string {
	var u *unavailable
	if errors.As(err, &u) {
		return subject + " " + u.Error()
	}
	var e *errcode.Error
	if errors.As(err, &e) && e.Err != nil {
		err = e.Err
	}
	return subject + ": " + err.Error()
}

// HintOf returns the hint of an error of Unavailable, or "".
func HintOf(err error) string {
	var u *unavailable
	if errors.As(err, &u) {
		return u.hint
	}
	return ""
}

// ImageHint is what helps a Bundle without files of its own.
const ImageHint = "pin the content as an image instead"

// none is the Source of a Bundle without files of its own.
type none struct{ reason string }

// None returns the Source of a Bundle without files of its own: each file it
// pins is unavailable, as reason says after the file's name.
func None(reason string) Source { return none{reason: reason} }

// Key names the content by its digest.
func (none) Key(_ string, d revision.Digest) string { return d.String() }

// Read returns the reason.
func (n none) Read(context.Context, string, revision.Digest, int64) ([]byte, error) {
	return nil, Unavailable(n.reason, ImageHint, nil)
}

// unread is the Source of Unread.
type unread struct{}

// Unread returns the Source of a run that reads no pinned content, such as
// one side of a diff between Revisions: whoever produced the canonical
// content checked what it pins, and a pin names its content by digest, which
// is all a comparison needs.
func Unread() Source { return unread{} }

// Key names the content by its digest.
func (unread) Key(_ string, d revision.Digest) string { return d.String() }

// Read returns ErrUnread.
func (unread) Read(context.Context, string, revision.Digest, int64) ([]byte, error) {
	return nil, ErrUnread
}

// Contents is the Source of the content that traveled beside a Revision,
// by digest: the layers of an OCI Revision or what Ruralz Control recorded.
type Contents struct {
	missing string
	files   map[revision.Digest][]byte
}

// NewContents returns the Source of files. A pin they lack is unavailable,
// as missing says after the file's name, such as "has no layer in the OCI
// Revision".
func NewContents(files []hub.PinnedFile, missing string) *Contents {
	c := &Contents{missing: missing, files: make(map[revision.Digest][]byte, len(files))}
	for _, f := range files {
		c.files[f.Digest] = f.Data
	}
	return c
}

// Key names the content by its digest.
func (c *Contents) Key(_ string, d revision.Digest) string { return d.String() }

// Read returns the content of d.
func (c *Contents) Read(_ context.Context, _ string, d revision.Digest, limit int64) ([]byte, error) {
	data, ok := c.files[d]
	switch {
	case !ok:
		return nil, Unavailable(c.missing, "", nil)
	case int64(len(data)) > limit:
		return nil, ErrLimit
	default:
		return data, nil
	}
}

// Pins is what a Bundle pins.
type Pins struct {
	// Files holds each pinned file once per digest, in order of the digests,
	// without its content.
	Files []hub.PinnedFile
	// Images holds the reference of each pinned image, sorted, each once.
	Images []string
}

// Empty reports a Bundle that pins nothing.
func (p Pins) Empty() bool { return len(p.Files) == 0 && len(p.Images) == 0 }

// Of returns the pins of b.
func Of(b *hub.Bundle) Pins {
	var g gather
	for _, p := range b.Pins() {
		g.add(p.Content)
	}
	return g.pins()
}

// gather collects pins.
type gather struct {
	files  map[revision.Digest]string
	images map[string]bool
}

// add collects c; a digest that stage F refuses pins nothing.
func (g *gather) add(c *v1alpha1.PinnedContent) {
	switch {
	case c == nil:
	case c.Image != "":
		if g.images == nil {
			g.images = map[string]bool{}
		}
		g.images[c.Image] = true
	default:
		d, err := revision.Parse(c.Digest)
		if err != nil {
			return
		}
		if g.files == nil {
			g.files = map[revision.Digest]string{}
		}
		if first, ok := g.files[d]; !ok || c.File < first {
			g.files[d] = c.File
		}
	}
}

// pins returns what add collected.
func (g *gather) pins() Pins {
	var p Pins
	for d, file := range g.files {
		p.Files = append(p.Files, hub.PinnedFile{Digest: d, Path: file})
	}
	slices.SortFunc(p.Files, func(a, b hub.PinnedFile) int { return Compare(a.Digest, b.Digest) })
	for image := range g.images {
		p.Images = append(p.Images, image)
	}
	slices.Sort(p.Images)
	return p
}

// Compare orders digests as their text does.
func Compare(a, b revision.Digest) int {
	x, y := a.Bytes(), b.Bytes()
	return bytes.Compare(x[:], y[:])
}

// holdsPin reports whether canonical bytes hold one of the members that pin
// content. They hold no whitespace, and a string of theirs writes its
// quotation marks with a backslash, so nothing but the member matches.
func holdsPin(b []byte) bool {
	return bytes.Contains(b, []byte(`"descriptors":{`)) || bytes.Contains(b, []byte(`"supergraph":{`)) || bytes.Contains(b, []byte(`"trustedDocuments":{`))
}

// Holder is a resource of canonical content with what it pins; a resource
// pins at most one content.
type Holder struct {
	Kind v1alpha1.Kind
	Name string
	Pin  v1alpha1.PinnedContent
}

// Holders returns the resources of ruralz.canonical.v1 content that pin
// content, in their order there, without running it through the pipeline. The
// error is of content that is no JSON of that form.
func Holders(content []byte) ([]Holder, error) {
	if !holdsPin(content) {
		return nil, nil
	}
	var doc struct {
		Resources []struct {
			Kind     v1alpha1.Kind `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec json.RawMessage `json:"spec"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("pinned: read the pins of canonical content: %w", err)
	}
	var out []Holder
	for _, r := range doc.Resources {
		if !holdsPin(r.Spec) {
			continue
		}
		c, err := pinOf(r.Kind, r.Spec)
		if err != nil {
			return nil, fmt.Errorf("pinned: read the pins of canonical content: %w", err)
		}
		if c != nil {
			out = append(out, Holder{Kind: r.Kind, Name: r.Metadata.Name, Pin: *c})
		}
	}
	return out, nil
}

// InContent returns the pins of ruralz.canonical.v1 content as Holders finds
// them: what travels beside the Revision, and what a Node's artifact cache
// keeps for it.
func InContent(content []byte) (Pins, error) {
	holders, err := Holders(content)
	if err != nil {
		return Pins{}, err
	}
	var g gather
	for i := range holders {
		g.add(&holders[i].Pin)
	}
	return g.pins(), nil
}

// pinOf returns what the canonical spec of a resource of kind pins, or nil.
func pinOf(kind v1alpha1.Kind, spec []byte) (*v1alpha1.PinnedContent, error) {
	switch kind {
	case v1alpha1.KindUpstream:
		var s struct {
			GRPC struct {
				Descriptors *v1alpha1.PinnedContent `json:"descriptors"`
			} `json:"grpc"`
		}
		err := json.Unmarshal(spec, &s)
		return s.GRPC.Descriptors, err
	case v1alpha1.KindRoute:
		var s struct {
			GraphQL struct {
				Supergraph *v1alpha1.PinnedContent `json:"supergraph"`
			} `json:"graphql"`
		}
		err := json.Unmarshal(spec, &s)
		return s.GraphQL.Supergraph, err
	case v1alpha1.KindPolicy:
		var s struct {
			Type   v1alpha1.PolicyType `json:"type"`
			Config json.RawMessage     `json:"config"`
		}
		if err := json.Unmarshal(spec, &s); err != nil || s.Type != v1alpha1.PolicyTypeValidationGraphQL {
			return nil, err
		}
		var c struct {
			TrustedDocuments *v1alpha1.PinnedContent `json:"trustedDocuments"`
		}
		err := json.Unmarshal(s.Config, &c)
		return c.TrustedDocuments, err
	default:
		return nil, nil
	}
}
