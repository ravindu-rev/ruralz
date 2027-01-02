// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	invokePath       = "/model/m/invoke"
	invokeStreamPath = "/model/m/invoke-with-response-stream"

	// claudeModel is a model that InvokeModel goes with.
	claudeModel = "anthropic.claude-3-haiku-20240307-v1:0"
)

// invokeBody returns the body of an InvokeModel request with more members.
func invokeBody(more string) string {
	return `{"anthropic_version":"bedrock-2023-05-31","max_tokens":5` + more + `}`
}

// invokeRequest decodes an InvokeModel request with these header fields.
func invokeRequest(path, body string, in http.Header) (*Request, error) {
	return Decode(v1alpha1.AIDialectBedrock, Input{Method: http.MethodPost, Path: path, Header: in, Body: []byte(body)}, Options{})
}

// invokeRefusals are requests of InvokeModel whose body is not the one of a Claude model,
// or asks for what its path says or what is up to the operator
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
func invokeRefusals() []refused {
	const bedrock = v1alpha1.AIDialectBedrock
	return []refused{
		{"InvokeModel, a body of Titan", bedrock, invokePath, `{"inputText":"x","textGenerationConfig":{"maxTokenCount":5}}`, "anthropic_version"},
		{"InvokeModel, a body of Nova", bedrock, invokePath, `{"schemaVersion":"messages-v1","messages":[{"role":"user","content":[{"text":"x"}]}],"inferenceConfig":{"maxTokens":5}}`, "anthropic_version"},
		{"InvokeModel, a body of Llama", bedrock, invokeStreamPath, `{"prompt":"x","max_gen_len":5}`, "anthropic_version"},
		{"InvokeModel, an empty body object", bedrock, invokePath, `{}`, "anthropic_version"},
		{"InvokeModel, null for the version", bedrock, invokePath, `{"anthropic_version":null,"max_tokens":5}`, "anthropic_version"},
		{"InvokeModel, a version of another kind", bedrock, invokePath, `{"anthropic_version":7}`, "anthropic_version"},
		{"InvokeModel, Text Completions", bedrock, invokePath, `{"prompt":"\n\nHuman: x\n\nAssistant:","max_tokens_to_sample":5}`, "anthropic_version"},
		{"InvokeModel, Text Completions with a version", bedrock, invokePath, `{"anthropic_version":"bedrock-2023-05-31","prompt":"x"}`, "prompt"},
		{"InvokeModel, the cap of Text Completions", bedrock, invokePath, invokeBody(`,"max_tokens_to_sample":9`), "max_tokens_to_sample"},
		{"InvokeModel, a model in the body", bedrock, invokePath, invokeBody(`,"model":"m"`), "model"},
		{"InvokeModel, a stream in the body", bedrock, invokePath, invokeBody(`,"stream":true`), "stream"},
		{"InvokeModel, no stream in the body of one", bedrock, invokeStreamPath, invokeBody(`,"stream":false`), "stream"},
		{"InvokeModel, fallbacks", bedrock, invokePath, invokeBody(`,"fallbacks":[{"model":"n"}]`), "fallbacks"},
		{"InvokeModel, a customer who pays", bedrock, invokePath, invokeBody(`,"billing_policy":{"bill_to":"user_profile"}`), "billing_policy.bill_to"},
		{"InvokeModel, the advisor", bedrock, invokePath, invokeBody(`,"tools":[{"type":"advisor_20260301","name":"advisor","model":"n"}]`), "tools[0].model"},
		{"InvokeModel, two choices", bedrock, invokePath, invokeBody(`,"n":2`), "n"},
		{"InvokeModel, a cap in a string", bedrock, invokePath, `{"anthropic_version":"bedrock-2023-05-31","max_tokens":"5"}`, "max_tokens"},
		{"case InvokeModel", bedrock, invokePath, invokeBody(`,"System":"x"`), "System"},
		{"case InvokeModel betas", bedrock, invokePath, invokeBody(`,"Anthropic_Beta":["b"]`), "Anthropic_Beta"},
		{"case InvokeModel guardrail", bedrock, invokePath, invokeBody(`,"Amazon-Bedrock-GuardrailConfig":{}`), "Amazon-Bedrock-GuardrailConfig"},
	}
}

// TestInvokeAccepts: a body for a Claude model passes, with what the Node reads of it, and
// null asks for nothing.
func TestInvokeAccepts(t *testing.T) {
	for _, c := range []struct {
		name, path, body string
		stream           bool
		limit            int64
	}{
		{"a document", invokePath, invokeBody(""), false, 5},
		{"a stream by its path", invokeStreamPath, invokeBody(""), true, 5},
		{"another version", invokePath, `{"anthropic_version":"2026-10-21","max_tokens":7}`, false, 7},
		{"no cap", invokePath, `{"anthropic_version":"bedrock-2023-05-31"}`, false, -1},
		{"null for what is refused", invokePath, invokeBody(`,"model":null,"stream":null,"prompt":null,"max_tokens_to_sample":null,"fallbacks":null`), false, 5},
		{"a guardrail", invokePath, invokeBody(`,"amazon-bedrock-guardrailConfig":{"tagSuffix":"xyz1","streamProcessingMode":"ASYNCHRONOUS"}`), false, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := invokeRequest(c.path, c.body, nil)
			if err != nil {
				t.Fatal(err)
			}
			limit := int64(-1)
			if r.OutputCap != nil {
				limit = *r.OutputCap
			}
			if r.API != APIInvoke || r.Model != "m" || r.Stream != c.stream || limit != c.limit {
				t.Errorf("the request is %s of %q, a stream: %t, with the cap %d", r.API, r.Model, r.Stream, limit)
			}
		})
	}
}

// TestInvokeHeaderRefuses: a header field of InvokeModel that names an account or a project,
// that holds a text which no guardrail reads, or that the Node does not know is refused by
// name, and the refusal shows nothing of a name that is none.
func TestInvokeHeaderRefuses(t *testing.T) {
	const prefix = "header.x-amzn-bedrock-"
	for _, c := range []struct {
		name, field string
		values      []string
		want        string
	}{
		{"an image", "Accept", []string{"image/png"}, "accept"},
		{"a guardrail of an account", "GuardrailIdentifier", []string{"arn:aws:bedrock:us-east-1:111122223333:guardrail/abc"}, "guardrailidentifier"},
		{"a text for a version", "GuardrailVersion", []string{"a b"}, "guardrailversion"},
		{"a text for a trace", "Trace", []string{"a b"}, "trace"},
		{"a text for a latency", "PerformanceConfig-Latency", []string{"a b"}, "performanceconfig-latency"},
		{"a text for a tier", "Service-Tier", []string{"a b"}, "service-tier"},
		{"a project", "ProjectIdentifier", []string{"proj_1"}, "projectidentifier"},
		{"a sentence in a label", "Request-Metadata", []string{`{"team":"a sentence"}`}, "request-metadata"},
		{"a sentence for the name of a label", "Request-Metadata", []string{`{"a sentence":"x"}`}, "request-metadata"},
		{"a number for a label", "Request-Metadata", []string{`{"team":1}`}, "request-metadata"},
		{"labels in a label", "Request-Metadata", []string{`{"team":{"a":"b"}}`}, "request-metadata"},
		{"labels in a list", "Request-Metadata", []string{`["team"]`}, "request-metadata"},
		{"two lists of labels", "Request-Metadata", []string{`{"a":"b"}{"c":"d"}`}, "request-metadata"},
		{"labels that break off", "Request-Metadata", []string{`{"team":"a"`}, "request-metadata"},
		{"a label that is too long", "Request-Metadata", []string{`{"team":"` + strings.Repeat("a", maxLabel+1) + `"}`}, "request-metadata"},
		{"labels that are too long", "Request-Metadata", []string{`{"team":"a"` + strings.Repeat(" ", maxLabels) + `}`}, "request-metadata"},
		{"a field of a later release", "Added-Later", []string{"x"}, "added-later"},
		{"a field of a later release twice", "Added-Later", []string{"x", "y"}, "added-later"},
		{"a name that is none", "a secret", []string{"x"}, "*"},
		{"a field twice", "Service-Tier", []string{"flex", "priority"}, "service-tier"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := http.Header{http.CanonicalHeaderKey(invokeHeader + c.field): c.values}
			for _, path := range []string{invokePath, invokeStreamPath} {
				_, err := invokeRequest(path, invokeBody(""), in)
				checkRefusal(t, err, prefix+c.want)
			}
			// To any other operation such a field means nothing.
			if _, err := invokeRequest(conversePath, `{}`, in); err != nil {
				t.Errorf("Converse: %v", err)
			}
		})
	}
}

// TestInvokeHeader: what InvokeModel has in its header reaches the provider as the client
// sent it, with the betas that the operator allows and nothing else, and no field of it goes
// with another operation.
func TestInvokeHeader(t *testing.T) {
	settings := http.Header{}
	for name, value := range map[string]string{
		"Accept": "application/json; charset=utf-8", "Trace": "ENABLED_FULL", "GuardrailIdentifier": "gr1abc2def3g", "GuardrailVersion": "DRAFT",
		"PerformanceConfig-Latency": "optimized", "Service-Tier": "flex",
		"Request-Metadata": `{ "team": "orchestrator", "test_case":"invoke_model" }`,
	} {
		settings.Set(invokeHeader+name, value)
	}
	in := http.Header{
		"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Anthropic-Beta": {"one, two"},
		"Authorization": {"Bearer x"}, "X-Amz-Security-Token": {"x"}, "X-Amz-Date": {"x"},
	}
	common := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Anthropic-Beta": {"one"}}
	maps.Copy(in, settings)
	whole := common.Clone()
	maps.Copy(whole, settings)
	for _, c := range []struct {
		path, body string
		want       http.Header
	}{
		{invokePath, invokeBody(""), whole},
		{invokeStreamPath, invokeBody(""), whole},
		{conversePath, `{}`, common},
	} {
		r, err := invokeRequest(c.path, c.body, in)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		call, err := r.Call(in, Attempt{Provider: &v1alpha1.AIProviderSpec{AllowedBetas: []string{"one"}}, Model: claudeModel})
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if !maps.EqualFunc(call.Header, c.want, slices.Equal[[]string]) {
			t.Errorf("%s: the header is %v, want %v", c.path, call.Header, c.want)
		}
	}
	// An empty field asks for nothing.
	empty := http.Header{}
	for name := range settings {
		empty.Set(name, "")
	}
	empty.Set(headerProject, "")
	if _, err := invokeRequest(invokePath, invokeBody(""), empty); err != nil {
		t.Errorf("with empty fields: %v", err)
	}
}

// TestInvokeEdits: the path gets the model of the candidate, the body the cap and the betas
// that the operator allows, and every other byte stays.
func TestInvokeEdits(t *testing.T) {
	limit := func(v int64) *int64 { return &v }
	const arn = "arn:aws:bedrock:us-east-1:111122223333:inference-profile/us." + claudeModel
	for _, c := range []struct {
		name, path, body string
		attempt          Attempt
		wantPath, want   string
	}{
		{
			"nothing to edit", invokePath, " {\"max_tokens\" : 5,\r\n\"anthropic_version\":\"bedrock-2023-05-31\", \"new\":1.50e+1,\"system\":\"caf\\u00e9\"}\n",
			Attempt{Model: claudeModel, OutputCap: limit(5)},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", "",
		},
		{
			"the ARN of a profile", invokeStreamPath, invokeBody(""),
			Attempt{Model: arn},
			"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A111122223333%3Ainference-profile%2Fus.anthropic.claude-3-haiku-20240307-v1%3A0/invoke-with-response-stream", "",
		},
		{
			"a cap lowered", invokePath, `{"anthropic_version":"v","max_tokens": 90}`,
			Attempt{Model: claudeModel, OutputCap: limit(9)},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", `{"anthropic_version":"v","max_tokens": 9}`,
		},
		{
			"a cap added", invokePath, `{"anthropic_version":"v"}`,
			Attempt{Model: claudeModel, OutputCap: limit(9)},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", `{"anthropic_version":"v","max_tokens":9}`,
		},
		{
			"betas", invokePath, `{"anthropic_version":"v","anthropic_beta":["x", "allowed", "y"]}`,
			Attempt{Model: claudeModel},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", `{"anthropic_version":"v","anthropic_beta":["allowed"]}`,
		},
		{
			"no beta left", invokePath, `{"anthropic_version":"v","anthropic_beta":["x"], "top_k":1}`,
			Attempt{Model: claudeModel},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", `{"anthropic_version":"v", "top_k":1}`,
		},
		{
			"markers of the Prompt Cache", invokePath, `{"anthropic_version":"v","cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}`,
			Attempt{Model: claudeModel, DisablePromptCache: true},
			"/model/anthropic.claude-3-haiku-20240307-v1%3A0/invoke", `{"anthropic_version":"v","system":[{"type":"text","text":"x"}]}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := invokeRequest(c.path, c.body, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.attempt.Provider = &v1alpha1.AIProviderSpec{AllowedBetas: []string{"allowed"}}
			call, err := r.Call(nil, c.attempt)
			if err != nil {
				t.Fatal(err)
			}
			if call.Method != http.MethodPost || call.Path != c.wantPath || call.Query != "" {
				t.Errorf("the call is %s %s?%s, want POST %s", call.Method, call.Path, call.Query, c.wantPath)
			}
			if c.want == "" {
				if &call.Body[0] != &r.Body[0] || len(call.Body) != len(r.Body) {
					t.Errorf("the body is\n%s, want the bytes of the client", call.Body)
				}
			} else if string(call.Body) != c.want {
				t.Errorf("got  %s\nwant %s", call.Body, c.want)
			}
		})
	}
}

// TestSuits: InvokeModel goes with a model that is one of Claude by its name, and with a
// resource of the account that does not say its model. For any other candidate there is no
// call, so no credential is attached to one. Every other API takes any model.
func TestSuits(t *testing.T) {
	const account = "arn:aws:bedrock:us-east-1:111122223333:"
	r, err := invokeRequest(invokePath, invokeBody(""), nil)
	if err != nil {
		t.Fatal(err)
	}
	converse, err := invokeRequest(conversePath, `{}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	to := &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock}
	for model, want := range map[string]bool{
		claudeModel:             true,
		"us." + claudeModel:     true,
		"global." + claudeModel: true,
		"us-gov." + claudeModel: true,
		claudeModel + ":200k":   true,
		"arn:aws:bedrock:us-east-1::foundation-model/" + claudeModel:              true,
		account + "inference-profile/eu." + claudeModel:                           true,
		account + "custom-model/" + claudeModel + "/abc":                          true,
		account + "application-inference-profile/abc":                             true,
		account + "provisioned-model/abc":                                         true,
		account + "custom-model-deployment/abc":                                   true,
		account + "prompt-router/abc":                                             true,
		"arn:aws-us-gov:bedrock:us-gov-west-1:111122223333:provisioned-model/abc": true,

		"amazon.nova-pro-v1:0":               false,
		"us.meta.llama3-3-70b-instruct-v1:0": false,
		"claude-sonnet-4":                    false,
		"":                                   false,
		"provisioned-model/abc":              false,
		account + "imported-model/abc":       false,
		account + "prompt/abc:1":             false,
		account + "inference-profile/us.amazon.nova-pro-v1:0":            false,
		account + "custom-model/amazon.nova-pro-v1:0/abc":                false,
		"arn:aws:sagemaker:us-east-1:111122223333:endpoint/abc":          false,
		"arn:aws:sagemaker:us-east-1:111122223333:provisioned-model/abc": false,
	} {
		call, err := r.Call(nil, Attempt{Provider: to, Model: model})
		if want {
			if err != nil || call == nil || r.Suits(to, model) != nil {
				t.Errorf("%q is refused: %v", model, err)
			}
			continue
		}
		if call != nil {
			t.Errorf("%q gets a call", model)
		}
		checkRefusal(t, err, "path")
		checkRefusal(t, r.Suits(to, model), "path")
		if err := converse.Suits(to, model); err != nil {
			t.Errorf("Converse with %q: %v", model, err)
		}
	}
}

// TestInvokeQuestion: the text of a question is what the user says last, and its rest has
// the settings of the header, the version and the betas, but not the labels under which
// Bedrock logs a request, nor the type that it is asked for.
func TestInvokeQuestion(t *testing.T) {
	const turns = `,"system":"S","messages":[{"role":"user","content":[{"type":"text","text":"A"}]}]`
	ask := func(path, body string, in http.Header) *Question {
		t.Helper()
		r, err := invokeRequest(path, body, in)
		if err != nil {
			t.Fatal(err)
		}
		return question(t, r, in)
	}
	plain := ask(invokePath, invokeBody(turns), nil)
	if plain.Text != "A" {
		t.Errorf("the question is %q", plain.Text)
	}
	for name, same := range map[string]*Question{
		"a stream":   ask(invokeStreamPath, invokeBody(turns), nil),
		"the labels": ask(invokePath, invokeBody(turns), http.Header{headerLabels: {`{"a":"b"}`}}),
		"the type":   ask(invokePath, invokeBody(turns), http.Header{headerAccept: {"*/*"}}),
		"the cap":    ask(invokePath, strings.Replace(invokeBody(turns), `:5`, `:9`, 1), nil),
	} {
		if *same != *plain {
			t.Errorf("%s parts two requests", name)
		}
	}
	seen := map[[32]byte]string{plain.Rest: "the plain request"}
	others := map[string]*Question{
		"a version": ask(invokePath, strings.Replace(invokeBody(turns), "bedrock-2023-05-31", "2026-10-21", 1), nil),
		"a beta":    ask(invokePath, invokeBody(turns+`,"anthropic_beta":["b"]`), nil),
		"a tag":     ask(invokePath, invokeBody(turns+`,"amazon-bedrock-guardrailConfig":{"tagSuffix":"x"}`), nil),
		"Messages":  question(t, asks(t, "anthropic-messages", `{"model":"m"`+turns+`}`), nil),
	}
	for _, name := range invokeSettings() {
		others[name] = ask(invokePath, invokeBody(turns), http.Header{name: {"x"}})
	}
	for name, q := range others {
		if other, ok := seen[q.Rest]; ok {
			t.Errorf("%s is %s", name, other)
		}
		seen[q.Rest] = name
	}
}

// TestInvokeFormat: the answer to InvokeModel is read as its own API, and its client may ask
// for the signature of a reasoning as that of Anthropic Messages does.
func TestInvokeFormat(t *testing.T) {
	for path, stream := range map[string]bool{invokePath: false, invokeStreamPath: true} {
		r, err := invokeRequest(path, invokeBody(""), nil)
		if err != nil {
			t.Fatal(err)
		}
		f := r.Format()
		if f.Dialect != v1alpha1.AIDialectBedrock || f.API != APIInvoke || f.Operation != OpGenerate || f.Stream != stream {
			t.Errorf("%s: the format is %+v", path, f)
		}
	}
	if !APIInvoke.SignsReasoning() || APIInvoke.String() != "Bedrock InvokeModel" {
		t.Errorf("%s signs its reasoning: %t", APIInvoke, APIInvoke.SignsReasoning())
	}
}

// TestInvokeCostsMemory: a request over the budget of the Node is no fault of its client.
func TestInvokeCostsMemory(t *testing.T) {
	in := Input{Method: http.MethodPost, Path: invokePath, Body: []byte(invokeBody(`,"system":"` + strings.Repeat("x ", 1<<10) + `"`))}
	var refusal *Refusal
	if _, err := Decode(v1alpha1.AIDialectBedrock, in, Options{MaxCost: 1}); err == nil || errors.As(err, &refusal) {
		t.Errorf("over its budget the decode returns %v", err)
	}
}
