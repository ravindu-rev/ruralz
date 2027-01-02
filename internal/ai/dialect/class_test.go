// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

const (
	// secret is a text that no API defines anywhere, and word one that could
	// be a word of an API: a value of an enumeration, a media type, an ID.
	secret = "project nightjar"
	word   = "nightjar"
)

// TestClasses puts a text into the place of every value that an API
// documents, and into a member it does not know at every level, and lists
// where a detector finds it: as text, as input that no detector can read,
// or nowhere, "-". The golden files are the tables of
// docs/architecture/06-ai-llm-gateway.md "Uninspected input" field by field.
//
// Nowhere is an answer only for a plain word, in a field that holds a word
// of the API, a marker or a signature. A text that is none has to land
// somewhere, whatever field it is in.
func TestClasses(t *testing.T) {
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			body := f.body(t)
			if _, err := f.decode(body); err != nil {
				t.Fatal(err)
			}
			x, err := jsonval.NewIndex(body, jsonval.IndexOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var table strings.Builder
			fmt.Fprintf(&table, "%s\t%q\t%q\n", "field", secret, word)
			row := func(path string, with func(value string) []byte) {
				t.Helper()
				var cells []string
				for _, value := range []string{secret, word} {
					cells = append(cells, landing(f.decode(with(`"`+value+`"`)))(value))
				}
				if cells[0] == nowhere {
					t.Errorf("%s: a text there is seen by nobody", path)
				}
				fmt.Fprintf(&table, "%s\t%s\n", path, strings.Join(cells, "\t"))
			}
			for p := range x.All(0) {
				if x.Kind(p) == jsonval.KindName {
					continue
				}
				tok := x.Token(p)
				if p != 0 {
					row(x.Path(p), func(value string) []byte {
						return slices.Concat(body[:tok.Offset], []byte(value), body[tok.End:])
					})
				}
				if tok.Kind != jsonval.KindObjectStart {
					continue
				}
				// A member the API does not know, as a value of its own, as
				// something with text at some depth and as a name.
				for _, m := range []string{`"added_later":%s`, `"added_later":{"items":[%s]}`, `%s:true`} {
					member := m
					if x.Len(p) > 0 {
						member = "," + m
					}
					row(x.Path(p)+"{"+strings.ReplaceAll(m, "%s", "...")+"}", func(value string) []byte {
						return slices.Concat(body[:tok.End-1], fmt.Appendf(nil, member, value), body[tok.End-1:])
					})
				}
			}
			golden(t, []byte(table.String()), "requests", f.name+".classes.txt")
		})
	}
}

// nowhere is the class of a text that nothing accounts for.
const nowhere = "-"

// landing says what became of a text in the request that Decode returned.
func landing(r *Request, err error) func(text string) string {
	return func(text string) string {
		var refusal *Refusal
		if errors.As(err, &refusal) {
			return "refused"
		}
		if err != nil {
			return err.Error()
		}
		var in []string
		add := func(class string) {
			if !slices.Contains(in, class) {
				in = append(in, class)
			}
		}
		holds := func(s Span) bool { return strings.Contains(string(r.Raw(s)), text) }
		if r.Model == text {
			add("model")
		}
		for _, s := range r.Texts {
			if holds(s.Span) {
				add(r.Parts[s.Part].Kind.String())
			}
		}
		for _, p := range r.Parts {
			if class := p.Kind.Class(); class != "" && holds(p.Value) {
				add(class)
			}
		}
		for _, tool := range r.Tools {
			// A name that is no plain word shows as *, which no fixture has.
			named := tool.Name == text || tool.Name == "*" && !plainWord([]byte(text))
			if tool.Server && (holds(tool.Value) || named) {
				add(ClassServerTools)
			}
		}
		for _, b := range r.betas {
			if r.String(b.value) == text {
				add("beta")
			}
		}
		for _, id := range r.StoredIDs {
			if id.ID == text {
				add("stored ID")
			}
		}
		for _, item := range r.Items {
			if item.ID == text {
				add("item ID")
			}
		}
		if len(in) == 0 {
			return nowhere
		}
		return strings.Join(in, ", ")
	}
}
