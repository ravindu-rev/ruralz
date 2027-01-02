// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// caseFacadeGuardrail checks that the guardrail which a client of the façade names in its
// header, in either API, reaches a provider of bedrock in the body of Converse and nowhere
// else. An answer in which the guardrail has stepped in ends as one of content_filter does,
// without the trace that the client has asked for, which quotes what the model wrote.
func caseFacadeGuardrail(t *testing.T, n *dialectNode) {
	const d = v1alpha1.AIDialectBedrock
	guardrail := [][2]string{
		{"X-Amzn-Bedrock-GuardrailIdentifier", "abc123"}, {"X-Amzn-Bedrock-GuardrailVersion", "7"}, {"X-Amzn-Bedrock-Trace", "ENABLED_FULL"},
	}
	for _, stream := range []bool{false, true} {
		for _, c := range modelRequests(stream) {
			if !c.facade || c.dialect != d {
				continue
			}
			t.Run(c.name+map[bool]string{false: ", a document", true: ", a stream"}[stream], func(t *testing.T) {
				eachProto(t, servedProtos(), func(t *testing.T, p proto) {
					n.enqueue(t, d, mockai.Generate, mockai.Answer{Text: []string{"The guardrail ", "says no."}, Stop: mockai.StopGuardrail})
					r := n.do(t, p, c.request(string(d), append(n.burden(), guardrail...)...))
					var text, end string
					if c.api == responsesAPI {
						got := readResponse(t, d, r, stream)
						details, _ := got.Final["incomplete_details"].(map[string]any)
						text = got.Text()
						end, _ = details["reason"].(string)
					} else {
						got := readChat(t, r, stream)
						text, end = got.text, got.finish
					}
					if text != "The guardrail says no." || end != "content_filter" {
						t.Errorf("the client reads %q, which ends with %q, want the words of the guardrail and content_filter", text, end)
					}
					for _, of := range []string{`"trace"`, `"modelOutput"`} {
						if strings.Contains(string(r.Body), of) {
							t.Errorf("the client reads %s, want nothing of the trace", r.Body)
						}
					}
					call := n.called(t, d)
					wantSettings(t, call)
					var sent struct{ GuardrailConfig map[string]any }
					want := map[string]any{"guardrailIdentifier": "abc123", "guardrailVersion": "7", "trace": "enabled_full"}
					if err := json.Unmarshal(call.Body, &sent); err != nil || !reflect.DeepEqual(sent.GuardrailConfig, want) {
						t.Errorf("the provider reads %s (%v), want the guardrailConfig %v", call.Body, err, want)
					}
				})
			})
		}
	}
}
