// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"cmp"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The fields of a call of InvokeModel, with the names that the documentation writes.
const (
	sentTrace     = "X-Amzn-Bedrock-Trace"
	sentGuardrail = "X-Amzn-Bedrock-GuardrailIdentifier"
	sentVersion   = "X-Amzn-Bedrock-GuardrailVersion"
	sentLatency   = "X-Amzn-Bedrock-PerformanceConfig-Latency"
	sentTier      = "X-Amzn-Bedrock-Service-Tier"
	sentLabels    = "X-Amzn-Bedrock-Request-Metadata"
	sentAccept    = "X-Amzn-Bedrock-Accept"
)

// TestInvokeRules checks what a call of InvokeModel has to hold, in its header and in
// its body, and that no other operation has its header fields.
func TestInvokeRules(t *testing.T) {
	const (
		claude   = "/model/anthropic.claude-m/invoke"
		messages = `"messages":[{"role":"user","content":"hi"}]`
		body     = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,` + messages + `}`
	)
	with := func(fields ...string) http.Header {
		h := http.Header{}
		for i := 1; i < len(fields); i += 2 {
			h.Add(fields[i-1], fields[i])
		}
		return h
	}
	for _, tc := range []struct {
		name       string
		path, body string
		header     http.Header
		status     int
		problem    string
	}{
		{"every field", claude, body, with(sentAccept, "*/*", sentTrace, "ENABLED_FULL", sentGuardrail, "gr1", sentVersion, "DRAFT", sentLatency, "optimized", sentTier, "flex", sentLabels, `{"team":"blue"}`), 200, ""},
		{"a guardrail by its ARN", claude, body, with(sentGuardrail, "arn:aws:bedrock:eu-west-1:123456789012:guardrail/gr1", sentVersion, "7"), 200, ""},
		{"fields that are empty", claude, body, with(sentGuardrail, "", sentVersion, ""), 200, ""},
		{"the settings of a guardrail", claude, body[:len(body)-1] + `,"amazon-bedrock-guardrailConfig":{"tagSuffix":"x"}}`, with(sentGuardrail, "gr1", sentVersion, "1"), 200, ""},
		{"an unknown field", claude, body, with("X-Amzn-Bedrock-Region", "eu-west-1"), 400, "X-Amzn-Bedrock-Region: the operation has no such header field"},
		{"a field with another operation", "/model/m/converse", `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`, with(sentGuardrail, "gr1", sentVersion, "1"), 400, "the operation has no such header field"},
		{"a field twice", claude, body, with(sentTier, "flex", sentTier, "flex"), 400, "does not take"},
		{"a format that a model has not", claude, body, with(sentAccept, "image/png"), 400, "does not take"},
		{"a trace that is none", claude, body, with(sentTrace, "yes"), 400, "does not take"},
		{"a guardrail that is none", claude, body, with(sentGuardrail, "GR 1", sentVersion, "1"), 400, "does not take"},
		{"a version that is none", claude, body, with(sentGuardrail, "gr1", sentVersion, "01"), 400, "does not take"},
		{"a latency that is none", claude, body, with(sentLatency, "low"), 400, "does not take"},
		{"a tier that is none", claude, body, with(sentTier, "gold"), 400, "does not take"},
		{"labels that are no object", claude, body, with(sentLabels, `["blue"]`), 400, "does not take"},
		{"a guardrail without its version", claude, body, with(sentGuardrail, "gr1"), 400, "an identifier and a version"},
		{"a version without its guardrail", claude, body, with(sentVersion, "1"), 400, "an identifier and a version"},
		{"settings without a guardrail", claude, body[:len(body)-1] + `,"amazon-bedrock-guardrailConfig":{}}`, nil, 400, "names no guardrail"},
		{"no version of the body", claude, `{"max_tokens":1,` + messages + `}`, nil, 400, "anthropic_version: Field required"},
		{"a model in the body", claude, body[:len(body)-1] + `,"model":"m"}`, nil, 400, "model: Extra inputs are not permitted"},
		{"a stream in the body", claude, body[:len(body)-1] + `,"stream":false}`, nil, 400, "stream: Extra inputs are not permitted"},
		{"no cap", claude, `{"anthropic_version":"bedrock-2023-05-31",` + messages + `}`, nil, 400, "max_tokens: Field required"},
		{"no messages", claude, `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1}`, nil, 400, "messages: a list"},
		{"a model of another vendor", "/model/mistral.large/invoke", body, nil, 400, "extraneous key [anthropic_version] is not permitted"},
		{"a container that the account has not", claude, body[:len(body)-1] + `,"container":"container_x"}`, nil, 400, "container: nothing stored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, v1alpha1.AIDialectBedrock, nil)
			r := newCall(t.Context(), t, s, tc.path, tc.body)
			for name, values := range tc.header {
				r.Header[name] = values
			}
			res := do(t, http.DefaultClient, r)
			if c := ended(t, s, 1)[0]; res.status != tc.status || !strings.Contains(c.Problem, tc.problem) || (c.Problem != "") != (tc.problem != "") {
				t.Errorf("status %d for the problem %q, want %d and %q", res.status, c.Problem, tc.status, tc.problem)
			}
		})
	}
}

// TestInvokeAnswer checks what an answer of InvokeModel has beside that of anthropic: the
// latency and the tier of its call and the type of what a stream holds in its header, and
// what a guardrail has done, whose trace only a call that asks for it gets.
func TestInvokeAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header map[string]string
		answer Answer
		// action are the actions of the events of a stream, in their order.
		action string
		trace  bool
	}{
		{"no guardrail", nil, Answer{Text: []string{"Hi"}}, "", false},
		{"a trace of none", map[string]string{sentTrace: "ENABLED"}, Answer{Text: []string{"Hi"}}, "", false},
		{"a guardrail", map[string]string{sentGuardrail: "gr1", sentVersion: "1", sentTrace: "DISABLED"}, Answer{Text: []string{"Hi"}}, "NONE NONE NONE NONE NONE NONE", false},
		{"a guardrail with its trace", map[string]string{sentGuardrail: "gr1", sentVersion: "1", sentTrace: "ENABLED"}, Answer{Text: []string{"Hi"}}, "NONE NONE NONE NONE NONE NONE", true},
		{"a guardrail that steps in", map[string]string{sentGuardrail: "gr1", sentVersion: "1"}, Answer{Text: []string{"No."}, Stop: StopGuardrail}, "NONE NONE NONE NONE NONE INTERVENED", false},
		{"a guardrail of the account", nil, Answer{Text: []string{"No."}, Stop: StopGuardrail}, "INTERVENED", false},
		{"latency and tier", map[string]string{sentLatency: "optimized", sentTier: "priority"}, Answer{Text: []string{"Hi"}}, "", false},
	} {
		for _, name := range []string{"bedrock invoke", "bedrock invoke stream"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				a := find(t, name)
				s := start(t, a.dialect, nil)
				if err := s.Enqueue(Generate, tc.answer); err != nil {
					t.Fatal(err)
				}
				r := newCall(t.Context(), t, s, a.path, a.body)
				for field, v := range tc.header {
					r.Header.Set(field, v)
				}
				res := do(t, http.DefaultClient, r)
				body := text(t, res.header, res.body)
				if res.status != http.StatusOK {
					t.Fatalf("status %d: %s", res.status, body)
				}
				var actions []string
				for _, part := range strings.Split(body, `"amazon-bedrock-guardrailAction":"`)[1:] {
					actions = append(actions, part[:strings.IndexByte(part, '"')])
				}
				want := tc.action
				if !a.stream {
					want = want[strings.LastIndexByte(want, ' ')+1:]
				}
				if got := strings.Join(actions, " "); got != want {
					t.Errorf("the actions are %q, want %q in\n%s", got, want, body)
				}
				trace := `"amazon-bedrock-trace":{"guardrail":{"modelOutput":["Hi"],"input":{"gr1"`
				if n := strings.Count(body, trace); n != 1 && tc.trace || n != 0 && !tc.trace {
					t.Errorf("%d traces in\n%s", n, body)
				}
				for _, field := range []string{sentLatency, sentTier} {
					if got := res.header.Get(field); got != tc.header[field] {
						t.Errorf("the answer has %s: %q, want %q", field, got, tc.header[field])
					}
				}
				if got := res.header.Get("X-Amzn-Bedrock-Content-Type"); (got == "application/json") != a.stream {
					t.Errorf("a stream holds %q", got)
				}
			})
		}
	}
	t.Run("counts", func(t *testing.T) {
		used := Answer{Text: []string{"Hi"}, Usage: &ai.Usage{Input: 10, Output: 5, CacheRead: 4, CacheWrite: 2, ExtendedCacheWrite: 1}}
		silent := used
		silent.UsageAt = UsageNever
		for _, tc := range []struct {
			name, call string
			answer     Answer
			// want are the input, the output, what the Prompt Cache gave and took, and the time.
			want string
		}{
			{"a document", "bedrock invoke", used, "10 5 4 3 42"},
			{"a document without its usage", "bedrock invoke", silent, "- - - - 42"},
			{"a stream, which has them in its last event", "bedrock invoke stream", used, "- - - - -"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := find(t, tc.call)
				s := start(t, a.dialect, nil)
				if err := s.Enqueue(Generate, tc.answer); err != nil {
					t.Fatal(err)
				}
				res := send(t, s, a.path, a.body)
				var got []string
				for _, name := range []string{"Input-Token-Count", "Output-Token-Count", "Cache-Read-Input-Token-Count", "Cache-Write-Input-Token-Count", "Invocation-Latency"} {
					got = append(got, cmp.Or(res.header.Get("X-Amzn-Bedrock-"+name), "-"))
				}
				if counts := strings.Join(got, " "); res.status != http.StatusOK || counts != tc.want {
					t.Errorf("status %d with the counts %s, want %s", res.status, counts, tc.want)
				}
			})
		}
	})
	t.Run("the name of its model", func(t *testing.T) {
		for model, want := range map[string]string{
			"anthropic.claude-m": "claude-m", "us.anthropic.claude-x-20250514-v1:0": "claude-x-20250514",
			"arn:aws:bedrock:eu-west-1:1:application-inference-profile/x": "claude-mock",
		} {
			if got := claudeName(model); got != want {
				t.Errorf("%s is %q to anthropic, want %q", model, got, want)
			}
		}
	})
	t.Run("pings", func(t *testing.T) {
		a := find(t, "bedrock invoke stream")
		s := start(t, a.dialect, nil)
		if err := s.Enqueue(Generate, Answer{Text: []string{"Hi"}}, Answer{Text: []string{"Hi"}, Preamble: 3}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int{0, 3} {
			res := send(t, s, a.path, a.body)
			if got := strings.Count(text(t, res.header, res.body), `{"type":"ping"}`); got != want {
				t.Errorf("%d pings, want %d", got, want)
			}
		}
	})
}
