// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package aiclient

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// mark is in the IDs of the items that one Node makes of one answer.
const mark = "ruralz_0123456789abcDEF"

// responseOf is a response with the status and what else changes until its end.
func responseOf(status, completed, details, output, usage string) string {
	return `{"id":"resp_1","object":"response","created_at":7,"status":"` + status + `","completed_at":` + completed + `,"error":null,"incomplete_details":` + details + `,` +
		`"model":"m","output":[` + output + `],"usage":` + usage + `,"access_programs":null,"background":false,"instructions":null,"max_output_tokens":null,` +
		`"max_tool_calls":null,"metadata":{},"parallel_tool_calls":true,"previous_response_id":null,"prompt_cache_key":null,"reasoning":{"effort":null,"summary":null},` +
		`"safety_identifier":null,"store":false,"temperature":null,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_logprobs":0,"top_p":null,` +
		`"truncation":"disabled","user":null}`
}

const (
	thought = `{"id":"rs_` + mark + `_0","type":"reasoning","summary":[{"type":"summary_text","text":"Hmm."}],"encrypted_content":"sealed"}`
	message = `{"id":"msg_` + mark + `_1","type":"message","status":"completed","role":"assistant","content":[` +
		`{"type":"output_text","text":"Hello.","annotations":[],"logprobs":[{"token":"Hello.","logprob":-0.5,"bytes":[72],"top_logprobs":[{"token":"Hello.","logprob":-0.5,"bytes":[72]}]}]},{"type":"refusal","refusal":"No."}]}`
	call = `{"id":"fc_` + mark + `_2","type":"function_call","status":"completed","call_id":"call_1","name":"f","arguments":"{\"a\":1}"}`
	used = `{"input_tokens":5,"input_tokens_details":{"cached_tokens":1,"cache_write_tokens":0},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":12}`
)

// document is an answer that has each kind of an item.
func document() string {
	return responseOf("completed", "9", "null", thought+","+message+","+call, used)
}

// stream is the same one in its events, which have no numbers yet.
func stream() []string {
	const at, logprob = `"item_id":"%s_` + mark + `_%d","output_index":%[2]d,`, `{"token":"Hello.","logprob":-0.5,"bytes":[72],"top_logprobs":[{"token":"Hello.","logprob":-0.5,"bytes":[72]}]}`
	rs, msg, fc := fmt.Sprintf(at, "rs", 0), fmt.Sprintf(at, "msg", 1), fmt.Sprintf(at, "fc", 2)
	begun := responseOf("in_progress", "null", "null", "", "null")
	return []string{
		`{"type":"response.created","response":` + begun + `}`,
		`{"type":"response.in_progress","response":` + begun + `}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_` + mark + `_0","type":"reasoning","summary":[]}}`,
		`{"type":"response.reasoning_summary_part.added",` + rs + `"summary_index":0,"part":{"type":"summary_text","text":""}}`,
		`{"type":"response.reasoning_summary_text.delta",` + rs + `"summary_index":0,"delta":"Hmm."}`,
		`{"type":"response.reasoning_summary_text.done",` + rs + `"summary_index":0,"text":"Hmm."}`,
		`{"type":"response.reasoning_summary_part.done",` + rs + `"summary_index":0,"part":{"type":"summary_text","text":"Hmm."}}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + thought + `}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_` + mark + `_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.content_part.added",` + msg + `"content_index":0,"part":{"type":"output_text","text":"","annotations":[],"logprobs":[]}}`,
		`{"type":"response.output_text.delta",` + msg + `"content_index":0,"delta":"Hello.","logprobs":[` + logprob + `]}`,
		`{"type":"response.output_text.done",` + msg + `"content_index":0,"text":"Hello.","logprobs":[` + logprob + `]}`,
		`{"type":"response.content_part.done",` + msg + `"content_index":0,"part":{"type":"output_text","text":"Hello.","annotations":[],"logprobs":[` + logprob + `]}}`,
		`{"type":"response.content_part.added",` + msg + `"content_index":1,"part":{"type":"refusal","refusal":""}}`,
		`{"type":"response.refusal.delta",` + msg + `"content_index":1,"delta":"No."}`,
		`{"type":"response.refusal.done",` + msg + `"content_index":1,"refusal":"No."}`,
		`{"type":"response.content_part.done",` + msg + `"content_index":1,"part":{"type":"refusal","refusal":"No."}}`,
		`{"type":"response.output_item.done","output_index":1,"item":` + message + `}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_` + mark + `_2","type":"function_call","status":"in_progress","call_id":"call_1","name":"f","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta",` + fc + `"delta":"{\"a\":"}`,
		`{"type":"response.function_call_arguments.delta",` + fc + `"delta":"1}"}`,
		`{"type":"response.function_call_arguments.done",` + fc + `"arguments":"{\"a\":1}"}`,
		`{"type":"response.output_item.done","output_index":2,"item":` + call + `}`,
		`{"type":"response.completed","response":` + document() + `}`,
	}
}

// problem is the event with which a Node ends a stream.
const problem = `{"error":{"message":"Bad Gateway (RZ-AI-009)","type":"server_error","param":null,"code":"RZ-AI-009"},"type":"error",` +
	`"message":"Bad Gateway (RZ-AI-009)","param":null,"title":"Bad Gateway","status":502,"code":"RZ-AI-009","requestId":"request-1"}`

// framed returns the events as a client gets them, each with its number.
func framed(events []string) string {
	var b strings.Builder
	for i, e := range events {
		_, rest, _ := strings.Cut(e, `"type":"`)
		if strings.HasPrefix(e, `{"error"`) {
			_, rest, _ = strings.Cut(e, `},"type":"`)
		}
		name, _, _ := strings.Cut(rest, `"`)
		fmt.Fprintf(&b, "event: %s\ndata: %s,\"sequence_number\":%d}\n\n", name, strings.TrimSuffix(e, "}"), i)
	}
	return b.String()
}

// TestReader: an answer as OpenAI sends it has nothing wrong, in a stream as in a document.
func TestReader(t *testing.T) {
	want := []string{"completed", `reasoning "Hmm." [<sealed>]`, `message "Hello." <"Hello." -0.5 [72] | "Hello." -0.5 [72]> refusal "No."`, `call call_1 f {"a":1}`, "usage 5 (1 read, 0 written) + 7 (2 reasoning) = 12"}
	for name, got := range map[string]string{"a document": document(), "a stream": framed(stream())} {
		c := &Reader{}
		c.ReadAll([]byte(got), name == "a stream")
		c.Check(t, name)
		if lines := c.Report(func(s string) string { return "<" + s + ">" }); !slices.Equal(lines, want) {
			t.Errorf("%s: the client has\n%s\nwant\n%s", name, strings.Join(lines, "\n"), strings.Join(want, "\n"))
		}
		if c.Text() != "Hello.No." || c.Document != (name == "a document") || c.Problem != nil {
			t.Errorf("%s: the text is %q, a document: %v, a problem: %v", name, c.Text(), c.Document, c.Problem)
		}
	}
	c := &Reader{}
	c.ReadAll([]byte(framed(append(stream()[:11], problem))), true)
	c.Check(t, "a stream that the Node ends")
	if c.Final != nil || c.Problem["code"] != "RZ-AI-009" {
		t.Errorf("a stream that the Node ends has the response %v and the problem %v", c.Final, c.Problem)
	}
}

// TestReaderComplains: whatever breaks the order of the events, or what one of them says of
// the others, is wrong.
func TestReaderComplains(t *testing.T) {
	at := func(events []string, typ string) int {
		i := slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, `{"type":"`+typ+`"`) })
		if i < 0 {
			t.Fatalf("there is no event %s", typ)
		}
		return i
	}
	drop := func(typ string) func([]string) []string {
		return func(events []string) []string { i := at(events, typ); return slices.Delete(events, i, i+1) }
	}
	change := func(typ, old, with string) func([]string) []string {
		return func(events []string) []string {
			i := at(events, typ)
			if !strings.Contains(events[i], old) {
				t.Fatalf("the event %s has no %s", typ, old)
			}
			events[i] = strings.Replace(events[i], old, with, 1)
			return events
		}
	}
	swap := func(a, b string) func([]string) []string {
		return func(events []string) []string {
			i, j := at(events, a), at(events, b)
			events[i], events[j] = events[j], events[i]
			return events
		}
	}
	for _, tc := range []struct {
		name string
		with func(events []string) []string
		want string
	}{
		{"no response.created", drop("response.created"), "response.in_progress is event 0"},
		{"no response.in_progress", drop("response.in_progress"), "response.output_item.added is event 1"},
		{"another response in progress", change("response.in_progress", `"model":"m"`, `"model":"n"`), "and the first event"},
		{"a response that starts with a usage", change("response.created", `"usage":null`, `"usage":`+used), "starts with"},
		{"an item that does not begin", drop("response.output_item.added"), "about item 0 of 0"},
		{"an item that does not end", drop("response.output_item.done"), "before its item 0"},
		{"an item that begins with its text", change("response.output_item.added", `"summary":[]`, `"summary":[{"type":"summary_text","text":"Hmm."}]`), "item 0 begins with"},
		{"an item without a number of its own", change("response.output_item.added", `"output_index":0`, `"output_index":1`), "item 1 begins behind 0"},
		{"an item with the ID of a provider", change("response.output_item.added", "rs_"+mark+"_0", "rs_123"), "which no Node has made"},
		{"another ID at the end of an item", change("response.output_item.done", mark+"_0", strings.ToLower(mark)+"_0"), "has begun with"},
		{"a part that does not begin", drop("response.content_part.added"), "is about part 0 of 0"},
		{"a part that does not end", drop("response.content_part.done"), "before the last one has ended"},
		{"a part that begins with its text", change("response.content_part.added", `"text":""`, `"text":"Hello."`), "a part begins with"},
		{"another text at the end of a part", change("response.content_part.done", `"Hello.","annotations"`, `"Hello!","annotations"`), "a part ends with"},
		{"a text that is not done", drop("response.output_text.done"), "a part ends with"},
		{"a delta behind the text", swap("response.output_text.delta", "response.output_text.done"), "comes when the text is done"},
		{"a delta that is lost", drop("response.function_call_arguments.delta"), "has the text"},
		{"a delta that says nothing", change("response.refusal.delta", `"No."`, `""`), "says nothing"},
		{"a delta of another kind", change("response.refusal.delta", `"type":"response.refusal.delta"`, `"type":"response.output_text.delta","logprobs":[]`), "is about a part of type refusal"},
		{"a delta for another item", change("response.refusal.delta", `"msg_`, `"fc_`), "is about the item"},
		{"log probabilities that are lost", change("response.output_text.done", `"logprob":-0.5`, `"logprob":-0.25`), "has the log probabilities"},
		{"an event without a member", change("response.output_text.done", `"text":"Hello.",`, ``), "has the text"},
		{"an event with one that is not known", change("response.output_text.done", `"text"`, `"x":1,"text"`), "has a member x"},
		{"an event that is not known", change("response.refusal.delta", `response.refusal.delta`, `response.refusal.changed`), "the a_known_type"},
		{"another text at the end", change("response.completed", `"text":"Hello."`, `"text":"Hello!"`), "ends with the output"},
		{"another head at the end", change("response.completed", `"created_at":7`, `"created_at":8`), "ends with the created_at"},
		{"a response that is stored", change("response.completed", `"store":false`, `"store":true`), "store true"},
		{"a reason for an answer that is complete", change("response.completed", `"incomplete_details":null`, `"incomplete_details":{"reason":"max_output_tokens"}`), "incomplete for the reason"},
		{"another status than that of the event", change("response.completed", `"status":"completed","completed_at":9,"error":null,"incomplete_details":null`, `"status":"incomplete","completed_at":null,"error":null,"incomplete_details":{"reason":"max_output_tokens"}`), "has the status of response.incomplete"},
		{"no end", drop("response.completed"), "the answer does not end"},
		{"an event behind the end", func(events []string) []string { return append(events, events[10]) }, "comes after the end"},
		{"an event behind a problem", func(events []string) []string { return slices.Insert(events, 11, problem) }, "comes after the end"},
		{"a problem that says two things", func(events []string) []string {
			return append(events[:11], strings.Replace(problem, `"code":"RZ-AI-009"}`, `"code":"RZ-AI-008"}`, 1))
		}, "and the error in it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Reader{}
			c.ReadAll([]byte(framed(tc.with(stream()))), true)
			if c.Final == nil && c.Problem == nil {
				c.wrong("the answer does not end")
			}
			if got := strings.Join(c.Wrong, "\n"); !strings.Contains(got, tc.want) || (got == "") != (tc.want == "") {
				t.Errorf("the client finds\n%s\nwant %q in it", got, tc.want)
			}
		})
	}
	t.Run("another number", func(t *testing.T) {
		c := &Reader{}
		c.ReadAll([]byte(strings.Replace(framed(stream()), `"sequence_number":5`, `"sequence_number":6`, 1)), true)
		if got := strings.Join(c.Wrong, "\n"); !strings.Contains(got, "has the number 6") {
			t.Errorf("the client finds %q", got)
		}
	})
	t.Run("another name", func(t *testing.T) {
		c := &Reader{}
		c.ReadAll([]byte(strings.Replace(framed(stream()), "event: response.refusal.done", "event: response.refusal.delta", 1)), true)
		if got := strings.Join(c.Wrong, "\n"); !strings.Contains(got, "with the name response.refusal.delta is of type response.refusal.done") {
			t.Errorf("the client finds %q", got)
		}
	})
	t.Run("arguments that are no JSON", func(t *testing.T) {
		document := strings.Replace(document(), `{\"a\":1}`, `{\"a\":`, 1)
		c, odd := &Reader{}, &Reader{Odd: true}
		c.ReadAll([]byte(document), false)
		odd.ReadAll([]byte(document), false)
		if got := strings.Join(c.Wrong, "\n"); !strings.Contains(got, "has the arguments") || len(odd.Wrong) > 0 {
			t.Errorf("the client finds %q, and one that knows of them %q", got, odd.Wrong)
		}
	})
}
