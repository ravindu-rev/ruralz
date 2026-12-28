// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestGuardrailReadsTheAnswerThatGoesOut: on a native surface a provider may answer a
// request for a stream with one JSON document. A guardrail reads what the client gets for
// what it is, a document whole and a stream event by event, whatever the candidate before
// it has begun (docs/architecture/06-ai-llm-gateway.md "Provider Fallback").
func TestGuardrailReadsTheAnswerThatGoesOut(t *testing.T) {
	const denied = "a nightjar"
	names := []string{"acme", "spare"}
	whole := func(text, finish string) mockai.Answer {
		return rawAnswer("application/json", `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"`+text+`"},"finish_reason":"`+finish+`"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}
	// A chunk with a delta commits a stream, so one that declines has none.
	stream := func(delta, finish string) mockai.Answer {
		return rawAnswer("text/event-stream", `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{`+delta+`},"finish_reason":"`+finish+`"}]}`+"\n\ndata: [DONE]\n\n")
	}
	says := `"role":"assistant","content":"` + denied + `"`
	broken := mockai.Answer{Text: []string{"Hello."}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}}
	for _, tc := range []struct {
		name          string
		first, second mockai.Answer
		// status is that of the response: a stream has begun before the guardrail ends it.
		status int
	}{
		{"a document behind a broken stream", broken, whole(denied, "stop"), http.StatusBadRequest},
		{"a stream behind a broken stream", broken, stream(says, "stop"), http.StatusOK},
		{"a document behind a declined stream", stream("", "content_filter"), whole(denied, "stop"), http.StatusBadRequest},
		{"a stream behind a declined document", whole("", "content_filter"), stream(says, "stop"), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newModelNode(t, "")
			for i, a := range []mockai.Answer{tc.first, tc.second} {
				if err := n.provider(names[i], v1alpha1.AIDialectOpenAI, "").SetAnswer(mockai.Generate, a); err != nil {
					t.Fatal(err)
				}
			}
			n.serve(aiModel("chat", "contentPolicyFallback: true", names...),
				aiUpstream(v1alpha1.AISurfaceNative, "retries: {attempts: 0}", "chat"), aiRoute("", "guard"),
				document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: words, denyList: [nightjar]}]}}"))
			res := n.do(n.chatRequest(asking("chat", `"stream":true`)))
			if got := res.Body.String(); res.Code != tc.status || strings.Contains(got, "nightjar") || !strings.Contains(got, "RZ-AI-010") {
				t.Errorf("%d %s, want %d with RZ-AI-010 and none of the text", res.Code, got, tc.status)
			}
			for _, name := range names {
				if got := len(n.mocks[name].Calls()); got != 1 {
					t.Errorf("%s got %d requests, want 1", name, got)
				}
			}
		})
	}
}
