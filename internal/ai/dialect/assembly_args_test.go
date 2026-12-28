// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// callsOf returns a stream of Gemini that has the parts of each chunk, and ends the
// answer in one more.
func callsOf(tb testing.TB, chunks ...string) []byte {
	tb.Helper()
	events := make([]string, 0, len(chunks)+1)
	for _, parts := range chunks {
		events = append(events, geminiChunk(parts, ""))
	}
	return streamed(tb, FramingSSE, append(events, geminiChunk("", "STOP"))...)
}

// spelledOut returns a chunk for each spelling of one place, with a piece of the string
// there.
func spelledOut() []string {
	out := []string{named}
	for _, path := range spellings() {
		out = append(out, calling(entry(path, "x", true)))
	}
	return append(out, calling(entry("$.a.b", "", false)), called)
}

// TestAssemblyArguments: the document of a stream has a call in one part with its whole
// arguments, however many pieces they have come in, and what is around the call as it
// would be without them.
func TestAssemblyArguments(t *testing.T) {
	for _, c := range []struct {
		name string
		// chunks are the parts of each chunk, and want those of the document.
		chunks []string
		want   string
	}{
		{"a number, and a string whose end has no value", []string{
			`{"functionCall":{"name":"controlLight","partialArgs":[{"jsonPath":"$.brightness","numberValue":50}],"willContinue":true}}`,
			`{"functionCall":{"partialArgs":[{"jsonPath":"$.colorTemperature","stringValue":"warm","willContinue":true}],"willContinue":true}}`,
			`{"functionCall":{"partialArgs":[{"jsonPath":"$.colorTemperature"}],"willContinue":true}}`,
			called,
		}, `{"functionCall":{"name":"controlLight","args":{"brightness":50,"colorTemperature":"warm"}}}`},
		{"two calls one after the other", []string{
			named, calling(entry("$.location", "New ", true)), calling(entry("$.location", "Delhi", true)), calling(entry("$.location", "", false)), called,
			named, calling(entry("$.location", "San Francisco", true)), calling(entry("$.location", "", false)), called,
		}, `{"functionCall":{"name":"f","args":{"location":"New Delhi"}}},{"functionCall":{"name":"f","args":{"location":"San Francisco"}}}`},
		{"two calls in a chunk", []string{
			named + "," + calling(entry("$.a", "x", false)) + "," + called + "," + named + "," + calling(entry("$.a", "y", false)), called,
		}, `{"functionCall":{"name":"f","args":{"a":"x"}}},{"functionCall":{"name":"f","args":{"a":"y"}}}`},
		{"a call in pieces beside a whole one", []string{
			`{"functionCall":{"name":"f","partialArgs":[` + entry("$.a", "x", false) + `]}},{"functionCall":{"name":"g","args":{"a": "y z"}}}`,
		}, `{"functionCall":{"name":"f","args":{"a":"x"}}},{"functionCall":{"name":"g","args":{"a":"y z"}}}`},
		{"an ID and a signature in front", []string{
			`{"functionCall":{"id":"c","name":"f","willContinue":true},"thoughtSignature":"s"}`, calling(entry("$.a", "x", false)), called,
		}, `{"functionCall":{"id":"c","name":"f","args":{"a":"x"}},"thoughtSignature":"s"}`},
		{"an ID and a signature at the end", []string{
			named, calling(entry("$.a", "x", false)), `{"functionCall":{"id":"c"},"thoughtSignature":"s"}`,
		}, `{"functionCall":{"name":"f","args":{"a":"x"},"id":"c"},"thoughtSignature":"s"}`},
		{"a name, an ID and a signature in every part", []string{
			`{"functionCall":{"id":"c","name":"f","willContinue":true},"thoughtSignature":"s"}`,
			`{"functionCall":{"id":"c","name":"f","partialArgs":[` + entry("$.a", "x", false) + `],"willContinue":true},"thoughtSignature":"s"}`,
			`{"functionCall":{"id":"c","name":"f"},"thoughtSignature":"s"}`,
		}, `{"functionCall":{"id":"c","name":"f","args":{"a":"x"}},"thoughtSignature":"s"}`},
		{"members that say nothing", []string{
			named, `{"functionCall":{"id":"","name":null,"args":{},"partialArgs":[],"willContinue":true},"thoughtSignature":""}`,
			`{"functionCall":{"args":null,"partialArgs":[` + entry("$.a", "x", false) + `],"willContinue":true}}`, `{"functionCall":{"args":{},"partialArgs":null}}`,
		}, `{"functionCall":{"name":"f","args":{"a":"x"}}}`},
		{"a call without arguments", []string{named, called}, `{"functionCall":{"name":"f","args":{}}}`},
		{"whole arguments", []string{
			`{"functionCall":{"name":"f","args":{"a": [1, "x y"]},"willContinue":false}}`,
		}, `{"functionCall":{"name":"f","args":{"a":[1,"x y"]}}}`},
		{"whole arguments in the first of two parts", []string{
			`{"functionCall":{"name":"f","args":{"a":1},"willContinue":true}}`, called,
		}, `{"functionCall":{"name":"f","args":{"a":1}}}`},
		{"objects and lists in each other", []string{
			calling(entry("$.a.b[0].c", "x", false), `{"jsonPath":"$.a.b[1]","numberValue":2}`, `{"jsonPath":"$.a.b[2][0]","boolValue":true}`, `{"jsonPath":"$.d","nullValue":null}`), called,
		}, `{"functionCall":{"args":{"a":{"b":[{"c":"x"},2,[true]]},"d":null}}}`},
		{"elements in another order", []string{
			calling(entry("$.a[2]", "z", false), entry("$.a[0]", "x", false), entry("$.a[1]", "y", false)), called,
		}, `{"functionCall":{"args":{"a":["x","y","z"]}}}`},
		{"values as they are written", []string{
			calling(`{"jsonPath":"$.a","numberValue":1.50}`, `{"jsonPath":"$.b","numberValue":-0}`, `{"jsonPath":"$.c","numberValue":1e+3}`, `{"jsonPath":"$.d","numberValue":12345678901234567890}`,
				`{"jsonPath":"$.e","boolValue":false}`, `{"jsonPath":"$.f","stringValue":"\u0041\/\"\\ é\n"}`), called,
		}, `{"functionCall":{"args":{"a":1.50,"b":-0,"c":1e+3,"d":12345678901234567890,"e":false,"f":"\u0041\/\"\\ é\n"}}}`},
		{"names of every kind", []string{
			calling(entry(`$["it's"]`, "1", false), entry(`$['the "x"\\ é']`, "2", false), entry("$['']", "3", false), entry("$['a.b']", "4", false), entry("$.é_1", "5", false), entry(`$['\n\u001f\'']`, "6", false), entry(`$["\"\ud83d\ude80"]`, "7", false)), called,
		}, `{"functionCall":{"args":{"it's":"1","the \"x\"\\ é":"2","":"3","a.b":"4","é_1":"5","\n\u001f'":"6","\"` + "\U0001f680" + `":"7"}}}`},
		{"names that look alike", []string{
			calling(entry("$.a", "1", false), entry("$.A", "2", false), entry("$['a ']", "3", false), entry("$.b[0]", "4", false), entry("$.c['0']", "5", false)), called,
		}, `{"functionCall":{"args":{"a":"1","A":"2","a ":"3","b":["4"],"c":{"0":"5"}}}}`},
		{"one place in many ways", spelledOut(), `{"functionCall":{"name":"f","args":{"a":{"b":"` + strings.Repeat("x", len(spellings())) + `"}}}}`},
		{"a long path", []string{
			calling(entry("$['"+strings.Repeat("n", 500)+"'][ "+strings.Repeat(" ", 500)+"0]", "x", false)), called,
		}, `{"functionCall":{"args":{"` + strings.Repeat("n", 500) + `":["x"]}}}`},
		{"strings side by side", []string{
			calling(entry("$.a", "x", true)), calling(entry("$.b", "y", true)), calling(entry("$.a", "z", false), entry("$.b", "u", true)), calling(entry("$.b", "", false)), called,
		}, `{"functionCall":{"args":{"a":"xz","b":"yu"}}}`},
		{"a string that ends twice", []string{
			calling(entry("$.a", "x", false)), calling(entry("$.a", "", false)), calling(`{"jsonPath":"$.a"}`), called,
		}, `{"functionCall":{"args":{"a":"x"}}}`},
		{"a number that ends", []string{
			calling(`{"jsonPath":"$.a","numberValue":1}`), calling(`{"jsonPath":"$.a"}`), called,
		}, `{"functionCall":{"args":{"a":1}}}`},
		{"a string whose first piece has no value", []string{
			calling(`{"jsonPath":"$.a","willContinue":true}`), calling(entry("$.a", "x", false)), called,
		}, `{"functionCall":{"args":{"a":"x"}}}`},
		{"empty strings", []string{
			calling(entry("$.a", "", false), entry("$.b", "", true), entry("$.b", "", false)), called,
		}, `{"functionCall":{"args":{"a":"","b":""}}}`},
		{"a character in two halves", []string{
			calling(`{"jsonPath":"$.a","stringValue":"\ud83d","willContinue":true}`), calling(entry("$.b", "y", false)), calling(`{"jsonPath":"$.a","stringValue":"\ude80 caf` + "\xc3" + `","willContinue":true}`), calling(`{"jsonPath":"$.a","stringValue":"` + "\xa9" + `"}`), called,
		}, `{"functionCall":{"args":{"a":"\ud83d\ude80 café","b":"y"}}}`},
		{"empty texts between the pieces", []string{
			named, `{"text":""}`, calling(entry("$.a", "x", true)) + `,{"text":"","thought":true}`, calling(entry("$.a", "y", false)), called,
		}, `{"functionCall":{"name":"f","args":{"a":"xy"}}}`},
		{"texts around a call", []string{
			`{"text":"A"}`, named, called, `{"text":"B"}`, `{"text":"b"}`,
		}, `{"text":"A"},{"functionCall":{"name":"f","args":{}}},{"text":"Bb"}`},
	} {
		stream := callsOf(t, c.chunks...)
		want := `{"candidates":[{"content":{"role":"model","parts":[` + c.want + `]},"finishReason":"STOP"}],"modelVersion":"g","responseId":"r"}`
		o := bounds()
		o.MaxDocument = len(want)
		for _, n := range []int{len(stream), 1} {
			if doc, err := assembled(geminiStream(), FramingSSE, stream, n, o); err != nil || string(doc) != want {
				t.Errorf("%s: %v\n got %s\nwant %s", c.name, err, doc, want)
			}
		}
		o.MaxDocument--
		if doc, err := assembled(geminiStream(), FramingSSE, stream, len(stream), o); !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("%s: a document of a byte more than the limit is %s, %v, want %v", c.name, doc, err, jsonval.ErrTooLarge)
		}
	}
	// The calls of two candidates have nothing to do with each other.
	both := func(one, other string) string {
		return `{"candidates":[{"index":0,"content":{"parts":[` + one + `]}},{"index":1,"content":{"parts":[` + other + `]}}]}`
	}
	doc, err := assembled(geminiStream(), FramingSSE, streamed(t, FramingSSE,
		both(calling(entry("$.a", "x", true)), calling(entry("$.a", "y", true))),
		both(calling(entry("$.a", "", false)), calling(entry("$.a", "z", false))),
		both(called, called),
		`{"candidates":[{"index":0,"finishReason":"STOP"},{"index":1,"finishReason":"STOP"}]}`,
	), 1<<20, bounds())
	want := `{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"args":{"a":"x"}}}]},"finishReason":"STOP"},{"index":1,"content":{"parts":[{"functionCall":{"args":{"a":"yz"}}}]},"finishReason":"STOP"}]}`
	if err != nil || string(doc) != want {
		t.Errorf("two candidates: %v\n got %s\nwant %s", err, doc, want)
	}
}

// TestAssemblyOfBrokenArguments: pieces that nobody can put together for sure make no
// document. Nothing says so but the document: all of the stream goes to the client as it
// is.
func TestAssemblyOfBrokenArguments(t *testing.T) {
	number := func(path string) string { return `{"jsonPath":"` + path + `","numberValue":1}` }
	with := func(call string) string { return `{"functionCall":{` + call + `}}` }
	text := entry("$.a", "x", false)
	for name, chunks := range map[string][]string{
		"a call without an end":                         {named},
		"a call whose pieces have no end":               {named, calling(text)},
		"a text in a call":                              {named, `{"text":"x"}`, called},
		"a signature by itself in a call":               {named, `{"text":"","thoughtSignature":"s"}`, called},
		"data in a call":                                {named, `{"inlineData":{"data":"aa"}}`, called},
		"another call in a call":                        {named, with(`"name":"g","args":{}`)},
		"another ID in a call":                          {with(`"id":"a","willContinue":true`), with(`"id":"b"`)},
		"another signature in a call":                   {`{"functionCall":{"willContinue":true},"thoughtSignature":"a"}`, `{"functionCall":{},"thoughtSignature":"b"}`},
		"two calls in a part":                           {`{"functionCall":{"name":"g"},"functionCall":{"name":"f","willContinue":true}}`, called},
		"whole arguments behind pieces":                 {calling(text), with(`"args":{"a":"x"}`)},
		"whole arguments in front of pieces":            {with(`"args":{"a":"x"},"willContinue":true`), calling(text), called},
		"other whole arguments":                         {with(`"args":{"a":"x"},"willContinue":true`), with(`"args":{"a":"y"}`)},
		"pieces that are an object":                     {with(`"partialArgs":{"a":"x"}`)},
		"pieces that are a text":                        {with(`"partialArgs":"x"`)},
		"a piece that is a number":                      {with(`"partialArgs":[1]`)},
		"a string without an end":                       {calling(entry("$.a", "x", true)), called},
		"a string without an end in a list":             {calling(entry("$.a[0].b", "x", true)), called},
		"a string that goes on behind its end":          {calling(text), calling(entry("$.a", "y", false)), called},
		"a string that begins again":                    {calling(text), calling(entry("$.a", "", true)), calling(entry("$.a", "", false)), called},
		"a number for a string":                         {calling(text), calling(number("$.a")), called},
		"a number in a string":                          {calling(entry("$.a", "x", true)), calling(number("$.a")), called},
		"a string for a number":                         {calling(number("$.a")), calling(text), called},
		"an empty string for a number":                  {calling(number("$.a")), calling(entry("$.a", "", false)), called},
		"two numbers":                                   {calling(number("$.a")), calling(number("$.a")), called},
		"a number that goes on":                         {calling(`{"jsonPath":"$.a","numberValue":1,"willContinue":true}`), called},
		"a member of a string":                          {calling(text, entry("$.a.b", "y", false)), called},
		"an element of a number":                        {calling(number("$.a"), number("$.a[0]")), called},
		"a string for an object":                        {calling(entry("$.a.b", "x", false), text), called},
		"an empty string for a list":                    {calling(entry("$.a[0]", "x", false), entry("$.a", "", false)), called},
		"an element of an object":                       {calling(entry("$.a.b", "x", false), entry("$.a[0]", "y", false)), called},
		"a member of a list":                            {calling(entry("$.a[0]", "x", false), entry("$.a.b", "y", false)), called},
		"an element of the arguments":                   {calling(entry("$[0]", "x", false)), called},
		"a string for the arguments":                    {calling(entry("$", "x", false)), called},
		"a list without its first element":              {calling(entry("$.a[1]", "x", false)), called},
		"a list without one in the middle":              {calling(entry("$.a[0]", "x", false), entry("$.a[2]", "y", false)), called},
		"an element with a number of no list":           {calling(entry("$.a[1024]", "x", false)), called},
		"an element with a number that no int has":      {calling(entry("$.a[9007199254740991]", "x", false)), called},
		"a path to every member":                        {calling(entry("$.a", "x", true), entry("$.*", "y", false)), called},
		"a path to every descendant":                    {calling(entry("$..a", "x", false)), called},
		"a path to every element":                       {calling(entry("$.a[*]", "x", false)), called},
		"a path to the last element":                    {calling(entry("$.a[-1]", "x", false)), called},
		"a path to some elements":                       {calling(entry("$.a[0:1]", "x", false)), called},
		"a path without a root":                         {calling(entry("a", "x", false)), called},
		"an empty path":                                 {calling(entry("", "x", false)), called},
		"a path that is a number":                       {calling(`{"jsonPath":1,"stringValue":"x"}`), called},
		"a path with half a character":                  {calling(`{"jsonPath":"$['\ud83d']","stringValue":"x"}`), called},
		"a path with a part of a byte sequence":         {calling(`{"jsonPath":"$['` + "\xc3" + `']","stringValue":"x"}`), called},
		"a value without a path":                        {calling(`{"stringValue":"x"}`), called},
		"a path without a value":                        {calling(`{"jsonPath":"$.a"}`), called},
		"a number as a string":                          {calling(`{"jsonPath":"$.a","stringValue":1}`), called},
		"a string as a number":                          {calling(`{"jsonPath":"$.a","numberValue":"1"}`), called},
		"a number as a truth value":                     {calling(`{"jsonPath":"$.a","boolValue":0}`), called},
		"a string as null":                              {calling(`{"jsonPath":"$.a","nullValue":"NULL_VALUE"}`), called},
		"two values in a piece":                         {calling(`{"jsonPath":"$.a","stringValue":"x","numberValue":1}`), called},
		"a value that the Node does not know":           {calling(`{"jsonPath":"$.a","structValue":{}}`), called},
		"a string that ends with half of its character": {calling(`{"jsonPath":"$.a","stringValue":"\ud83d"}`), called},
	} {
		a := NewAssembly(geminiStream(), FramingSSE, bounds())
		_ = a.Write(callsOf(t, chunks...), nil)
		if doc, err := a.Document(ai.Usage{}, UsageNone, nil); !errors.Is(err, ErrMalformed) || doc != nil {
			t.Errorf("%s: %q, %v, want %v", name, doc, err, ErrMalformed)
		}
	}
}
