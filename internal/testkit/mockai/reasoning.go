// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// What a model has thought goes back to its provider in the next request of the
// conversation, with what the provider has signed it with. An account that has a name
// takes back only what it has signed itself, and by the rules that its provider documents:
//
//   - anthropic wants a thinking with the text that it gave or without one, and not at the
//     end of a request
//     (https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks),
//     behind the same system prompt, tools and messages
//     (https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks);
//   - bedrock wants the same, and always the text
//     (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningTextBlock.html);
//   - gemini also takes a dummy in the place of a signature, and its models from version 3
//     on refuse a step since the last words of the user whose first call has none
//     (https://aistudio.google.com/docs/thought-signatures);
//   - openai takes the encrypted_content of a reasoning item
//     (https://developers.openai.com/api/docs/guides/reasoning).

// signature signs the reasoning of an account without a name.
const signature = "bW9jay1zaWduYXR1cmU="

// dummies are the signatures of gemini that say that there is none.
func dummies() []string {
	return []string{"context_engineering_is_the_way_to_go", "skip_thought_signature_validator"}
}

// thought is reasoning that the account has signed.
type thought struct {
	signature string
	// text is what it says, and behind a hash of the conversation in front of it.
	text   string
	behind [sha256.Size]byte
}

// sign returns what signs the reasoning text: for an account with a name the same for the
// same text, and something else than any other account gives.
func (s *Server) sign(text string) string {
	if s.cfg.Account == "" {
		return signature
	}
	sum := sha256.Sum256([]byte(s.cfg.Account + "\n" + text))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// signed has the account remember the reasoning of a, its answer to q, and returns what
// signs that, "" for an API that signs nothing.
func (s *Server) signed(q *request, a *Answer) string {
	if q.op != Generate || len(a.Thinking) == 0 {
		return ""
	}
	switch q.wire {
	case wireMessages, wireConverse, wireGemini:
	case wireResponses:
		if !q.sealed {
			return ""
		}
	default:
		return ""
	}
	text := strings.Join(a.Thinking, "")
	t := thought{s.sign(text), text, q.behind}
	s.script.think(t)
	return t.signature
}

// think remembers t.
func (s *script) think(t thought) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.thoughts = append(s.thoughts, t)
	if over := len(s.thoughts) - maxStored; over > 0 {
		s.thoughts = slices.Clone(s.thoughts[over:])
	}
}

// signedBy returns the reasoning that the account has signed with signature, and whether
// it knows that signature at all: Store may have told it of one.
func (s *script) signedBy(signature string) (given []thought, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.thoughts {
		if t.signature == signature {
			given = append(given, t)
		}
	}
	return given, len(given) > 0 || slices.Contains(s.stored, signature)
}

// readReasoning holds the reasoning that the call brings back to the rules of its provider.
// An account without a name, whose signatures say nothing, knows none of them.
func (q *request) readReasoning(doc map[string]any) *refusal {
	switch q.wire {
	case wireMessages, wireConverse:
		return q.readThinking(doc)
	case wireGemini:
		return q.readSignatures(doc)
	case wireResponses:
		return q.readEncrypted(doc)
	default:
		return nil
	}
}

// readThinking reads the blocks of Messages and of Converse.
func (q *request) readThinking(doc map[string]any) *refusal {
	tools := doc["tools"]
	if config, ok := get[map[string]any](doc, "toolConfig"); ok {
		tools = config["tools"]
	}
	messages, _ := get[[]any](doc, "messages")
	front := func(n int) [sha256.Size]byte { return hashOf(doc["system"], tools, messages[:n]) }
	q.behind = front(len(messages))
	if q.signedBy == nil {
		return nil
	}
	for i, m := range messages {
		blocks, _ := get[[]any](m, "content")
		for j, b := range blocks {
			signature, text, ok := thinkingOf(b)
			if !ok {
				continue
			}
			given, known := q.signedBy(signature)
			is := func(holds func(thought) bool) bool { return len(given) == 0 || slices.ContainsFunc(given, holds) }
			switch {
			case !known:
				return refuse(Invalid, "messages.%d.content.%d: Invalid `signature` in `thinking` block", i, j)
			case !is(func(t thought) bool { return t.text == text || text == "" && q.wire == wireMessages }):
				return refuse(Invalid, "messages.%d.content.%d: `thinking` or `redacted_thinking` blocks cannot be modified", i, j)
			case !is(func(t thought) bool { return t.behind == front(i) }):
				return refuse(Invalid, "messages.%d.content.%d: the `thinking` block is bound to a different conversation", i, j)
			case i == len(messages)-1 && j == len(blocks)-1:
				return refuse(Invalid, "messages.%d: The final block in an assistant message cannot be `thinking`", i)
			}
		}
	}
	return nil
}

// thinkingOf returns what signs the block b of Messages or of Converse and the text that it
// signs, and whether b is reasoning. What is encrypted whole has no text.
func thinkingOf(b any) (signature, text string, ok bool) {
	kind, _ := get[string](b, "type")
	content, converse := get[map[string]any](b, "reasoningContent")
	switch {
	case kind == "thinking":
		signature, _ = get[string](b, "signature")
		text, _ = get[string](b, "thinking")
	case kind == "redacted_thinking":
		signature, _ = get[string](b, "data")
	case !converse:
		return "", "", false
	default:
		if whole, redacted := get[string](content, "redactedContent"); redacted {
			return whole, "", true
		}
		signature, _ = get[string](content["reasoningText"], "signature")
		text, _ = get[string](content["reasoningText"], "text")
	}
	return signature, text, true
}

// hashOf returns a hash of vs without what a provider does not take for a change: the
// markers of the Prompt Cache, and the text of a thinking.
func hashOf(vs ...any) [sha256.Size]byte {
	b, err := json.Marshal(unmarked(vs))
	if err != nil {
		panic(err) // they are values of a JSON document
	}
	return sha256.Sum256(b)
}

// unmarked is hashOf's view of v.
func unmarked(v any) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, 0, len(v))
		for _, x := range v {
			if _, marker := get[any](x, "cachePoint"); !marker {
				out = append(out, unmarked(x))
			}
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, x := range v {
			if name != "cache_control" {
				out[name] = unmarked(x)
			}
		}
		if v["type"] == "thinking" {
			out["thinking"] = ""
		}
		return out
	default:
		return v
	}
}

// signsCalls reports whether the model of gemini signs the first call of each step, and
// wants that signature back.
func signsCalls(model string) bool {
	return strings.HasPrefix(model, "gemini-3") || strings.HasPrefix(model, "gemini-4")
}

// readSignatures reads the thought signatures of gemini.
func (q *request) readSignatures(doc map[string]any) *refusal {
	if q.signedBy == nil {
		return nil
	}
	contents, _ := get[[]any](doc, "contents")
	// asked is where the user has said something last, a result of a function aside.
	asked := -1
	for i, c := range contents {
		parts, _ := get[[]any](c, "parts")
		if role, _ := get[string](c, "role"); role != "model" && slices.ContainsFunc(parts, func(p any) bool {
			_, result := get[any](p, "functionResponse")
			return !result
		}) {
			asked = i
		}
	}
	for i, c := range contents {
		parts, _ := get[[]any](c, "parts")
		called := false
		for j, p := range parts {
			signature, _ := get[string](p, "thoughtSignature")
			if _, known := q.signedBy(signature); signature != "" && !known && !slices.Contains(dummies(), signature) {
				return refuse(Invalid, "contents[%d].parts[%d].thought_signature: no signature of this account", i, j)
			}
			call, ok := get[map[string]any](p, "functionCall")
			if ok && !called && signature == "" && i > asked && signsCalls(q.model) {
				return refuse(Invalid, "Function call `%v` in the `%d.` content block is missing a `thought_signature`.", call["name"], i)
			}
			called = called || ok
		}
	}
	return nil
}

// readEncrypted reads the reasoning items of Responses, and whether the client wants those
// of the answer encrypted, as one always gets them that has nothing stored.
func (q *request) readEncrypted(doc map[string]any) *refusal {
	include, _ := get[[]any](doc, "include")
	store, sent := get[bool](doc, "store")
	q.sealed = slices.Contains(include, any("reasoning.encrypted_content")) || sent && !store
	if q.signedBy == nil {
		return nil
	}
	input, _ := get[[]any](doc, "input")
	for i, x := range input {
		kind, _ := get[string](x, "type")
		content, _ := get[string](x, "encrypted_content")
		if kind != "reasoning" || content == "" {
			continue
		}
		if _, known := q.signedBy(content); !known {
			return &refusal{failure: Invalid, problem: fmt.Sprintf("input[%d]: The encrypted content could not be verified.", i)}
		}
	}
	return nil
}
