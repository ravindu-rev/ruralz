// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// partial returns an entry of partialArgs with a piece of the string at path, after
// which another one comes.
func partial(path, text string) string {
	return fmt.Sprintf(`{"jsonPath":%q,"stringValue":%q,"willContinue":true}`, path, text)
}

// pathed is a stream of Vertex AI with a call that has the entries of partialArgs,
// those of each event. What the call leaves open ends with an event that has no piece
// of it.
func pathed(events ...string) streamed {
	calling := func(call, end string) string {
		return `{"candidates":[{"content":{"parts":[{"functionCall":{` + call + `}}],"role":"model"}` + end + `,"index":0}],"modelVersion":"m"}`
	}
	s := streamed{
		name:        "arguments in pieces",
		request:     modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Stream: true, Body: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`},
		contentType: sse,
		frames:      []string{calling(`"name":"f","willContinue":true`, "")},
	}
	for _, entries := range events {
		s.frames = append(s.frames, calling(`"partialArgs":[`+entries+`],"willContinue":true`, ""))
	}
	s.frames = append(s.frames, calling("", ""), calling(`"name":"g"`, `,"finishReason":"STOP"`))
	return s
}

// strewn returns what the client of x reads of the pieces that it was sent: the path of
// each and its text.
func strewn(t testing.TB, x *modelcalltest.Exchange, sent []string) []string {
	t.Helper()
	format := x.Format()
	framing := format.Framing(sse)
	r, f := dialect.NewReader(format, framing, dialect.AnswerOptions{}), dialect.NewFramer(framing, 1<<20)
	var out []string
	for frame, err := range f.Feed([]byte(strings.Join(sent, ""))) {
		if err != nil {
			t.Fatal(err)
		}
		e, err := r.Read(frame)
		if err != nil {
			t.Fatalf("read the frame %q: %v", frame, err)
		}
		for _, text := range e.Texts {
			if text.Form == dialect.FormString && text.Span != e.Parts[text.Part].Name {
				out = append(out, string(e.TextBytes(nil, text)))
			}
		}
	}
	return out
}

// renaming returns a Policy that writes with for word in the paths of the strings, and
// in nothing else.
func renaming(word, with string) filter.Filter {
	return onChunk(func(text *modelcall.Text) {
		if !text.Piece && !text.Name {
			text.Set(bytes.ReplaceAll(text.Bytes(), []byte(word), []byte(with)))
		}
	})
}

// holding returns a Policy that holds back the text of every run up to its end, and
// gives do all other texts.
func holding(do func(text *modelcall.Text)) filter.Filter {
	held := map[dialect.Run][]byte{}
	return onChunk(func(text *modelcall.Text) {
		if !text.Piece {
			do(text)
			return
		}
		all := slices.Concat(held[text.Run], text.Bytes())
		if held[text.Run] = all; !text.Last {
			all = nil
		}
		text.Set(all)
	})
}

// rewriting returns a Policy that changes the bytes of a chunk, as a Plugin does.
func rewriting(change func(data []byte) []byte) filter.Filter {
	return handler(func(_ context.Context, x filter.Exchange) filter.Result {
		if err := x.Chunk().Replace(change(bytes.Clone(x.Chunk().Data()))); err != nil {
			return filter.Undecided("RZ-AI-014", err)
		}
		return filter.Next()
	})
}

// TestPathOfALateEvent: a run ends with an event that has no piece of it, and what a
// Policy has held back of it goes to the client in an event of its own. The path there
// is what every Policy has made of it, whichever of them gives the event its text: one
// that has taken a word out of the path alone changes no byte of the event at hand, and
// the next one must not bring the word back.
func TestPathOfALateEvent(t *testing.T) {
	const path = "$['secret'].q"
	nothing := func(*modelcall.Text) {}
	idle := onChunk(nothing)
	var before []byte
	begin := handler(func(_ context.Context, x filter.Exchange) filter.Result {
		before = bytes.Clone(x.Chunk().Data())
		return filter.Next()
	})
	restored := rewriting(func([]byte) []byte { return before })
	// spaced writes the chunk anew without a change of what it says.
	spaced := rewriting(func(data []byte) []byte { return bytes.ReplaceAll(data, []byte(`"parts":[`), []byte(`"parts": [`)) })
	stream := []string{partial(path, "a "), partial(path, "b")}
	read := func(name string) []string {
		return []string{"$['" + name + "'].q", "", "$['" + name + "'].q", "", "$['" + name + "'].q", "a b"}
	}
	for _, c := range []struct {
		name     string
		events   []string
		policies []filter.Filter
		want     []string
	}{
		{"the second Policy holds the text", stream, []filter.Filter{renaming("secret", "[X]"), holding(nothing)}, read("[X]")},
		{"the third holds it, and the second does nothing", stream, []filter.Filter{renaming("secret", "[X]"), idle, holding(nothing)}, read("[X]")},
		{"the second holds it and changes the path again", stream, []filter.Filter{
			renaming("secret", "[X]"), holding(func(text *modelcall.Text) {
				if !text.Name {
					text.Set(bytes.ReplaceAll(text.Bytes(), []byte("[X]"), []byte("[Y]")))
				}
			}),
		}, read("[Y]")},
		{"the third holds it, and the second changes the path again", stream, []filter.Filter{renaming("secret", "[X]"), renaming("[X]", "[Y]"), holding(nothing)}, read("[Y]")},
		{"the second holds it, and the third changes the path again", stream, []filter.Filter{renaming("secret", "[X]"), holding(nothing), renaming("[X]", "[Y]")}, read("[Y]")},
		{"the first holds it, and the others change the path", stream, []filter.Filter{holding(nothing), renaming("secret", "[X]"), renaming("[X]", "[Y]")}, read("[Y]")},
		{"the second brings the path back", stream, []filter.Filter{renaming("secret", "[X]"), renaming("[X]", "secret"), holding(nothing)}, read("secret")},
		{"behind one that failed", stream, []filter.Filter{
			renaming("secret", "[X]"), begin, onChunk(func(text *modelcall.Text) {
				if !text.Name {
					text.Set([]byte("$.failed"))
				}
			}), restored, holding(nothing),
		}, read("[X]")},
		{"behind one that failed when it had done nothing", stream, []filter.Filter{renaming("secret", "[X]"), begin, idle, restored, holding(nothing)}, read("[X]")},
		{"behind a Plugin", stream, []filter.Filter{renaming("secret", "[X]"), spaced, holding(nothing)}, read("[X]")},
		{"behind a Plugin that writes one event anew", stream, []filter.Filter{
			renaming("secret", "[X]"), rewriting(func(data []byte) []byte {
				return bytes.Replace(data, []byte(`"stringValue":"a "`), []byte(`"stringValue": "a "`), 1)
			}), holding(nothing),
		}, read("[X]")},
		{"behind two Plugins with a Policy between them", stream, []filter.Filter{renaming("secret", "[X]"), spaced, renaming("[X]", "[Y]"), spaced, holding(nothing)}, read("[Y]")},
		{
			"behind a Plugin that takes out the last piece",
			[]string{partial(path, "a "), strings.Replace(partial(path, "b"), `,"willContinue":true`, "", 1)},
			[]filter.Filter{
				renaming("secret", "[X]"), rewriting(func(data []byte) []byte {
					return bytes.Replace(data, []byte(`{"jsonPath":"$['[X]'].q","stringValue":"b"}`), nil, 1)
				}), holding(nothing),
			},
			[]string{"$['[X]'].q", "", "$['[X]'].q", "a "},
		},
		{
			"behind a Plugin, with a path that says no place",
			[]string{partial(path, "a ") + "," + partial("$.*", "b")},
			[]filter.Filter{renaming("secret", "[X]"), spaced, holding(nothing)},
			[]string{"$['[X]'].q", "", "$.*", "", "$['[X]'].q", "a b"},
		},
		{
			"of two strings",
			[]string{partial(path, "a "), partial("$.other", "c "), partial(path, "b") + "," + partial("$.other", "d")},
			[]filter.Filter{renaming("secret", "[X]"), holding(nothing)},
			[]string{"$['[X]'].q", "", "$.other", "", "$['[X]'].q", "", "$.other", "", "$['[X]'].q", "a b", "$.other", "c d"},
		},
		{
			"of a string without a path",
			[]string{`{"stringValue":"a ","willContinue":true}`, `{"stringValue":"b","willContinue":true}`},
			[]filter.Filter{renaming("secret", "[X]"), holding(nothing)},
			[]string{"", "", "a b"},
		},
		{
			"of a string whose last piece has no path",
			[]string{partial(path, "a "), `{"stringValue":"b","willContinue":true}`},
			[]filter.Filter{renaming("secret", "[X]"), holding(nothing)},
			[]string{"$['[X]'].q", "", "", "$['[X]'].q", "a b"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := pathed(c.events...)
			x := modelcalltest.New(t, s.request)
			out := x.Stream(t.Context(), t, s.contentType, s.body(t), c.policies...)
			if out.Undecided != nil {
				t.Fatalf("a Policy cannot decide: %v", out.Undecided.Err)
			}
			if got := strewn(t, x, out.Sent); !slices.Equal(got, c.want) {
				t.Errorf("the client reads %q, want %q", got, c.want)
			}
			if held := x.Budget.Reserved; held != kept(t, x) {
				t.Errorf("%d bytes stay reserved, want the %d of the request", held, kept(t, x))
			}
		})
	}
}

// TestValueBehindAPath: the bytes of an event after a Policy that has changed only the
// path of a run which ends with it are those of the event itself, and still they stand
// for what that Policy has made of it: also once another one has replaced them and
// failed, and for whoever asks again.
func TestValueBehindAPath(t *testing.T) {
	s := pathed(partial("$['secret']", "a"))
	x := modelcalltest.New(t, s.request)
	paths := func(c *modelcall.Chunk) (out []string) {
		for text := range c.Texts().All() {
			if !text.Piece && !text.Name {
				out = append(out, string(text.Bytes()))
			}
		}
		return out
	}
	var ends int
	x.Stream(t.Context(), t, s.contentType, s.body(t), handler(func(ctx context.Context, x filter.Exchange) filter.Result {
		chunk := x.Chunk()
		value := func() *modelcall.Chunk {
			c, err := modelcall.ChunkOf(x)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		if got := paths(value()); !slices.Equal(got, []string{"$['secret']"}) || bytes.Contains(chunk.Data(), []byte("secret")) {
			return filter.Next()
		}
		ends++
		data := bytes.Clone(chunk.Data())
		change := func(path, last string) {
			texts := value().Texts()
			for text := range texts.All() {
				if text.Piece {
					text.Set([]byte(last))
				} else {
					text.Set([]byte(path))
				}
			}
			if err := texts.Apply(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		change("$['█']", "")
		if !bytes.Equal(chunk.Data(), data) {
			t.Errorf("a change of the path alone makes the event %q", chunk.Data())
		}
		changed := value()
		if got := paths(changed); !slices.Equal(got, []string{"$['█']"}) {
			t.Errorf("behind the first Policy the paths are %q", got)
		}
		change("$.failed", "more")
		if got := chunk.Data(); !bytes.Contains(got, []byte(`{"jsonPath":"$.failed","stringValue":"more"}`)) {
			t.Errorf("behind the second Policy the event is %q", got)
		}
		if err := chunk.Replace(data); err != nil {
			t.Fatal(err)
		}
		if again := value(); again != changed {
			t.Errorf("behind a Policy that failed the paths are %q", paths(again))
		}
		return filter.Next()
	}))
	if ends != 1 {
		t.Errorf("%d events end the string without a piece of it, want 1", ends)
	}
}

// TestPathsWithEscapes: a path may have an escape sequence for a character of a name,
// and whoever takes the arguments reads the character. So a Policy is told of it as of
// a JSON text, wherever the path is.
func TestPathsWithEscapes(t *testing.T) {
	const plain, escaped = "$.a['b c']", `$['\u0061']["b\tc"]`
	marked := func(texts *modelcall.Texts) (out []string) {
		for text := range texts.All() {
			if !text.Piece && !text.Name && text.Kind == dialect.KindToolCall && strings.HasPrefix(string(text.Bytes()), "$") {
				out = append(out, fmt.Sprintf("%s %t", text.Bytes(), text.JSON))
			}
		}
		return out
	}
	entries := partial(plain, "x") + "," + partial(escaped, "y")
	want := []string{plain + " false", escaped + " true"}
	x := modelcalltest.New(t, modelcalltest.Request{
		Dialect: v1alpha1.AIDialectGemini, Stream: true,
		Body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[` + entries + `]}}]}]}`,
	})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	if got := marked(r.Texts()); !slices.Equal(got, want) {
		t.Errorf("the paths of a request are %q, want %q", got, want)
	}
	s := pathed(entries)
	for contentType, body := range map[string]string{"application/json": s.frames[1], sse: s.body(t)} {
		x := modelcalltest.New(t, s.request)
		x.Answer(contentType, body)
		a, err := x.Call.Answer(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		if got := marked(a.Texts()); !slices.Equal(got, want) {
			t.Errorf("the paths of an answer as %s are %q, want %q", contentType, got, want)
		}
	}
	x = modelcalltest.New(t, s.request)
	var got []string
	x.Stream(t.Context(), t, s.contentType, s.body(t), handler(func(_ context.Context, x filter.Exchange) filter.Result {
		c, err := modelcall.ChunkOf(x)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, marked(c.Texts())...)
		return filter.Next()
	}))
	// Once with the pieces, and once more where the strings end.
	if !slices.Equal(got, slices.Concat(want, want)) {
		t.Errorf("the paths of a stream are %q, want %q twice", got, want)
	}
}
