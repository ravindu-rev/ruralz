// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// nested are requests whose edits meet: markers inside of what holds
// markers, lists that lose every element, caps in several places, and texts
// inside of what goes.
func nested() map[string][]string {
	return map[string][]string{
		"openai-chat": {
			`{"model":"m","stream":true,"stream_options":null,"max_tokens":1,"max_completion_tokens":2}`,
			`{"messages":[{"role":"tool","tool_call_id":"a b","content":[{"type":"text","text":"x","prompt_cache_breakpoint":{"mode":"a b","ttl":"12h"}}]}],"model":"m"}`,
			`{"model":"m","messages":[{"role":"assistant","tool_calls":[{"type":"function","id":"c","function":{"name":"f","arguments":"{\"a\":[1,\"b\"],\"a\\u0062\":null}"}},{"type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}]}`,
		},
		"openai-responses": {
			`{"model":"m","input":[{"type":"reasoning","id":"a b","summary":[{"type":"summary_text","text":"x"}]},{"role":"user","content":[{"type":"output_text","text":"x","logprobs":[{"token":"x y","top_logprobs":[]}],"prompt_cache_breakpoint":{}}]}]}`,
			`{"model":"m","prompt":{"id":"p","variables":{"a":{"type":"input_image","image_url":"data:,x","more":"y z"},"b c":"d"}},"prompt_cache_key":null}`,
		},
		"anthropic-messages": {
			`{"model":"m","cache_control":{"type":"a b"},"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","cache_control":{"type":"ephemeral"},"content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}]}`,
			`{"model":"m","tools":[{"name":"f","cache_control":{"note":["a b","c d"]}}],"system":[{"cache_control":{},"type":"text","text":""}]}`,
		},
		"gemini-generate": {
			`{"generation_config":null,"contents":{"parts":{"text":"x"}}}`,
			`{"contents":[{"parts":[{"functionCall":{"args":null,"partialArgs":[{"stringValue":"a b"}]}},{"added":{"a":"b c"}},{"text":"x","added":"b c"}]}]}`,
			`{"contents":[{"parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.a","stringValue":"a b","willContinue":true},{"jsonPath":"$.\u0061","stringValue":""}],"willContinue":true}}]},{"parts":[{"functionCall":{"partial_args":[{"json_path":"$.a","string_value":"c d"},{"jsonPath":"$.b","number_value" : 4711},{"stringValue":"x y","numberValue":1}]}}]}]}`,
		},
		"bedrock-converse": {
			`{"messages":[{"role":"user","content":[{"cachePoint":{"type":"default"}},{"toolResult":{"toolUseId":"a","content":[{"cachePoint":{"type":"default"}},{"cachePoint":{"type":"x y"}}]}},{"cachePoint":{"type":"default"}}]}]}`,
			`{"messages":[{"role":"user","content":[{"cachePoint":{"type":"default"},"toolResult":{"toolUseId":"a","content":[{"cachePoint":{"type":"default"}}]}}]}]}`,
			`{"system":[{"cachePoint":{"type":"default"}} , {"cachePoint":{"type":"default"}}],"toolConfig":{"tools":[{"cachePoint":{"type":"default"}}]}}`,
			`{"additionalModelRequestFields":{"cache_control":{},"anthropic_beta":["a b"],"max_tokens":3,"tools":[{"name":"f","cache_control":{"a":"b c"}}],"inferenceConfig":{"max_tokens":4}}}`,
			`{"additionalModelRequestFields":{"anthropic_beta":[],"max_tokens":3},"inferenceConfig":{}}`,
		},
		"bedrock-invoke": {
			`{"anthropic_version":"bedrock-2023-05-31","anthropic_beta":["a","b-2"],"max_tokens":3,"cache_control":{"type":"a b"},"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","cache_control":{"type":"ephemeral"},"content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}]}`,
			`{"anthropic_version":"a b","anthropic_beta":[ "a b" ],"tools":[{"name":"f","cache_control":{"note":["a b","c d"]}}],"system":[{"cache_control":{},"type":"text","text":""}],"amazon-bedrock-guardrailConfig":{"tagSuffix":"a b","streamProcessingMode":"ASYNCHRONOUS","new":"c d"}}`,
		},
		"mistral-chat": {
			`{"model":"m","prompt_cache_key":7,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"x"}],"signature":"a b"}]}]}`,
		},
		"ollama-chat": {
			`{"model":"m","options":{"num_predict":-1,"stop":["a b"]},"messages":[{"role":"tool","tool_name":"f g"}]}`,
		},
	}
}

// FuzzRequest decodes a body of every API and makes all edits of it at
// once: the model, the caps, the usage chunk, the cache key, the markers,
// the betas, the stored IDs and a redaction of every text. Whatever the
// body holds, nothing panics, no edit fails, the result is strict JSON, what
// nothing edits is byte for byte the same, and a second decode finds the
// edits made.
func FuzzRequest(f *testing.F) {
	all := fixtures()
	for i, fx := range all {
		f.Add(uint8(i), fx.body(f))
		for _, body := range nested()[fx.name] {
			f.Add(uint8(i), []byte(body))
		}
		for _, c := range rowsOfParts() {
			if c.of.name == fx.name {
				f.Add(uint8(i), []byte(c.body))
			}
		}
		if fx.name != "gemini-generate" {
			continue
		}
		for _, parts := range strewn() {
			body := `{"contents":[{"role":"model","parts":[` + strings.Join(parts, ",") + `]}]}`
			f.Add(uint8(i), []byte(body))
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, body []byte) {
		fx := all[int(which)%len(all)]
		before := bytes.Clone(body)
		r, err := fx.decode(body)
		if err != nil {
			var refusal *Refusal
			if !errors.As(err, &refusal) || refusal.Reason == "" {
				t.Fatalf("the decode fails with %v", err)
			}
			return
		}
		checkContent(t, &r.Content)
		checkQuestion(t, fx, r)
		if fx.facade {
			return
		}
		if _, _, err = decodeCounted(t, r.Endpoint, fx.facade, body); err != nil {
			t.Fatalf("a second decode fails with %v", err)
		}
		checkCost(t, "the body", r, attempt(r))
		unedited(t, r)
		edited(t, fx, r)
		if !bytes.Equal(body, before) {
			t.Fatal("the client's body has changed")
		}
	})
}

// checkContent checks what every consumer of a Content relies on.
func checkContent(t *testing.T, c *Content) {
	t.Helper()
	for i, p := range c.Parts {
		for _, s := range []Span{p.Value, p.ID, p.Name} {
			if s.Start < 0 || s.End < s.Start || s.End > len(c.Body) {
				t.Fatalf("part %d sits at %v of %d bytes", i, s, len(c.Body))
			}
		}
		if p.Kind == 0 {
			t.Fatalf("part %d has no kind", i)
		}
	}
	spans := make([]Span, 0, len(c.Texts))
	last := int32(0)
	for i, s := range c.Texts {
		if s.Part < last || int(s.Part) >= len(c.Parts) {
			t.Fatalf("text %d is one of part %d, after one of part %d", i, s.Part, last)
		}
		last = s.Part
		if c.Parts[s.Part].Kind.Class() != "" {
			t.Fatalf("text %d belongs to a part that says it holds none", i)
		}
		if s.Form != FormNumber && (c.Body[s.Start] != '"' || c.Body[s.End-1] != '"') {
			t.Fatalf("text %d is no string: %q", i, c.Raw(s.Span))
		}
		if n := len(c.TextBytes(nil, s)); c.TextLen(s) != n {
			t.Fatalf("text %d, %q, reads as %d bytes, and its length is %d", i, c.Raw(s.Span), n, c.TextLen(s))
		}
		spans = append(spans, s.Span)
	}
	slices.SortFunc(spans, func(a, b Span) int { return a.Start - b.Start })
	for i := 1; i < len(spans); i++ {
		if spans[i].Start < spans[i-1].End {
			t.Fatalf("two texts share %q", c.Raw(spans[i]))
		}
	}
	size := 0
	for piece := range c.Pieces() {
		size += len(piece)
	}
	if size > len(c.Body) {
		t.Fatalf("the pieces are %d bytes of a body of %d", size, len(c.Body))
	}
	if int64(size) > c.Size() {
		t.Fatalf("the pieces are %d bytes, and Size says %d", size, c.Size())
	}
	checkStrings(t, c)
}

// checkStrings checks that each text of the body is a piece of one text and of no other,
// that the pieces of a string of partialArgs are all in one, that no piece whose path
// says a place is in the string of another place, and that other texts go on only in
// those of their choice and kind.
func checkStrings(t *testing.T, c *Content) {
	t.Helper()
	of, strung := make([]int, len(c.Texts)), map[Run]int{}
	for i := range c.Texts {
		next, first := c.Next(i)
		if first == (of[i] != 0) {
			t.Fatalf("text %d begins one: %t, and is a piece of the one of text %d", i, first, of[i]-1)
		}
		if first {
			of[i] = i + 1
		}
		if next >= 0 {
			if next <= i || of[next] != 0 {
				t.Fatalf("text %d, a piece of the one of text %d, goes on with text %d", i, of[i]-1, next)
			}
			of[next] = of[i]
		}
		p := c.arg(i)
		if p == nil {
			if next < 0 {
				continue
			}
			a, b := &c.Parts[c.Texts[i].Part], &c.Parts[c.Texts[next].Part]
			if a.Kind > KindToolResult || a.Kind == KindToolCall || a.Kind != b.Kind || !oneText(a.Type, b.Type) || a.Message != b.Message || a.Role != b.Role {
				t.Fatalf("text %d of the part %+v goes on in one of %+v", i, a, b)
			}
			if c.Texts[i].Form != FormString || c.Texts[next].Form != FormString {
				t.Fatalf("%s goes on in %s, and no text does but a string", c.Raw(c.Texts[i].Span), c.Raw(c.Texts[next].Span))
			}
			continue
		}
		if had, ok := strung[p.run]; ok && had != of[i] {
			t.Fatalf("the string %+v is in the texts %d and %d", p.run, had-1, of[i]-1)
		}
		strung[p.run] = of[i]
		if p.path < 0 {
			continue
		}
		place, ok := appendPlace(nil, c.TextBytes(nil, c.Texts[p.path]))
		if ok == p.loose || ok && len(place) <= maxPlace && string(place) != p.run.Place {
			t.Fatalf("the path %s says %s, %t, and is that of %+v", c.Raw(c.Texts[p.path].Span), place, ok, p.run)
		}
	}
}

// oneText reports whether parts of the types a and b may hold one text: those of one type,
// and in a request those that its API has for one kind of text.
func oneText(a, b string) bool {
	types := []string{"text", "guardContent", "input_text", "output_text", "summary_text", "reasoning_text"}
	return a == b || slices.Contains(types, a) && slices.Contains(types, b)
}

// betaNames returns the betas that a body asks for.
func betaNames(r *Request) []string {
	var names []string
	for _, b := range r.betas {
		name := ""
		if r.Body[b.value.Start] == '"' {
			name = r.String(b.value)
		}
		names = append(names, name)
	}
	return names
}

// unedited checks that an attempt which asks for nothing new returns the
// body itself.
func unedited(t *testing.T, r *Request) {
	t.Helper()
	if r.API == APIChat && r.Stream && !r.IncludeUsage && r.Dialect == v1alpha1.AIDialectOpenAI || slices.Contains(betaNames(r), "") {
		return
	}
	a := Attempt{Provider: &v1alpha1.AIProviderSpec{AllowedBetas: betaNames(r)}, Model: r.Model}
	if r.API == APIInvoke {
		// It goes with a Claude model alone, and has that in its path.
		a.Model = claudeModel
	}
	c, err := r.Call(nil, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Body) != len(r.Body) || &c.Body[0] != &r.Body[0] {
		t.Fatalf("a request without an edit is\n%s, not the body\n%s", c.Body, r.Body)
	}
}

// edited makes every edit of r at once and checks the result.
func edited(t *testing.T, fx fixture, r *Request) {
	t.Helper()
	// A text that the body does not hold in any spelling.
	fresh := "zq"
	for holds(r.Body, fresh) {
		fresh += "z"
	}
	limit := int64(77)
	a := Attempt{
		Provider: &v1alpha1.AIProviderSpec{}, Model: fresh + "-model", OutputCap: &limit,
		PromptCacheKey: fresh + "-key", DisablePromptCache: true, StoredIDs: []string{},
	}
	for i := range r.StoredIDs {
		a.StoredIDs = append(a.StoredIDs, fmt.Sprintf("%s-id-%d", fresh, i))
	}
	var rs []Replacement
	for i, s := range r.Texts {
		rs = append(rs, Replacement{Text: i, To: len(r.TextBytes(nil, s)), With: fmt.Sprintf("%s-text-%d", fresh, i)})
	}
	var edits []edit
	_, _ = redactCounted(t, func(b *budget) (_ []byte, err error) {
		edits, _, err = r.redactions(rs, b)
		return nil, err
	})
	e := newEditor(r.Body, r.top, 0, 0)
	e.edits = append(e.edits, edits...)
	if err := r.edit(e, a); err != nil {
		t.Fatal(err)
	}
	out, err := e.bytes(0, nil)
	if err != nil {
		t.Fatalf("a body that decodes has no room for its edits: %v", err)
	}
	if err = jsonval.Validate(out, jsonval.ScanOptions{}); err != nil {
		if errors.Is(err, jsonval.ErrDuplicateName) && twoValues(r) {
			return
		}
		t.Fatalf("the edited body is no strict JSON: %v\n%s", err, out)
	}
	checkKept(t, r, out)

	fx.path = r.Path(a.Model)
	again, err := fx.decode(out)
	if err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) && refusal.Reason == "is sent under both of its names" && twoValues(r) {
			return
		}
		t.Fatalf("the edited body does not decode: %v\n%s", err, out)
	}
	checkContent(t, &again.Content)
	if again.Model != a.Model {
		t.Errorf("the model is %q", again.Model)
	}
	if again.CacheMarkers != 0 || len(again.betas) != 0 {
		t.Errorf("%d markers and %d betas are left", again.CacheMarkers, len(again.betas))
	}
	if again.Operation == OpGenerate && (again.OutputCap == nil || *again.OutputCap != limit) {
		t.Errorf("the cap is not %d", limit)
	}
	if again.Stream != r.Stream {
		t.Errorf("stream is %v, was %v", again.Stream, r.Stream)
	}
	if again.Dialect == v1alpha1.AIDialectOpenAI && again.API == APIChat && again.Stream && !again.IncludeUsage {
		t.Error("the usage chunk is not asked for")
	}
	if again.cacheKey.name != "" && again.PromptCacheKey != a.PromptCacheKey {
		t.Errorf("the cache key is %q", again.PromptCacheKey)
	}
	for _, id := range again.StoredIDs {
		if !strings.HasPrefix(id.ID, fresh) {
			t.Errorf("the stored ID %q is left", id.ID)
		}
	}
	for _, s := range again.Texts {
		text := string(again.TextBytes(nil, s))
		if s.Form != FormJSON && !strings.HasPrefix(text, fresh) {
			t.Errorf("the text %q at %s is left", text, again.Field(s.Span))
		}
	}
}

// twoValues reports whether an entry of partialArgs has a string beside its number,
// which has a string in its place then. No provider takes an entry with two values, and
// the body with the two strings is refused: by Redact where both have one name, and
// where one is stringValue and the other string_value by whoever reads it.
func twoValues(r *Request) bool {
	entry := func(t Text) string {
		field := r.Field(t.Span)
		return field[:strings.LastIndexByte(field, '.')]
	}
	strung := map[string]bool{}
	for i, t := range r.Texts {
		if r.arg(i) != nil {
			strung[entry(t)] = true
		}
	}
	return slices.ContainsFunc(r.Texts, func(t Text) bool {
		_, ok := r.numberField(t)
		return ok && strung[entry(t)]
	})
}

// holds reports whether a string or a name of body has the text in it.
func holds(body []byte, text string) bool {
	x, err := jsonval.NewIndex(body, jsonval.IndexOptions{})
	if err != nil {
		return false
	}
	for p := range x.All(0) {
		if k := x.Kind(p); (k == jsonval.KindString || k == jsonval.KindName) && strings.Contains(x.Text(p), text) {
			return true
		}
	}
	return false
}

// checkKept checks that every byte of the body outside of what the request
// says an edit may change is in out, in its order: that no edit took more
// than its own.
func checkKept(t *testing.T, r *Request, out []byte) {
	t.Helper()
	body := r.Body
	touched := make([]bool, len(body))
	touch := func(from, to int) {
		for i := from; i < to; i++ {
			touched[i] = true
		}
	}
	value := func(s Span) { touch(s.Start, s.End) }
	// Members are added at the end of an object, before the space there.
	added := make([]bool, len(body)+1)
	for _, in := range []list{r.top, r.cap.object, r.usage.object, r.cacheKey.object} {
		if in.span.End > 0 {
			at := in.span.End - 1
			for isSpace(body[at-1]) {
				at--
			}
			added[at] = true
		}
	}
	// A member that goes takes the comma beside it along, and space.
	member := func(s slot) {
		from, to := s.Start, s.End
		for from > 0 && isSpace(body[from-1]) {
			from--
		}
		if body[from-1] == ',' {
			from--
		}
		for isSpace(body[to]) {
			to++
		}
		if body[to] == ',' {
			to++
		}
		for isSpace(body[to]) {
			to++
		}
		touch(from, to)
	}
	value(r.model)
	value(r.cap.value)
	value(r.cap.null)
	value(r.usage.value)
	value(r.usage.null)
	value(r.cacheKey.value)
	for _, f := range r.capNames {
		member(f.slot)
	}
	for _, m := range r.markers {
		member(m)
	}
	for _, b := range r.betas {
		member(b.slot)
	}
	if len(r.betas) > 0 {
		member(r.betaSlot)
	}
	for _, id := range r.StoredIDs {
		value(id.Value)
	}
	for _, s := range r.Texts {
		value(s.Span)
		if name, ok := r.numberField(s); ok {
			value(name)
		}
	}
	for _, s := range r.logprobs {
		value(s)
	}
	rest := out
	for i := 0; i < len(body); {
		if touched[i] {
			i++
			continue
		}
		end := i + 1
		for end < len(body) && !touched[end] && !added[end] {
			end++
		}
		at := bytes.Index(rest, body[i:end])
		if at < 0 {
			t.Fatalf("%q of the body is missing from the rest %q", body[i:end], rest)
		}
		rest = rest[at+end-i:]
		i = end
	}
}
