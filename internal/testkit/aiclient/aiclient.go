// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package aiclient is a client of the Responses API for tests. It reads the answers that a
// Node writes itself, from what a provider of another API has said, and it is stricter than
// any SDK. It has the rules of those for Python and JavaScript, which put the response
// together from the events of a stream
// (https://github.com/openai/openai-python/blob/main/src/openai/lib/streaming/responses/_responses.py,
// https://github.com/openai/openai-node/blob/master/src/lib/responses/response-accumulator.ts),
// and beside them whatever else OpenAI would not send is an error. It reads the API with
// nothing of the code that writes it.
package aiclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Reader reads one answer, a document or the events of a stream, in their order.
type Reader struct {
	// Odd is set for an answer in which the arguments of a call need not be a JSON text.
	Odd bool

	// Document is set for an answer that is one. Final is that, or the response in the
	// last event, and First the one in the first event.
	Document     bool
	First, Final map[string]any
	// Problem is the event with which a Node has ended the stream in the place of the last
	// one.
	Problem map[string]any
	// Wrong is what the answer has that OpenAI would not send.
	Wrong []string

	// next is the number of the next event.
	next  int
	items []*builtItem
}

// builtItem is what the events have said of an item.
type builtItem struct {
	item  map[string]any
	texts []*builtText
	done  bool
}

// builtText is a part of an item, or the arguments of a call. It is done once the client
// has all of its text, and over when the part has ended.
type builtText struct {
	typ, text  string
	likely     []any
	done, over bool
}

// shape says what an object has: the names of its members, each with a colon and a letter
// for what it is, s for a string, n for a number, b for true or false, l for a list and o
// for an object. A question mark says that it may be null, and a star in front of the name
// that it need not be there.
type shape string

const (
	responseShape shape = "id:s object:s created_at:n status:s completed_at:n? error:o? incomplete_details:o? model:s " +
		"*service_tier:s output:l usage:o? access_programs:o? background:b instructions:s? max_output_tokens:n? " +
		"max_tool_calls:n? metadata:o parallel_tool_calls:b previous_response_id:s? prompt_cache_key:s? reasoning:o " +
		"safety_identifier:s? store:b temperature:n? text:o tool_choice:so tools:l top_logprobs:n top_p:n? truncation:s " +
		"user:s? *input_transformations:l"
	usageShape   shape = "input_tokens:n input_tokens_details:o output_tokens:n output_tokens_details:o total_tokens:n"
	messageShape shape = "id:s type:s status:s role:s content:l"
	callShape    shape = "id:s type:s status:s call_id:s name:s arguments:s"
	thoughtShape shape = "id:s type:s summary:l *encrypted_content:s"
	logprobShape shape = "token:s logprob:n bytes:l top_logprobs:l"
	likelyShape  shape = "token:s logprob:n bytes:l"
)

// partShape returns the shape of a part of an item.
func partShape(typ string) shape {
	switch typ {
	case "output_text":
		return "type:s text:s annotations:l logprobs:l"
	case "refusal":
		return "type:s refusal:s"
	case "summary_text":
		return "type:s text:s"
	default:
		return "a_known_type:s"
	}
}

// eventShape returns the shape of an event.
func eventShape(typ string) shape {
	const event, text = "type:s sequence_number:n ", "item_id:s output_index:n "
	switch typ {
	case "response.created", "response.in_progress", "response.completed", "response.incomplete":
		return event + "response:o"
	case "response.output_item.added", "response.output_item.done":
		return event + "output_index:n item:o"
	case "response.content_part.added", "response.content_part.done":
		return event + text + "content_index:n part:o"
	case "response.output_text.delta":
		return event + text + "content_index:n delta:s logprobs:l"
	case "response.output_text.done":
		return event + text + "content_index:n text:s logprobs:l"
	case "response.refusal.delta":
		return event + text + "content_index:n delta:s"
	case "response.refusal.done":
		return event + text + "content_index:n refusal:s"
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		return event + text + "summary_index:n part:o"
	case "response.reasoning_summary_text.delta":
		return event + text + "summary_index:n delta:s"
	case "response.reasoning_summary_text.done":
		return event + text + "summary_index:n text:s"
	case "response.function_call_arguments.delta":
		return event + text + "delta:s"
	case "response.function_call_arguments.done":
		// Format.Replay gives the name of the function too, as OpenAI did in 2026.
		return event + text + "arguments:s *name:s"
	case "error":
		// It has a problem document too, whose members are those of a Node
		// (docs/architecture/06-ai-llm-gateway.md "Error answers").
		return event + "error:o message:s param:s? code:s title:s status:n *detail:s requestId:s"
	default:
		return "a_known_type:s"
	}
}

// wrong records what an answer has that OpenAI would not send.
func (c *Reader) wrong(format string, args ...any) {
	c.Wrong = append(c.Wrong, fmt.Sprintf(format, args...))
}

// shaped returns v as an object, and what is wrong with its members.
func (c *Reader) shaped(what string, v any, want shape) map[string]any {
	o, ok := v.(map[string]any)
	if !ok {
		c.wrong("%s is %v, and no object", what, v)
		return nil
	}
	known := map[string]bool{}
	for _, m := range strings.Fields(string(want)) {
		name, kinds, _ := strings.Cut(m, ":")
		name, optional := strings.CutPrefix(name, "*")
		known[name] = true
		v, there := o[name]
		kind := ""
		switch v.(type) {
		case string:
			kind = "s"
		case float64:
			kind = "n"
		case bool:
			kind = "b"
		case []any:
			kind = "l"
		case map[string]any:
			kind = "o"
		default:
			kind = "?"
		}
		if there && !strings.Contains(kinds, kind) || !there && !optional {
			c.wrong("%s has the %s %v (there: %v), want one of %s", what, name, v, there, kinds)
		}
	}
	for name := range o {
		if !known[name] {
			c.wrong("%s has a member %s", what, name)
		}
	}
	return o
}

// String returns the string that o has in name.
func String(o map[string]any, name string) string {
	s, _ := o[name].(string)
	return s
}

// List returns the list that o has in name.
func List(o map[string]any, name string) []any {
	l, _ := o[name].([]any)
	return l
}

// ReadAll reads all that the client has got of an answer, which is a stream or not.
func (c *Reader) ReadAll(got []byte, stream bool) {
	if !stream {
		c.Read(got)
		return
	}
	for frame := range bytes.SplitAfterSeq(got, []byte("\n\n")) {
		if len(frame) > 0 {
			c.Read(frame)
		}
	}
}

// Read reads a document or an event of a stream.
func (c *Reader) Read(frame []byte) {
	if c.Final != nil || c.Problem != nil {
		c.wrong("%q comes after the end", frame)
		return
	}
	text, event := bytes.CutPrefix(frame, []byte("event: "))
	name := ""
	if c.Document = !event; event {
		line, rest, _ := bytes.Cut(text, []byte("\n"))
		data, some := bytes.CutPrefix(rest, []byte("data: "))
		data, ended := bytes.CutSuffix(data, []byte("\n\n"))
		if name, text = string(line), data; !some || !ended || bytes.ContainsAny(data, "\r\n") {
			c.wrong("%q is no event with one line of data", frame)
		}
	}
	if err := jsonval.Validate(text, jsonval.ScanOptions{}); err != nil {
		c.wrong("%q: %v", text, err)
	}
	var o map[string]any
	if err := json.Unmarshal(text, &o); err != nil {
		c.wrong("%q: %v", text, err)
		return
	}
	if !event {
		c.ends("the document", o)
		return
	}
	o = c.shaped("the event "+name, o, eventShape(name))
	if typ := String(o, "type"); typ != name || o["sequence_number"] != float64(c.next) {
		c.wrong("event %d with the name %s is of type %s and has the number %v", c.next, name, typ, o["sequence_number"])
	}
	c.next++
	c.event(name, o)
}

// event reads the event o of a stream.
func (c *Reader) event(name string, o map[string]any) {
	switch name {
	case "response.created", "response.in_progress":
		r := c.response(name, o["response"], "in_progress")
		if want := map[string]int{"response.created": 1, "response.in_progress": 2}[name]; c.next != want {
			c.wrong("%s is event %d", name, c.next-1)
		}
		if c.First == nil {
			c.First = r
		} else if !reflect.DeepEqual(r, c.First) {
			c.wrong("%s has the response %v, and the first event %v", name, r, c.First)
		}
		return
	case "response.completed", "response.incomplete":
		c.ends(name, o["response"])
		if status := "response." + String(c.Final, "status"); status != name {
			c.wrong("%s has the status of %s", name, status)
		}
		return
	case "error":
		e := c.shaped("the error", o["error"], "message:s type:s param:s? code:s")
		if c.Problem = o; e["message"] != o["message"] || e["code"] != o["code"] || e["param"] != o["param"] {
			c.wrong("the event says %v, and the error in it %v", o, e)
		}
		return
	}
	if c.next < 3 {
		c.wrong("%s is event %d", name, c.next-1)
	}
	index, _ := o["output_index"].(float64)
	at := int(index)
	if name == "response.output_item.added" {
		if at != len(c.items) {
			c.wrong("item %d begins behind %d", at, len(c.items))
			return
		}
		c.begins(at, c.item(name, at, o["item"], "in_progress"))
		return
	}
	if at < 0 || at >= len(c.items) || c.items[at].done {
		c.wrong("%s is about item %d of %d, or one that has ended", name, at, len(c.items))
		return
	}
	i := c.items[at]
	if name == "response.output_item.done" {
		c.finishes(at, c.item(name, at, o["item"], ""))
		return
	}
	if id := String(i.item, "id"); o["item_id"] != id {
		c.wrong("%s is about the item %v, and item %d is %s", name, o["item_id"], at, id)
	}
	c.text(name, i, o)
}

// text reads an event about a text of the item i.
func (c *Reader) text(name string, i *builtItem, o map[string]any) {
	of := map[string]string{
		"output_text": "message", "refusal": "message", "content_part": "message",
		"reasoning_summary_part": "reasoning", "reasoning_summary_text": "reasoning", "function_call_arguments": "function_call",
	}
	what, event, _ := strings.Cut(strings.TrimPrefix(name, "response."), ".")
	if typ := String(i.item, "type"); of[what] != typ {
		c.wrong("%s is about an item of type %s", name, typ)
		return
	}
	at := 0.0
	switch of[what] {
	case "message":
		at, _ = o["content_index"].(float64)
	case "reasoning":
		at, _ = o["summary_index"].(float64)
	}
	if event == "added" {
		if n := len(i.texts); int(at) != n || n > 0 && !i.texts[n-1].over {
			c.wrong("part %v begins behind %d, or before the last one has ended", at, n)
			return
		}
		x := &builtText{likely: []any{}}
		i.texts = append(i.texts, x)
		p, _ := o["part"].(map[string]any)
		if x.typ = String(p, "type"); !reflect.DeepEqual(p, x.part()) {
			c.wrong("a part begins with %v, want %v", p, x.part())
		}
		return
	}
	if int(at) != len(i.texts)-1 || i.texts[int(at)].over {
		c.wrong("%s is about part %v of %d, or one that has ended", name, at, len(i.texts))
		return
	}
	x := i.texts[int(at)]
	if strings.HasSuffix(what, "_part") {
		if p := o["part"]; !x.done || !reflect.DeepEqual(p, x.part()) {
			c.wrong("a part ends with %v (its text is done: %v), want %v", p, x.done, x.part())
		}
		x.over = true
		return
	}
	if typ, want := strings.TrimPrefix(what, "reasoning_"), x.typ; typ != want {
		c.wrong("%s is about a part of type %s", name, want)
	}
	if x.done {
		c.wrong("%s comes when the text is done", name)
	}
	if what == "output_text" {
		c.tokens(List(o, "logprobs"))
	}
	if event == "delta" {
		piece := String(o, "delta")
		if piece == "" && len(List(o, "logprobs")) == 0 {
			c.wrong("%s says nothing", name)
		}
		x.text += piece
		x.likely = append(x.likely, List(o, "logprobs")...)
		return
	}
	member := map[string]string{"refusal": "refusal", "function_call_arguments": "arguments"}[what]
	if member == "" {
		member = "text"
	}
	if got := o[member]; got != x.text {
		c.wrong("%s has the text %q, want %q", name, got, x.text)
	}
	if got, some := o["logprobs"]; some && !reflect.DeepEqual(got, any(x.likely)) {
		c.wrong("%s has the log probabilities %v, want %v", name, got, x.likely)
	}
	x.done = true
}

// part returns the part that x is.
func (x *builtText) part() map[string]any {
	switch x.typ {
	case "output_text":
		return map[string]any{"type": x.typ, "text": x.text, "annotations": []any{}, "logprobs": x.likely}
	case "refusal":
		return map[string]any{"type": x.typ, "refusal": x.text}
	default:
		return map[string]any{"type": x.typ, "text": x.text}
	}
}

// begins adds the item, in which nothing is yet.
func (c *Reader) begins(at int, item map[string]any) {
	i := &builtItem{item: item}
	for _, other := range c.items {
		if id := String(item, "call_id"); String(other.item, "id") == String(item, "id") || id != "" && String(other.item, "call_id") == id {
			c.wrong("item %d has an ID that another one has: %v", at, item)
		}
	}
	if len(List(item, "content"))+len(List(item, "summary"))+len(String(item, "arguments")+String(item, "encrypted_content")) > 0 {
		c.wrong("item %d begins with %v", at, item)
	}
	if String(item, "type") == "function_call" {
		i.texts = []*builtText{{typ: "function_call_arguments"}}
	}
	c.items = append(c.items, i)
}

// finishes ends the item, which has all that the events before have said of it.
func (c *Reader) finishes(at int, item map[string]any) {
	i := c.items[at]
	parts := []any{}
	for _, x := range i.texts {
		if x.typ == "function_call_arguments" {
			x.over = x.done
			if args := String(item, "arguments"); args != x.text {
				c.wrong("item %d ends with the arguments %q, want %q", at, args, x.text)
			}
		}
		if !x.over {
			c.wrong("item %d ends before its part %v", at, x)
		}
		parts = append(parts, x.part())
	}
	for _, name := range []string{"content", "summary"} {
		if got, some := item[name]; some && !reflect.DeepEqual(got, any(parts)) {
			c.wrong("item %d ends with the parts %v, want %v", at, got, parts)
		}
	}
	for _, name := range []string{"id", "type", "call_id", "name", "role"} {
		if item[name] != i.item[name] {
			c.wrong("item %d ends with the %s %v, and has begun with %v", at, name, item[name], i.item[name])
		}
	}
	i.item, i.done = item, true
}

// item checks an item of the answer: its members, its ID, and what is in it. One in a
// document or in the last event has the status "".
func (c *Reader) item(what string, at int, v any, status string) map[string]any {
	o, _ := v.(map[string]any)
	what = fmt.Sprintf("item %d of %s", at, what)
	start, want := "", shape("a_known_type:s")
	switch String(o, "type") {
	case "message":
		if start, want = "msg_", messageShape; String(o, "role") != "assistant" {
			c.wrong("%s is of the role %v", what, o["role"])
		}
	case "function_call":
		if start, want = "fc_", callShape; String(o, "call_id") == "" {
			c.wrong("%s has no call_id", what)
		}
	case "reasoning":
		start, want = "rs_", thoughtShape
	}
	if o = c.shaped(what, v, want); o == nil {
		return nil
	}
	mark, made := strings.CutPrefix(String(o, "id"), start+"ruralz_")
	mark, own := strings.CutSuffix(mark, fmt.Sprintf("_%d", at))
	if !made || !own || len(mark) != 16 || strings.ContainsFunc(mark, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	}) {
		c.wrong("%s has the ID %v, which no Node has made", what, o["id"])
	}
	for _, p := range slices.Concat(List(o, "content"), List(o, "summary")) {
		part, _ := p.(map[string]any)
		part = c.shaped("a part of "+what, part, partShape(String(part, "type")))
		if len(List(part, "annotations")) > 0 {
			c.wrong("%s has the annotations %v", what, part["annotations"])
		}
		c.tokens(List(part, "logprobs"))
	}
	if start == "rs_" {
		return o
	}
	got := String(o, "status")
	if status != "" && got != status || status == "" && got != "completed" && got != "incomplete" {
		c.wrong("%s has the status %s, want %s", what, got, status)
	}
	if args := String(o, "arguments"); start == "fc_" && got == "completed" && !c.Odd {
		if err := jsonval.Validate([]byte(args), jsonval.ScanOptions{}); err != nil {
			c.wrong("%s has the arguments %q: %v", what, args, err)
		}
	}
	return o
}

// tokens checks log probabilities.
func (c *Reader) tokens(all []any) {
	for _, v := range all {
		t := c.shaped("a token", v, logprobShape)
		for _, top := range List(t, "top_logprobs") {
			c.shaped("a likely token", top, likelyShape)
		}
	}
}

// response checks a response, whose status is the one that is given, or that of an answer
// which has ended.
func (c *Reader) response(what string, v any, status string) map[string]any {
	r := c.shaped(what, v, responseShape)
	got, output := String(r, "status"), List(r, "output")
	details, reason := c.reason(what, r)
	created, _ := r["created_at"].(float64)
	switch at, _ := r["completed_at"].(float64); {
	case String(r, "object") != "response" || String(r, "id") == "" || String(r, "model") == "":
		c.wrong("%s is %v", what, r)
	case status != "":
		if got != status || at != 0 || details || len(output) > 0 || r["usage"] != nil {
			c.wrong("%s starts with %v", what, r)
		}
	case got == "completed":
		if at < created || details {
			c.wrong("%s was completed at %v, made at %v, incomplete for the reason %q", what, at, created, reason)
		}
	case got != "incomplete" || at != 0 || reason != "max_output_tokens" && reason != "content_filter":
		c.wrong("%s has the status %s, was completed at %v and is incomplete for the reason %q", what, got, at, reason)
	}
	if r["error"] != nil || r["store"] != false || r["previous_response_id"] != nil {
		c.wrong("%s has the error %v, store %v and previous_response_id %v", what, r["error"], r["store"], r["previous_response_id"])
	}
	if u := r["usage"]; u != nil {
		u := c.shaped("the usage of "+what, u, usageShape)
		c.shaped("the input_tokens_details of "+what, u["input_tokens_details"], "cached_tokens:n cache_write_tokens:n")
		c.shaped("the output_tokens_details of "+what, u["output_tokens_details"], "reasoning_tokens:n")
	}
	for i, item := range output {
		item := c.item(what, i, item, "")
		if String(item, "status") == "incomplete" && (i != len(output)-1 || got != "incomplete") {
			c.wrong("item %d of %d is incomplete in a response that is %s", i, len(output), got)
		}
	}
	return r
}

// reason returns why the response r is incomplete, if it is.
func (c *Reader) reason(what string, r map[string]any) (some bool, reason string) {
	v := r["incomplete_details"]
	if v == nil {
		return false, ""
	}
	return true, String(c.shaped("the incomplete_details of "+what, v, "reason:s"), "reason")
}

// ends reads the whole answer, which has what the events have said.
func (c *Reader) ends(what string, v any) {
	r := c.response(what, v, "")
	if c.Final = r; c.Document || r == nil {
		return
	}
	output := []any{}
	for i, item := range c.items {
		if !item.done {
			c.wrong("the answer ends before its item %d", i)
		}
		output = append(output, any(item.item))
	}
	if got := r["output"]; !reflect.DeepEqual(got, any(output)) {
		c.wrong("the answer ends with the output %v, want %v", got, output)
	}
	for name := range c.First {
		switch name {
		case "status", "completed_at", "incomplete_details", "output", "usage":
		default:
			if !reflect.DeepEqual(r[name], c.First[name]) {
				c.wrong("the answer ends with the %s %v, and has begun with %v", name, r[name], c.First[name])
			}
		}
	}
	if len(r) != len(c.First) {
		c.wrong("the answer ends with %d members, and has begun with %d", len(r), len(c.First))
	}
}

// Text returns all that the model has said in the answer, its refusals included.
func (c *Reader) Text() string {
	text := ""
	for _, item := range List(c.Final, "output") {
		o, _ := item.(map[string]any)
		for _, p := range List(o, "content") {
			part, _ := p.(map[string]any)
			text += String(part, "text") + String(part, "refusal")
		}
	}
	return text
}

// Report returns what a client has of the answer in a few lines: how it ended, each item,
// and the usage. Of reasoning that is encrypted it has what open makes of it.
func (c *Reader) Report(open func(sealed string) string) []string {
	if c.Final == nil {
		return []string{"no end"}
	}
	status := String(c.Final, "status")
	if details, _ := c.Final["incomplete_details"].(map[string]any); details != nil {
		status += ": " + String(details, "reason")
	}
	out := []string{status}
	for _, v := range List(c.Final, "output") {
		out = append(out, reportItem(v, open))
	}
	if u, _ := c.Final["usage"].(map[string]any); u != nil {
		in, _ := u["input_tokens_details"].(map[string]any)
		of, _ := u["output_tokens_details"].(map[string]any)
		out = append(out, fmt.Sprintf("usage %v (%v read, %v written) + %v (%v reasoning) = %v", u["input_tokens"],
			in["cached_tokens"], in["cache_write_tokens"], u["output_tokens"], of["reasoning_tokens"], u["total_tokens"]))
	}
	return out
}

// reportItem returns an item in one line.
func reportItem(v any, open func(sealed string) string) string {
	o, _ := v.(map[string]any)
	line := String(o, "type")
	if line == "function_call" {
		line = fmt.Sprintf("call %s %s %s", String(o, "call_id"), String(o, "name"), String(o, "arguments"))
	}
	for _, p := range slices.Concat(List(o, "summary"), List(o, "content")) {
		part, _ := p.(map[string]any)
		if text, refuses := part["refusal"]; refuses {
			line += fmt.Sprintf(" refusal %q", text)
		} else {
			line += fmt.Sprintf(" %q", String(part, "text"))
		}
		for _, t := range List(part, "logprobs") {
			line += " <" + reportToken(t) + ">"
		}
	}
	if sealed, some := o["encrypted_content"].(string); some {
		line += " [" + open(sealed) + "]"
	}
	if String(o, "status") == "incomplete" {
		line += " (incomplete)"
	}
	return line
}

// reportToken returns a token with its log probability, and those that were likely in its
// place.
func reportToken(v any) string {
	o, _ := v.(map[string]any)
	out := fmt.Sprintf("%q %v %v", o["token"], o["logprob"], o["bytes"])
	for _, top := range List(o, "top_logprobs") {
		out += " | " + reportToken(top)
	}
	return out
}

// Check reports whatever OpenAI would not send of an answer that has ended.
func (c *Reader) Check(tb testing.TB, name string) {
	tb.Helper()
	if c.Final == nil && c.Problem == nil {
		c.wrong("the answer does not end")
	}
	for _, w := range c.Wrong {
		tb.Errorf("%s: %s", name, w)
	}
}
