// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// converseBody returns the body of a call of Converse with more members.
func converseBody(more string) string {
	return `{"messages":[{"role":"user","content":[{"text":"hi"}]}]` + more + `}`
}

// TestConverseGuardrail checks what the body of a call of Converse may say of a guardrail.
// The words for a trace are not those of InvokeModel, and only a stream says how it is
// checked.
func TestConverseGuardrail(t *testing.T) {
	const document, stream = "/model/m/converse", "/model/m/converse-stream"
	for _, tc := range []struct {
		name, path, config string
		status             int
		problem            string
	}{
		{"a guardrail", document, `{"guardrailIdentifier":"gr1","guardrailVersion":"DRAFT","trace":"enabled_full"}`, 200, ""},
		{"a guardrail of a stream", stream, `{"guardrailIdentifier":"gr1","guardrailVersion":"7","trace":"disabled","streamProcessingMode":"async"}`, 200, ""},
		{"a guardrail by its ARN", document, `{"guardrailIdentifier":"arn:aws:bedrock:eu-west-1:123456789012:guardrail/gr1","guardrailVersion":"7"}`, 200, ""},
		{"members that are empty", document, `{"guardrailIdentifier":"","guardrailVersion":""}`, 200, ""},
		{"members that are null", document, `{"guardrailIdentifier":null,"guardrailVersion":null,"trace":null}`, 200, ""},
		{"null", document, `null`, 200, ""},
		{"no object", document, `"gr1"`, 400, "guardrailConfig: an object is required"},
		{"a guardrail that is none", document, `{"guardrailIdentifier":"GR 1","guardrailVersion":"1"}`, 400, "guardrailConfig.guardrailIdentifier: the member does not take GR 1"},
		{"a version that is none", document, `{"guardrailIdentifier":"gr1","guardrailVersion":"01"}`, 400, "guardrailConfig.guardrailVersion: the member does not take 01"},
		{"a version that is a number", document, `{"guardrailIdentifier":"gr1","guardrailVersion":1}`, 400, "guardrailConfig.guardrailVersion: the member does not take 1"},
		{"a trace of InvokeModel", document, `{"guardrailIdentifier":"gr1","guardrailVersion":"1","trace":"ENABLED"}`, 400, "guardrailConfig.trace: the member does not take ENABLED"},
		{"a mode that is none", stream, `{"guardrailIdentifier":"gr1","guardrailVersion":"1","streamProcessingMode":"SYNCHRONOUS"}`, 400, "guardrailConfig.streamProcessingMode: the member does not take SYNCHRONOUS"},
		{"a guardrail without its version", document, `{"guardrailIdentifier":"gr1"}`, 400, "an identifier and a version"},
		{"a version without its guardrail", stream, `{"guardrailVersion":"1"}`, 400, "an identifier and a version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, v1alpha1.AIDialectBedrock, nil)
			res := send(t, s, tc.path, converseBody(`,"guardrailConfig":`+tc.config))
			if c := ended(t, s, 1)[0]; res.status != tc.status || !strings.Contains(c.Problem, tc.problem) || (c.Problem != "") != (tc.problem != "") {
				t.Errorf("status %d for the problem %q, want %d and %q", res.status, c.Problem, tc.status, tc.problem)
			}
		})
	}
}

// TestConverseTrace checks that an answer of Converse has the trace of a guardrail, once and
// with what the model wrote, for a call that names one and asks for its trace.
func TestConverseTrace(t *testing.T) {
	const trace = `"trace":{"guardrail":{"modelOutput":["No."],"inputAssessment":{"gr1":{"invocationMetrics":{"guardrailProcessingLatency":42}}},` +
		`"outputAssessments":{"gr1":[{"invocationMetrics":{"guardrailProcessingLatency":42}}]}}}`
	for name, tc := range map[string]struct {
		config string
		want   int
	}{
		"no guardrail":               {"", 0},
		"a trace of none":            {`{"trace":"enabled"}`, 0},
		"a guardrail":                {`{"guardrailIdentifier":"gr1","guardrailVersion":"1"}`, 0},
		"a guardrail without trace":  {`{"guardrailIdentifier":"gr1","guardrailVersion":"1","trace":"disabled"}`, 0},
		"a guardrail with its trace": {`{"guardrailIdentifier":"gr1","guardrailVersion":"1","trace":"enabled"}`, 1},
		"a guardrail in full":        {`{"guardrailIdentifier":"gr1","guardrailVersion":"1","trace":"enabled_full"}`, 1},
	} {
		for _, path := range []string{"/model/m/converse", "/model/m/converse-stream"} {
			t.Run(name+path, func(t *testing.T) {
				s := start(t, v1alpha1.AIDialectBedrock, nil)
				if err := s.Enqueue(Generate, Answer{Text: []string{"No."}, Stop: StopGuardrail}); err != nil {
					t.Fatal(err)
				}
				more := ""
				if tc.config != "" {
					more = `,"guardrailConfig":` + tc.config
				}
				res := send(t, s, path, converseBody(more))
				body := text(t, res.header, res.body)
				if res.status != http.StatusOK || !strings.Contains(body, `"stopReason":"guardrail_intervened"`) {
					t.Fatalf("status %d: %s", res.status, body)
				}
				if whole, all := strings.Count(body, trace), strings.Count(body, `"trace"`); whole != tc.want || all != tc.want {
					t.Errorf("%d traces, %d of them as documented, want %d in\n%s", all, whole, tc.want, body)
				}
			})
		}
	}
}
