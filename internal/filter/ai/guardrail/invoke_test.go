// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// traced returns what a guardrail of Bedrock adds to an answer of InvokeModel, which the
// request has asked for with its trace: the trace quotes the model, and what was found.
func traced(said, match string) string {
	return `"amazon-bedrock-guardrailAction":"INTERVENED","amazon-bedrock-trace":{"guardrail":{"modelOutput":[` + quote(said) + `],` +
		`"outputs":[{"gr1":{"wordPolicy":{"customWords":[{"match":` + quote(match) + `,"action":"BLOCKED"}]}}}]}}`
}

// TestInvokeTrace: the trace of a guardrail of Bedrock has the text that the provider has
// kept from the client in the answer itself, so the detectors read it too, in a whole answer
// and in the last event of a stream.
func TestInvokeTrace(t *testing.T) {
	s := named("InvokeModel")
	document := func(said, match string) string {
		return `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"Sorry."}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":1,"output_tokens":2},` + traced(said, match) + `}`
	}
	stream := func(said, match string) []string {
		out := s.stream([]string{"Sor", "ry."}, nil)
		return append(out[:len(out)-1], `{"type":"message_stop",`+traced(said, match)+`}`)
	}
	for _, c := range []struct {
		action v1alpha1.GuardrailAction
		code   string
		// said and match are what the client gets in the trace.
		said, match string
	}{
		{block, CodeBlocked, "", ""},
		{redact, "", "a " + mark + " b", mark},
		{flag, "", "a nightjar b", "nightjar"},
	} {
		t.Run(string(c.action)+"/a whole answer", func(t *testing.T) {
			x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
			x.Answer("application/json", document("a nightjar b", "nightjar"))
			resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(c.action)))
			switch {
			case c.code != "":
				if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != c.code {
					t.Errorf("the response is %+v, want 400 %s", resp, c.code)
				}
			case resp != nil || x.Body(t) != document(c.said, c.match):
				t.Errorf("the client gets %s with the response %+v, want %s", x.Body(t), resp, document(c.said, c.match))
			}
			if got, want := decisions(x), decided(phase.OnResponse, c.action); !slices.Equal(got, want) {
				t.Errorf("the decisions are %v, want %v", got, want)
			}
		})
		t.Run(string(c.action)+"/a stream", func(t *testing.T) {
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, stream("a nightjar b", "nightjar"), newPolicy(t, "guard", closed, detectors(c.action)))
			want := s.frame(t, stream(c.said, c.match))
			if c.code != "" {
				events := stream("", "")
				want = s.frame(t, events[:len(events)-1])
			}
			if got := strings.Join(f.sent, ""); f.code != c.code || got != want {
				t.Errorf("the client gets the code %q and\n%s\nwant %q and\n%s", f.code, s.opened(t, got), c.code, s.opened(t, want))
			}
			if got, want := decisions(x), decided(phase.OnChunk, c.action); !slices.Equal(got, want) {
				t.Errorf("the decisions are %v, want %v", got, want)
			}
		})
	}
}

// TestInvokeChunks: a redaction writes the event of a chunk anew, in the envelope that the
// provider has given it. What was held back of a text goes out in front of the event that
// ends that, in a chunk of its own, and every other chunk keeps its bytes.
func TestInvokeChunks(t *testing.T) {
	s := named("InvokeModel")
	provided := s.stream([]string{"a nightjar b", " is a bird", " of the night"}, nil)
	x := modelcalltest.New(t, s.streaming())
	f := flow(t.Context(), t, x, s, provided, newPolicy(t, "guard", closed, detectors(redact)))
	if f.code != "" || len(f.sent) != len(provided) {
		t.Fatalf("the client gets %d events and the code %q, want all %d", len(f.sent), f.code, len(provided))
	}
	// The night at the end waits for what may follow.
	want := s.stream([]string{"a " + mark + " b", " is a bird", " of the "}, nil)
	for i, event := range want {
		want := s.frame(t, []string{event})
		if end := `{"type":"content_block_stop","index":0}`; event == end {
			if !strings.HasSuffix(f.sent[i], want) || s.opened(t, f.sent[i]) != `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"night"}}`+"\n"+end+"\n" {
				t.Errorf("the client gets\n%s\nin front of the end, want what has waited", s.opened(t, f.sent[i]))
			}
			continue
		}
		if f.sent[i] != want {
			t.Errorf("event %d is\n%q\nwant\n%q", i, f.sent[i], want)
		}
	}
}
