// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// tagger puts tags behind the IDs of stored state in one answer
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
type tagger struct {
	tag func(id string) string
	// checked are the IDs that the request named, each with its tag, and sorted a
	// copy of that list in order, which is made once the answer repeats an ID and there
	// are more than fewIDs.
	checked, sorted []string
}

// fewIDs is how many IDs are looked through one by one.
const fewIDs = 16

func newTagger(o AnswerOptions) tagger { return tagger{tag: o.Tag, checked: o.StoredIDs} }

// of returns the tag that goes behind id, and "" where none does: behind no
// ID at all, one that no provider would write, and one that the answer
// repeats from a request which did not have it. What of goes on to remember it has
// m reserve first, and kept says how much that is.
func (t *tagger) of(id string, repeated bool, m Memory) (string, error) {
	if t.tag == nil || id == "" || len(id) > MaxIDBytes {
		return "", nil
	}
	if repeated {
		if named, err := t.named(id, m); err != nil || !named {
			return "", err
		}
	}
	return t.tag(id), nil
}

// named reports whether the request named id.
func (t *tagger) named(id string, m Memory) (bool, error) {
	if len(t.checked) <= fewIDs {
		return slices.Contains(t.checked, id), nil
	}
	if t.sorted == nil {
		if err := m(jsonval.ListSize[string](len(t.checked))); err != nil {
			return false, err
		}
		t.sorted = make([]string, len(t.checked))
		copy(t.sorted, t.checked)
		slices.Sort(t.sorted)
	}
	_, named := slices.BinarySearch(t.sorted, id)
	return named, nil
}

// kept is the memory that t has in use beside its AnswerOptions.
func (t *tagger) kept() int64 { return jsonval.ListSize[string](cap(t.sorted)) }

// MaxIDBytes is the length of the longest ID of stored state that gets a tag. No
// provider has one that comes near it.
const MaxIDBytes = 1 << 10

// minted reads the string at p, an ID that the provider has given to what it
// keeps, and puts its tag behind it. It is for the places where the API
// itself writes one: under the same name elsewhere there may be anything that
// the client, a model or a tool wrote, and with a tag this caller could go
// and use what is somebody else's.
func (a *answer) minted(p jsonval.Pos) { a.storedAt(p, false) }

// repeated reads the string at p, an ID that the answer gives back from its
// request.
func (a *answer) repeated(p jsonval.Pos) { a.storedAt(p, true) }

func (a *answer) storedAt(p jsonval.Pos, repeated bool) {
	if a.x.Kind(p) != jsonval.KindString {
		return
	}
	a.setting(p)
	raw := a.inside(p)
	if a.out.tagger.tag == nil || len(raw) > 6*MaxIDBytes || jsonval.UnescapedLen(raw) > MaxIDBytes {
		return
	}
	tag, err := a.out.tagger.of(a.copied(p), repeated, a.beside)
	if err != nil && a.err == nil {
		a.err = err
	}
	if tag != "" {
		// The tag comes as a string, and there is a copy of it in the edit.
		a.charge(2 * taken(int64(len(tag))))
		at := a.span(p).End - 1
		a.e.tags = push(&a.walker, a.e.tags, edit{at, at, []byte(tag)}, editSize)
	}
}
