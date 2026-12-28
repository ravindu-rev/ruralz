// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// FuzzRecorder: whatever a client and a provider send, what a span gets of it is
// as the conventions say, within its limit, the same however the events of a
// stream come together, and reserved until its release.
func FuzzRecorder(f *testing.F) {
	type exchange struct {
		generation
		framing dialect.Framing
	}
	var kinds []exchange
	seen := map[exchange]bool{}
	for _, file := range answers(f) {
		g, framing, body := asked(f, file)
		prompt := g.body
		g.body = ""
		if e := (exchange{g, framing}); !seen[e] {
			seen[e], kinds = true, append(kinds, e)
		}
		f.Add(uint8(len(kinds)-1), []byte(prompt), body) //nolint:gosec // some twenty kinds
	}
	for _, g := range prompts(f) {
		prompt := g.body
		for i, k := range kinds {
			if k.dialect == g.dialect && k.facade == g.facade && k.path == g.path {
				f.Add(uint8(i), []byte(prompt), []byte("{}"))
			}
		}
	}
	f.Fuzz(func(t *testing.T, kind uint8, prompt, answer []byte) {
		k := kinds[int(kind)%len(kinds)]
		in := dialect.Input{Method: http.MethodPost, Path: k.path, Query: k.query, Body: prompt}
		var r *dialect.Request
		var err error
		if k.facade {
			r, err = dialect.DecodeFacade(in, dialect.Options{})
		} else {
			r, err = dialect.Decode(k.dialect, in, dialect.Options{})
		}
		if err != nil {
			return
		}
		pieces := [][]byte{answer}
		if k.framing != dialect.FramingNone {
			framer := dialect.NewFramer(k.framing, len(answer))
			pieces = nil
			for frame, err := range framer.Feed(answer) {
				if err != nil {
					return
				}
				pieces = append(pieces, bytes.Clone(frame))
			}
			rest, err := framer.Close()
			if err != nil {
				return
			}
			pieces = append(pieces, bytes.Clone(rest))
		}
		texts := func(pieces ...[]byte) emit.Content {
			b, s := new(budget), newContentSpan()
			rec := capturing().Record(s, b, 0, r)
			for i, p := range pieces {
				rec.Sent(k.framing, p, i == len(pieces)-1)
			}
			rec.Attach()
			checkContent(t, s.content)
			if s.sets > 0 {
				s.content.Release()
			}
			if b.held != 0 {
				t.Errorf("%d bytes are reserved after the release", b.held)
			}
			return s.content
		}
		one, all := texts(pieces...), texts(answer)
		for key, text := range attributesOf(one) {
			if other := attributesOf(all)[key]; !bytes.Equal(text, other) {
				t.Errorf("%s is\n%s\nfrom %d pieces, and at once\n%s", key, text, len(pieces), other)
			}
		}
	})
}
