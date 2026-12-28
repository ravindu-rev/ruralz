// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// listModels makes c the call that asks for as many models as the provider
// lists at once
// (https://platform.claude.com/docs/en/api/models/list,
// https://ai.google.dev/api/models#method:-models.list).
func listModels(to Endpoint, c *Call) error {
	switch to.API {
	case APIConverse:
		// The API that lists them is another service of AWS, on another host.
		return refuse("path", "asks for the models, which dialect bedrock does not list")
	case APIMessages:
		c.Query = "limit=1000"
	case APIGemini:
		c.Query = "pageSize=1000"
	default:
	}
	c.Path = to.Path("")
	return nil
}

// AppendModels appends the answer to a request for the model list in which the
// Node offers the models with these names, as a client of the façade gets it.
// The error is that of a name which is no UTF-8.
func AppendModels(dst []byte, names []string, created time.Time) ([]byte, error) {
	return written(dst, 0, func(w *writer) {
		w.models(func() {
			for _, name := range names {
				w.object(func() {
					w.field("id").string(name)
					w.field("object").string("model")
					w.field("created").int(created.Unix())
					w.field("owned_by").string("ruralz")
				})
			}
		})
	})
}

// models writes a list of models, each of which list writes.
func (w *writer) models(list func()) {
	w.object(func() {
		w.field("object").string("list")
		w.field("data").array(list)
	})
}

// providerModels writes the model list in the index, which a provider has
// written in the format f, as OpenAI writes it.
func (f Format) providerModels(w *writer, x *jsonval.Index) {
	list := x.Get(0, "data")
	if f.API == APIGemini {
		list = x.Get(0, "models")
	}
	var buf [maxWord]byte
	w.models(func() {
		for _, m := range x.Elements(list) {
			id, owner, created := x.Get(m, "id"), jsonval.NoPos, int64(0)
			switch f.API {
			case APIGemini:
				id = x.Get(m, "name")
			case APIMessages:
				at, err := time.Parse(time.RFC3339, string(wordAt(x, x.Get(m, "created_at"), &buf)))
				if err == nil {
					created = at.Unix()
				}
			default:
				created, _ = x.Int(x.Get(m, "created"))
				owner = x.Get(m, "owned_by")
			}
			if x.Kind(id) != jsonval.KindString {
				continue
			}
			raw := x.Raw(id)
			name := raw[1 : len(raw)-1]
			if rest, ok := cutStart(name, geminiModels); ok {
				name = rest
			}
			w.object(func() {
				w.field("id").text(func() { put(w, name) })
				w.field("object").string("model")
				w.field("created").int(created)
				if w.field("owned_by"); x.Kind(owner) == jsonval.KindString {
					w.raw(x.Raw(owner))
				} else {
					w.string(string(f.Dialect))
				}
			})
			if w.err != nil {
				return
			}
		}
	})
}
