// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// blocks is a body that repeats one block.
type blocks struct {
	name    string
	dialect v1alpha1.AIDialect
	path    string
	// before and after enclose the blocks, bad is one that is refused.
	before, block, after, bad string
	// field is the path of the stored ID of the block at position 1, if a
	// block names one.
	field string
}

// body returns the body with n blocks.
func (b blocks) body(n int, first ...string) string {
	return b.before + strings.Join(append(first, slices.Repeat([]string{b.block}, n)...), ",") + b.after
}

// repeated returns bodies whose blocks sit in every list that a decoder
// reads: messages, content, tools, and stored state at any depth.
func repeated() []blocks {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama

		chat     = "/v1/chat/completions"
		messages = "/v1/messages"
		generate = "/v1beta/models/m:generateContent"
		converse = "/model/m/converse"
	)
	return []blocks{
		{
			"Chat Completions content", openai, chat,
			`{"model":"m","messages":[{"role":"user","content":[`, `{"type":"file","file":{"file_id":"a"}}`, `]}]}`,
			`{"type":"text","Text":"x"}`, "messages[0].content[1].file.file_id",
		},
		{
			"Chat Completions messages", openai, chat,
			`{"model":"m","messages":[`, `{"role":"assistant","audio":{"id":"a"}}`, `]}`,
			`{"role":"user","Content":"x"}`, "messages[1].audio.id",
		},
		{
			"Chat Completions tools", mistral, chat,
			`{"model":"m","tools":[`, `{"type":"document_library","library_ids":["a"]}`, `]}`,
			`{"Type":"x"}`, "tools[1].library_ids[0]",
		},
		{
			"embeddings", openai, "/v1/embeddings",
			`{"model":"m","input":[`, `"text"`, `]}`, `{}`, "",
		},
		{
			"Responses items", openai, "/v1/responses",
			`{"model":"m","input":[`, `{"type":"item_reference","id":"a"}`, `]}`,
			`{"type":"message","Role":"user"}`, "input[1].id",
		},
		{
			"Responses content", openai, "/v1/responses",
			`{"model":"m","input":[{"role":"user","content":[`, `{"type":"input_file","file_id":"a"}`, `]}]}`,
			`{"type":"input_text","Text":"x"}`, "input[0].content[1].file_id",
		},
		{
			"Responses tools", openai, "/v1/responses",
			`{"model":"m","tools":[`, `{"type":"file_search","vector_store_ids":["a"]}`, `]}`,
			`7`, "tools[1].vector_store_ids[0]",
		},
		{
			"Responses state of an unknown item", openai, "/v1/responses",
			`{"model":"m","input":[{"type":"new_call","list":[`, `{"file_id":"a"}`, `]}]}`,
			`{"container_id":"` + strings.Repeat("x", 4<<10) + `"}`, "input[0].list[1].file_id",
		},
		{
			"Anthropic Messages content", anthropic, messages,
			`{"model":"m","messages":[{"role":"user","content":[`, `{"type":"image","source":{"type":"file","file_id":"a"}}`, `]}]}`,
			`{"type":"text","Text":"x"}`, "messages[0].content[1].source.file_id",
		},
		{
			"Anthropic Messages messages", anthropic, messages,
			`{"model":"m","messages":[`, `{"role":"user","content":[{"type":"container_upload","file_id":"a"}]}`, `]}`,
			`{"role":"user","Content":"x"}`, "messages[1].content[0].file_id",
		},
		{
			"Anthropic Messages skills", anthropic, messages,
			`{"model":"m","container":{"skills":[`, `{"type":"custom","skill_id":"a"}`, `]}}`,
			`7`, "container.skills[1].skill_id",
		},
		{
			"Anthropic Messages tools", anthropic, messages,
			`{"model":"m","tools":[`, `{"name":"f","input_schema":{},"cache_control":{"type":"ephemeral"}}`, `]}`,
			`{"Name":"f"}`, "",
		},
		{
			"Gemini parts", gemini, generate,
			`{"contents":[{"parts":[`, `{"fileData":{"fileUri":"files/a"}}`, `]}]}`,
			`{"Text":"x"}`, "contents[0].parts[1].fileData.fileUri",
		},
		{
			"Gemini pieces of arguments", gemini, generate,
			`{"contents":[{"parts":[{"functionCall":{"partialArgs":[`, `{"jsonPath":"$.a","stringValue":"b c","willContinue":true}`, `]}}]}]}`,
			`{"StringValue":"x"}`, "",
		},
		{
			"Gemini calls that go on", gemini, generate,
			`{"contents":[{"parts":[`, `{"functionCall":{"partialArgs":[{"jsonPath":"$.a","stringValue":"b"}],"willContinue":true}}`, `]}]}`,
			`{"functionCall":{"WillContinue":true}}`, "",
		},
		{
			"Gemini tools", gemini, generate,
			`{"tools":[`, `{"fileSearch":{"fileSearchStoreNames":["a"]}}`, `]}`,
			`{"FileSearch":{}}`, "tools[1].fileSearch.fileSearchStoreNames[0]",
		},
		{
			"Bedrock Converse content", bedrock, converse,
			`{"messages":[{"role":"user","content":[`, `{"image":{"source":{"s3Location":{"uri":"a"}}}}`, `]}]}`,
			`{"Text":"x"}`, "messages[0].content[1].image.source.s3Location.uri",
		},
		{
			"Bedrock Converse tools", bedrock, converse,
			`{"toolConfig":{"tools":[`, `{"cachePoint":{"type":"default"}}`, `]}}`,
			`{"ToolSpec":{}}`, "",
		},
		{
			"Bedrock Converse betas", bedrock, converse,
			`{"additionalModelRequestFields":{"anthropic_beta":[`, `"beta"`, `]}}`,
			`"` + strings.Repeat("x", 4<<10) + `"`, "",
		},
		{
			"Ollama messages", ollama, "/api/chat",
			`{"model":"m","messages":[`, `{"role":"user","content":"x","images":["a"]}`, `]}`,
			`{"role":"user","Images":[]}`, "",
		},
	}
}

// work decodes a body under a budget for what the decode holds beside the
// index, 0 for none, and returns the number of values it walked over.
func work(t *testing.T, b blocks, body string, budget int64) (int64, *Request, error) {
	t.Helper()
	e, err := Match(b.dialect, "POST", b.path)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDecoder(e, false, Input{Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if budget > 0 {
		d.max = d.cost + budget
	}
	r, err := d.request()
	return d.x.Visits(), r, err
}

// TestDecodeIsLinear: twice the blocks cost at most twice the work, in
// messages, content, tools and stored state alike, so no body a client
// sends costs more than its size.
func TestDecodeIsLinear(t *testing.T) {
	const n = 1000
	for _, b := range repeated() {
		t.Run(b.name, func(t *testing.T) {
			once, r, err := work(t, b, b.body(n), 0)
			if err != nil {
				t.Fatal(err)
			}
			twice, _, err := work(t, b, b.body(2*n), 0)
			if err != nil {
				t.Fatal(err)
			}
			if twice > 2*once {
				t.Errorf("%d blocks take %d steps, %d blocks %d", n, once, 2*n, twice)
			}
			if b.field == "" {
				return
			}
			if len(r.StoredIDs) != n {
				t.Fatalf("%d stored IDs in %d blocks", len(r.StoredIDs), n)
			}
			if got := r.Field(r.StoredIDs[1].Value); got != b.field {
				t.Errorf("the second stored ID sits at %q, want %q", got, b.field)
			}
		})
	}
}

// TestDecodeStopsAtItsFirstFailure: once a body is refused or over its
// memory budget, nothing more of it is read, however long it goes on.
func TestDecodeStopsAtItsFirstFailure(t *testing.T) {
	const n = 1000
	for _, b := range repeated() {
		t.Run(b.name, func(t *testing.T) {
			check := func(name string, budget int64, wrong func(error) bool, first ...string) {
				t.Helper()
				once, _, err := work(t, b, b.body(n, first...), budget)
				if wrong(err) {
					t.Fatalf("%s: %v", name, err)
				}
				twice, _, _ := work(t, b, b.body(2*n, first...), budget)
				if once != twice {
					t.Errorf("%s: %d steps with %d blocks after it, %d with %d", name, once, n, twice, 2*n)
				}
			}
			tooLarge := func(err error) bool { return !errors.Is(err, jsonval.ErrTooLarge) }
			check("budget", 10*partSize, tooLarge)
			if len(b.bad) > 4<<10 {
				// The block is no refusal but spends the budget by itself.
				check("budget of one block", 2<<10, tooLarge, b.bad)
				return
			}
			check("refusal", 0, func(err error) bool {
				var r *Refusal
				return !errors.As(err, &r)
			}, b.bad)
		})
	}
}

// TestEditIsLinear: removing twice the markers looks at no more than twice
// the bytes, also where wide gaps separate them and where markers and
// other blocks alternate.
func TestEditIsLinear(t *testing.T) {
	const marker = `{"cachePoint":{"type":"default"}}`
	for name, block := range map[string]string{
		"neighbors":   marker,
		"wide gaps":   strings.Repeat(" \n", 50) + marker + strings.Repeat("\t", 100),
		"alternating": marker + `, {"text":"x"} `,
	} {
		t.Run(name, func(t *testing.T) {
			looked := func(n int) int {
				body := `{"system":[` + strings.Join(slices.Repeat([]string{block}, n), ",") + `]}`
				r, err := Decode(v1alpha1.AIDialectBedrock, Input{Method: "POST", Path: "/model/m/converse", Body: []byte(body)}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				if r.CacheMarkers != n {
					t.Fatalf("%d markers, want %d", r.CacheMarkers, n)
				}
				e := newEditor(r.Body, r.top, 0, 0)
				for _, m := range r.markers {
					e.remove(m)
				}
				out, err := e.bytes(0, nil)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(out), "cachePoint") || !strictJSON(string(out)) {
					t.Fatalf("%d markers leave %.200s", n, out)
				}
				return e.looked
			}
			once := looked(1000)
			twice := looked(2000)
			if twice > 2*once+2 {
				t.Errorf("1000 markers take %d bytes, 2000 markers %d", once, twice)
			}
		})
	}
}

// strictJSON reports whether text is strict JSON.
func strictJSON(text string) bool {
	return jsonval.Validate([]byte(text), jsonval.ScanOptions{}) == nil
}

// TestPiecesCopyOnlyAroundEscapes: the text before an escape comes in one
// piece that is the body itself, however long it is, so a text is never
// read twice for the one escape at its end.
func TestPiecesCopyOnlyAroundEscapes(t *testing.T) {
	const long = 10 * pieceBytes
	want := strings.Repeat("a", long) + "\n" + strings.Repeat("b", long)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.ReplaceAll(want, "\n", `\n`) + `"}]}`)
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: "/v1/chat/completions", Body: body}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var text []byte
	copied, pieces := 0, 0
	for piece, end := range r.Pieces() {
		// A piece of the body has the rest of the body as its capacity.
		if at := cap(body) - cap(piece); at < 0 || at >= len(body) || &body[at] != &piece[0] {
			copied += len(piece)
		}
		text = append(text, piece...)
		pieces++
		if end != (len(text) == len(want)) {
			t.Errorf("piece %d says end %v after %d bytes", pieces, end, len(text))
		}
	}
	if string(text) != want {
		t.Errorf("the pieces make %d bytes, want %d", len(text), len(want))
	}
	if copied > pieceBytes || pieces != 3 {
		t.Errorf("%d pieces with %d copied bytes, want 3 with at most %d", pieces, copied, pieceBytes)
	}
}

// asked returns bodies of the façade whose blocks sit in every list that a
// translation reads or writes.
func asked() []blocks {
	const (
		openai  = v1alpha1.AIDialectOpenAI
		chat    = "/v1/chat/completions"
		said    = `{"model":"m","messages":[`
		hi      = `{"role":"user","content":"Hi"}`
		offered = `,"tools":[{"type":"function","function":{"name":"f"}}]`
		call    = `{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":[1]}"}}`
	)
	return append(askedItems(), []blocks{
		{name: "messages", path: chat, before: said, block: hi, after: `]}`},
		{name: "messages of two speakers", path: chat, before: said, block: hi + `,{"role":"assistant","content":"Hello"}`, after: `]}`},
		{name: "messages of nothing", path: chat, before: said + hi + ",", block: `{"role":"user"}`, after: `]}`},
		{name: "instructions", path: chat, before: said + hi + ",", block: `{"role":"system","content":"Be kind."}`, after: `]}`},
		{name: "texts", path: chat, before: said + `{"role":"user","content":[`, block: `{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}`, after: `]}]}`},
		{name: "images", path: chat, before: said + `{"role":"user","content":[`, block: `{"type":"image_url","image_url":{"url":"data:image/png;base64,aa"}}`, after: `]}]}`},
		{name: "files", path: chat, before: said + `{"role":"user","content":[{"type":"text","text":"Hi"},`, block: `{"type":"file","file":{"file_data":"data:text/plain;base64,aGk="}}`, after: `]}]}`},
		{name: "calls", path: chat, before: said + hi + `,{"role":"assistant","tool_calls":[`, block: call, after: `]}]` + offered + `}`},
		{name: "calls and results", path: chat, before: said + hi + ",", block: `{"role":"assistant","tool_calls":[` + call + `]},{"role":"tool","tool_call_id":"c","content":"x"}`, after: `]` + offered + `}`},
		{name: "calls and results without an ID", path: chat, before: said + hi + ",", block: `{"role":"assistant","function_call":{"name":"f"}},{"role":"function","name":"f","content":"x"}`, after: `]` + offered + `}`},
		{name: "texts of a result", path: chat, before: said + hi + `,{"role":"assistant","tool_calls":[` + call + `]},{"role":"tool","tool_call_id":"c","content":[`, block: `{"type":"text","text":"x"}`, after: `]}]` + offered + `}`},
		{name: "tools", path: chat, before: said + hi + `],"tools":[`, block: `{"type":"function","function":{"name":"f","description":"Does it","parameters":{"properties":{}}}}`, after: `]}`},
		{name: "allowed tools", path: chat, before: said + hi + `]` + offered + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[`, block: `{"type":"function","function":{"name":"f"}}`, after: `]}}}`},
		{name: "stop sequences", path: chat, before: said + hi + `],"stop":[`, block: `"END"`, after: `]}`},
		{name: "schema", path: chat, before: said + hi + `],"response_format":{"type":"json_schema","json_schema":{"name":"n","description":"d","schema":{"oneOf":[`, block: `{"type":"string"}`, after: `]}}}}`},
		{name: "texts to embed", path: "/v1/embeddings", before: `{"model":"m","input":[`, block: `"Hi"`, after: `]}`},
	}...)
}

// steps are the values of a request that a translation walks over: to read it,
// to find out how large the body is that comes of it, and to write that. For
// embeddings count has the steps of both.
type steps struct{ read, count, write int64 }

// encode translates the body of a façade request for the dialect of to, whose
// body may have limit bytes, or any number of them where that is 0. It returns
// the steps that it takes, and the length of the body if there is one.
func encode(t *testing.T, path, body string, to target, limit int64) (s steps, size int, err error) {
	t.Helper()
	r, err := DecodeFacade(Input{Method: "POST", Path: path, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	most := int64(1000)
	a := Attempt{Model: to.model, OutputCap: &most, MaxBody: limit}
	e := translated(Endpoint{Dialect: to.dialect, Operation: r.Operation})
	f, err := newForm(r, e, a)
	if err != nil {
		t.Fatal(err)
	}
	if r.Operation == OpEmbed {
		v := f.embeddings()
		if s.read = f.x.Visits(); f.err != nil {
			return s, 0, f.err
		}
		var c Call
		err = v.call(e, a, &c)
		s.count = f.x.Visits() - s.read
		return s, len(c.Body), err
	}
	f.read(r.size)
	if s.read = f.x.Visits(); f.err != nil {
		return s, 0, f.err
	}
	w := writer{counts: true, limit: limit}
	f.write(&w)
	if s.count = f.x.Visits() - s.read; w.err != nil {
		return s, 0, w.err
	}
	w = writer{}
	f.write(&w)
	s.write = f.x.Visits() - s.read - s.count
	return s, len(w.buf), w.err
}

// TestTranslationIsLinear: twice the blocks cost at most twice the work and
// make at most twice the body, in every list of a request and for every
// dialect.
func TestTranslationIsLinear(t *testing.T) {
	const n = 1000
	for _, b := range asked() {
		for _, to := range targets()[1:] {
			t.Run(b.name+"/"+string(to.dialect), func(t *testing.T) {
				once, short, err := encode(t, b.path, b.body(n), to, 0)
				if err != nil {
					t.Skip(err)
				}
				twice, long, err := encode(t, b.path, b.body(2*n), to, 0)
				if err != nil {
					t.Fatal(err)
				}
				// The numbers of documents have more digits.
				if twice.read > 2*once.read || twice.count > 2*once.count || twice.write > 2*once.write || long > 2*short+2*n {
					t.Errorf("%d blocks take %+v steps and make %d bytes, %d blocks %+v and %d", n, once, short, 2*n, twice, long)
				}
			})
		}
	}
}

// TestTranslationStopsAtItsFirstFailure: once a request is refused, or its body
// is over the limit, nothing more is read or written, however long it goes on.
func TestTranslationStopsAtItsFirstFailure(t *testing.T) {
	const (
		n = 1000
		// The first is refused where it is read, and the second once its
		// arguments are written. The others are the same in the Responses API.
		noCall     = `{"role":"tool","tool_call_id":"x","content":"y"}`
		noJSON     = `{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":"[]"}}]}`
		noCallItem = `{"type":"function_call_output","call_id":"x","output":"y"}`
		noJSONItem = `{"type":"function_call","call_id":"x","name":"f","arguments":"[]"}`
	)
	refused := func(err error) bool {
		var refusal *Refusal
		return errors.As(err, &refusal)
	}
	for _, b := range asked() {
		for _, to := range targets()[1:] {
			t.Run(b.name+"/"+string(to.dialect), func(t *testing.T) {
				_, size, err := encode(t, b.path, b.body(n), to, 0)
				if err != nil {
					t.Skip(err)
				}
				if size > n {
					once, _, err := encode(t, b.path, b.body(n), to, 500)
					if !errors.Is(err, jsonval.ErrTooLarge) || refused(err) {
						t.Fatalf("a body over its limit: %v", err)
					}
					if twice, _, _ := encode(t, b.path, b.body(2*n), to, 500); once.count != twice.count || once.write+twice.write > 0 {
						t.Errorf("a body over its limit: %+v steps with %d blocks, %+v with %d", once, n, twice, 2*n)
					}
				}
				noCall, noJSON := noCall, noJSON
				switch {
				case strings.HasSuffix(b.before, `"messages":[`):
				case strings.HasSuffix(b.before, `"input":[`) && b.path == responsesPath:
					noCall, noJSON = noCallItem, noJSONItem
				default:
					return
				}
				once, _, err := encode(t, b.path, b.body(n, noCall), to, 0)
				if !refused(err) {
					t.Fatalf("a result of no call: %v", err)
				}
				if twice, _, _ := encode(t, b.path, b.body(2*n, noCall), to, 0); once != twice || once.count+once.write > 0 {
					t.Errorf("a result of no call: %+v steps with %d blocks after it, %+v with %d", once, n, twice, 2*n)
				}
				once, _, err = encode(t, b.path, b.body(n, noJSON), to, 0)
				if !refused(err) {
					t.Fatalf("arguments that are no object: %v", err)
				}
				if twice, _, _ := encode(t, b.path, b.body(2*n, noJSON), to, 0); once.write != twice.write {
					t.Errorf("arguments that are no object: %+v steps with %d blocks after them, %+v with %d", once, n, twice, 2*n)
				}
			})
		}
	}
}

// longReply is an answer with many parts that the client of the façade gets: a
// document, or the frames of a stream.
type longReply struct {
	name    string
	format  Format
	framing Framing
	frames  []string
}

// longReplies returns answers with n texts, calls or log probabilities, in every
// format that the façade translates.
func longReplies(n int) []longReply {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
	)
	many := func(part string) string { return strings.Repeat(part+",", n-1) + part }
	one := func(part string) string { return strings.TrimSuffix(part, ",") }
	list := func(part func(i string) string) string { return one(numbered(n, part)) }
	args := `{"a":[1,2,{"b":"c d"}],"e":"\u00e9 \"f\""}`
	inside := strings.ReplaceAll(strings.ReplaceAll(args, `\`, `\\`), `"`, `\"`)
	blocks := `{"content":[` + many(`{"type":"text","text":"a \"b\""}`) + `,` + many(`{"type":"tool_use","id":"t","name":"f","input":`+args+`}`) + `,` + many(`{"type":"tool_use","id":"t","name":"f"}`) + `],"stop_reason":"tool_use"}`
	parts := `{"candidates":[{"content":{"parts":[` + many(`{"text":"a \"b\""}`) + `,` + many(`{"functionCall":{"name":"f","args":`+args+`},"thoughtSignature":"c2ln"}`) + `]},"finishReason":"STOP",` +
		`"logprobsResult":{"chosenCandidates":[` + many(`{"token":"a b","logProbability":-1}`) + `],"topCandidates":[` + many(`{"candidates":[{"token":"a","logProbability":-1},{"token":"b"}]}`) + `]}}]}`
	uses := `{"output":{"message":{"content":[` + many(`{"text":"a \"b\""}`) + `,` + many(`{"toolUse":{"toolUseId":"t","name":"f","input":`+args+`}}`) + `]}},"stopReason":"tool_use"}`
	said := `{"choices":[{"message":{"content":[` + many(`{"type":"text","text":"a \"b\""}`) + `],"tool_calls":[` + many(`{"id":"c","function":{"name":"f","arguments":`+args+`}}`) + `]},"finish_reason":"tool_calls",` +
		`"logprobs":{"content":[` + many(`{"token":"a b","logprob":-1,"top_logprobs":[{"token":"a"},{"token":"b"}]}`) + `]}}]}`
	added := `{"choices":[{"delta":{"content":[` + many(`{"type":"text","text":"a \"b\""}`) + `],"tool_calls":[` +
		list(func(i string) string {
			return `{"index":` + i + `,"id":"c` + i + `","function":{"name":"f","arguments":"` + inside + `"}},`
		}) + `]},"logprobs":{"content":[` + many(`{"token":"a b"}`) + `]}}]}`
	started := `{"choices":[{"delta":{"tool_calls":[` + list(func(i string) string {
		return `{"index":` + i + `,"id":"c","function":{"name":"f","arguments":""}},`
	}) + `]}}]}`
	turns := `{"choices":[{"delta":{"tool_calls":[` + list(func(i string) string {
		return `{"index":0,"id":"c` + i + `","function":{"name":"f","arguments":""}},`
	}) + `]}}]}`
	whole := `{"choices":[{"index":0,"message":{"content":"a","tool_calls":[` + many(`{"id":"c","type":"function","function":{"name":"f","arguments":"`+inside+`"}}`) + `]},"logprobs":{"content":[` + many(`{"token":"a b"}`) + `]},"finish_reason":"tool_calls"}]}`
	choices := `{"choices":[` + many(`{"message":{"role":"assistant","content":"a b"}}`) + `]}`
	const end = `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`
	return []longReply{
		{"Messages", answerOf(anthropic, false), FramingNone, []string{blocks}},
		{"Messages as a stream", answerOf(anthropic, true), FramingNone, []string{blocks}},
		{"Gemini", answerOf(gemini, false), FramingNone, []string{parts}},
		{"Gemini as a stream", answerOf(gemini, true), FramingNone, []string{parts}},
		{"Gemini, one chunk", answerOf(gemini, true), FramingSSE, []string{parts}},
		{"Converse", answerOf(bedrock, false), FramingNone, []string{uses}},
		{"Converse as a stream", answerOf(bedrock, true), FramingNone, []string{uses}},
		{"Chat", answerOf(mistral, false), FramingNone, []string{said}},
		{"Chat as a stream", answerOf(mistral, true), FramingNone, []string{said}},
		{"Chat, one chunk", answerOf(mistral, true), FramingSSE, []string{added, end, `[DONE]`}},
		{"Chat, calls without arguments", answerOf(mistral, true), FramingSSE, []string{started, end, `[DONE]`}},
		{"Chat, calls that take the place of each other", answerOf(mistral, true), FramingSSE, []string{turns, end, `[DONE]`}},
		{"OpenAI as a stream", answerOf(openai, true), FramingNone, []string{whole}},
		{"OpenAI, choices as a stream", answerOf(openai, true), FramingNone, []string{choices}},
	}
}

// TestTranslatedAnswersAreLinear: twice the parts of an answer cost at most twice
// the work, and give the client at most twice the bytes.
func TestTranslatedAnswersAreLinear(t *testing.T) {
	const n = maxEntries / 4
	work := func(c longReply) (steps int64, size int) {
		events, tr := translation(t, c.format, c.framing, options(), c.frames...)
		for _, e := range events {
			size += len(e.framed.frame)
		}
		return tr.in.index.Visits() + tr.out.index.Visits(), size
	}
	long := longReplies(2 * n)
	for i, c := range longReplies(n) {
		once, short := work(c)
		// The numbers of the calls have more digits.
		if twice, size := work(long[i]); twice > 2*once || size > 2*short+6*n {
			t.Errorf("%s: %d parts take %d steps and make %d bytes, %d parts %d and %d", c.name, n, once, short, 2*n, twice, size)
		}
	}
}
