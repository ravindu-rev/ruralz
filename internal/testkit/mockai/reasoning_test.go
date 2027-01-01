// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestReasoningComesBack checks that an account with a name takes back the reasoning that it
// has signed, by the rules that its provider documents, and that of no other account.
func TestReasoningComesBack(t *testing.T) {
	const (
		messages = `{"model":"m","max_tokens":9,"system":"SYSTEM","tools":[{"name":"f","input_schema":{"type":"object"}MARK}],"messages":[{"role":"user","content":[{"type":"text","text":"ASK"MARK}]}`
		thinking = `,{"role":"assistant","content":[{"type":"thinking","thinking":"TEXT","signature":"SIGNED"},{"type":"text","text":"So."}]}`
		converse = `{"system":[{"text":"SYSTEM"}MARK],"toolConfig":{"tools":[{"toolSpec":{"name":"f"}}MARK]},"messages":[{"role":"user","content":[{"text":"ASK"}MARK]}`
		reasons  = `,{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"TEXT","signature":"SIGNED"}}},{"text":"So."}]}`
		contents = `{"contents":[{"role":"user","parts":[{"text":"ASK"}]}`
		called   = `,{"role":"model","parts":[{"text":"So."},{"functionCall":{"name":"f","args":{}},"thoughtSignature":"SIGNED"}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}`
		input    = `{"model":"m","store":false,"input":[{"role":"user","content":"ASK"}`
		item     = `,{"type":"reasoning","summary":[],"encrypted_content":"SIGNED"},{"role":"assistant","content":"So."}`
		more     = `,{"role":"user","content":[{"type":"text","text":"Go on."}]}`
		further  = `,{"role":"user","content":[{"text":"Go on."}]}`
		parted   = `,{"role":"user","parts":[{"text":"Go on."}]}`
		end      = `]}`
	)
	const aMark, aPoint = `,"cache_control":{"type":"ephemeral"}`, `,{"cachePoint":{"type":"default"}}`
	const changed, bound = "blocks cannot be modified", "bound to a different conversation"
	type change map[string]string
	type rule struct {
		name string
		// with are the parts of the next request that are others than those of the first
		// one, and problem says why it is refused.
		with    change
		problem string
	}
	for _, api := range []struct {
		name        string
		dialect     v1alpha1.AIDialect
		path        string
		first, next string
		rules       []rule
	}{
		{"messages", v1alpha1.AIDialectAnthropic, "/v1/messages", messages, thinking + more, []rule{
			{"without its text", change{"TEXT": ""}, ""},
			{"with another text", change{"TEXT": "Hmmm."}, changed},
			{"behind another system prompt", change{"SYSTEM": "Be long."}, bound},
			{"behind another message", change{"ASK": "Why not?"}, bound},
			{"behind markers of the Prompt Cache", change{"MARK": aMark}, ""},
			{"at the end", change{`,{"type":"text","text":"So."}`: "", more: ""}, "messages.1: The final block"},
			{"of another account", change{"SIGNED": "OTHER"}, "messages.1.content.0: Invalid `signature`"},
			{"encrypted whole, of another account", change{`"type":"thinking","thinking":"TEXT","signature"`: `"type":"redacted_thinking","data"`, "SIGNED": "OTHER"}, "Invalid `signature`"},
			{"encrypted whole, from before", change{`"type":"thinking","thinking":"TEXT","signature"`: `"type":"redacted_thinking","data"`, "SIGNED": "older"}, ""},
		}},
		{"converse", v1alpha1.AIDialectBedrock, "/model/m/converse", converse, reasons + further, []rule{
			{"without its text", change{"TEXT": ""}, changed},
			{"behind another system prompt", change{"SYSTEM": "Be long."}, bound},
			{"behind another message", change{"ASK": "Why not?"}, bound},
			{"behind markers of the Prompt Cache", change{"MARK": aPoint}, ""},
			{"at the end", change{`,{"text":"So."}`: "", further: ""}, "messages.1: The final block"},
			{"of another account", change{"SIGNED": "OTHER"}, "Invalid `signature`"},
			{"encrypted whole, of another account", change{`"reasoningText":{"text":"TEXT","signature":"SIGNED"}`: `"redactedContent":"OTHER"`}, "Invalid `signature`"},
			{"encrypted whole, from before", change{`"reasoningText":{"text":"TEXT","signature":"SIGNED"}`: `"redactedContent":"older"`}, ""},
		}},
		{"gemini", v1alpha1.AIDialectGemini, "/v1beta/models/gemini-3-flash:generateContent", contents, called, []rule{
			{"behind another message", change{"ASK": "Why not?"}, ""},
			{"of another account", change{"SIGNED": "OTHER"}, "contents[1].parts[1].thought_signature"},
			{"a dummy", change{"SIGNED": "skip_thought_signature_validator"}, ""},
			{"another dummy", change{"SIGNED": "context_engineering_is_the_way_to_go"}, ""},
			{"a call without a signature", change{`,"thoughtSignature":"SIGNED"`: ""}, "Function call `f` in the `1.` content block is missing a `thought_signature`."},
			{"an earlier call without a signature", change{`,"thoughtSignature":"SIGNED"`: "", end: parted + end}, ""},
			{"a second call without a signature", change{`"thoughtSignature":"SIGNED"}`: `"thoughtSignature":"SIGNED"},{"functionCall":{"name":"g","args":{}}}`}, ""},
			{"a call without a signature, to an older model", change{`,"thoughtSignature":"SIGNED"`: "", "gemini-3": "gemini-2.5"}, ""},
		}},
		{"responses", v1alpha1.AIDialectOpenAI, "/v1/responses", input, item, []rule{
			{"behind another message", change{"ASK": "Why not?"}, ""},
			{"of another account", change{"SIGNED": "OTHER"}, "input[1]: The encrypted content could not be verified."},
			{"an item without it", change{`,"encrypted_content":"SIGNED"`: ""}, ""},
		}},
	} {
		fill := func(text string, with change) string {
			for old, now := range with {
				text = strings.ReplaceAll(text, old, now)
			}
			return strings.NewReplacer("SYSTEM", "Be brief.", "ASK", "Why?", "MARK", "", "TEXT", "Hmm.").Replace(text)
		}
		for _, r := range append([]rule{{"as it was", nil, ""}, {"from before", change{"SIGNED": "older"}, ""}}, api.rules...) {
			t.Run(api.name+" "+r.name, func(t *testing.T) {
				signed := func(account string) (*Server, string) {
					s := start(t, api.dialect, func(c *Config) { c.Account = account })
					if err := s.Enqueue(Generate, Answer{Thinking: []string{"Hm", "m."}, Text: []string{"So."}, ToolCalls: []ToolCall{{Name: "f"}}}); err != nil {
						t.Fatal(err)
					}
					res, c := send(t, s, api.path, fill(api.first+end, nil)), s.Calls()[0]
					if res.status != http.StatusOK || c.Signed == "" || strings.Count(string(res.body), c.Signed) != 1 {
						t.Fatalf("answered %d, signed with %q: %s", res.status, c.Signed, res.body)
					}
					return s, c.Signed
				}
				s, own := signed("acme")
				_, other := signed("second")
				if own == other {
					t.Fatalf("two accounts sign with %q", own)
				}
				s.Store("older")
				body := strings.NewReplacer("SIGNED", own, "OTHER", other).Replace(fill(api.first+api.next+end, r.with))
				res := send(t, s, strings.Replace(api.path, "gemini-3", fill("gemini-3", r.with), 1), body)
				c := s.Calls()[1]
				if (res.status == http.StatusOK) != (r.problem == "") || !strings.Contains(c.Problem, r.problem) {
					t.Errorf("%s\nis answered %d with the problem %q, want %q", body, res.status, c.Problem, r.problem)
				}
			})
		}
	}
}

// TestSignedReasoning checks where the signature of an account with a name stands, and that
// one without a name signs all with the same and takes whatever comes back.
func TestSignedReasoning(t *testing.T) {
	answer := Answer{Thinking: []string{"Hmm."}, Text: []string{"So."}, ToolCalls: []ToolCall{{Name: "f"}}}
	worded := answer
	worded.ToolCalls = nil
	ask := func(string) string { return `{"contents":[{"parts":[{"text":"Why?"}]}]}` }
	for _, tc := range []struct {
		name, api, path, body string
		answer                Answer
		// want is around the signature, "" for an answer without one.
		want string
	}{
		{"an older model of gemini", "gemini", "/v1beta/models/gemini-2.5-pro:generateContent", "", answer, `{"text":"So.","thoughtSignature":"SIGNED"}`},
		{"a newer one", "gemini", "/v1beta/models/gemini-3-pro:generateContent", "", answer, `"args":{}},"thoughtSignature":"SIGNED"}`},
		{"a newer one without a call", "gemini", "/v1beta/models/gemini-4-pro:generateContent", "", worded, `{"text":"So.","thoughtSignature":"SIGNED"}`},
		{"responses", "openai responses", "", "", answer, ""},
		{"responses with the reasoning encrypted", "openai responses", "", `{"model":"m","input":"Why?","include":["reasoning.encrypted_content"]}`, answer, `"encrypted_content":"SIGNED"}`},
		{"responses that are not stored", "openai responses", "", `{"model":"m","input":"Why?","store":false}`, answer, `"encrypted_content":"SIGNED"}`},
	} {
		for _, account := range []string{"acme", ""} {
			t.Run(tc.name+" "+account, func(t *testing.T) {
				a := find(t, tc.api)
				if tc.path != "" {
					a.path, a.body = tc.path, ask(tc.path)
				}
				if tc.body != "" {
					a.body = tc.body
				}
				s := start(t, a.dialect, func(c *Config) { c.Account = account })
				if err := s.Enqueue(Generate, tc.answer); err != nil {
					t.Fatal(err)
				}
				res, c := send(t, s, a.path, a.body), s.Calls()[0]
				if (c.Signed == "") != (tc.want == "") || (c.Signed == signature) != (account == "" && tc.want != "") {
					t.Errorf("the answer is signed with %q", c.Signed)
				}
				if want := strings.Replace(tc.want, "SIGNED", c.Signed, 1); !strings.Contains(string(res.body), want) || want == "" && strings.Contains(string(res.body), signature) {
					t.Errorf("the answer is %s, want %s in it", res.body, want)
				}
			})
		}
	}
	t.Run("an account without a name", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectAnthropic, nil)
		if res := send(t, s, "/v1/messages", `{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"Why?"},`+
			`{"role":"assistant","content":[{"type":"thinking","thinking":"Hmm.","signature":"any"},{"type":"text","text":"So."}]},{"role":"user","content":"Go on."}]}`); res.status != http.StatusOK {
			t.Errorf("answered %d: %s", res.status, res.body)
		}
	})
	t.Run("only the newest", func(t *testing.T) {
		x := newScript(Credentials{})
		x.think(thought{signature: "first"})
		for n := range maxStored {
			x.think(thought{signature: numbered("x", n)})
		}
		_, first := x.signedBy("first")
		if _, second := x.signedBy(numbered("x", 0)); first || !second || len(x.thoughts) != maxStored {
			t.Errorf("keeps %d thoughts, the first %t", len(x.thoughts), first)
		}
	})
}
