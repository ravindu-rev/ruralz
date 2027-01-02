// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// nodeID is the ID that the Node gives to an answer in these tests, and nodeMark what is of
// it in the IDs of the items.
const (
	nodeID   = "resp_ruralz_0123456789abcdef"
	nodeMark = "DQcsY1P7EeUit9xf"
)

// The fields of a request for reasoning.
const (
	reasoned = `,"reasoning":{"effort":"high","summary":"auto"}`
	asStream = `,"stream":true`
)

// weather is a request to the Responses API that offers the functions that answers calls.
func weather(fields string) string {
	return `{"model":"assistant","instructions":"Be brief.","input":"How is the weather in Porto?","tools":[` +
		`{"type":"function","name":"get_time","strict":false},{"type":"function","name":"get_weather","strict":false}]` + fields + `}`
}

// targetOf returns the target of the dialect d.
func targetOf(d v1alpha1.AIDialect) target {
	for _, to := range targets() {
		if to.dialect == d {
			return to
		}
	}
	return target{}
}

// responding returns the format of the answer to the request body at the candidate to, and
// the options that the Node has for it. An answer that goes on with a conversation has an ID
// of its own.
func responding(tb testing.TB, to target, body string) (Format, TranslatorOptions) {
	tb.Helper()
	c, err := facadeCallOf(responsesPath, body, to, nil)
	if err != nil {
		tb.Fatal(err)
	}
	o := options()
	o.ID, o.Echo, o.Now = nodeID, c.Echo, func() time.Time { return time.Unix(1767225605, 0) }
	if n := len(aiclient.List(requestOf(tb, body), "input")); n > 1 {
		o.ID += fmt.Sprintf("-%d", n)
	}
	return c.Format, o
}

// respondTo has the provider to answer the request body with a stream of events that have
// payloads, and returns what the client gets.
func respondTo(tb testing.TB, to target, body string, payloads ...string) []*Event {
	tb.Helper()
	f, o := responding(tb, to, body)
	events, _ := translation(tb, f, f.Framing(""), o, payloads...)
	return events
}

// respondWith is respondTo for a provider that answers with one document.
func respondWith(tb testing.TB, to target, body, document string) []*Event {
	tb.Helper()
	f, o := responding(tb, to, body)
	events, _ := translation(tb, f, FramingNone, o, document)
	return events
}

// TestTranslatedResponses: an answer reads the same to a client of the Responses API
// whatever dialect it comes from, and whether the provider and the client stream it or not.
func TestTranslatedResponses(t *testing.T) {
	const (
		thought  = `reasoning "Let me see."`
		sealed   = thought + ` [t c2ln]`
		together = `message "It is \"18 °C\"\nin Porto 🌤."`
		apart    = `message "It is \"18 °C\"\nin Porto 🌤" "."`
		clock    = " get_time {}"
		forecast = ` get_weather {"city":"Por\"to","days":[1,2]}`
		usage    = "usage 16 (4 read, 2 written) + 30 (9 reasoning) = 46"
	)
	// What each has in one stream and in one document. The provider says where a text ends,
	// and each is a part of its own.
	want := map[v1alpha1.AIDialect][2][]string{}
	add := func(d v1alpha1.AIDialect, stream, document string, lines ...string) {
		for i, message := range []string{stream, document} {
			w := want[d]
			w[i] = append(append([]string{"completed", lines[0], message}, lines[1:]...), usage)
			want[d] = w
		}
	}
	made := "call call_ruralz_" + nodeMark
	add(v1alpha1.AIDialectAnthropic, apart, apart, sealed, "call toolu_1"+clock, "call toolu_2"+forecast)
	add(v1alpha1.AIDialectGemini, together, apart, thought, "reasoning [c c2ln]", made+"_3"+clock, made+"_4"+forecast)
	add(v1alpha1.AIDialectBedrock, together, together, sealed, "call tooluse_1"+clock, "call tooluse_2"+forecast)
	add(v1alpha1.AIDialectMistral, together, `message "It is \"18 °C\"" "\nin Porto 🌤."`, thought, "call D681PevKs"+clock, "call E792QfwLt"+forecast)
	add(v1alpha1.AIDialectOllama, together, together, thought, "call call_a"+clock, "call call_b"+forecast)
	for _, a := range answers() {
		to := targetOf(a.dialect)
		lines := want[a.dialect]
		for i := range lines {
			last := &lines[i][len(lines[i])-1]
			switch a.dialect {
			case v1alpha1.AIDialectGemini, v1alpha1.AIDialectMistral:
				*last = strings.Replace(*last, "2 written", "0 written", 1)
			case v1alpha1.AIDialectBedrock:
				*last = strings.Replace(*last, "9 reasoning", "0 reasoning", 1)
			case v1alpha1.AIDialectOllama:
				*last = "usage 16 (0 read, 0 written) + 30 (0 reasoning) = 46"
			default: // the others report all of it
			}
		}
		checkResponse(t, string(a.dialect)+", a stream", respondTo(t, to, weather(reasoned+asStream), a.stream...), lines[0]...)
		again := checkResponse(t, string(a.dialect)+", a document as a stream", respondWith(t, to, weather(reasoned+asStream), a.document), lines[1]...)
		one := checkResponse(t, string(a.dialect)+", a document", respondWith(t, to, weather(reasoned), a.document), lines[1]...)
		if !one.Document || again.Document || !reflect.DeepEqual(one.Final, again.Final) {
			t.Errorf("%s: a document says\n%v, and the end of its stream\n%v", a.dialect, one.Final, again.Final)
		}
	}
}

// responsesAnswers returns the fixtures of the answers that a call of the Responses API to
// the façade can get.
func responsesAnswers() []answerFixture {
	var out []answerFixture
	for _, f := range answerFixtures() {
		if f.dialect == v1alpha1.AIDialectOpenAI && f.api == APIResponses {
			out = append(out, f)
		}
	}
	for _, f := range facadeAnswers() {
		if f.dialect != v1alpha1.AIDialectOpenAI && f.operation == OpGenerate {
			out = append(out, f)
		}
	}
	return out
}

// TestTranslatedResponsesFixtures compares what a client of the Responses API gets for the
// documented answers of every dialect with golden files, as TestTranslatorFixtures does for
// Chat Completions, and reads all of it as strictly as an SDK.
func TestTranslatedResponsesFixtures(t *testing.T) {
	for _, f := range responsesAnswers() {
		t.Run(f.file, func(t *testing.T) {
			var b strings.Builder
			for _, stream := range []bool{false, true} {
				if !stream && f.framing() != FramingNone {
					continue
				}
				body := `{"model":"assistant","input":"Hi","reasoning":{"effort":"high","summary":"auto"},"stream":` + fmt.Sprint(stream) + `}`
				format, o := responding(t, targetOf(f.dialect), body)
				fmt.Fprintf(&b, "stream %v\n%s\n", stream, dumpTranslation(t, format, f.framing(), f.body(t), o))
				if format.API == APIResponses {
					continue
				}
				events, tr := frameByFrame(t, format, f.framing(), f.body(t), o)
				if c := readEvents(t, events); tr.Outcome().Stop != StopError {
					c.Check(t, f.file)
				} else if c.Final != nil {
					t.Errorf("an answer that fails ends with %v", c.Final)
				}
			}
			golden(t, []byte(b.String()), "facade", "responses", f.file+".txt")
		})
	}
}

// frameByFrame returns the events that a client gets for the bytes of an answer, and the
// Translator behind them.
func frameByFrame(tb testing.TB, f Format, framing Framing, body []byte, o TranslatorOptions) (all []*Event, tr *Translator) {
	tb.Helper()
	tr = NewTranslator(f, framing, o)
	take := func(events []*Event, err error) {
		if err != nil {
			tb.Fatal(err)
		}
		all = append(all, events...)
	}
	for _, frame := range frames(tb, framing, body) {
		take(tr.Read(frame))
	}
	take(tr.Close())
	return all, tr
}

// request is a request to the Responses API as a client holds it.
type request map[string]any

// requestOf returns the request that body is, with its input as a list.
func requestOf(tb testing.TB, body string) request {
	tb.Helper()
	var r request
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		tb.Fatal(err)
	}
	if text, ok := r["input"].(string); ok {
		r["input"] = []any{map[string]any{"role": "user", "content": text}}
	}
	return r
}

// body returns the request as it is sent.
func (r request) body(tb testing.TB) string {
	tb.Helper()
	out, err := json.Marshal(r)
	if err != nil {
		tb.Fatal(err)
	}
	return string(out)
}

// say adds items to the input.
func (r request) say(items ...any) { r["input"] = append(aiclient.List(r, "input"), items...) }

// goesOn has the client read an answer to the request and go on behind it: with all items of
// that, and a result for each call.
func (r request) goesOn(tb testing.TB, name string, events []*Event) {
	tb.Helper()
	c := readEvents(tb, events)
	c.Check(tb, name)
	output := aiclient.List(c.Final, "output")
	r.say(output...)
	for _, v := range output {
		if item, _ := v.(map[string]any); aiclient.String(item, "type") == "function_call" {
			r.say(map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": "done"})
		}
	}
}

// turnOf returns the message i of the conversation in a call.
func turnOf(tb testing.TB, c *Call, i int) string {
	tb.Helper()
	x, err := jsonval.NewIndex(c.Body, jsonval.IndexOptions{})
	if err != nil {
		tb.Fatal(err)
	}
	for _, name := range []string{"messages", "contents"} {
		for j, m := range x.Elements(x.Get(0, name)) {
			if i == j {
				return string(x.Raw(m))
			}
		}
	}
	return ""
}

// secondAnswer returns what a model that reasons says to the results of its calls, in the
// format of the dialect d.
func secondAnswer(d v1alpha1.AIDialect) string {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return `{"id":"msg_2","content":[{"type":"redacted_thinking","data":"cmVk"},{"type":"thinking","thinking":"Both are there.","signature":"bmV4dA=="},` +
			`{"type":"text","text":"Rain at noon."}],"stop_reason":"end_turn"}`
	case v1alpha1.AIDialectBedrock:
		return `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"redactedContent":"cmVk"}},` +
			`{"reasoningContent":{"reasoningText":{"text":"Both are there.","signature":"bmV4dA=="}}},{"text":"Rain at noon."}]}},"stopReason":"end_turn"}`
	default:
		return `{"candidates":[{"content":{"role":"model","parts":[{"text":"Both are there.","thought":true},{"text":"Rain at noon.","thoughtSignature":"bmV4dA=="}]},"finishReason":"STOP"}]}`
	}
}

// thinkers are the dialects whose reasoning goes back to the model.
func thinkers() []v1alpha1.AIDialect {
	return []v1alpha1.AIDialect{v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock}
}

// answeringOf returns the answer of the dialect d.
func answeringOf(d v1alpha1.AIDialect) answering {
	for _, a := range answers() {
		if a.dialect == d {
			return a
		}
	}
	return answering{}
}

// TestReasoningGoesBack: a client that holds the conversation itself sends back what it has
// got, and the model finds its reasoning where that was, with its signatures, through any
// number of answers. That is so for each way in which the answer has come.
func TestReasoningGoesBack(t *testing.T) {
	const (
		text = `It is \"18 °C\"\nin Porto 🌤`
		city = `{"city":"Por\"to","days":[1,2]}`
	)
	// The first answer and the second one, for a client that has a summary of the reasoning
	// and for one that has not.
	want := map[v1alpha1.AIDialect][2][2]string{}
	both := func(first, second string) [2][2]string { return [2][2]string{{first, second}, {first, second}} }
	want[v1alpha1.AIDialectAnthropic] = both(
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"c2ln"},{"type":"text","text":"`+text+`"},{"type":"text","text":"."},`+
			`{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}},{"type":"tool_use","id":"toolu_2","name":"get_weather","input":`+city+`}]}`,
		`{"role":"assistant","content":[{"type":"redacted_thinking","data":"cmVk"},{"type":"thinking","thinking":"","signature":"bmV4dA=="},{"type":"text","text":"Rain at noon."}]}`)
	want[v1alpha1.AIDialectGemini] = both(
		`{"role":"model","parts":[{"text":"`+text+`"},{"text":"."},{"functionCall":{"name":"get_time","args":{}},"thoughtSignature":"c2ln"},{"functionCall":{"name":"get_weather","args":`+city+`}}]}`,
		`{"role":"model","parts":[{"text":"Rain at noon.","thoughtSignature":"bmV4dA=="}]}`)
	const (
		said     = `{"text":"` + text + `."},{"toolUse":{"toolUseId":"tooluse_1","name":"get_time","input":{}}},{"toolUse":{"toolUseId":"tooluse_2","name":"get_weather","input":` + city + `}}]}`
		redacted = `{"role":"assistant","content":[{"reasoningContent":{"redactedContent":"cmVk"}},`
	)
	// Bedrock wants its text back too. A client without that keeps the signature to itself.
	want[v1alpha1.AIDialectBedrock] = [2][2]string{
		{
			`{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"Let me see.","signature":"c2ln"}}},` + said,
			redacted + `{"reasoningContent":{"reasoningText":{"text":"Both are there.","signature":"bmV4dA=="}}},{"text":"Rain at noon."}]}`,
		},
		{`{"role":"assistant","content":[` + said, redacted + `{"text":"Rain at noon."}]}`},
	}
	for _, d := range thinkers() {
		to, a := targetOf(d), answeringOf(d)
		for i, fields := range []string{reasoned, `,"include":["reasoning.encrypted_content"]`} {
			for way, fields := range map[string]string{
				"a stream": fields + asStream, "a document as a stream": fields + asStream, "a document": fields,
			} {
				name := fmt.Sprintf("%s, %s, fields%s", d, way, fields)
				r := requestOf(t, weather(fields))
				if way == "a stream" {
					r.goesOn(t, name, respondTo(t, to, r.body(t), a.stream...))
				} else {
					r.goesOn(t, name, respondWith(t, to, r.body(t), a.document))
				}
				r.goesOn(t, name, respondWith(t, to, r.body(t), secondAnswer(d)))
				r.say(map[string]any{"role": "user", "content": "Thanks."})
				call, err := facadeCallOf(responsesPath, r.body(t), to, nil)
				if err != nil {
					t.Fatal(err)
				}
				for j, turn := range []int{1, 3} {
					got := turnOf(t, call, turn)
					if d == v1alpha1.AIDialectGemini && way == "a stream" {
						// A chunk does not say where a text ends.
						got = strings.Replace(got, ` 🌤."}`, ` 🌤"},{"text":"."}`, 1)
					}
					if got != want[d][i][j] {
						t.Errorf("%s: turn %d of the conversation is\n%s, want\n%s", name, turn, got, want[d][i][j])
					}
				}
				if strings.Contains(string(call.Echo), "input_transformations") {
					t.Errorf("%s: something was withheld: %s", name, call.Echo)
				}
			}
		}
	}
}

// conversed returns the request that a client sends behind two answers of the dialect d.
func conversed(tb testing.TB, d v1alpha1.AIDialect) request {
	tb.Helper()
	r := requestOf(tb, weather(reasoned))
	for _, document := range []string{answeringOf(d).document, secondAnswer(d)} {
		r.goesOn(tb, string(d), respondWith(tb, targetOf(d), r.body(tb), document))
	}
	r.say(map[string]any{"role": "user", "content": "Thanks."})
	return r
}

// TestReasoningStaysOut: a model gets no reasoning that its provider would refuse, since
// another candidate has made it or since the conversation in front of it is another one, and
// the answer says so. All else of the conversation it gets.
func TestReasoningStaysOut(t *testing.T) {
	const (
		first  = "c2ln"
		second = "bmV4dA=="
		sealed = "cmVk"
	)
	// Of the reasoning in the input, item 1 is of the first answer, and 7 and 8 of the second.
	items := func(r request) []map[string]any {
		var out []map[string]any
		for _, v := range aiclient.List(r, "input") {
			item, _ := v.(map[string]any)
			out = append(out, item)
		}
		return out
	}
	drop := func(r request, from, to int) {
		r["input"] = slices.Delete(slices.Clone(aiclient.List(r, "input")), from, to)
	}
	const mismatch, prefix, cut = "model_mismatch", "prefix_mismatch", "turn_boundary"
	for _, c := range []struct {
		name string
		// change makes the request another one, or the candidate.
		change  func(r request)
		attempt func(a *Attempt)
		// keeps is the reasoning that stays, and why the reasons why the rest does not.
		keeps []string
		why   []string
	}{
		{"nothing", func(request) {}, nil, []string{first, sealed, second}, nil},
		{"another account", func(request) {}, func(a *Attempt) { a.Account = "other" }, nil, []string{mismatch, mismatch, mismatch}},
		{"another model", func(request) {}, func(a *Attempt) { a.Model = strings.Replace(a.Model, "opus", "fable", 1) }, nil, []string{mismatch, mismatch, mismatch}},
		{"other instructions", func(r request) { r["instructions"] = "Be kind." }, nil, nil, []string{prefix, prefix, prefix}},
		{"no instructions", func(r request) { delete(r, "instructions") }, nil, nil, []string{prefix, prefix, prefix}},
		{"another function", func(r request) {
			r["tools"] = append(slices.Clone(aiclient.List(r, "tools")), map[string]any{"type": "function", "name": "h"})
		}, nil, nil, []string{prefix, prefix, prefix}},
		{"another question", func(r request) { items(r)[0]["content"] = "And in Faro?" }, nil, nil, []string{prefix, prefix, prefix}},
		{"another text of the first answer", func(r request) {
			items(r)[2]["content"] = []any{map[string]any{"type": "output_text", "text": "It is warm."}}
		}, nil, []string{first}, []string{prefix, prefix}},
		{"other arguments of a call", func(r request) { items(r)[4]["arguments"] = `{"city":"Faro"}` }, nil, []string{first}, []string{prefix, prefix}},
		{"another result of a call", func(r request) { items(r)[5]["output"] = "none" }, nil, []string{first}, []string{prefix, prefix}},
		{"the first answer without its reasoning", func(r request) { drop(r, 1, 2) }, nil, nil, []string{prefix, prefix}},
		{"the second answer without the first of its reasoning", func(r request) { drop(r, 7, 8) }, nil, []string{first}, []string{prefix}},
		{"the second answer without its text", func(r request) { drop(r, 9, 10) }, nil, []string{first}, []string{cut, cut}},
		{"another text of the last answer", func(r request) {
			items(r)[9]["content"] = []any{map[string]any{"type": "output_text", "text": "Sun."}}
		}, nil, []string{first, sealed, second}, nil},
		{"arguments with space in them", func(r request) { items(r)[4]["arguments"] = ` { "city": "Por\"to", "days": [ 1, 2 ] } ` }, nil, []string{first, sealed, second}, nil},
		{"the items without their IDs", func(r request) {
			for _, item := range items(r) {
				delete(item, "id")
			}
		}, nil, []string{first, sealed, second}, nil},
	} {
		for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock} {
			r := conversed(t, d)
			c.change(r)
			call, err := facadeCallOf(responsesPath, r.body(t), targetOf(d), c.attempt)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range []string{first, sealed, second} {
				if got, want := strings.Contains(string(call.Body), `"`+data+`"`), slices.Contains(c.keeps, data); got != want {
					t.Errorf("%s with %s: the model gets the reasoning %s: %v, want %v: %s", d, c.name, data, got, want, call.Body)
				}
			}
			if strings.Contains(string(call.Body), sealMark) {
				t.Errorf("%s with %s: the model gets a seal: %s", d, c.name, call.Body)
			}
			var echo struct {
				Withheld []struct{ ID, Type, Action, Reason string } `json:"input_transformations"`
			}
			if err := json.Unmarshal(echoOf(call), &echo); err != nil {
				t.Fatal(err)
			}
			var why []string
			for _, w := range echo.Withheld {
				if why = append(why, w.Reason); w.Type != "reasoning" || w.Action != "removed" || !strings.HasPrefix(w.ID, "rs_ruralz_") {
					t.Errorf("%s with %s: the answer says %+v", d, c.name, w)
				}
			}
			if !slices.Equal(why, c.why) {
				t.Errorf("%s with %s: the answer says %q, want %q", d, c.name, why, c.why)
			}
		}
	}
}

// TestReasoningOfGemini: a signature of Gemini is bound to the model that has made it and to
// nothing else, and goes back to the part that it was with, or to one of its own.
func TestReasoningOfGemini(t *testing.T) {
	gemini := targetOf(v1alpha1.AIDialectGemini)
	r := conversed(t, gemini.dialect)
	r["instructions"], r["tools"] = "Be kind.", nil
	call, err := facadeCallOf(responsesPath, r.body(t), gemini, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"functionCall":{"name":"get_time","args":{}},"thoughtSignature":"c2ln"},{"functionCall":{"name":"get_weather",`,
		`{"text":"Rain at noon.","thoughtSignature":"bmV4dA=="}`,
	} {
		if strings.Count(string(call.Body), want) != 1 {
			t.Errorf("behind another conversation the model gets %s, want %s in it", call.Body, want)
		}
	}
	for name, change := range map[string]func(a *Attempt){
		"account": func(a *Attempt) { a.Account = "other" },
		"model":   func(a *Attempt) { a.Model = "gemini-3.5-pro" },
	} {
		call, err := facadeCallOf(responsesPath, r.body(t), gemini, change)
		if err != nil {
			t.Fatal(err)
		}
		if body, echo := string(call.Body), string(call.Echo); strings.Contains(body, "thoughtSignature") || strings.Contains(body, sealMark) || strings.Count(echo, `"reason":"model_mismatch"`) != 2 {
			t.Errorf("another %s gets %s, and the answer says %s", name, body, echo)
		}
	}

	// Where its text, its call and its signatures come in, and how they go back.
	const (
		text   = `{"text":"a"}`
		more   = `{"text":"b"}`
		signed = `{"text":"a","thoughtSignature":"czE="}`
		other  = `{"text":"b","thoughtSignature":"czI="}`
		empty  = `{"text":"","thoughtSignature":"czM="}`
		call1  = `{"functionCall":{"id":"c1","name":"get_time","args":{}}}`
		call2  = `{"functionCall":{"id":"c2","name":"get_time","args":{}}}`
		sign1  = `{"functionCall":{"id":"c1","name":"get_time","args":{}},"thoughtSignature":"czQ="}`
		sign2  = `{"functionCall":{"id":"c2","name":"get_time","args":{}},"thoughtSignature":"czU="}`
		think  = `{"text":"Hm.","thought":true}`
	)
	for _, c := range []struct {
		name string
		// chunks have the parts of the answer, and want is what goes back of it.
		chunks []string
		want   string
	}{
		{"a text", []string{text}, text},
		{"a signed text", []string{signed}, signed},
		{"a text and a signature behind it", []string{text, empty}, text + "," + empty},
		{"a text in pieces, of which the last is signed", []string{text, other}, `{"text":"ab"},{"text":"","thoughtSignature":"czI="}`},
		{"a signed text and another text", []string{signed + "," + more}, signed + "," + more},
		{"a signature behind the thought", []string{think, empty, more}, empty + "," + more},
		// Gemini takes no call without a signature, but one that says that there is none.
		{"a call", []string{call1}, strings.TrimSuffix(call1, "}") + `,"thoughtSignature":"skip_thought_signature_validator"}`},
		{"a signed call", []string{sign1}, sign1},
		{"two calls at once, of which the first is signed", []string{sign1 + "," + call2}, sign1 + "," + call2},
		{"two signed calls", []string{sign1, sign2}, sign1 + "," + sign2},
		{"a thought and a signed call", []string{think, sign1}, sign1},
		{"a text and a signed call", []string{text, sign1}, text + "," + sign1},
		{"a signed text and a signed call", []string{signed, sign1}, signed + "," + sign1},
		{"a signed call and a signature behind it", []string{sign1, empty}, sign1 + "," + empty},
	} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s, stream %v", c.name, stream)
			r := requestOf(t, weather(reasoned))
			if stream {
				r["stream"] = true
				var chunks []string
				for _, parts := range c.chunks {
					chunks = append(chunks, `{"candidates":[{"content":{"role":"model","parts":[`+parts+`]}}]}`)
				}
				r.goesOn(t, name, respondTo(t, gemini, r.body(t), append(chunks, `{"candidates":[{"finishReason":"STOP"}]}`)...))
			} else {
				r.goesOn(t, name, respondWith(t, gemini, r.body(t), `{"candidates":[{"content":{"role":"model","parts":[`+strings.Join(c.chunks, ",")+`]},"finishReason":"STOP"}]}`))
			}
			call, err := facadeCallOf(responsesPath, r.body(t), gemini, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := turnOf(t, call, 1), `{"role":"model","parts":[`+c.want+`]}`; got != want {
				t.Errorf("%s: the model gets back\n%s, want\n%s", name, got, want)
			}
		}
	}
}

// TestReasoningOfAnotherProvider: the items that a client has from one candidate go to
// every other one, as after a Provider Fallback, and what nobody else can read is left out.
func TestReasoningOfAnotherProvider(t *testing.T) {
	const (
		openai = `{"type":"reasoning","id":"rs_0abc","summary":[{"type":"summary_text","text":"Think."}],"encrypted_content":"gAAAAABo"}`
		stored = `{"type":"reasoning","id":"rs_0abd","summary":[]}`
	)
	for _, from := range targets() {
		r := requestOf(t, weather(reasoned))
		// What nobody but the candidate that has made it gets.
		var own []string
		switch from.dialect {
		case v1alpha1.AIDialectOpenAI:
			r.say(json.RawMessage(openai), json.RawMessage(stored), json.RawMessage(itemText), json.RawMessage(userHi))
			own = []string{"gAAAAABo", "rs_0abc", "rs_0abd", "msg_1"}
		case v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock:
			own = []string{"c2ln"}
			fallthrough
		default:
			r.goesOn(t, string(from.dialect), respondWith(t, from, r.body(t), answeringOf(from.dialect).document))
		}
		for _, to := range targets() {
			call, err := facadeCallOf(responsesPath, r.body(t), to, nil)
			if err != nil {
				t.Errorf("from %s to %s: %v", from.dialect, to.dialect, err)
				continue
			}
			body := string(call.Body)
			for _, mark := range []string{sealMark, "msg_" + madeID, "rs_" + madeID, "fc_" + madeID} {
				if strings.Contains(body, mark) {
					t.Errorf("from %s to %s: the provider gets %s in %s", from.dialect, to.dialect, mark, body)
				}
			}
			for _, mark := range own {
				if got := strings.Contains(body, mark); got != (from == to) {
					t.Errorf("from %s to %s: the provider gets %s: %v, in %s", from.dialect, to.dialect, mark, got, body)
				}
			}
			for _, text := range []string{"in Porto", `"get_weather"`, `done"`} {
				if from.dialect != v1alpha1.AIDialectOpenAI && !strings.Contains(body, text) {
					t.Errorf("from %s to %s: the provider does not get %s in %s", from.dialect, to.dialect, text, body)
				}
			}
			if from != to && (strings.Contains(body, "Let me see.") || strings.Contains(body, "Think.")) {
				t.Errorf("from %s to %s: the provider gets the summary in %s", from.dialect, to.dialect, body)
			}
		}
	}
}

// TestReasoningForThoseWhoAsk: a client gets reasoning if it asks for that, for a summary of
// it or for an effort, and the text of it with a summary alone. It never finds a word of it
// in an answer that it has not asked for one in.
func TestReasoningForThoseWhoAsk(t *testing.T) {
	const (
		summary = `reasoning "Let me see."`
		sealed  = "reasoning [t c2ln]"
		signed  = "reasoning [c c2ln]"
	)
	type lines map[v1alpha1.AIDialect][]string
	for _, c := range []struct {
		fields string
		want   lines
	}{
		{"", nil},
		{`,"reasoning":{"effort":"none"}`, nil},
		{`,"reasoning":{"effort":null,"summary":null},"include":[]`, nil},
		{`,"include":["message.input_image.image_url"]`, nil},
		{`,"include":["reasoning.encrypted_content"]`, lines{
			// Bedrock takes a signature back with its text only, and the client has none.
			v1alpha1.AIDialectAnthropic: {sealed}, v1alpha1.AIDialectGemini: {signed},
		}},
		{`,"reasoning":{"effort":"high"}`, lines{
			v1alpha1.AIDialectAnthropic: {sealed}, v1alpha1.AIDialectGemini: {signed},
		}},
		{`,"reasoning":{"summary":"concise"}`, lines{
			v1alpha1.AIDialectAnthropic: {summary + " [t c2ln]"}, v1alpha1.AIDialectBedrock: {summary + " [t c2ln]"},
			v1alpha1.AIDialectGemini: {summary, signed}, v1alpha1.AIDialectMistral: {summary}, v1alpha1.AIDialectOllama: {summary},
		}},
		{`,"reasoning":{"effort":"none","summary":"auto"}`, lines{
			v1alpha1.AIDialectAnthropic: {summary + " [t c2ln]"}, v1alpha1.AIDialectBedrock: {summary + " [t c2ln]"},
			v1alpha1.AIDialectMistral: {summary}, v1alpha1.AIDialectOllama: {summary},
		}},
	} {
		for _, a := range answers() {
			if a.dialect == v1alpha1.AIDialectGemini && strings.Contains(c.fields, `"none"`) {
				// It has no way to ask for an answer without thinking.
				continue
			}
			to, body := targetOf(a.dialect), weather(c.fields+asStream)
			for name, events := range map[string][]*Event{
				"a stream": respondTo(t, to, body, a.stream...), "a document": respondWith(t, to, body, a.document),
			} {
				name = fmt.Sprintf("%s, %s, fields %s", a.dialect, name, c.fields)
				r := readEvents(t, events)
				r.Check(t, name)
				var got []string
				for _, line := range linesOf(r) {
					if strings.HasPrefix(line, "reasoning") {
						got = append(got, line)
					}
				}
				if want := c.want[a.dialect]; !slices.Equal(got, want) {
					t.Errorf("%s: the client gets %q, want %q", name, got, want)
				}
				says := false
				for _, line := range c.want[a.dialect] {
					says = says || strings.HasPrefix(line, summary)
				}
				for _, e := range events {
					if out, _ := e.Bytes(); !e.Hidden && !says && strings.Contains(string(out), "Let me see.") {
						t.Errorf("%s: the client gets %s", name, out)
					}
				}
			}
		}
	}
	// What the provider has given in another block than its text and signature are.
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		content string
		fields  string
		want    []string
	}{
		{
			"two thoughts", v1alpha1.AIDialectAnthropic,
			`{"type":"thinking","thinking":"a","signature":"QQ=="},{"type":"redacted_thinking","data":"Qg=="},{"type":"thinking","thinking":"c","signature":"Qw=="}`, reasoned,
			[]string{`reasoning "a" [t QQ==]`, "reasoning [r Qg==]", `reasoning "c" [t Qw==]`},
		},
		{
			"a thought without a text", v1alpha1.AIDialectAnthropic, `{"type":"thinking","thinking":"","signature":"QQ=="}`, reasoned,
			[]string{"reasoning [t QQ==]"},
		},
		{
			"a thought without a signature", v1alpha1.AIDialectAnthropic, `{"type":"thinking","thinking":"a","signature":""},{"type":"thinking","thinking":"b"}`, reasoned,
			[]string{`reasoning "a"`, `reasoning "b"`},
		},
		{
			"a thought without anything", v1alpha1.AIDialectAnthropic, `{"type":"thinking","thinking":"","signature":""},{"type":"thinking"},{"type":"redacted_thinking","data":""}`, reasoned,
			nil,
		},
		{
			"two thoughts", v1alpha1.AIDialectBedrock,
			`{"reasoningContent":{"reasoningText":{"text":"a","signature":"QQ=="}}},{"reasoningContent":{"redactedContent":"Qg=="}},{"reasoningContent":{"reasoningText":{"text":"c","signature":"Qw=="}}}`, reasoned,
			[]string{`reasoning "a" [t QQ==]`, "reasoning [r Qg==]", `reasoning "c" [t Qw==]`},
		},
		{
			// The second and the third could not go back without the first.
			"two thoughts for a client without a summary", v1alpha1.AIDialectBedrock,
			`{"reasoningContent":{"reasoningText":{"text":"a","signature":"QQ=="}}},{"reasoningContent":{"redactedContent":"Qg=="}},{"reasoningContent":{"reasoningText":{"text":"","signature":"Qw=="}}}`, `,"reasoning":{"effort":"high"}`,
			[]string{"reasoning [r Qg==]", "reasoning [t Qw==]"},
		},
	} {
		document := `{"content":[` + c.content + `,{"type":"text","text":"Well."}],"stop_reason":"end_turn"}`
		if c.dialect == v1alpha1.AIDialectBedrock {
			document = `{"output":{"message":{"content":[` + c.content + `,{"text":"Well."}]}},"stopReason":"end_turn"}`
		}
		want := append(append([]string{"completed"}, c.want...), `message "Well."`)
		for _, stream := range []string{"", asStream} {
			checkResponse(t, string(c.dialect)+", "+c.name+stream, respondWith(t, targetOf(c.dialect), weather(c.fields+stream), document), want...)
		}
	}
}

// TestResponsesReasons: an answer that has broken off is incomplete, and so is its last
// item, for the reason that the API has a word for. Any other is completed, the one that
// waits for the results of its calls too.
func TestResponsesReasons(t *testing.T) {
	const (
		length = "max_output_tokens"
		filter = "content_filter"
	)
	for _, c := range endings() {
		to := targetOf(c.dialect)
		want := []string{"completed", `message "a"`}
		switch c.want {
		case "length":
			want = []string{"incomplete: " + length, `message "a" (incomplete)`}
		case "content_filter":
			want = []string{"incomplete: " + filter, `message "a" (incomplete)`}
		}
		if c.dialect == v1alpha1.AIDialectAnthropic {
			// It says what it has used at the end of a stream only.
			events := respondTo(t, to, weather(asStream), c.stream()...)
			checkResponse(t, string(c.dialect)+", a stream that ends with "+c.reason, events, append(want, "usage 0 (0 read, 0 written) + 1 (0 reasoning) = 1")...)
		} else {
			checkResponse(t, string(c.dialect)+", a stream that ends with "+c.reason, respondTo(t, to, weather(asStream), c.stream()...), want...)
		}
		checkResponse(t, string(c.dialect)+", a document as a stream that ends with "+c.reason, respondWith(t, to, weather(asStream), c.document()), want...)
		checkResponse(t, string(c.dialect)+", a document that ends with "+c.reason, respondWith(t, to, weather(""), c.document()), want...)
	}

	// What the answer has broken off in is its last item alone, whatever that is.
	const start = `{"type":"content_block_start","index":%d,"content_block":%s}`
	thought := []string{
		fmt.Sprintf(start, 0, `{"type":"thinking","thinking":"","signature":""}`),
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hm"}}`,
	}
	end := []string{`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`, `{"type":"message_stop"}`}
	text := []string{
		`{"type":"content_block_stop","index":0}`, fmt.Sprintf(start, 1, `{"type":"text","text":""}`),
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"a"}}`, `{"type":"content_block_stop","index":1}`,
	}
	call := []string{
		fmt.Sprintf(start, 2, `{"type":"tool_use","id":"t","name":"f","input":{}}`),
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
	}
	for _, c := range []struct {
		name     string
		payloads []string
		want     []string
	}{
		{"nothing", end, nil},
		{"a thought", slices.Concat(thought, end), []string{`reasoning "Hm"`}},
		{"a text", slices.Concat(thought, text, end), []string{`reasoning "Hm"`, `message "a" (incomplete)`}},
		{"a call", slices.Concat(thought, text, call, end), []string{`reasoning "Hm"`, `message "a"`, `call t f {"a": (incomplete)`}},
		{"a call that has ended", slices.Concat(thought, text, call, []string{`{"type":"content_block_stop","index":2}`}, end), []string{`reasoning "Hm"`, `message "a"`, `call t f {"a": (incomplete)`}},
		{"a call without arguments", slices.Concat(thought, text, call[:1], end), []string{`reasoning "Hm"`, `message "a"`, `call t f  (incomplete)`}},
	} {
		events := respondTo(t, targetOf(v1alpha1.AIDialectAnthropic), weather(reasoned+asStream), c.payloads...)
		checkResponse(t, "broken off in "+c.name, events, append([]string{"incomplete: " + length}, c.want...)...)
	}
	document := `{"content":[{"type":"text","text":"a"},{"type":"tool_use","id":"t","name":"f"}],"stop_reason":"max_tokens"}`
	for _, stream := range []string{"", asStream} {
		checkResponse(t, "a document that has broken off in a call"+stream, respondWith(t, targetOf(v1alpha1.AIDialectAnthropic), weather(stream), document),
			"incomplete: "+length, `message "a"`, `call t f  (incomplete)`)
	}
}

// TestResponsesCalls: a client of the Responses API knows the calls of an answer by their
// IDs, so each has one that no other has, whatever the provider gives. The items of calls
// that go on side by side end in their order.
func TestResponsesCalls(t *testing.T) {
	mistral := targetOf(v1alpha1.AIDialectMistral)
	chat := func(calls string) string { return `{"choices":[{"delta":{"tool_calls":[` + calls + `]}}]}` }
	const (
		first  = `{"index":0,"id":"call\u005f1","function":{"name":"f","arguments":"{}"}}`
		second = `{"index":1,"id":"call_1","function":{"name":"f","arguments":"{}"}}`
		third  = `{"index":2,"function":{"name":"g","arguments":"{}"}}`
		fourth = `{"index":3,"id":"call_2","function":{"name":"g","arguments":"{}"}}`
		end    = `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`
	)
	want := []string{"completed", "call call_1 f {}", "call call_ruralz_" + nodeMark + "_1 f {}", "call call_ruralz_" + nodeMark + "_2 g {}", "call call_2 g {}"}
	checkResponse(t, "a stream", respondTo(t, mistral, weather(asStream), chat(first), chat(second), chat(third+","+fourth), end, "[DONE]"), want...)
	document := `{"choices":[{"message":{"tool_calls":[` + strings.Join([]string{first, second, third, fourth}, ",") + `]},"finish_reason":"tool_calls"}]}`
	checkResponse(t, "a document", respondWith(t, mistral, weather(""), document), want...)

	// The events of two calls that take turns.
	var got []string
	for _, e := range respondTo(t, mistral, weather(asStream),
		chat(`{"index":0,"id":"a","function":{"name":"f","arguments":"{"}},{"index":1,"id":"b","function":{"name":"g","arguments":"{"}}`),
		chat(`{"index":1,"function":{"arguments":"}"}}`), chat(`{"index":0,"function":{"arguments":"}"}}`), end, "[DONE]") {
		x, err := jsonval.NewIndex(e.Body, jsonval.IndexOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.TrimPrefix(x.Text(x.Get(0, "type")), "response.")+string(x.Raw(x.Get(0, "output_index"))))
	}
	if want := []string{
		"created", "in_progress", "output_item.added0", "function_call_arguments.delta0", "output_item.added1", "function_call_arguments.delta1",
		"function_call_arguments.delta1", "function_call_arguments.delta0",
		"function_call_arguments.done0", "output_item.done0", "function_call_arguments.done1", "output_item.done1", "completed",
	}; !slices.Equal(got, want) {
		t.Errorf("the client gets the events\n%q, want\n%q", got, want)
	}
}

// TestResponsesHead: what the events say of the answer itself is what the provider says of
// it in front of the first one, but for the ID, which is that of the Node. So no two answers
// have an ID or an item in common.
func TestResponsesHead(t *testing.T) {
	ollama, anthropic, bedrock := targetOf(v1alpha1.AIDialectOllama), targetOf(v1alpha1.AIDialectAnthropic), targetOf(v1alpha1.AIDialectBedrock)
	const text = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`
	stop := []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`}
	for _, c := range []struct {
		name     string
		to       target
		payloads []string
		want     string
	}{
		{
			"what the provider says", ollama,
			[]string{`{"id":"c","created":1767225603,"model":"m","service_tier":"flex","system_fingerprint":"fp","choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}`, `[DONE]`},
			"m flex 1767225603 1767225605",
		},
		{
			"a time in the future", ollama,
			[]string{`{"id":"c","created":1790000000,"model":"m","choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}`, `[DONE]`},
			"m <nil> 1790000000 1790000000",
		},
		{
			"another one in every chunk", ollama,
			[]string{
				`{"id":"c","created":5,"model":"m","choices":[{"delta":{"content":"a"}}]}`,
				`{"id":"d","created":6,"model":"n","service_tier":"flex","choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}`, `[DONE]`,
			},
			"m <nil> 5 1767225605",
		},
		{
			"a message of Anthropic", anthropic,
			append([]string{`{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-6-20261021","content":[]}}`, text}, stop...),
			"claude-opus-5-6-20261021 <nil> 1767225600 1767225605",
		},
		{"no head", anthropic, append([]string{text}, stop...), "claude-opus-5-6 <nil> 1767225600 1767225605"},
		{
			"a provider that says nothing", bedrock,
			[]string{`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a"}}`, `messageStop {"stopReason":"end_turn"}`, `metadata {}`},
			bedrock.model + " <nil> 1767225600 1767225605",
		},
	} {
		r := readEvents(t, respondTo(t, c.to, weather(asStream), c.payloads...))
		r.Check(t, c.name)
		number := func(name string) int64 {
			n, _ := r.Final[name].(float64)
			return int64(n)
		}
		if got := fmt.Sprintf("%v %v %d %d", r.Final["model"], r.Final["service_tier"], number("created_at"), number("completed_at")); got != c.want || r.Final["id"] != nodeID {
			t.Errorf("%s: the head is %v %s, want %s %s", c.name, r.Final["id"], got, nodeID, c.want)
		}
	}
	// Without a clock the time of the answer is the only one.
	f, o := responding(t, anthropic, weather(""))
	o.Now, o.ID = nil, "resp_ruralz_\xff"
	events, _ := translation(t, f, FramingNone, o, `{"content":[{"type":"text","text":"a"}],"stop_reason":"end_turn"}`)
	r := readEvents(t, events)
	if r.Check(t, "without a clock"); r.Final["completed_at"] != 1767225600.0 || r.Final["id"] != "resp_ruralz_?" {
		t.Errorf("without a clock the client has %v", r.Final)
	}
	if id := aiclient.String(aiclient.List(r.Final, "output")[0].(map[string]any), "id"); strings.Contains(id, nodeMark) {
		t.Errorf("the item of another answer has the ID %s", id)
	}
}

// deltasOf returns what the events add to a text or to the arguments of a call, as it stands
// in them.
func deltasOf(tb testing.TB, events []*Event) (deltas []string) {
	tb.Helper()
	for _, e := range events {
		out, err := e.Bytes()
		if err != nil {
			tb.Fatal(err)
		}
		if _, text, ok := strings.Cut(string(out), `"delta":"`); ok && !e.Hidden {
			text, _, _ = strings.Cut(text, `"`)
			deltas = append(deltas, text)
		}
	}
	return deltas
}

// TestResponsesHalfCharacters: a provider may cut a character in two between two events. The
// client gets it with the event that has the second half. Half a character without another
// half is another character of the same length. So each event is a text of its own, and the
// deltas together are the text that the last events repeat.
func TestResponsesHalfCharacters(t *testing.T) {
	to := targetOf(v1alpha1.AIDialectAnthropic)
	for _, c := range []struct {
		name string
		// pieces are what the provider sends, and deltas what the client gets of that.
		pieces, deltas []string
		want           string
	}{
		{"two escapes", []string{`a \ud83d`, `\ude80 b`}, []string{"a ", `\ud83d\ude80 b`}, "a \U0001f680 b"},
		{"two bytes and two bytes", []string{"a \xf0\x9f", "\x9a\x80 b"}, []string{"a ", "\U0001f680 b"}, "a \U0001f680 b"},
		{"byte by byte", []string{"\xf0", "\x9f", "\x9a", "\x80"}, []string{"\U0001f680"}, "\U0001f680"},
		{"an escape and the end", []string{`a \ud83d`}, []string{"a ", `\ufffd`}, "a \ufffd"},
		{"bytes and the end", []string{"a \xf0\x9f"}, []string{"a ", "??"}, "a ??"},
		{"an escape and another text", []string{`a \ud83d`, "b"}, []string{"a ", `\ufffdb`}, "a \ufffdb"},
		{"an escape and another one", []string{`\ud83d`, `\u0041\n`}, []string{`\ufffd\u0041\n`}, "\ufffdA\n"},
		{"bytes and another text", []string{"a \xf0\x9f", "b"}, []string{"a ", "??b"}, "a ??b"},
		{"an escape in the middle", []string{`a\ud83db`}, []string{`a\ufffdb`}, "a\ufffdb"},
		{"the second escape alone", []string{`a \ude80`, "b"}, []string{`a \ufffd`, "b"}, "a \ufffdb"},
		{"the last byte alone", []string{"a \x80", "b"}, []string{"a ?", "b"}, "a ?b"},
		{"the first escape twice", []string{`\ud83d`, `\ud83d`, `\ude80`}, []string{`\ufffd`, `\ud83d\ude80`}, "\ufffd\U0001f680"},
		{"the first byte twice", []string{"\xf0", "\xf0\x9f\x9a\x80"}, []string{"?\U0001f680"}, "?\U0001f680"},
		{"an escape and bytes", []string{`\ud83d`, "\x9a\x80"}, []string{`\ufffd??`}, "\ufffd??"},
		{"bytes and an escape", []string{"\xf0\x9f", `\ude80`}, []string{`??\ufffd`}, "??\ufffd"},
	} {
		var payloads []string
		for _, piece := range c.pieces {
			payloads = append(payloads, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+piece+`"}}`)
		}
		payloads = append(payloads, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
		events := respondTo(t, to, weather(asStream), payloads...)
		checkResponse(t, c.name, events, "completed", fmt.Sprintf("message %q", c.want))
		if got := deltasOf(t, events); !slices.Equal(got, c.deltas) {
			t.Errorf("%s: the client gets %q, want %q", c.name, got, c.deltas)
		}
		// What waits counts as soon as the provider has sent it.
		written := 0
		for _, e := range events {
			for piece := range e.Output() {
				if len(piece) > 0 {
					written++
					break
				}
			}
		}
		if written != len(c.pieces) {
			t.Errorf("%s: %d events have output, want %d", c.name, written, len(c.pieces))
		}
		document := `{"content":[{"type":"text","text":"` + strings.Join(c.pieces, "") + `"}],"stop_reason":"end_turn"}`
		checkResponse(t, c.name+", a document", respondWith(t, to, weather(""), document), "completed", fmt.Sprintf("message %q", c.want))
	}
}

// TestResponsesHalfCharactersAnywhere: that is so for everything that a client gets of an
// answer, and what it sends back of it is what the model has to get, with the reasoning.
func TestResponsesHalfCharactersAnywhere(t *testing.T) {
	to := targetOf(v1alpha1.AIDialectAnthropic)
	stream := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a \ud83d"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"\ude80 b ` + "\xf0\x9f" + `"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"Let me \ud83d"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"c2ln\ud83d"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"redacted_thinking","data":"cmVk` + "\xf0" + `"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_\ud83d","name":"get_\ud83d","input":{}}}`,
		`{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{\"a\":\"\ud83d"}}`,
		`{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"\"}"}}`,
		`{"type":"content_block_stop","index":4}`,
		`{"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"toolu_\ud83e","name":"get_time","input":{}}}`,
		`{"type":"content_block_stop","index":5}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`,
	}
	document := `{"content":[{"type":"text","text":"a \ud83d"},{"type":"text","text":"\ude80 b ` + "\xf0\x9f" + `"},` +
		`{"type":"thinking","thinking":"Let me \ud83d","signature":"c2ln\ud83d"},{"type":"redacted_thinking","data":"cmVk` + "\xf0" + `"},` +
		`{"type":"tool_use","id":"toolu_\ud83d","name":"get_\ud83d","input":{"a":"\ud83d"}},` +
		`{"type":"tool_use","id":"toolu_\ud83e","name":"get_time","input":{}}],"stop_reason":"tool_use"}`
	for _, c := range []struct {
		name   string
		answer func(body string) []*Event
		// half is what the arguments have, a JSON text, in the place of the half.
		half string
	}{
		{"a stream", func(body string) []*Event { return respondTo(t, to, body, stream...) }, "\ufffd"},
		{"a document as a stream", func(body string) []*Event { return respondWith(t, to, body, document) }, `\ufffd`},
	} {
		r := requestOf(t, weather(reasoned+asStream))
		events := c.answer(r.body(t))
		checkResponse(t, c.name, events, "completed", "message \"a \ufffd\" \"\ufffd b ??\"", "reasoning \"Let me \ufffd\" [t c2ln\ufffd]",
			"reasoning [r cmVk?]", "call toolu_\ufffd get_\ufffd {\"a\":\""+c.half+"\"}",
			// The client knows both calls by the same ID otherwise.
			"call call_ruralz_"+nodeMark+"_4 get_time {}")
		r.goesOn(t, c.name, events)
		call, err := facadeCallOf(responsesPath, r.body(t), to, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Anthropic takes no such ID of a call.
		want := "{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"a \ufffd\"},{\"type\":\"text\",\"text\":\"\ufffd b ??\"}," +
			"{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"c2ln\ufffd\"},{\"type\":\"redacted_thinking\",\"data\":\"cmVk?\"}," +
			"{\"type\":\"tool_use\",\"id\":\"call_F9o8HmqAJHidG2D5ns1ArB7y\",\"name\":\"get_\ufffd\",\"input\":{\"a\":\"" + c.half + "\"}}," +
			`{"type":"tool_use","id":"call_ruralz_` + nodeMark + `_4","name":"get_time","input":{}}]}`
		if got := turnOf(t, call, 1); got != want || strings.Contains(string(call.Echo), "input_transformations") {
			t.Errorf("%s: the model gets back\n%s, want\n%s", c.name, got, want)
		}
	}

	// The probability of a token comes with the token, and the token with its other half.
	token := func(piece, token string) string {
		return `{"choices":[{"index":0,"delta":{"content":"` + piece + `"},"logprobs":{"content":[{"token":"` + token + `","logprob":-1}]}}]}`
	}
	events := respondTo(t, targetOf(v1alpha1.AIDialectMistral), weather(`,"include":["message.output_text.logprobs"]`+asStream),
		token(`\ud83d`, `\ud83d`), token("\x80", "\x80"), token("\xf0\x9f", "\xf0\x9f"), token("\x9a\x80", "\x9a\x80"),
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
	checkResponse(t, "tokens", events, "completed", "message \"\ufffd?\U0001f680\""+
		" <\"\ufffd\" -1 [239 191 189]>"+` <"?" -1 [63]> <"??" -1 [63 63]> <"??" -1 [63 63]>`)
	if got, want := deltasOf(t, events), []string{"", `\ufffd?`, "", "\U0001f680"}; !slices.Equal(got, want) {
		t.Errorf("the client gets %q, want %q", got, want)
	}
}
