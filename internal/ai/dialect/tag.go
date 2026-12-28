// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import "github.com/ravindu-rev/ruralz/internal/jsonval"

// tagger puts tags behind the IDs of stored state in one answer
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
type tagger struct {
	tag func(id string) string
	// checked are the IDs that the request named, each with its tag.
	checked map[string]struct{}
}

func newTagger(o AnswerOptions) tagger {
	t := tagger{tag: o.Tag}
	if o.Tag != nil && len(o.StoredIDs) > 0 {
		t.checked = make(map[string]struct{}, len(o.StoredIDs))
		for _, id := range o.StoredIDs {
			t.checked[id] = struct{}{}
		}
	}
	return t
}

// of returns the tag that goes behind id, and "" where none does: behind no
// ID at all, one that no provider would write, and one that the answer
// repeats from a request which did not have it.
func (t *tagger) of(id string, repeated bool) string {
	if t.tag == nil || id == "" || len(id) > MaxIDBytes {
		return ""
	}
	if _, ok := t.checked[id]; repeated && !ok {
		return ""
	}
	return t.tag(id)
}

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
	if tag := a.out.tagger.of(a.copied(p), repeated); tag != "" {
		// The tag comes as a string, and there is a copy of it in the edit.
		a.charge(2 * taken(int64(len(tag))))
		at := a.span(p).End - 1
		a.e.tags = push(&a.walker, a.e.tags, edit{at, at, []byte(tag)}, editSize)
	}
}
