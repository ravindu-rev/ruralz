// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// full is an answer with everything the API of a documents: each kind of
// content, a tool call in two pieces, and every count.
func full(a api) Answer {
	w := generating(a.dialect)[0]
	switch {
	case strings.Contains(a.name, "chat completions"):
		w = wireChat
	case strings.Contains(a.name, "responses"):
		w = wireResponses
	case strings.Contains(a.name, "invoke"):
		w = wireInvoke
	}
	can := abilities(a.dialect, w, a.stream)
	u := ai.Usage{Input: 1000, Output: 50}
	out := Answer{
		Text:      []string{"Hel", "lo <b>&"},
		ToolCalls: []ToolCall{{Name: "get_weather", Arguments: []string{`{"city":`, `"Paris"}`}}},
		Usage:     &u,
		Container: can.container,
	}
	if can.thinking {
		out.Thinking = []string{"Hm", "m."}
	}
	if can.toolUsePrompt {
		out.ToolUsePrompt = 100
	}
	if can.cacheRead {
		u.CacheRead = 4000
	}
	if can.cacheWrite {
		u.CacheWrite, u.ExtendedCacheWrite = 5000, 2000
	}
	if can.reasoning {
		u.Reasoning = 20
	}
	if can.searches {
		u.WebSearches = 3
	}
	if can.fetches {
		u.WebFetches = 1
	}
	return out
}

// TestWireFormats compares what the mock sends with golden files, one per
// API, streamed and whole. They follow the documentation that the encoders
// cite.
func TestWireFormats(t *testing.T) {
	for _, a := range apis() {
		t.Run(a.name, func(t *testing.T) {
			s := start(t, a.dialect, nil)
			if err := s.Enqueue(Generate, full(a)); err != nil {
				t.Fatal(err)
			}
			res := send(t, s, a.path, a.body)
			if res.err != nil {
				t.Fatal(res.err)
			}
			if c := ended(t, s, 1)[0]; c.Problem != "" || c.Outcome != Finished || c.Stream != a.stream {
				t.Fatalf("problem %q, outcome %q, stream %t", c.Problem, c.Outcome, c.Stream)
			}
			golden(t, a.name, fmt.Sprintf("%d %s\n%s", res.status, res.header.Get("Content-Type"), text(t, res.header, res.body)))
		})
	}
}

// TestSpecialAnswers compares the answers that only some APIs have with
// golden files.
func TestSpecialAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, api string
		answer    Answer
	}{
		{"openai chat refusal stream", "openai chat stream", Answer{Refusal: []string{"I", " cannot."}}},
		{"openai chat refusal", "openai chat", Answer{Refusal: []string{"I", " cannot."}}},
		{"openai chat audio stream", "openai chat stream", Answer{Audio: []string{"Good", " day."}}},
		{"openai chat audio", "openai chat", Answer{Audio: []string{"Good", " day."}}},
		{"openai responses refusal stream", "openai responses stream", Answer{Refusal: []string{"I", " cannot."}}},
		{"openai responses failed stream", "openai responses stream", Answer{Text: []string{"Hel"}, Stop: StopFailed}},
		{"openai responses incomplete stream", "openai responses stream", Answer{Text: []string{"Hel"}, Stop: StopLength}},
		{"anthropic refused stream", "anthropic messages stream", Answer{Stop: StopRefused}},
		{"anthropic refused", "anthropic messages", Answer{Stop: StopRefused}},
		{"gemini blocked stream", "gemini stream", Answer{Stop: StopBlocked}},
		{"gemini blocked", "gemini", Answer{Stop: StopBlocked}},
		{"gemini refused stream", "gemini stream", Answer{Stop: StopRefused}},
		{"bedrock refused stream", "bedrock converse stream", Answer{Stop: StopRefused}},
		{"bedrock invoke refused stream", "bedrock invoke stream", Answer{Stop: StopRefused}},
		{"bedrock invoke guardrail stream", "bedrock invoke stream", Answer{Text: []string{"No."}, Stop: StopGuardrail}},
		{"bedrock invoke guardrail", "bedrock invoke", Answer{Text: []string{"No."}, Stop: StopGuardrail, UsageAt: UsageNever}},
		{"mistral usage after stream", "mistral chat stream", Answer{Text: []string{"Hi"}, UsageAt: UsageAfter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := find(t, tc.api)
			s := start(t, a.dialect, nil)
			if err := s.Enqueue(Generate, tc.answer); err != nil {
				t.Fatal(err)
			}
			res := send(t, s, a.path, a.body)
			if c := ended(t, s, 1)[0]; c.Problem != "" || c.Outcome != Finished {
				t.Fatalf("problem %q, outcome %q", c.Problem, c.Outcome)
			}
			golden(t, tc.name, text(t, res.header, res.body))
		})
	}
}

// TestStops checks the name under which each API says why an answer ends,
// streamed and whole, and that a reason it does not document is no answer.
func TestStops(t *testing.T) {
	const none = ""
	for _, tc := range []struct {
		api string
		// end, length, tools, refused, blocked, guardrail, context, failed.
		want [8]string
	}{
		{"openai chat", [8]string{"stop", "length", "tool_calls", "content_filter", none, none, none, none}},
		{"mistral chat", [8]string{"stop", "length", "tool_calls", none, none, none, "model_length", "error"}},
		{"ollama chat completions", [8]string{"stop", "length", "tool_calls", none, none, none, none, none}},
		{"openai responses", [8]string{`"status":"completed"`, "max_output_tokens", `"status":"completed"`, "content_filter", none, none, none, `"status":"failed","error":{"code":"server_error"`}},
		{"anthropic messages", [8]string{"end_turn", "max_tokens", "tool_use", "refusal", none, none, "model_context_window_exceeded", none}},
		{"gemini", [8]string{"STOP", "MAX_TOKENS", "STOP", "SAFETY", `"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"`, none, none, none}},
		{"bedrock converse", [8]string{"end_turn", "max_tokens", "tool_use", "content_filtered", none, "guardrail_intervened", "model_context_window_exceeded", none}},
		{"bedrock invoke", [8]string{"end_turn", "max_tokens", "tool_use", "refusal", none, `"amazon-bedrock-guardrailAction":"INTERVENED"`, "model_context_window_exceeded", none}},
		{"ollama", [8]string{"stop", "length", "stop", none, none, none, none, none}},
	} {
		for i, a := range []Answer{
			{},
			{Stop: StopLength},
			{ToolCalls: []ToolCall{{Name: "f"}}},
			{Stop: StopRefused},
			{Stop: StopBlocked},
			{Stop: StopGuardrail},
			{Stop: StopContext},
			{Stop: StopFailed},
		} {
			for _, stream := range []string{"", " stream"} {
				x, want := find(t, tc.api+stream), tc.want[i]
				if a.Stop == StopContext && x.name == "mistral chat stream" {
					want = none // its schema gives a stream no such reason
				}
				t.Run(fmt.Sprintf("%s/%s%d", x.name, a.Stop, i), func(t *testing.T) {
					s := start(t, x.dialect, nil)
					err := s.Enqueue(Generate, a)
					res := send(t, s, x.path, x.body)
					if want == none {
						if err == nil && res.status != http.StatusInternalServerError {
							t.Fatalf("a reason the API does not document was sent: %s", res.body)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if body := text(t, res.header, res.body); !strings.Contains(body, want) {
						t.Errorf("no %q in\n%s", want, body)
					}
				})
			}
		}
	}
	t.Run("a reason of the test", func(t *testing.T) {
		x := find(t, "anthropic messages stream")
		s := start(t, x.dialect, nil)
		if err := s.Enqueue(Generate, Answer{Reason: "pause_turn"}); err != nil {
			t.Fatal(err)
		}
		if res := send(t, s, x.path, x.body); !strings.Contains(string(res.body), `"stop_reason":"pause_turn"`) {
			t.Errorf("no pause_turn in\n%s", res.body)
		}
	})
}

// TestFailures compares every error of every dialect with a golden file, by
// status and within a stream.
func TestFailures(t *testing.T) {
	for _, d := range []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock,
		v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	} {
		t.Run(string(d), func(t *testing.T) {
			s := start(t, d, nil)
			var out strings.Builder
			var classes []Failure
			for _, f := range forms(d) {
				if !slices.Contains(classes, f.failure) {
					classes = append(classes, f.failure)
				}
				for _, a := range apis() {
					if a.dialect != d || a.stream {
						continue
					}
					if err := s.Enqueue(Generate, Answer{Failure: f.failure, Code: f.name()}); err != nil {
						t.Fatal(err)
					}
					res := send(t, s, a.path, a.body)
					_, _ = fmt.Fprintf(&out, "%s: %s: %d", f.failure, a.name, res.status)
					if kind := res.header.Get("X-Amzn-Errortype"); kind != "" {
						_, _ = fmt.Fprintf(&out, " %s", kind)
					}
					_, _ = fmt.Fprintf(&out, "\n  %s\n", res.body)
				}
			}
			for _, f := range classes {
				for _, a := range apis() {
					if a.dialect != d || !a.stream {
						continue
					}
					err := s.Enqueue(Generate, Answer{Fault: &Fault{At: BeforeBody(), Kind: Report, Failure: f}})
					if err != nil {
						if d != v1alpha1.AIDialectBedrock {
							t.Fatal(err)
						}
						continue // not every error of bedrock is an exception of its stream
					}
					res := send(t, s, a.path, a.body)
					if d == v1alpha1.AIDialectBedrock && res.status == http.StatusInternalServerError {
						continue // one that the stream of its other API alone has
					}
					if res.status != http.StatusOK {
						t.Errorf("%s in the stream of %s has status %d", f, a.name, res.status)
					}
					_, _ = fmt.Fprintf(&out, "%s: %s:\n  %s\n", f, a.name, strings.ReplaceAll(strings.TrimRight(text(t, res.header, res.body), "\n"), "\n", "\n  "))
				}
			}
			golden(t, string(d)+" errors", out.String())
		})
	}
}

// TestFailureCodes checks that Code picks a documented form and that an
// undocumented class or code is refused when it is scripted.
func TestFailureCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		failure Failure
		code    string
		status  int // 0: refused
	}{
		{"the first form of a class", v1alpha1.AIDialectOpenAI, RateLimited, "", 429},
		{"another code", v1alpha1.AIDialectOpenAI, PolicyRefused, "misalignment_policy_violation", 403},
		{"the spend cap of anthropic", v1alpha1.AIDialectAnthropic, SpendCapped, "enforced_spend_limit_reached", 429},
		{"billing of anthropic", v1alpha1.AIDialectAnthropic, SpendCapped, "billing_error", 402},
		{"an exception by its name", v1alpha1.AIDialectBedrock, Overloaded, "ModelNotReadyException", 429},
		{"a code of another class", v1alpha1.AIDialectOpenAI, RateLimited, "server_error", 0},
		{"a refusal that mistral does not document", v1alpha1.AIDialectMistral, PolicyRefused, "", 0},
		{"a spend cap that gemini does not document", v1alpha1.AIDialectGemini, SpendCapped, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, nil)
			err := s.Enqueue(Generate, Answer{Failure: tc.failure, Code: tc.code})
			if tc.status == 0 {
				if err == nil {
					t.Error("scripted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range apis() {
				if a.dialect == tc.dialect {
					if res := send(t, s, a.path, a.body); res.status != tc.status {
						t.Errorf("status %d, want %d", res.status, tc.status)
					}
					return
				}
			}
		})
	}
}
