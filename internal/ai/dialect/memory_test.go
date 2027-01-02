// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// allocated returns the bytes that f allocates, whether they are still in use
// at its end or not. So it is at least the most that f has in use at any time.
func allocated(f func()) int64 {
	return int64(allocs.Bytes(f)) //nolint:gosec // a test allocates less than MaxInt64 bytes
}

// fewKiB is what a decode or a read takes whatever it reads.
const fewKiB = 12 << 10

// TestSizes: what the budget counts for an entry of each list is what the entry
// takes.
func TestSizes(t *testing.T) {
	for _, c := range []struct {
		of   reflect.Type
		size int
	}{
		{reflect.TypeFor[Part](), partSize},
		{reflect.TypeFor[Text](), textSize},
		{reflect.TypeFor[Span](), spanSize},
		{reflect.TypeFor[partialStart](), partialStartSize},
		{reflect.TypeFor[string](), stringSize},
		{reflect.TypeFor[argPiece](), argPieceSize},
		{reflect.TypeFor[textLink](), textLinkSize},
		{reflect.TypeFor[struct {
			run Run
			at  int
		}](), runEntrySize},
		{reflect.TypeFor[Tool](), toolSize},
		{reflect.TypeFor[StoredID](), storedIDSize},
		{reflect.TypeFor[Item](), itemSize},
		{reflect.TypeFor[slot](), slotSize},
		{reflect.TypeFor[capField](), capFieldSize},
		{reflect.TypeFor[beta](), betaSize},
		{reflect.TypeFor[edit](), editSize},
		{reflect.TypeFor[stretch](), stretchSize},
		{reflect.TypeFor[Replacement](), replacementSize},
		{reflect.TypeFor[textRange](), rangeSize},
		{reflect.TypeFor[[]byte](), sliceSize},
		{reflect.TypeFor[turn](), turnSize},
		{reflect.TypeFor[piece](), pieceSize},
		{reflect.TypeFor[toolCall](), toolCallSize},
		{reflect.TypeFor[toolDef](), toolDefSize},
		{reflect.TypeFor[jsonval.Pos](), posSize},
		{reflect.TypeFor[tableSlot](), tableSlotSize},
		{reflect.TypeFor[writer](), writerSize},
		{reflect.TypeFor[Event](), eventSize},
		{reflect.TypeFor[openCall](), openCallSize},
		{reflect.TypeFor[openRun](), openRunSize},
		{reflect.TypeFor[callDelta](), callDeltaSize},
		{reflect.TypeFor[outputItem](), outputItemSize},
		{reflect.TypeFor[outputText](), outputTextSize},
		{reflect.TypeFor[node](), nodeSize},
	} {
		if got := int(c.of.Size()); got > c.size || strconv.IntSize == 64 && got != c.size {
			t.Errorf("%s takes %d bytes, and the budget counts %d", c.of, got, c.size)
		}
	}
}

// TestTaken: the allocator takes no more for a slice of any length than taken
// says, and taken says no more than it has to.
func TestTaken(t *testing.T) {
	for _, n := range []int64{0, 1, 8, 9, 100, 1000, 1025, 4097, 10_000, 32 << 10, 32<<10 + 1, 40_000, 1 << 20, 1<<20 + 1} {
		// The room that append finds is all of what the allocator gave.
		got := int64(cap(append([]byte(nil), make([]byte, n)...)))
		if want := taken(n); got > want || want > n+n/5+8<<10 {
			t.Errorf("%d bytes take %d, and taken says %d", n, got, want)
		}
	}
}

// TestDecodeTakesWhatItSays: a decode takes the memory that it counts and no
// more, so it stays within Options.MaxCost, and a request keeps what Cost says.
func TestDecodeTakesWhatItSays(t *testing.T) {
	type request struct {
		name   string
		e      Endpoint
		facade bool
		body   []byte
	}
	var all []request
	add := func(name string, d v1alpha1.AIDialect, facade bool, path string, body []byte) {
		e, err := Match(d, http.MethodPost, path)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, request{name, e, facade, body})
	}
	for _, f := range fixtures() {
		add(f.name, f.dialect, f.facade, f.path, f.body(t))
	}
	for _, b := range repeated() {
		add(b.name, b.dialect, false, b.path, []byte(b.body(5000)))
	}
	for _, b := range asked() {
		add("façade, "+b.name, v1alpha1.AIDialectOpenAI, true, b.path, []byte(b.body(5000)))
	}
	long := strings.Repeat("x", 1<<20)
	const chat = "/v1/chat/completions"
	add("a long text", v1alpha1.AIDialectOpenAI, false, chat, []byte(`{"model":"m","messages":[{"role":"user","content":"`+long+`\n"}]}`))
	add("a long name of a tool", v1alpha1.AIDialectOpenAI, false, chat, []byte(`{"model":"m","tools":[{"type":"function","function":{"name":"`+long+`\n"}}]}`))
	add("a long field", v1alpha1.AIDialectOpenAI, false, chat, []byte(`{"model":"m","`+long+`\n":"a b"}`))
	add("many fields", v1alpha1.AIDialectOpenAI, false, chat, []byte(`{"model":"m"`+strings.Repeat(`,"a b":"c d"`, 1)+numbered(20_000, func(i string) string { return `,"n` + i + `":1` })+`}`))
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			r, cost, err := decodeCounted(t, c.e, c.facade, c.body)
			if err != nil {
				t.Fatal(err)
			}
			if kept := allocs.Held(func() any {
				r, err := decode(c.e, c.facade, Input{Body: c.body}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}); kept > r.Cost()+fewKiB {
				t.Errorf("a request of %d bytes keeps %d and says %d", len(c.body), kept, r.Cost())
			}
			if _, err = decode(c.e, c.facade, Input{Body: c.body}, Options{MaxCost: cost}); err != nil {
				t.Errorf("with a budget of what it takes: %v", err)
			}
			if _, err = decode(c.e, c.facade, Input{Body: c.body}, Options{MaxCost: cost - 1}); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("with a budget of one byte less: %v, want %v", err, jsonval.ErrTooLarge)
			}
			checkMemory(t, c.name, func() func(m Memory) error {
				return func(m Memory) error {
					_, err := decode(c.e, c.facade, Input{Body: c.body}, Options{Memory: m})
					return err
				}
			})
		})
	}
}

// decodeCounted decodes a body and returns what the decode counts, and checks
// that it takes no more.
func decodeCounted(tb testing.TB, e Endpoint, facade bool, body []byte) (r *Request, cost int64, err error) {
	tb.Helper()
	var d *decoder
	took := allocated(func() {
		if d, err = newDecoder(e, facade, Input{Body: body}, Options{}); err == nil {
			r, err = d.request()
		}
	})
	if d != nil {
		cost = d.cost
	}
	if err == nil && took > cost+fewKiB {
		tb.Errorf("a decode of %d bytes takes %d and counts %d", len(body), took, cost)
	}
	return r, cost, err
}

// readCounted reads a frame and returns what the read counts, and checks that
// it takes no more, with what the client gets of the frame.
func readCounted(tb testing.TB, r *Reader, frame []byte) (e *Event, cost int64, err error) {
	tb.Helper()
	var b budget
	var broken error
	took := allocated(func() {
		if e, err = r.next(frame, &b); err == nil {
			_, broken = e.Bytes()
		}
	})
	if broken != nil {
		tb.Error(broken)
	}
	if took > b.cost+fewKiB {
		tb.Errorf("a frame of %d bytes takes %d, and %d are counted", len(frame), took, b.cost)
	}
	return e, b.cost, err
}

// TestClassifyTakesLittle: whatever the size of the body of an error, Classify
// takes no more than 1 MiB to read it, and leaves the rest to the status.
func TestClassifyTakesLittle(t *testing.T) {
	const n = 4 << 20
	for name, body := range map[string]string{
		"digits":            `{"error":{"code":"insufficient_quota","a":[` + strings.Repeat("1,", n/2) + `1]}}`,
		"words":             `[` + strings.Repeat(`{"code":"overloaded"},`, n/22) + `{}]`,
		"sentences":         `{"error":[` + strings.Repeat(`"`+strings.Repeat("a b", 700)+`",`, n/2100) + `{}]}`,
		"broken characters": `{"error":{"message":"` + strings.Repeat("a\xff", n/2) + `"}}`,
		"one sentence":      `{"error":{"message":"` + strings.Repeat(`a\n`, n/3) + `"}}`,
	} {
		var f *Failure
		took := allocated(func() {
			f = Format{Dialect: v1alpha1.AIDialectOpenAI}.Classify(http.StatusTooManyRequests, http.Header{}, []byte(nil))
		})
		if took > fewKiB {
			t.Errorf("nothing takes %d bytes", took)
		}
		text := []byte(body)
		took = allocated(func() {
			f = Format{Dialect: v1alpha1.AIDialectOpenAI}.Classify(http.StatusTooManyRequests, http.Header{}, text)
		})
		if f.Class != FailureRateLimit || took > 1<<20+fewKiB {
			t.Errorf("%s: %s, and %d bytes are taken", name, f.Class, took)
		}
	}
}

// numbered joins what each returns for the numbers from 0 to n.
func numbered(n int, each func(i string) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(each(strconv.Itoa(i)))
	}
	return b.String()
}

// longParts are requests to the façade with one part of some 10 MiB, and the
// dialects that take it.
func longParts() []struct{ name, body, dialects string } {
	const size = 10 << 20
	const all = "openai anthropic gemini bedrock mistral ollama"
	// Three bytes make four characters. These have a slash and a plus, which
	// the escapes below write in another way.
	text := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("caf\u00e9?~>\n", size/4*3/10)))
	escaped := strings.NewReplacer("/", `\/`, "+", `\u002b`, "Y", `\u0059`).Replace(text)
	hi := `,{"type":"text","text":"Sum it up."}`
	return []struct{ name, body, dialects string }{
		{"a document of plain text", cell{messages: user(`{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,` + text + `"}}` + hi)}.body(), "openai anthropic gemini bedrock mistral"},
		{"a document of plain text in escapes", cell{messages: user(`{"type":"file","file":{"filename":"a.txt","file_data":"data:text\/plain;base64,` + escaped + `"}}` + hi)}.body(), "openai anthropic gemini bedrock mistral"},
		{"a PDF in escapes", cell{messages: user(`{"type":"file","file":{"filename":"a.pdf","file_data":"data:application\/pdf;base64,` + escaped + `"}}` + hi)}.body(), "openai anthropic gemini bedrock mistral"},
		{"an image in escapes", cell{messages: user(`{"type":"image_url","image_url":{"url":"data:image\/png;base64,` + escaped + `"}}` + hi)}.body(), all},
		{"a sound in escapes", cell{messages: user(`{"type":"input_audio","input_audio":{"format":"wav","data":"` + escaped + `"}}` + hi)}.body(), "openai gemini bedrock mistral ollama"},
		{"arguments of a call", cell{fields: tools, messages: saysHi + `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":\"` + strings.Repeat(`\\n caf\u00e9 \\\"`, size/18) + `\"}"}}]},` + answerF}.body(), all},
		{"a result of a call", cell{fields: tools, messages: saysHi + "," + callsF + `,{"role":"tool","tool_call_id":"call_1","content":"` + strings.Repeat(`a \"b\" \u00e9\n`, size/15) + `"}`}.body(), all},
		{"a text in escapes", cell{messages: `{"role":"user","content":"` + strings.Repeat(`a \"b\" \u00e9\n`, size/15) + `"}`}.body(), all},
		{"a schema", cell{fields: `"response_format":{"type":"json_schema","json_schema":{"name":"n","description":"` + strings.Repeat(`a \"b\" \u00e9\n`, size/30) + `","schema":{"type":"object","description":"` + strings.Repeat(`a \"b\" \u00e9\n`, size/30) + `"}}}`}.body(), all},
	}
}

// TestTranslationMakesNoCopies: a translation takes no more memory than its
// caller knows before it: Request.CallCost, which is a small part of the body
// here, and what it writes, and that once. Whatever a dialect makes of a long
// part, no copy of it is made on the way.
func TestTranslationMakesNoCopies(t *testing.T) {
	for _, c := range longParts() {
		t.Run(c.name, func(t *testing.T) {
			r, err := DecodeFacade(Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if r.CallCost() > int64(len(c.body)/10) {
				t.Errorf("CallCost of %d bytes = %d, more than a tenth", len(c.body), r.CallCost())
			}
			most := int64(1000)
			for _, to := range targets() {
				a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model, OutputCap: &most}
				var call *Call
				took := allocated(func() { call, err = r.Call(http.Header{}, a) })
				if takes := has(c.dialects, string(to.dialect)); takes != (err == nil) {
					t.Errorf("%s: %v", to.dialect, err)
				}
				if err != nil {
					continue
				}
				if bound := r.CallCost() + int64(len(call.Body)); took > bound {
					t.Errorf("%s: a body of %d bytes takes %d, over the bound of %d", to.dialect, len(call.Body), took, bound)
				}
				if cap(call.Body) > len(call.Body) && to.dialect != v1alpha1.AIDialectOpenAI {
					t.Errorf("%s: a body of %d bytes has room for %d", to.dialect, len(call.Body), cap(call.Body))
				}
			}
		})
	}
}

// TestTranslationOfABrokenDocument: a document of plain text that is no UTF-8 in
// its very last byte is refused where its text goes out as text, with nothing
// of it written: no Call comes back, and no memory is taken for one.
func TestTranslationOfABrokenDocument(t *testing.T) {
	text := strings.Repeat("caf\u00e9 ", 1<<20)
	for name, end := range map[string]string{
		"the start of a character":         "\xc3",
		"the first half of an emoji":       "\xf0\x9f",
		"a byte that starts nothing":       "\xff",
		"the end of a character by itself": "\xa9",
	} {
		data := base64.StdEncoding.EncodeToString([]byte(text + end))
		body := cell{messages: user(`{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,` + data + `"}},{"type":"text","text":"x"}`)}.body()
		r, err := DecodeFacade(Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		most := int64(1000)
		for _, to := range targets()[1:] {
			a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model, OutputCap: &most}
			var call *Call
			took := allocated(func() { call, err = r.Call(http.Header{}, a) })
			var refusal *Refusal
			switch {
			case to.dialect != v1alpha1.AIDialectAnthropic:
				// The others get the bytes of the document, or none at all.
			case !errors.As(err, &refusal) || refusal.Field != "messages[0].content[0].file.file_data" || call != nil:
				t.Errorf("%s: %v with the call %v", name, err, call != nil)
			case took > r.CallCost():
				t.Errorf("%s: a refusal takes %d bytes, over the bound of %d", name, took, r.CallCost())
			}
		}
	}
}

// checkCost makes the call of a for r once more and checks that it takes no
// more memory than its caller knows before, and that it has the Memory reserve its body,
// if that is a new one, and what the answer repeats of the request, before it takes any of
// them.
func checkCost(tb testing.TB, name string, r *Request, a Attempt) {
	tb.Helper()
	header := http.Header{}
	var c *Call
	all := ledger{most: 1 << 40}
	a.Memory = all.reserve
	took := allocated(func() { c, _ = r.Call(header, a) })
	bound, made := r.CallCost(), c != nil && len(c.Body) > 0 && &c.Body[0] != &r.Body[0]
	if made {
		bound += int64(len(c.Body) + len(c.Echo))
	}
	if took > bound {
		tb.Errorf("%s: a call to %s takes %d bytes, over the bound of %d, for a body of %d", name, a.Provider.Dialect, took, bound, len(r.Body))
	}
	if !made {
		return
	}
	body := jsonval.AllocSize(int64(cap(c.Body)), false)
	if want := body + jsonval.AllocSize(int64(cap(c.Echo)), false); all.reserved != want {
		tb.Errorf("%s: a call to %s reserves %d bytes for a body and an echo that take %d", name, a.Provider.Dialect, all.reserved, want)
	}
	// Without the last byte of either of them there is none of it.
	for _, few := range []struct{ most, made int64 }{{body - 1, 0}, {all.reserved - 1, body}} {
		if few.most < body && few.made > 0 {
			continue
		}
		some := ledger{most: few.most}
		a.Memory = some.reserve
		var err error
		took = allocated(func() { c, err = r.Call(header, a) })
		if !errors.Is(err, errNone) || c != nil || took > r.CallCost()+few.made {
			tb.Errorf("%s: a call to %s without memory takes %d bytes and ends with %v, want at most %d and %v", name, a.Provider.Dialect, took, err, r.CallCost()+few.made, errNone)
		}
	}
}

// heavy are requests to the façade that are nothing but what a translation
// takes most memory for: values, names, and entries of every list.
func heavy(n int) []cell {
	many := func(s string) string { return strings.Repeat(s+",", n-1) + s }
	call := func(args string) string {
		return `{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"` + args + `"}}]}`
	}
	return []cell{
		{"digits", `"metadata":{"a":[` + many("1") + `]}`, ""},
		{"functions", `"functions":[` + many(`{"name":""}`) + `]`, ""},
		{"stop sequences", `"stop":[` + many(`"a"`) + `]`, ""},
		{"messages", "", many(`{"role":"user"}`) + "," + saysHi},
		{"texts", "", user(many(`{"type":"text","text":"a"}`))},
		{"calls of old", "", saysHi + "," + many(`{"role":"assistant","function_call":{"name":""}},{"role":"function"}`)},
		{"allowed tools", tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[` + many(`{"type":"function","function":{"name":"f"}}`) + `]}}`, ""},
		{"names in arguments", "", saysHi + "," + call(`{\"a\":{`+strings.TrimSuffix(numbered(n, func(i string) string { return `\"` + i + `\":1,` }), ",")+`}}`)},
		{"quotes and colons in arguments", "", saysHi + "," + call(`{\"a\":\"`+strings.Repeat(`\\\":`, n)+`\"}`)},
		{"arguments in several calls", "", saysHi + "," + strings.TrimSuffix(strings.Repeat(call(`{`+strings.TrimSuffix(numbered(n/20, func(i string) string { return `\"` + i + `\":1,` }), ",")+`}`)+",", 20), ",")},
	}
}

// TestCallCost: no request takes more for a call than CallCost says, in any
// dialect, and that is in proportion to its body.
func TestCallCost(t *testing.T) {
	most := int64(1000)
	facade := func(name, path, body string) {
		r, err := DecodeFacade(Input{Method: http.MethodPost, Path: path, Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bound := callBase + 10*int64(len(body))
		if r.API == APIResponses {
			bound += echoBase
		}
		if r.CallCost() > bound {
			t.Errorf("%s: CallCost of %d bytes = %d, over %d", name, len(body), r.CallCost(), bound)
		}
		for _, to := range routes() {
			checkCost(t, name, r, Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model, OutputCap: &most})
		}
	}
	const chat = "/v1/chat/completions"
	for _, c := range slices.Concat(cells(), stored(), grown(), heavy(20_000)) {
		if _, err := DecodeFacade(Input{Method: http.MethodPost, Path: chat, Body: []byte(c.body())}, Options{}); err != nil {
			continue
		}
		facade(c.name, chat, c.body())
	}
	for _, a := range slices.Concat(wishes(), storedItems(), grownItems(), heavyItems(20_000)) {
		if _, err := DecodeFacade(Input{Method: http.MethodPost, Path: responsesPath, Body: []byte(a.body())}, Options{}); err != nil {
			continue
		}
		facade(a.name, responsesPath, a.body())
	}
	for _, b := range asked() {
		facade(b.name, b.path, b.body(maxEmbeddingTexts))
	}
	for _, f := range fixtures() {
		r, err := f.decode(f.body(t))
		if err != nil {
			t.Fatal(err)
		}
		a := attempt(r)
		checkCost(t, f.name, r, a)
		a.DisablePromptCache = false
		checkCost(t, f.name, r, a)
	}
	for _, b := range repeated() {
		r, err := Decode(b.dialect, Input{Method: http.MethodPost, Path: b.path, Body: []byte(b.body(5000))}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		checkCost(t, b.name, r, attempt(r))
	}
}

// TestEmbeddingsCallTakesLittle: the call for the vectors of many texts takes
// its body once and a few KiB.
func TestEmbeddingsCallTakesLittle(t *testing.T) {
	list := slices.Repeat([]string{strings.Repeat("caf\u00e9\n", 1000)}, maxEmbeddingTexts)
	for _, to := range targets() {
		if embeds(to.dialect) != nil {
			continue
		}
		var c *Call
		var err error
		took := allocated(func() {
			c, err = EmbeddingsCall(Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model}, list, 256)
		})
		if err != nil {
			t.Fatal(err)
		}
		if took > int64(len(c.Body))+callBase {
			t.Errorf("%s: a body of %d bytes takes %d", to.dialect, len(c.Body), took)
		}
		checkMemory(t, "embeddings of "+string(to.dialect), func() func(m Memory) error {
			return func(m Memory) error {
				_, err := EmbeddingsCall(Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model, Memory: m}, list, 256)
				return err
			}
		})
	}
}

// TestReadTakesWhatItSays: a read takes the memory that it counts beside the
// frame and no more, whatever the frame holds, so it stays within
// AnswerOptions.MaxCost.
func TestReadTakesWhatItSays(t *testing.T) {
	type frame struct {
		name    string
		format  Format
		framing Framing
		frame   []byte
	}
	var all []frame
	for _, f := range answerFixtures() {
		for i, p := range frames(t, f.framing(), f.body(t)) {
			all = append(all, frame{f.file + ", frame " + strconv.Itoa(i), f.format(), f.framing(), slices.Clone(p)})
		}
	}
	for _, c := range longAnswers(5000) {
		all = append(all, frame{"long, " + c.name, c.format, FramingNone, c.body})
	}
	const n = 1 << 20
	chat, converse := streamOf(v1alpha1.AIDialectOpenAI, APIChat), streamOf(v1alpha1.AIDialectBedrock, APIConverse)
	long := strings.Repeat("a \xff\\u00e9", n/9)
	delta := func(text string) string {
		return `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`
	}
	var many []string
	for i := range 2000 {
		many = append(many, "h"+strconv.Itoa(i), "v")
	}
	all = append(all,
		frame{"many data lines", chat, FramingSSE, []byte("data: {\"choices\":[\n" + strings.Repeat("data: {},\n", n/10) + "data: {}]}\n\n")},
		frame{"many empty data lines", chat, FramingSSE, []byte("data: {\n" + strings.Repeat("data\n", n/5) + "data: }\n\n")},
		frame{"many other lines", chat, FramingSSE, []byte(strings.Repeat("event: x\n: y\n", n/12) + "data: {}\n\n")},
		frame{"a long name of an event", chat, FramingSSE, []byte("event: " + long + "\ndata: {}\n\n")},
		frame{"an event without data", chat, FramingSSE, []byte(": " + long + "\n\n")},
		frame{"a text with broken characters", chat, FramingSSE, []byte(`data: {"choices":[{"delta":{"content":"` + long + "\"}}]}\n\n")},
		frame{"an error that is no JSON", chat, FramingSSE, []byte("event: error\ndata: " + long + "\n\n")},
		frame{"many digits", chat, FramingSSE, []byte(`data: {"a":[` + strings.Repeat("1,", n/2) + "1]}\n\n")},
		frame{"many texts", chat, FramingSSE, []byte(`data: {"a":[` + strings.Repeat(`"a b",`, n/6) + "1]}\n\n")},
		frame{"many calls", chat, FramingSSE, []byte(`data: {"choices":[{"delta":{"tool_calls":[` + strings.Repeat(`{"index":0,"function":{"arguments":"{"}},`, n/40) + "{}]}}]}\n\n")},
		frame{"many log probabilities", chat, FramingSSE, []byte(`data: {"choices":[` + strings.Repeat(`{"logprobs":{"content":[]}},`, n/28) + "{}]}\n\n")},
		frame{"many stored IDs", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, []byte(`data: {"type":"response.completed","response":{"id":"r","output":[` + strings.Repeat(`{"type":"reasoning","id":"a"},`, n/30) + "{}]}}\n\n")},
		frame{"stored IDs in many data lines", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, []byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"output\":[\n" + strings.Repeat("data:{\"type\":\"reasoning\",\"id\":\"a\"},\n", n/35) + "data: {}]}}\n\n")},
		frame{"many pieces of arguments", streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, []byte(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[` + strings.Repeat(`{"jsonPath":"$.a","stringValue":"b"},`, n/40) + `{}]}}]}}]}` + "\n\n")},
		frame{"many paths of arguments", streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, []byte(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[` + numbered(n/40, func(i string) string { return `{"jsonPath":"$.a` + i + `","stringValue":"b"},` }) + `{}]}}]}}]}` + "\n\n")},
		frame{"many pieces of arguments in a document", Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpGenerate}, FramingNone, []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[` + numbered(n/40, func(i string) string { return `{"jsonPath":"$.a` + i + `","stringValue":"b"},` }) + `{}]}}]}}]}`)},
		frame{"many headers", converse, FramingEvents, []byte(awsMessage(t, `{"message":"slow down"}`, append(many, ":message-type", "exception", ":exception-type", "throttlingException")...))},
		frame{"a long chunk", invokeStream(), FramingEvents, frameOf(t, FramingEvents, chunkOf(delta(strings.Repeat("a b ", n/4))))},
		frame{"a chunk with broken characters", invokeStream(), FramingEvents, frameOf(t, FramingEvents, chunkOf(delta(long)))},
		frame{"a chunk whose text has escapes", invokeStream(), FramingEvents, frameOf(t, FramingEvents, strings.ReplaceAll(chunkOf(delta(strings.Repeat("?~", n/2))), "/", `\/`))},
		frame{"a chunk with stored IDs", invokeStream(), FramingEvents, frameOf(t, FramingEvents, chunkOf(`{"type":"message_start","message":{"id":"m","container":{"id":"c"},"content":[{"type":"text","text":"`+strings.Repeat("a b ", n/4)+`"}]}}`))},
		frame{"a chunk with much padding", invokeStream(), FramingEvents, frameOf(t, FramingEvents, `chunk {"p":"`+strings.Repeat("abc", n/3)+`","bytes":"eyJ0eXBlIjoicGluZyJ9"}`)},
		frame{"a chunk with many members", invokeStream(), FramingEvents, frameOf(t, FramingEvents, `chunk {"a":[`+strings.Repeat("1,", n/2)+`1],"bytes":"eyJ0eXBlIjoicGluZyJ9"}`)},
		frame{"a long error in a header", converse, FramingEvents, []byte(awsMessage(t, long, ":message-type", "error", ":error-code", "x", ":error-message", strings.Repeat("a\xff", 1<<14)))},
	)
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			_, cost, err := readCounted(t, NewReader(c.format, c.framing, AnswerOptions{Tag: tagOf}), c.frame)
			if err != nil {
				t.Fatal(err)
			}
			if cost < 2 {
				return
			}
			read := func(limit int64) error {
				_, err := NewReader(c.format, c.framing, AnswerOptions{Tag: tagOf, MaxCost: limit}).Read(c.frame)
				return err
			}
			if err = read(cost); err != nil {
				t.Errorf("with a budget of what it takes: %v", err)
			}
			if err = read(cost - 1); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("with a budget of one byte less: %v, want %v", err, jsonval.ErrTooLarge)
			}
		})
	}
}

// TestEventCostOfLongFrames: what the events of a frame say that they hold beside it is
// all that they do, with the event of the provider that Output reads where a Translator
// has made them, and not more than twice that. A caller keeps the events of a frame
// until the client has got them.
func TestEventCostOfLongFrames(t *testing.T) {
	// holds checks the events that read returns for frame.
	holds := func(t *testing.T, frame []byte, read func() ([]*Event, error)) {
		t.Helper()
		// Others in the process take memory too, so the least of a few measurements
		// counts.
		held, said := int64(math.MaxInt64), int64(0)
		for tries := 0; held > said && tries < 5; tries++ {
			said = 0
			held = min(held, allocs.Held(func() any {
				events, err := read()
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					if said += e.Cost(); len(e.framed.frame) > 0 && &e.framed.frame[0] != &frame[0] {
						said += taken(int64(cap(e.framed.frame)))
					}
				}
				said += 16 * int64(cap(events))
				return events
			}))
		}
		if held > said || said > 2*held+fewKiB {
			t.Errorf("the events of a frame of %d bytes hold %d and say %d", len(frame), held, said)
		}
	}
	for _, c := range longReplies(maxEntries / 2) {
		t.Run(c.name, func(t *testing.T) {
			for i, p := range c.frames {
				frame := frameOf(t, c.framing, p)
				holds(t, frame, func() ([]*Event, error) {
					e, err := NewReader(c.format, c.framing, options().AnswerOptions).Read(frame)
					return []*Event{e}, err
				})
				holds(t, frame, func() ([]*Event, error) {
					tr := NewTranslator(c.format, c.framing, options())
					for _, before := range c.frames[:i] {
						if _, err := tr.Read(frameOf(t, c.framing, before)); err != nil {
							return nil, err
						}
					}
					return tr.Read(frame)
				})
			}
		})
	}
	const n = 1 << 18
	chat, many := streamOf(v1alpha1.AIDialectOpenAI, APIChat), strings.Repeat("a", 32)
	for name, frame := range map[string]string{
		"a comment":                  ": " + many + "\n\n",
		"a long name of an event":    "event: " + strings.Repeat(many, n/32) + "\n\n",
		"many data lines":            "data: {\"choices\":[\n" + strings.Repeat("data: {},\n", n/10) + "data: {}]}\n\n",
		"many empty data lines":      "data: {\n" + strings.Repeat("data\n", n/5) + "data: }\n\n",
		"many lines behind the end":  "data: [DONE]\n" + strings.Repeat("data: \n", n/7) + "\n",
		"a text of broken character": `data: {"choices":[{"delta":{"content":"` + strings.Repeat("a \xff", n/3) + "\"}}]}\n\n",
		"an error that is no JSON":   "event: error\ndata: " + strings.Repeat("a \xff", n/3) + "\n\n",
		"many calls":                 `data: {"choices":[{"delta":{"tool_calls":[` + strings.Repeat(`{"index":0,"function":{"arguments":"{"}},`, n/40) + "{}]}}]}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			holds(t, []byte(frame), func() ([]*Event, error) {
				e, err := NewReader(chat, FramingSSE, AnswerOptions{}).Read([]byte(frame))
				return []*Event{e}, err
			})
		})
	}
	// The end of a stream ends every run of text that is open.
	t.Run("the end of many choices", func(t *testing.T) {
		done := frameOf(t, FramingSSE, "[DONE]")
		holds(t, done, func() ([]*Event, error) {
			r := NewReader(chat, FramingSSE, AnswerOptions{Runs: true})
			if _, err := r.Read(frameOf(t, FramingSSE, `{"choices":[`+strings.TrimSuffix(numbered(500, func(i string) string { return `{"index":` + i + `,"delta":{"content":"a"}},` }), ",")+`]}`)); err != nil {
				return nil, err
			}
			e, err := r.Read(done)
			return []*Event{e}, err
		})
	})
}

// TestReaderKeepsLittle: what a Reader keeps from one frame to the next is less
// than 1 MiB, also in the longest stream with the most open parts.
func TestReaderKeepsLittle(t *testing.T) {
	const most = 1 << 20
	for _, c := range openings() {
		framing := c.format.Framing("")
		read := func(r *Reader, payload string) bool {
			_, err := r.Read(frameOf(t, framing, payload))
			if err != nil && !errors.Is(err, jsonval.ErrTooLarge) {
				t.Fatal(err)
			}
			return err == nil
		}
		// The largest frame of which a Reader keeps the storage.
		values := `"added":[` + strings.Repeat("1,", keptBytes/jsonval.IndexEntryBytes-100) + "1]"
		large := strings.TrimSuffix(c.begin(0), "}") + "," + values + "}"
		if got := allocs.Held(func() any {
			r := NewReader(c.format, framing, AnswerOptions{})
			for i := 0; read(r, c.begin(i)); i++ {
				if i > 2*maxEntries {
					t.Fatal("the parts have no end")
				}
			}
			read(r, large)
			return r
		}); got > most {
			t.Errorf("%s: with open parts a Reader keeps %d bytes", c.name, got)
		}
		if got := allocs.Held(func() any {
			r := NewReader(c.format, framing, AnswerOptions{})
			for i := 1; i <= maxEntries; i++ {
				if !read(r, c.end(i)) {
					break
				}
			}
			return r
		}); got > most {
			t.Errorf("%s: with parts that ended ahead a Reader keeps %d bytes", c.name, got)
		}
		// A frame that takes much more than a Reader may keep.
		huge := strings.TrimSuffix(c.begin(0), "}") + `,"added":[` + strings.Repeat("1,", 1<<19) + "1]}"
		if got := allocs.Held(func() any {
			r := NewReader(c.format, framing, AnswerOptions{})
			read(r, huge)
			return r
		}); got > most {
			t.Errorf("%s: after a frame of 1 MiB a Reader keeps %d bytes", c.name, got)
		}
	}
}

// TestReaderKept: what a Reader says that it keeps between two frames is all that
// it does, from the first frame of a stream to the one with the most open parts,
// and not many times that.
func TestReaderKept(t *testing.T) {
	for _, c := range openings() {
		framing := c.format.Framing("")
		for _, parts := range []int{1, 10, 200, 2 * maxEntries} {
			for name, payload := range map[string]func(i int) string{"open": c.begin, "ended ahead": func(i int) string { return c.end(i + 1) }} {
				// Others in the process take memory too, such as the first checksum for
				// its table, so the least of a few measurements counts.
				got, said := int64(math.MaxInt64), int64(0)
				for tries := 0; got > said && tries < 5; tries++ {
					got = min(got, allocs.Held(func() any {
						r := NewReader(c.format, framing, AnswerOptions{})
						for i := range parts {
							if _, err := r.Read(frameOf(t, framing, payload(i))); err != nil {
								if !errors.Is(err, jsonval.ErrTooLarge) {
									t.Fatal(err)
								}
								break
							}
						}
						said = r.Kept()
						return r
					}))
				}
				if got > said || said > 4*max(got, 0)+64<<10 {
					t.Errorf("%s: with %d parts %s a Reader keeps %d bytes and says %d", c.name, parts, name, got, said)
				}
			}
		}
	}
}

// TestScannerTakesLittle: whatever the size of a body, a Scanner keeps less than
// 1 MiB of it, and takes no more than that once more to read what it has kept.
func TestScannerTakesLittle(t *testing.T) {
	const most = 1 << 20
	const n = 2 << 20
	responses := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	type body struct {
		name   string
		format Format
		body   []byte
	}
	var all []body
	for _, c := range longAnswers(20_000) {
		all = append(all, body{c.name, c.format, c.body})
	}
	for name, text := range map[string]string{
		"a text":           `{"id":"` + strings.Repeat("a", n),
		"a number":         `{"id":` + strings.Repeat("1", n),
		"arrays":           strings.Repeat("[", jsonval.MaxDepthLimit),
		"arrays in arrays": strings.Repeat("[[],", jsonval.MaxDepthLimit),
		"objects":          strings.Repeat(`{"output":`, jsonval.MaxDepthLimit),
		"long names":       strings.Repeat(`{"`+strings.Repeat("a", digestText)+`":`, jsonval.MaxDepthLimit),
		"long texts":       `{"a":[` + strings.Repeat(`"`+strings.Repeat("a", digestText)+`",`, n/digestText),
		"short texts":      `{"a":[` + strings.Repeat(`"",`, n/3),
		"many fields":      `{` + strings.Repeat(`"a":[1],`, n/8),
		"errors":           `{"error":[` + strings.Repeat(`"`+strings.Repeat("a b", 700)+`",`, n/2100),
		"errors in error":  `{"error":[` + strings.Repeat(`"a b",`, n/6),
		"a long item":      `{"output":[{"type":"message","content":[` + strings.Repeat(`{"type":"output_text"},`, n/23) + `{}]}]}`,
		"an item of texts": `{"output":[{"type":"message","content":[` + strings.Repeat(`"a b",`, n/6) + `{}]}]}`,
	} {
		all = append(all, body{name, responses, []byte(text)})
	}
	for _, c := range all {
		var s *Scanner
		kept := allocs.Held(func() any {
			s = NewScanner(c.format, AnswerOptions{Tag: tagOf})
			for at := 0; at < len(c.body); at += 1000 {
				piece := c.body[at:min(at+1000, len(c.body))]
				if took := allocated(func() { s.Feed(piece) }); took > most {
					t.Errorf("%s: 1000 bytes take %d", c.name, took)
				}
			}
			return s
		})
		if kept > most {
			t.Errorf("%s: of %d bytes a Scanner keeps %d", c.name, len(c.body), kept)
		}
		if took := allocated(func() { _ = s.Close() }); took > most {
			t.Errorf("%s: the end takes %d bytes", c.name, took)
		}
	}
}

// redactCounted makes a redaction and returns what it counts, and checks that it
// takes no more.
func redactCounted(tb testing.TB, redact func(b *budget) ([]byte, error)) (out []byte, cost int64) {
	tb.Helper()
	var b budget
	var err error
	if took := allocated(func() { out, err = redact(&b) }); took > b.cost+fewKiB {
		tb.Errorf("a redaction that makes %d bytes takes %d and counts %d", len(out), took, b.cost)
	}
	if err != nil {
		tb.Fatal(err)
	}
	return out, b.cost
}

// checkRedactionCost makes the redaction rs with redact, and checks that it
// counts what it takes, that this is no more than the new text and more bytes,
// and that it is what a budget of so much allows and one of a byte less does
// not.
func checkRedactionCost(t *testing.T, rs []Replacement, more int, redact func(rs []Replacement, b *budget) ([]byte, error)) {
	t.Helper()
	out, cost := redactCounted(t, func(b *budget) ([]byte, error) { return redact(rs, b) })
	if bound := int64(len(out)+more) + int64(len(out)+more)/64 + fewKiB; cost > bound {
		t.Errorf("a redaction that makes %d bytes needs %d, over %d", len(out), cost, bound)
	}
	if again, err := redact(rs, &budget{max: cost}); err != nil || !bytes.Equal(again, out) {
		t.Errorf("with a budget of what it takes: %d bytes, %v", len(again), err)
	}
	if again, err := redact(rs, &budget{max: cost - 1}); !errors.Is(err, jsonval.ErrTooLarge) || again != nil {
		t.Errorf("with a budget of one byte less: %d bytes, %v, want %v", len(again), err, jsonval.ErrTooLarge)
	}
}

// The most that Content.Redact says it needs for a replacement, and for a value
// that one goes over.
const (
	perReplacement = 200
	perValue       = 250
)

// TestRedactionTakesWhatItSays: a redaction of a request takes the memory that
// it counts and no more, whatever its matches go over, so it stays within its
// maxCost, and it needs no more than Redact says.
func TestRedactionTakesWhatItSays(t *testing.T) {
	const n = 1 << 20
	digits := strings.Repeat("1,", n/2) + "1"
	chat := func(messages string) string { return `{"model":"m","messages":[` + messages + `]}` }
	user := func(text string) string { return `{"role":"user","content":"` + text + `"}` }
	call := func(arguments string) string {
		return chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"` + arguments + `"}}]}`)
	}
	for _, c := range []struct {
		name, body string
		// match is what gives way, wherever it is, or "" for all of the last
		// text.
		match string
		// more is what Redact says that this needs beside the replacements
		// and the new body.
		more int
	}{
		{"a text without escapes", chat(user(strings.Repeat("a b ", n/4) + "secret")), "secret", 0},
		{"a text with escapes", chat(user(strings.Repeat(`a\n`, n/3) + "secret")), "secret", n},
		{"another text than the long one", chat(user(strings.Repeat(`a\n`, n/3)) + "," + user("secret")), "secret", 0},
		{"many texts", chat(strings.Repeat(user("secret")+",", n/40) + user("secret")), "secret", 0},
		{"many texts with escapes", chat(strings.Repeat(user(`\nsecret`)+",", n/40) + user(`\nsecret`)), "secret", n},
		{"many matches in one text", chat(user(strings.Repeat("secret ", n/7))), "secret", 0},
		{"all of a text", chat(user(strings.Repeat("a b ", n/4))), "", 0},
		{"arguments of numbers", call(`{\"a\":[` + digits + `],\"b\":\"secret\"}`), "secret", 2 * n},
		{"a number in arguments", call(`{\"a\":[` + digits + `,42]}`), "42", 2 * n},
		{"all numbers of arguments", call(`[` + digits + `]`), "", 2*n + perValue*n/2},
		{"all strings of arguments", call(`[` + strings.Repeat(`\"a\",`, n/6) + `1]`), "", 2*n + perValue*n/6},
		{"all of arguments with little to replace", call(`[` + strings.Repeat(`\"\",`, n/5) + `1]`), "", 2 * n},
		{"arguments that are no JSON", call(strings.Repeat(`secret\n`, n/8)), "secret", n},
		{"all strings of arguments that break", call(`[` + strings.Repeat(`\"a\",`, n/6) + `,`), "", n + perValue*n/6},
		{"all numbers of arguments that break", call(`[` + digits + `,,`), "", n + perValue*n/2},
		{"all strings of arguments that nest too deep for a scanner", call(strings.Repeat(`[`, jsonval.MaxDepthLimit+1) + strings.Repeat(`\"a\",`, n/6)), "", n + perValue*n/6},
		{
			"a name in a schema",
			`{"model":"m","messages":[` + saysHi + `],"tools":[{"type":"function","function":{"name":"f","parameters":{"secret":[` + digits + `]}}}]}`,
			"secret", 17 * n,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			last := len(r.Texts) - 1
			rs := []Replacement{{Text: last, To: len(r.TextBytes(nil, r.Texts[last])), With: "[gone]"}}
			if c.match != "" {
				rs = find(&r.Content, c.match, "[gone]")
			}
			if len(rs) == 0 {
				t.Fatal("there is no match")
			}
			checkRedactionCost(t, rs, c.more+perReplacement*len(rs), r.redact)
		})
	}
}

// TestRedactionOfAnAnswerTakesWhatItSays: a redaction of a frame takes the
// memory that it counts and no more, whatever is in the frame.
func TestRedactionOfAnAnswerTakesWhatItSays(t *testing.T) {
	const n = 1 << 19
	chat, converse := streamOf(v1alpha1.AIDialectOpenAI, APIChat), streamOf(v1alpha1.AIDialectBedrock, APIConverse)
	says := func(text string) string { return `{"choices":[{"index":0,"delta":{"content":"` + text + `"}}]}` }
	calls := func(piece string) string {
		return `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + piece + `"}}]}}]}`
	}
	exception := func(payload, sentence string) string {
		headers := []string{":message-type", "exception", ":exception-type", "throttlingException"}
		if sentence != "" {
			headers = append(headers, ":error-message", sentence)
		}
		return awsMessage(t, payload, headers...)
	}
	for _, c := range []struct {
		name    string
		format  Format
		framing Framing
		frame   string
		// match is what gives way, or "" for all of every text.
		match string
		// more is what Redact says that this needs beside the replacements
		// and twice the new frame.
		more int
	}{
		{"a text", chat, FramingSSE, "data: " + says(strings.Repeat("a b ", n/4)+"secret") + "\n\n", "secret", 0},
		{"many data lines", chat, FramingSSE, "data: {\"a\":[\n" + strings.Repeat("data: 1,\n", n/9) + "data: 1],\ndata: \"choices\":[{\"delta\":{\"content\":\"secret\"}}]}\n\n", "secret", 0},
		{"a line of NDJSON", streamOf(v1alpha1.AIDialectOllama, APIOllama), FramingLines, `{"response":"` + strings.Repeat(`a\n`, n/3) + "secret\"}\n", "secret", n},
		{"an element of an array", streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingArray, `,{"candidates":[{"content":{"parts":[{"text":"` + strings.Repeat("a b ", n/4) + `secret"}]}}]}`, "secret", 0},
		{"a message of AWS", converse, FramingEvents, awsMessage(t, `{"contentBlockIndex":0,"delta":{"text":"`+strings.Repeat("a b ", n/4)+`secret"}}`, ":message-type", "event", ":event-type", "contentBlockDelta"), "secret", 0},
		{"a chunk of InvokeModel", invokeStream(), FramingEvents, awsMessage(t, string(chunkPayload("abc", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+strings.Repeat("a b ", n/4)+`secret"}}`))), ":message-type", "event", ":event-type", "chunk"), "secret", n},
		{"a sentence in a header", converse, FramingEvents, exception(`{"message":"`+strings.Repeat("a b ", n/4)+`secret"}`, strings.Repeat("secret ", 9000)), "secret", 1 << 18},
		{"an error that is no JSON", chat, FramingSSE, "event: error\ndata: " + strings.Repeat("a \\ b ", n/6) + "secret\n\n", "secret", 4 * n},
		{"all of a piece of arguments", chat, FramingSSE, "data: " + calls(`[`+strings.Repeat("12,", n/3)+`1`) + "\n\n", "", n + perValue*n/3},
		{"all strings of a piece", chat, FramingSSE, "data: " + calls(`[`+strings.Repeat(`\"a\",`, n/6)+`\"a`) + "\n\n", "", n + perValue*n/6},
		{"a piece that is no JSON", chat, FramingSSE, "data: " + calls(strings.Repeat("secret ", n/7)) + "\n\n", "secret", n},
		{"many pieces that end in an escape", chat, FramingSSE, `data: {"choices":[{"delta":{"tool_calls":[` + strings.Repeat(`{"index":0,"function":{"arguments":"\"a\\\\"}},{"index":0,"function":{"arguments":"n\","}},`, n/90) + "{}]}}]}\n\n", "", n + perValue*n/45},
		{"many log probabilities", chat, FramingSSE, `data: {"choices":[{"delta":{"content":"secret"}},` + strings.Repeat(`{"logprobs":{"content":[]}},`, n/28) + "{}]}\n\n", "secret", 100 * n / 28},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, err := NewReader(c.format, c.framing, AnswerOptions{}).Read([]byte(c.frame))
			if err != nil {
				t.Fatal(err)
			}
			var rs []Replacement
			for i, text := range e.Texts {
				if s := e.TextBytes(nil, text); c.match == "" && len(s) > 0 {
					rs = append(rs, Replacement{Text: i, To: len(s), With: "[gone]"})
				}
			}
			if c.match != "" {
				rs = find(&e.Content, c.match, "[gone]")
			}
			if len(rs) == 0 {
				t.Fatal("there is no match")
			}
			out, err := e.Redact(rs, 0)
			if err != nil {
				t.Fatal(err)
			}
			checkRedactionCost(t, rs, c.more+perReplacement*len(rs)+len(out), e.redact)
		})
	}
}

// TestRedactionStopsAtItsBound: a match over the many values of a JSON text would
// make a redaction take a hundred times the body. With a bound it takes no more
// than that, and nothing comes back.
func TestRedactionStopsAtItsBound(t *testing.T) {
	const n = 1 << 20
	body := `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"[` + strings.Repeat("1,", n/2) + `1]"}}]}]}`
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	last := len(r.Texts) - 1
	rs := []Replacement{{Text: last, To: len(r.TextBytes(nil, r.Texts[last])), With: "[gone]"}}
	if _, cost := redactCounted(t, func(b *budget) ([]byte, error) { return r.redact(rs, b) }); cost < 100*n {
		t.Fatalf("without a bound the redaction needs %d bytes only", cost)
	}
	var out []byte
	took := allocated(func() { out, err = r.Redact(rs, 4*n) })
	if !errors.Is(err, jsonval.ErrTooLarge) || out != nil || took > 4*n+fewKiB {
		t.Errorf("with a bound of %d bytes: %d bytes, %v, and %d are taken", 4*n, len(out), err, took)
	}
}

// TestTranslatorTakesWhatItSays: a Translator takes the memory that it counts
// beside the frame and the document for the client, and no more, whatever the
// answer holds, so it stays within TranslatorOptions.MaxCost.
func TestTranslatorTakesWhatItSays(t *testing.T) {
	for _, c := range append(shortReplies(), longReplies(maxEntries/2)...) {
		t.Run(c.name, func(t *testing.T) {
			// The costs of the frames, and of the end.
			var costs []int64
			tr := NewTranslator(c.format, c.framing, options())
			frames := make([][]byte, len(c.frames)+1)
			for i, p := range c.frames {
				frames[i] = frameOf(t, c.framing, p)
			}
			for _, frame := range frames {
				_, cost, err := translateCounted(t, tr, frame)
				if err != nil {
					t.Fatal(err)
				}
				costs = append(costs, cost)
			}
			// run gives the frames a budget, and returns the first error.
			run := func(limit int64) error {
				o := options()
				o.MaxCost = limit
				tr := NewTranslator(c.format, c.framing, o)
				for _, frame := range frames[:len(c.frames)] {
					if _, err := tr.Read(frame); err != nil {
						return err
					}
				}
				_, err := tr.Close()
				return err
			}
			most := slices.Max(costs)
			if err := run(most); err != nil {
				t.Errorf("with a budget of what it takes: %v", err)
			}
			if err := run(most - 1); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("with a budget of one byte less: %v, want %v", err, jsonval.ErrTooLarge)
			}
		})
	}
}

// TestTranslatorMaxBody: what the client gets for a document stays within
// TranslatorOptions.MaxBody, all chunks of it together, and one byte more is the
// error that says the limit.
func TestTranslatorMaxBody(t *testing.T) {
	for _, a := range answers() {
		clients := askings(t, a.dialect, false)
		// The events of Responses say each text several times, and have a bound of their own.
		clients = append(clients, askings(t, a.dialect, true)[0])
		for _, c := range clients {
			f, stream := c.format, c.format.Stream
			size := int64(0)
			events, _ := translation(t, f, FramingNone, c.o, a.document)
			for _, e := range events {
				size += int64(len(e.framed.frame))
			}
			o := c.o
			o.MaxBody = size
			if again, _ := translation(t, f, FramingNone, o, a.document); len(again) != len(events) {
				t.Errorf("%s for %s, stream %v: with a limit of %d bytes the client gets %d events, want %d", a.dialect, c.name, stream, size, len(again), len(events))
			}
			for limit := size - 1; limit > 0; limit -= 1 + size/20 {
				o.MaxBody = limit
				tr := NewTranslator(f, FramingNone, o)
				events, err := tr.Read([]byte(a.document))
				var tooLarge *SizeError
				if !errors.As(err, &tooLarge) || tooLarge.Limit != limit || !errors.Is(err, jsonval.ErrTooLarge) || events != nil {
					t.Errorf("%s for %s, stream %v: with a limit of %d bytes: %d events, %v", a.dialect, c.name, stream, limit, len(events), err)
				}
				if tr.size > limit {
					t.Errorf("%s for %s, stream %v: with a limit of %d bytes %d are written", a.dialect, c.name, stream, limit, tr.size)
				}
				if events, err = tr.Close(); len(events) > 0 || err != nil {
					t.Errorf("%s for %s, stream %v: behind that the client gets %d events, %v", a.dialect, c.name, stream, len(events), err)
				}
			}
		}
	}
	// The limit is not for the frames of a stream, which MaxCost bounds, nor for the events
	// of Responses, whatever they are made of.
	a := answers()[0]
	for i, c := range askings(t, a.dialect, true) {
		c.o.MaxBody = 1
		if events, _ := translation(t, c.format, FramingSSE, c.o, a.stream...); len(events) == 0 {
			t.Errorf("a stream for %s has no events", c.name)
		}
		if i == 0 {
			continue
		}
		if events, _ := translation(t, c.format, FramingNone, c.o, a.document); len(events) == 0 {
			t.Errorf("a document as a stream for %s has no events", c.name)
		}
	}
}

// TestTranslatorKeepsLittle: what a Translator keeps from one frame to the next is
// less than 2 MiB, also in the longest stream with the most calls that are open.
func TestTranslatorKeepsLittle(t *testing.T) {
	f := answerOf(v1alpha1.AIDialectMistral, true)
	long := `"added":[` + strings.Repeat("1,", keptBytes/jsonval.IndexEntryBytes-100) + "1]"
	if got := allocs.Held(func() any {
		tr := NewTranslator(f, FramingSSE, options())
		for i := range maxEntries {
			calls := `"tool_calls":[{"index":` + strconv.Itoa(i) + `,"id":"c","function":{"name":"f","arguments":"{"}}]`
			if _, err := tr.Read(frameOf(t, FramingSSE, `{`+long+`,"choices":[{"delta":{"content":"`+strings.Repeat(`\n`, 1000)+`",`+calls+`}}]}`)); err != nil {
				t.Fatal(err)
			}
		}
		if len(tr.calls) != maxEntries {
			t.Errorf("a Translator keeps %d calls apart, want %d", len(tr.calls), maxEntries)
		}
		return tr
	}); got > 2<<20 {
		t.Errorf("a Translator keeps %d bytes", got)
	}
	if got := allocs.Held(func() any {
		tr := NewTranslator(f, FramingSSE, options())
		if _, err := tr.Read(frameOf(t, FramingSSE, `{"added":[`+strings.Repeat("1,", 1<<20)+`1],"choices":[{"delta":{"content":"a"}}]}`)); err != nil {
			t.Fatal(err)
		}
		return tr
	}); got > 2<<20 {
		t.Errorf("after a frame of 2 MiB a Translator keeps %d bytes", got)
	}
}
