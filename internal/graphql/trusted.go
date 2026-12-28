// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// CodeConfig is the code of a Finding about content that breaks the rules of
// its field (docs/architecture/02-configuration-model.md "Error codes").
const CodeConfig = "RZ-CFG-005"

// MaxFindings is how many findings one text gives. A text with more is wrong
// as a whole, and each finding costs a look at its place.
const MaxFindings = 50

// Finding is one fault of a text that a Bundle holds or pins. A map of
// trusted documents gives CodeConfig, a supergraph RZ-CFG-062.
type Finding struct {
	Code string
	// Subgraph names the subgraph, and with it the entry of
	// graphql.subgraphs, that the finding is about; empty for the text
	// itself.
	Subgraph string
	// Message says what is wrong in one line, and Hint what to write
	// instead, if there is more to say.
	Message string
	Hint    string
	// Position is the place in the text; the zero Position for none.
	Position syntax.Position
}

// Text returns the message with the place it is about at its end, for a report
// that points at the field the text stands in or is pinned by.
func (f Finding) Text() string {
	if f.Position.Line == 0 {
		return f.Message
	}
	return f.Message + " at " + f.Position.String()
}

// Trusted is the set of documents that the Routes of a validation.graphql
// Policy trust, read from the JSON map that the Policy pins. It is Documents,
// so the documents a client names by their hash are found before a Route is
// chosen as well.
type Trusted struct {
	documents []trustedDocument
	index     map[string]int
	// operations returns the digests of the canonical texts of all operations in
	// the documents. The first call works them out.
	operations func() map[[sha256.Size]byte]struct{}
}

// trustedDocument is one entry of the map.
type trustedDocument struct {
	text string
	at   syntax.Position
}

// ParseTrusted reads a map of trusted documents: one strict JSON object from
// the Hash of each document to the document. It returns nil and what is
// wrong, MaxFindings of it at most, when data is no such map; whether the
// documents run on a Route is Trusted.Check.
func ParseTrusted(data []byte) (*Trusted, []Finding) {
	const hint = "write a JSON object from the lower-case hexadecimal SHA-256 of each document to the document"
	found := func(off int, message string) []Finding {
		return []Finding{{Code: CodeConfig, Message: message, Hint: hint, Position: syntax.Position(jsonval.PositionOf(data, off))}}
	}
	s := jsonval.NewScanner(data, jsonval.ScanOptions{})
	broken := func(err error) []Finding {
		var e *jsonval.Error
		if !errors.As(err, &e) {
			return found(0, "the map of trusted documents is not strict JSON")
		}
		return found(e.Offset, "the map of trusted documents is not strict JSON: "+e.Msg)
	}
	open, err := s.Next()
	if err != nil {
		return nil, broken(err)
	}
	if open.Kind != jsonval.KindObjectStart {
		return nil, found(open.Offset, "the map of trusted documents is no JSON object")
	}
	t := &Trusted{index: map[string]int{}}
	var fs []Finding
	places := jsonval.NewLocator(data)
	for len(fs) < MaxFindings {
		name, err := s.Next()
		if err != nil {
			return nil, broken(err)
		}
		if name.Kind == jsonval.KindObjectEnd {
			err = afterEnd(s)
			if err != nil {
				return nil, broken(err)
			}
			break
		}
		hash := s.Text(name)
		v, err := s.Next()
		if err != nil {
			return nil, broken(err)
		}
		at := syntax.Position(places.Position(name.Offset))
		wrong := ""
		switch {
		case !IsHash(hash):
			wrong = "a member of the map is not named by a lower-case hexadecimal SHA-256"
		case v.Kind != jsonval.KindString:
			wrong = "a member of the map is no document, which is a string"
		case Hash(s.Text(v)) != hash:
			wrong = "a member of the map is not named by the SHA-256 of its document"
		default:
			t.index[hash] = len(t.documents)
			t.documents = append(t.documents, trustedDocument{text: s.Text(v), at: at})
		}
		if wrong != "" {
			fs = append(fs, Finding{Code: CodeConfig, Message: wrong, Hint: hint, Position: at})
		}
		if err := skipValue(s, v); err != nil {
			return nil, broken(err)
		}
	}
	if fs != nil {
		return nil, fs
	}
	t.operations = sync.OnceValue(func() map[[sha256.Size]byte]struct{} { return operationsOf(t.documents) })
	return t, nil
}

// operationsOf returns the digests of the canonical texts of the operations of
// ds. A document that is no GraphQL, and an operation that is wrong, run nowhere
// and are left out.
func operationsOf(ds []trustedDocument) map[[sha256.Size]byte]struct{} {
	all := make(map[[sha256.Size]byte]struct{}, len(ds))
	for _, d := range ds {
		doc, err := syntax.ParseExecutable(d.text, MaxTokens)
		if err != nil {
			continue
		}
		z := newSizer(doc)
		for i := range doc.Operations {
			if o, err := newOperation(z, &doc.Operations[i]); err == nil {
				all[sha256.Sum256([]byte(o.text))] = struct{}{}
			}
		}
	}
	return all
}

// has reports whether t has the document whose Hash is hash.
func (t *Trusted) has(hash string) bool {
	_, ok := t.index[hash]
	return ok
}

// runs reports whether a document of t has the operation whose canonical text
// (Operation.Text) is text, whichever way the document writes it.
func (t *Trusted) runs(text string) bool {
	_, ok := t.operations()[sha256.Sum256([]byte(text))]
	return ok
}

// Document returns the trusted document whose Hash is hash, and whether
// there is one. It never fails.
func (t *Trusted) Document(_ context.Context, hash string) (string, bool, error) {
	i, ok := t.index[hash]
	if !ok {
		return "", false, nil
	}
	return t.documents[i].text, true, nil
}

// Len returns how many documents t holds.
func (t *Trusted) Len() int { return len(t.documents) }

// Refused is a trusted document that is wrong for the Routes which trust it.
type Refused struct {
	Finding
	// Reason is what the finding says is wrong with the document.
	Reason *Error
	// By has the indexes of those runs, of the ones that Trusted.Check was
	// given, which refuse the document, the first of them with Reason.
	By []int
}

// Check returns what is wrong with the document i of t, counted from 0, for
// the Routes that trust it under the limits l, or nil. It is wrong when it is
// not GraphQL, when it has no operation, when an operation of it is past a
// limit on one of the Routes, and when none of them runs it. A map may hold
// the documents for several supergraphs, so one that a single Route does not
// run for another reason than a limit is for another Route.
//
// runs has an element for each supergraph of these Routes, which says of an
// operation what Federation.Check says, and a nil one if some are in
// pass-through mode, where the count of the fields has a limit instead. With
// none, as for a Policy on no Route, the limits that hold in both modes are
// left. An error of a run that is no *Error, such as that of a context, ends
// the check and is returned.
func (t *Trusted) Check(i int, l Limits, runs []func(*Operation) error) (*Refused, error) {
	d := t.documents[i]
	refusals, err := l.checkDocument(d.text, runs)
	if err != nil {
		return nil, err
	}
	var e *Error
	var by []int
	for r, no := range refusals {
		switch {
		case no == nil:
		case e == nil || no.limits() && !e.limits():
			e, by = no, []int{r}
		case no.limits() == e.limits():
			by = append(by, r)
		default:
		}
	}
	if e == nil || !e.limits() && len(by) < len(refusals) {
		return nil, nil
	}
	if len(runs) == 0 {
		by = nil
	}
	message := "a trusted document does not run: " + e.Explain()
	if e.Position.Line > 0 {
		message += " (at " + e.Position.String() + " of its text)"
	}
	return &Refused{Finding: Finding{Code: CodeConfig, Message: message, Hint: e.Hint(), Position: d.at}, Reason: e, By: by}, nil
}

// checkDocument returns, for each of runs, what keeps an operation of a
// document from running under l, or nil. Without runs it has one element, for
// what every run refuses. The operations share the sizes of the fragments, so
// the work that comes before the runs is that of reading the document however
// many there are.
func (l Limits) checkDocument(text string, runs []func(*Operation) error) ([]*Error, error) {
	refusals := make([]*Error, max(len(runs), 1))
	all := func(err error) ([]*Error, error) {
		e, err := refusalOf(err)
		for r := range refusals {
			refusals[r] = e
		}
		return refusals, err
	}
	d, err := syntax.ParseExecutable(text, MaxTokens)
	if err != nil {
		return all(syntaxError(text, err))
	}
	if len(d.Operations) == 0 {
		return all(refuse("the document has no operation"))
	}
	z := newSizer(d)
	for i := range d.Operations {
		def := &d.Operations[i]
		size, err := z.selections(def.Selections)
		if err != nil {
			return all(err)
		}
		if err := l.check(z, def, size); err != nil {
			return all(err)
		}
		var o *Operation
		for r, run := range runs {
			if refusals[r] != nil {
				continue
			}
			if run == nil {
				err = l.checkFields(text, def, size)
			} else {
				if o == nil {
					if o, err = newOperation(z, def); err != nil {
						return all(err)
					}
				}
				err = run(o)
			}
			if refusals[r], err = refusalOf(err); err != nil {
				return nil, err
			}
		}
	}
	return refusals, nil
}

// refusalOf returns err as the *Error that it is, or as an error that is none.
func refusalOf(err error) (*Error, error) {
	var e *Error
	if errors.As(err, &e) {
		return e, nil
	}
	return nil, err
}
