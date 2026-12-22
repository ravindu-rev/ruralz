// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package delta codes the change between two Revisions as the operations
// of a Control Stream Delta (docs/architecture/04-control-plane-and-gitops.md
// "Control Stream"): each replaces one resource of the ruralz.canonical.v1
// content, named by kind and name, with its new canonical form, adding it
// when absent, or deletes one. Ruralz Control computes the operations with
// Diff and a Node patches its active content with Apply, whose result must
// hash to the assigned digest.
//
// The package moves the bytes of whole resources and judges none of them:
// the digest decides whether the patched content is the Revision, and the
// canonical decoder reads it like any other.
package delta

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ErrContent reports content that is not a ruralz.canonical.v1 document,
// or an operation that is no change to one.
var ErrContent = errors.New("delta: not a change of ruralz.canonical.v1 content")

// The framing of a ruralz.canonical.v1 document, whose resources stand
// between them, separated by commas.
const (
	header  = `{"format":"` + canonical.Format + `","resources":[`
	trailer = `]}`
)

// maxDepth bounds the nesting read, the canonical decoder's own limit.
const maxDepth = 128

// Op is one operation: Replace holds the resource's new canonical form, or
// nil to delete the resource.
type Op struct {
	Kind    string
	Name    string
	Replace []byte
}

// Resource is one resource of a document: its identity and its canonical
// form, which aliases the document.
type Resource struct {
	Kind string
	Name string
	Form []byte
}

// compare orders resources as the format does: by kind, then by name.
func compare(kindA, nameA, kindB, nameB string) int {
	return cmp.Or(
		cmp.Compare(hub.KindOrder(v1alpha1.Kind(kindA)), hub.KindOrder(v1alpha1.Kind(kindB))),
		cmp.Compare(kindA, kindB), cmp.Compare(nameA, nameB))
}

// Split returns the resources of a document in its order.
func Split(content []byte) ([]Resource, error) {
	body, ok := bytes.CutPrefix(content, []byte(header))
	if ok {
		body, ok = bytes.CutSuffix(body, []byte(trailer))
	}
	if !ok {
		return nil, fmt.Errorf("%w: it is not framed as %s", ErrContent, canonical.Format)
	}
	// The scanner reads the resources as the array they are.
	list := content[len(header)-1 : len(content)-1]
	if len(body) == 0 {
		return nil, nil
	}
	s := jsonval.NewScanner(list, jsonval.ScanOptions{MaxDepth: maxDepth})
	if _, err := s.Next(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContent, err)
	}
	var out []Resource
	for {
		t, err := s.Next()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrContent, err)
		}
		if t.Kind == jsonval.KindArrayEnd {
			break
		}
		r, err := resource(s, t, list)
		if err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && compare(out[n-1].Kind, out[n-1].Name, r.Kind, r.Name) >= 0 {
			return nil, fmt.Errorf("%w: %s %s is out of order", ErrContent, clip(r.Kind), clip(r.Name))
		}
		out = append(out, r)
	}
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: data follows the resources", ErrContent)
	}
	return out, nil
}

// resource reads the resource whose first token is t.
func resource(s *jsonval.Scanner, t jsonval.Token, data []byte) (Resource, error) {
	if t.Kind != jsonval.KindObjectStart {
		return Resource{}, fmt.Errorf("%w: a resource is %s, not an object", ErrContent, t.Kind)
	}
	r := Resource{}
	depth := s.Depth()
	var hasKind, hasName bool
	member := ""
	for {
		n, err := s.Next()
		if err != nil {
			return Resource{}, fmt.Errorf("%w: %w", ErrContent, err)
		}
		switch {
		case s.Depth() < depth:
			if !hasKind || !hasName {
				return Resource{}, fmt.Errorf("%w: a resource has no kind or no metadata.name", ErrContent)
			}
			r.Form = data[t.Offset:n.End]
			return r, nil
		case n.Kind == jsonval.KindName && s.Depth() == depth:
			member = s.Text(n)
		case n.Kind == jsonval.KindString && s.Depth() == depth && member == "kind":
			r.Kind, hasKind = s.Text(n), true
		case n.Kind == jsonval.KindName && s.Depth() == depth+1 && member == "metadata" && s.Text(n) == "name":
			v, err := s.Next()
			if err != nil {
				return Resource{}, fmt.Errorf("%w: %w", ErrContent, err)
			}
			if v.Kind != jsonval.KindString {
				return Resource{}, fmt.Errorf("%w: a resource's metadata.name is %s, not a string", ErrContent, v.Kind)
			}
			r.Name, hasName = s.Text(v), true
		}
	}
}

// Diff returns the operations that turn base into target, in the format's
// order: the resources target adds or changes, and the ones it lacks.
func Diff(base, target []byte) ([]Op, error) {
	from, err := Split(base)
	if err != nil {
		return nil, fmt.Errorf("the base: %w", err)
	}
	to, err := Split(target)
	if err != nil {
		return nil, fmt.Errorf("the target: %w", err)
	}
	var ops []Op
	i, j := 0, 0
	for i < len(from) || j < len(to) {
		c := 0
		switch {
		case i == len(from):
			c = 1
		case j == len(to):
			c = -1
		default:
			c = compare(from[i].Kind, from[i].Name, to[j].Kind, to[j].Name)
		}
		switch {
		case c < 0:
			ops = append(ops, Op{Kind: from[i].Kind, Name: from[i].Name})
			i++
		case c > 0:
			ops = append(ops, Op{Kind: to[j].Kind, Name: to[j].Name, Replace: to[j].Form})
			j++
		default:
			if !bytes.Equal(from[i].Form, to[j].Form) {
				ops = append(ops, Op{Kind: to[j].Kind, Name: to[j].Name, Replace: to[j].Form})
			}
			i++
			j++
		}
	}
	return ops, nil
}

// Size returns the bytes of the resources and names ops carry, the encoded
// size of a Delta without its fixed fields.
func Size(ops []Op) int {
	n := 0
	for _, o := range ops {
		n += len(o.Kind) + len(o.Name) + len(o.Replace)
	}
	return n
}

// Apply patches base with ops and returns the new document. It refuses an
// operation that names a resource twice, deletes one base lacks, or
// carries a form of another resource; whether the result is the Revision
// is for its digest to say.
func Apply(base []byte, ops []Op) ([]byte, error) {
	from, err := Split(base)
	if err != nil {
		return nil, fmt.Errorf("the base: %w", err)
	}
	sorted := slices.Clone(ops)
	slices.SortStableFunc(sorted, func(a, b Op) int { return compare(a.Kind, a.Name, b.Kind, b.Name) })
	size := len(base) + len(sorted)
	for i, o := range sorted {
		if i > 0 && o.Kind == sorted[i-1].Kind && o.Name == sorted[i-1].Name {
			return nil, fmt.Errorf("%w: two operations name %s %s", ErrContent, clip(o.Kind), clip(o.Name))
		}
		if o.Replace == nil {
			continue
		}
		size += len(o.Replace)
		if err := names(o); err != nil {
			return nil, err
		}
	}
	out := make([]byte, 0, size)
	out = append(out, header...)
	first := true
	add := func(form []byte) {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, form...)
	}
	i := 0
	for _, o := range sorted {
		for i < len(from) && compare(from[i].Kind, from[i].Name, o.Kind, o.Name) < 0 {
			add(from[i].Form)
			i++
		}
		present := i < len(from) && from[i].Kind == o.Kind && from[i].Name == o.Name
		if present {
			i++
		}
		switch {
		case o.Replace != nil:
			add(o.Replace)
		case !present:
			return nil, fmt.Errorf("%w: it deletes %s %s, which the base lacks", ErrContent, clip(o.Kind), clip(o.Name))
		}
	}
	for ; i < len(from); i++ {
		add(from[i].Form)
	}
	return append(out, trailer...), nil
}

// names checks that an operation's form is one object holding the
// resource the operation names.
func names(o Op) error {
	s := jsonval.NewScanner(o.Replace, jsonval.ScanOptions{MaxDepth: maxDepth})
	t, err := s.Next()
	if err != nil {
		return fmt.Errorf("%w: %s %s: %w", ErrContent, clip(o.Kind), clip(o.Name), err)
	}
	r, err := resource(s, t, o.Replace)
	if err != nil {
		return err
	}
	if _, err := s.Next(); !errors.Is(err, io.EOF) || len(r.Form) != len(o.Replace) {
		return fmt.Errorf("%w: %s %s: its form is not one object alone", ErrContent, clip(o.Kind), clip(o.Name))
	}
	if r.Kind != o.Kind || r.Name != o.Name {
		return fmt.Errorf("%w: the form of %s %s is that of %s %s", ErrContent, clip(o.Kind), clip(o.Name), clip(r.Kind), clip(r.Name))
	}
	return nil
}

// clip bounds an identity in an error.
func clip(s string) string {
	const limit = 64
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return fmt.Sprintf("%q", s)
}
