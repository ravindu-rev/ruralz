// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// limits returns the spec of a model with limits.
func limits(l v1alpha1.AIModelLimits) v1alpha1.AIModelSpec { return v1alpha1.AIModelSpec{Limits: &l} }

// tagged returns id as the Node gives it to principal for the provider.
func tagged(t *testing.T, id, principal, provider string) string {
	t.Helper()
	k, err := isolation.NewKeeper([]byte(macKey))
	if err != nil {
		t.Fatal(err)
	}
	return id + k.Tagger(principal, provider)(id)
}

// TestDecodeRefuses: a request that the Route does not serve is refused with the
// code, the status and the field of its fault, in the form of the client's API, and
// reaches no provider.
func TestDecodeRefuses(t *testing.T) {
	responses := func(more string) request {
		return request{path: "/v1/responses", body: `{"model":"chat","input":"Say hello."` + more + `}`, principal: "alice"}
	}
	const image = `"messages":[{"role":"user","content":[{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]`
	// invoke is a request of InvokeModel for the model name, with more members.
	invoke := func(name, more string) request {
		return request{
			path: "/model/" + name + "/invoke", principal: "alice",
			body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}]` + more + `}`,
		}
	}
	for _, tc := range []struct {
		name    string
		native  v1alpha1.AIDialect
		options Options
		spec    v1alpha1.AIModelSpec
		// second adds a candidate at another account, and keyless takes the MAC key
		// from the Node.
		second, keyless bool
		q               request
		status          int
		code            string
		// field is what the body of the problem says that the error is about.
		field, detail string
	}{
		{
			name: "a body that is not JSON", q: request{body: `{"model":"chat"`},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "a member twice", q: request{body: chat(`"stream":false,"stream":true`)},
			status: 400, code: "RZ-AI-002", detail: "not strict JSON",
		},
		{
			name: "a path that the façade does not have", q: request{path: "/v1/completions", body: chat("")},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "a method that the operation does not have", q: request{method: http.MethodGet, body: ""},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "an operation that no native API lists", native: v1alpha1.AIDialectAnthropic,
			q:      request{path: "/v1/messages/batches", body: `{}`},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "a query parameter that the API does not allow", native: v1alpha1.AIDialectGemini,
			q:      request{path: "/v1beta/models/chat:generateContent", query: "alt=media", body: `{"contents":[{"parts":[{"text":"hi"}]}]}`},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "two choices", q: request{body: chat(`"n":2`)},
			status: 400, code: "RZ-AI-002", field: "n",
		},
		{
			name: "a model of no Upstream", q: request{body: strings.Replace(chat(""), `"chat"`, `"other"`, 1)},
			status: 404, code: "RZ-AI-001", field: "model", detail: "model names no model of this Route",
		},
		{
			name: "a model of no Upstream in the path", native: v1alpha1.AIDialectGemini,
			q:      request{path: "/v1beta/models/other:generateContent", body: `{"contents":[{"parts":[{"text":"hi"}]}]}`},
			status: 404, code: "RZ-AI-001", detail: "path names no model of this Route",
		},
		{
			name: "a model of no Upstream in the path of InvokeModel", native: v1alpha1.AIDialectBedrock, q: invoke("other", ""),
			status: 404, code: "RZ-AI-001", detail: "path names no model of this Route",
		},
		{
			name: "a model in the body of InvokeModel", native: v1alpha1.AIDialectBedrock, q: invoke("chat", `,"model":"claude-of-the-client"`),
			status: 400, code: "RZ-AI-002", detail: "model is no field of InvokeModel, whose path names the model",
		},
		{
			name: "a stream in the body of InvokeModel", native: v1alpha1.AIDialectBedrock, q: invoke("chat", `,"stream":true`),
			status: 400, code: "RZ-AI-002", detail: "stream is no field of InvokeModel, whose path asks for a stream",
		},
		{
			name: "the body of another family of models", native: v1alpha1.AIDialectBedrock,
			q:      request{path: "/model/chat/invoke", body: `{"inputText":"Say hello.","textGenerationConfig":{"maxTokenCount":9}}`},
			status: 400, code: "RZ-AI-002", detail: "anthropic_version is missing, and only the body of a Claude model, which has it, goes with InvokeModel",
		},
		{
			name: "the older body of a Claude model", native: v1alpha1.AIDialectBedrock,
			q:      request{path: "/model/chat/invoke", body: `{"anthropic_version":"bedrock-2023-05-31","prompt":"Human: Say hello.","max_tokens_to_sample":9}`},
			status: 400, code: "RZ-AI-002", detail: "is a field of Text Completions, which the Node does not forward",
		},
		{
			name: "a model of another Region", spec: v1alpha1.AIModelSpec{AllowedRegions: []v1alpha1.RegionName{"us-east-1", "us-west-2"}},
			q: request{body: chat("")}, status: 403, code: "RZ-AI-015",
		},
		{
			name: "a model of no Region at all", spec: v1alpha1.AIModelSpec{AllowedRegions: []v1alpha1.RegionName{}},
			q: request{body: chat("")}, status: 403, code: "RZ-AI-015",
		},
		{
			name: "more input than the model takes", spec: limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(2))}),
			q: request{body: chat("")}, status: 400, code: "RZ-AI-003", detail: "more than the 2 tokens",
		},
		{
			name: "an input by reference under a Token Budget", options: Options{Budgeted: true},
			q: request{body: `{"model":"chat",` + image + `}`}, status: 400, code: "RZ-AI-002", field: "messages[0].content[1].image_url.url",
		},
		{
			name: "a tool that the provider runs under a Token Budget", native: v1alpha1.AIDialectOpenAI, options: Options{Budgeted: true},
			q: responses(`,"tools":[{"type":"web_search"}]`), status: 400, code: "RZ-AI-002", field: "tools[0]",
		},
		{
			name: "an input by reference in InvokeModel under a Token Budget", native: v1alpha1.AIDialectBedrock, options: Options{Budgeted: true},
			q:      invoke("chat", `,"system":[{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}}]`),
			status: 400, code: "RZ-AI-002", detail: "system[0].source",
		},
		{
			name: "a tool that the provider runs in InvokeModel under a Token Budget", native: v1alpha1.AIDialectBedrock, options: Options{Budgeted: true},
			q: invoke("chat", `,"tools":[{"type":"web_search_20250305","name":"web_search"}]`), status: 400, code: "RZ-AI-002", detail: "tools[0]",
		},
		{
			name: "stored state without a tag", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true},
			q: responses(`,"previous_response_id":"resp_1"`), status: 400, code: "RZ-AI-002", field: "previous_response_id",
			detail: "without the tag",
		},
		{
			name: "stored state of another caller", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true},
			q:      responses(`,"previous_response_id":"` + tagged(t, "resp_1", "mallory", "acme") + `"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without the tag",
		},
		{
			name: "stored state of an account that the model does not use", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true},
			q:      responses(`,"previous_response_id":"` + tagged(t, "resp_1", "alice", "elsewhere") + `"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without the tag",
		},
		{
			name: "stored state of two accounts", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true}, second: true,
			q: request{path: "/v1/responses", principal: "alice", body: `{"model":"chat","previous_response_id":"` + tagged(t, "resp_1", "alice", "acme") +
				`","input":[{"type":"item_reference","id":"` + tagged(t, "msg_1", "alice", "second") + `"}]}`},
			status: 400, code: "RZ-AI-002", field: "input[0].id", detail: "another provider",
		},
		{
			name: "stored state for nobody", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true},
			q:      request{path: "/v1/responses", body: `{"model":"chat","input":"hi","previous_response_id":"` + tagged(t, "resp_1", "alice", "acme") + `"}`},
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without a principal",
		},
		{
			name: "stored state on a Node without a key", native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true}, keyless: true,
			q:      responses(`,"previous_response_id":"` + tagged(t, "resp_1", "alice", "acme") + `"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "no key",
		},
		// The Responses API of the façade keeps to the same rules.
		{
			name: "Responses whose body is not JSON", q: request{path: "/v1/responses", body: `{"model":"chat"`},
			status: 400, code: "RZ-AI-002",
		},
		{
			name: "Responses for a model of no Upstream", q: request{path: "/v1/responses", body: `{"model":"other","input":"Say hello."}`},
			status: 404, code: "RZ-AI-001", field: "model", detail: "model names no model of this Route",
		},
		{
			name: "Responses without a model", q: request{path: "/v1/responses", body: `{"input":"Say hello."}`},
			status: 400, code: "RZ-AI-002", field: "model",
		},
		{
			name: "Responses in the background", q: responses(`,"background":true`),
			status: 400, code: "RZ-AI-002", field: "background", detail: "background asks for an answer that comes later",
		},
		{
			name: "Responses with another model for images", q: responses(`,"tools":[{"type":"image_generation","model":"image-of-the-client"}]`),
			status: 400, code: "RZ-AI-002", field: "tools[0].model", detail: "chooses another model",
		},
		{
			name: "Responses with more input than the model takes", spec: limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(2))}),
			q: responses(""), status: 400, code: "RZ-AI-003", detail: "more than the 2 tokens",
		},
		{
			name: "Responses with an input by reference under a Token Budget", options: Options{Budgeted: true},
			q:      request{path: "/v1/responses", body: `{"model":"chat","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`},
			status: 400, code: "RZ-AI-002", field: "input[0].content[0].image_url",
		},
		{
			name: "Responses with a tool that the provider runs under a Token Budget", options: Options{Budgeted: true},
			q: responses(`,"tools":[{"type":"web_search"}]`), status: 400, code: "RZ-AI-002", field: "tools[0]",
		},
		{
			name: "stored Responses without a tag", options: Options{Isolated: true}, q: responses(`,"previous_response_id":"resp_1"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without the tag",
		},
		{
			name: "stored Responses of another caller", options: Options{Isolated: true},
			q:      responses(`,"previous_response_id":"` + tagged(t, "resp_1", "mallory", "acme") + `"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without the tag",
		},
		{
			name: "stored Responses for nobody", options: Options{Isolated: true},
			q:      request{path: "/v1/responses", body: `{"model":"chat","input":"hi","previous_response_id":"` + tagged(t, "resp_1", "alice", "acme") + `"}`},
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "without a principal",
		},
		{
			name: "stored Responses on a Node without a key", options: Options{Isolated: true}, keyless: true,
			q:      responses(`,"previous_response_id":"` + tagged(t, "resp_1", "alice", "acme") + `"`),
			status: 400, code: "RZ-AI-002", field: "previous_response_id", detail: "no key",
		},
		{
			name: "a stored item of another caller", options: Options{Isolated: true},
			q: request{
				path: "/v1/responses", principal: "alice",
				body: `{"model":"chat","input":[{"type":"item_reference","id":"` + tagged(t, "msg_1", "mallory", "acme") + `"}]}`,
			},
			status: 400, code: "RZ-AI-002", field: "input[0].id", detail: "without the tag",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			if tc.keyless {
				g.env.Keeper = nil
			}
			d := tc.native
			if d == "" {
				d = v1alpha1.AIDialectOpenAI
			}
			names := []string{"acme"}
			g.provider("acme", d)
			if tc.second {
				g.provider("second", d)
				names = append(names, "second")
			}
			r := g.route(setup{native: tc.native, options: tc.options, models: []*modelcall.Model{g.model("chat", tc.spec, names...)}})
			s := g.send(r, tc.q)
			if s.status() != tc.status || s.code() != tc.code {
				t.Fatalf("answered %d %s (%v), want %d %s", s.status(), s.code(), s.err, tc.status, tc.code)
			}
			if !strings.Contains(s.refused.Detail, tc.detail) {
				t.Errorf("the detail is %q, want %q in it", s.refused.Detail, tc.detail)
			}
			got := s.got.String()
			if !strings.Contains(got, `"code":"`+tc.code+`"`) || !strings.Contains(got, `"requestId":"request-1"`) {
				t.Errorf("the client reads %s, want the problem with its code and the ID of the request", got)
			}
			if tc.field != "" && !strings.Contains(got, `"param":"`+tc.field+`"`) {
				t.Errorf("the client reads %s, want the field %s", got, tc.field)
			}
			for name, m := range g.mocks {
				if n := len(m.Calls()); n != 0 {
					t.Errorf("the provider %s has got %d calls", name, n)
				}
			}
		})
	}
}

// TestRequestsKeepToTheConfiguration: a field with which a request goes around the
// configuration of the operator is refused by its name, and no provider hears of it,
// whoever has put it into the body: the client, a Policy of the Route or one of the
// Upstream, on a native Route and in a step of a composition. Where the field asks for
// nothing, the provider gets it as it is.
func TestRequestsKeepToTheConfiguration(t *testing.T) {
	const blocks = `{"messages":[{"role":"user","content":[{"text":"Say hello."}]}]`
	const (
		responses = `{"model":"chat","input":"Say hello."`
		messages  = `{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}]`
		invoke    = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}]`
		contents  = `{"contents":[{"role":"user","parts":[{"text":"Say hello."}]}]`
		chats     = `{"model":"chat","messages":[{"role":"user","content":"Say hello."}]`
	)
	for _, f := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		// path and body are those of a request, whose last brace is left out.
		path, body string
		// refused and passes are the field with a value that is refused and with one that
		// is not, and detail is what the client learns.
		refused, passes, detail string
		// region is the one that the model allows, or "" for a model that is served anywhere.
		region v1alpha1.RegionName
	}{
		{
			"an answer in the background", v1alpha1.AIDialectOpenAI, "/v1/responses", responses,
			`,"background":true`, `,"background":false`, "background asks for an answer that comes later", "",
		},
		{
			"another model for the moderation", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", chats,
			`,"moderation":{"model":"moderation-of-the-client"}`, `,"moderation":{"model":null}`, "moderation.model chooses another model", "",
		},
		{
			"another model for images", v1alpha1.AIDialectOpenAI, "/v1/responses", responses,
			`,"tools":[{"type":"image_generation","model":"image-of-the-client"}]`, `,"tools":[{"type":"image_generation"}]`,
			"tools[0].model chooses another model", "",
		},
		{
			"fallbacks", v1alpha1.AIDialectAnthropic, "/v1/messages", messages,
			`,"fallbacks":[{"model":"claude-of-the-client"}]`, `,"fallbacks":null`, "fallbacks names other models", "",
		},
		{
			"another model as the advisor", v1alpha1.AIDialectAnthropic, "/v1/messages", messages,
			`,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-of-the-client"}]`, `,"tools":[{"type":"bash_20250124","name":"bash"}]`,
			"tools[0].model chooses another model", "",
		},
		{
			"another payer", v1alpha1.AIDialectAnthropic, "/v1/messages", messages,
			`,"billing_policy":{"type":"billing_policy","bill_to":"user_profile"}`, `,"billing_policy":{"type":"billing_policy","bill_to":"self"}`,
			"billing_policy.bill_to names another payer", "",
		},
		{
			"a place for a model with allowedRegions", v1alpha1.AIDialectAnthropic, "/v1/messages", messages,
			`,"inference_geo":"global"`, `,"inference_geo":null`, "inference_geo chooses where the provider runs the model", "eu",
		},
		{
			"another model by a router", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"generationConfig":{"routingConfig":{"manualMode":{"modelName":"gemini-of-the-client"}}}`,
			`,"generationConfig":{"routingConfig":null,"maxOutputTokens":40}`,
			"generationConfig.routingConfig chooses another model", "",
		},
		{
			"other checks of Model Armor", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"modelArmorConfig":{"promptTemplateName":"projects/p/locations/l/templates/t"}`, `,"modelArmorConfig":null`,
			"modelArmorConfig chooses the checks of Model Armor", "",
		},
		{
			"another place for the answer", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"outputConfig":{"outputUriPrefix":"gs://bucket-of-the-client"}`, `,"outputConfig":{}`,
			"outputConfig.outputUriPrefix names where the provider stores the answer", "",
		},
		{
			"another place for a video", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"generationConfig":{"responseFormat":[{"video":{"delivery":"URI","gcsUri":"gs://bucket-of-the-client/video"}}]}`,
			`,"generationConfig":{"responseFormat":[{"video":{"delivery":"INLINE","gcsUri":null}}],"maxOutputTokens":40}`,
			"generationConfig.responseFormat[0].video.gcsUri names where the provider stores the answer", "",
		},
		{
			"data of a project", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"tools":[{"retrieval":{"vertexAiSearch":{"datastore":"projects/p/locations/l/collections/c/dataStores/d"}}}]`,
			`,"tools":[{"retrieval":{"externalApi":{"endpoint":"https://search.example"}}}]`, "tools[0].retrieval.vertexAiSearch.datastore names data of a project", "",
		},
		{
			"a secret of a project", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"tools":[{"googleMaps":{"authConfig":{"apiKeyConfig":{"apiKeySecret":"projects/p/secrets/s/versions/1"}}}}]`, `,"tools":[{"googleMaps":{}}]`,
			"tools[0].googleMaps.authConfig.apiKeyConfig.apiKeySecret names a secret of a project", "",
		},
		{
			"a service account of a project", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`,"tools":[{"retrieval":{"externalApi":{"authConfig":{"authType":"GOOGLE_SERVICE_ACCOUNT_AUTH"}}}}]`,
			`,"tools":[{"retrieval":{"externalApi":{"authConfig":{"authType":"NO_AUTH"}}}}]`,
			"tools[0].retrieval.externalApi.authConfig.authType has the provider act as a service account", "",
		},
		{
			"fallbacks for the model of Bedrock", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"additionalModelRequestFields":{"fallbacks":"default"}`, `,"additionalModelRequestFields":{"fallbacks":null}`,
			"additionalModelRequestFields.fallbacks names other models", "",
		},
		{
			"another payer for the model of Bedrock", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"additionalModelRequestFields":{"billing_policy":{"bill_to":"user_profile"}}`, `,"additionalModelRequestFields":{"billing_policy":{"bill_to":"self"}}`,
			"additionalModelRequestFields.billing_policy.bill_to names another payer", "",
		},
		{
			"a place for the model of Bedrock with allowedRegions", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"additionalModelRequestFields":{"inference_geo":"us"}`, `,"additionalModelRequestFields":{"inference_geo":null}`,
			"additionalModelRequestFields.inference_geo chooses where the provider runs the model", "eu",
		},
		{
			"a project", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"projectIdentifier":"project-of-the-client"`, `,"projectIdentifier":null`, "projectIdentifier names a project", "",
		},
		{
			"a guardrail of an account", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"guardrailConfig":{"guardrailIdentifier":"arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc","guardrailVersion":"1"}`,
			`,"guardrailConfig":{"guardrailIdentifier":"abc","guardrailVersion":"1"}`, "guardrailConfig.guardrailIdentifier names an account", "",
		},
		{
			"a bucket of an account", v1alpha1.AIDialectBedrock, "/model/chat/converse", blocks,
			`,"system":[{"guardContent":{"image":{"format":"png","source":{"s3Location":{"uri":"s3://b/c","bucketOwner":"111122223333"}}}}}]`, `,"system":[]`,
			"system[0].guardContent.image.source.s3Location.bucketOwner names an account", "",
		},
		{
			"fallbacks of InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke", invoke,
			`,"fallbacks":[{"model":"claude-of-the-client"}]`, `,"fallbacks":null`, "fallbacks names other models", "",
		},
		{
			"another model as the advisor of InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke", invoke,
			`,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-of-the-client"}]`, `,"tools":[{"type":"bash_20250124","name":"bash"}]`,
			"tools[0].model chooses another model", "",
		},
		{
			"another payer of InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke", invoke,
			`,"billing_policy":{"type":"billing_policy","bill_to":"user_profile"}`, `,"billing_policy":{"type":"billing_policy","bill_to":"self"}`,
			"billing_policy.bill_to names another payer", "",
		},
		{
			"a place for a model of InvokeModel with allowedRegions", v1alpha1.AIDialectBedrock, "/model/chat/invoke", invoke,
			`,"inference_geo":"global"`, `,"inference_geo":null`, "inference_geo chooses where the provider runs the model", "eu",
		},
		{
			"another model for a guardrail", v1alpha1.AIDialectMistral, "/v1/chat/completions", chats,
			`,"guardrails":[{"moderation_llm_v2":{"model_name":"moderation-of-the-client"}}]`, `,"guardrails":[{"moderation_llm_v2":{"action":"block"}}]`,
			"guardrails[0].moderation_llm_v2.model_name chooses another model", "",
		},
	} {
		// plain is what the client sends where a Policy puts the field in.
		plain := f.body + "}"
		upstream := func(b string) *hooks {
			return &hooks{request: func(leg *filter.Leg) *filter.Response {
				swap(leg.Request, b)
				return nil
			}}
		}
		type answer struct {
			status       int
			code, detail string
		}
		asks := func(b string) request {
			return request{path: f.path, body: b, header: http.Header{"Anthropic-Version": {"2023-06-01"}}}
		}
		send := func(g *rig, r *Route, q request) answer {
			s := g.send(r, q)
			a := answer{status: s.status(), code: s.code()}
			if s.refused != nil {
				a.detail = s.refused.Detail
			}
			return a
		}
		step := func(g *rig, r *Route, q request) answer {
			s, _ := g.step(r, 1<<20, q)
			return answer{s.status, s.problem, s.detail}
		}
		for _, way := range []struct {
			name string
			send func(g *rig, r *Route, b string) answer
		}{
			{"from the client", func(g *rig, r *Route, b string) answer { return send(g, r, asks(b)) }},
			{"from a Policy of the Route", func(g *rig, r *Route, b string) answer {
				q := asks(plain)
				q.forward = func(x *filtertest.Exchange) {
					if err := x.Msg.SetBody(t.Context(), []byte(b)); err != nil {
						t.Error(err)
					}
				}
				return send(g, r, q)
			}},
			{"from a Policy of the Upstream", func(g *rig, r *Route, b string) answer {
				q := asks(plain)
				q.hooks = upstream(b)
				return send(g, r, q)
			}},
			{"from the client, in a step", func(g *rig, r *Route, b string) answer { return step(g, r, asks(b)) }},
			{"from a Policy of the Upstream, in a step", func(g *rig, r *Route, b string) answer {
				q := asks(plain)
				q.hooks = upstream(b)
				return step(g, r, q)
			}},
		} {
			t.Run(f.name+" "+way.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", f.dialect)
				spec := capped()
				if f.region != "" {
					g.env.Region, spec.AllowedRegions = string(f.region), []v1alpha1.RegionName{f.region}
				}
				r := g.route(setup{native: f.dialect, models: []*modelcall.Model{g.model("chat", spec, "acme")}})
				if a := way.send(g, r, f.body+f.refused+"}"); a.status != http.StatusBadRequest || a.code != "RZ-AI-002" || !strings.HasPrefix(a.detail, f.detail) {
					t.Errorf("answered %d %s: %s, want 400 RZ-AI-002: %s", a.status, a.code, a.detail, f.detail)
				}
				if n := len(g.mocks["acme"].Calls()); n != 0 {
					t.Errorf("the provider has got %d calls", n)
				}
				if a := way.send(g, r, f.body+f.passes+"}"); a.status != http.StatusOK {
					t.Fatalf("answered %d %s: %s with %s, want 200", a.status, a.code, a.detail, f.passes)
				}
				if got := string(g.call("acme", 0).Body); !strings.Contains(got, f.passes) {
					t.Errorf("the provider reads %s, want %s in it", got, f.passes)
				}
			})
		}
	}
}

// TestInferenceGeo: where the provider runs the model is up to the client for a model
// without allowedRegions, whose configuration says nothing about places.
func TestInferenceGeo(t *testing.T) {
	g := newRig(t)
	g.env.Region = "eu-west-1"
	g.provider("acme", v1alpha1.AIDialectAnthropic)
	r := g.route(setup{native: v1alpha1.AIDialectAnthropic, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
	const geo = `"inference_geo":"us"`
	s := g.send(r, request{
		path: "/v1/messages", header: http.Header{"Anthropic-Version": {"2023-06-01"}},
		body: `{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}],` + geo + `}`,
	})
	if s.status() != http.StatusOK {
		t.Fatalf("answered %d %s, want 200", s.status(), s.code())
	}
	if got := string(g.call("acme", 0).Body); !strings.Contains(got, geo) {
		t.Errorf("the provider reads %s, want %s in it", got, geo)
	}
}

// TestStateOfTheAccount: what the operator has made with the provider for somebody is
// refused on a Route with an auth-class Policy, since no answer of the Node has given its
// name to the caller. On a Route without one, nothing tells the callers apart, and the
// provider gets the name as it is.
func TestStateOfTheAccount(t *testing.T) {
	const contents = `{"contents":[{"role":"user","parts":[{"text":"Say hello."}]}],`
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		// body is a request, whose member names holds the name at field.
		body, names, field string
	}{
		{
			"the storage of a customer", v1alpha1.AIDialectOpenAI, "/v1/responses", `{"model":"chat","input":"Say hello.",`,
			`"storage_routing":{"routing_key":"customer-7"}`, "storage_routing.routing_key",
		},
		{
			"a private server behind a tunnel", v1alpha1.AIDialectAnthropic, "/v1/messages", `{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}],`,
			`"mcp_servers":[{"type":"url","name":"docs","url":"https://docs.abc.tunnel.anthropic.com/mcp"}]`, "mcp_servers[0].url",
		},
		{
			"a voice of the project", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`"generationConfig":{"maxOutputTokens":9,"speechConfig":{"voiceConfig":{"voice":"voice_7"}}}`, "generationConfig.speechConfig.voiceConfig.voice",
		},
		{
			"a cache of the project", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", contents,
			`"cachedContent":"projects/7/locations/eu/cachedContents/8"`, "cachedContent",
		},
		{
			"a container of InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke",
			`{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}],`,
			`"container":"container_7"`, "container",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect).Store("projects/7/locations/eu/cachedContents/8", "container_7")
			models := []*modelcall.Model{g.model("chat", capped(), "acme")}
			q := request{path: tc.path, header: http.Header{"Anthropic-Version": {"2023-06-01"}}, body: tc.body + tc.names + "}", principal: "alice"}
			s := g.send(g.route(setup{native: tc.dialect, options: Options{Isolated: true}, models: models}), q)
			if s.status() != http.StatusBadRequest || s.code() != "RZ-AI-002" || !strings.HasPrefix(s.refused.Detail, tc.field+" names stored provider state") {
				t.Errorf("a Route with an auth-class Policy answers %d %s, want 400 RZ-AI-002 about %s", s.status(), s.code(), tc.field)
			}
			if n := len(g.mocks["acme"].Calls()); n != 0 {
				t.Errorf("the provider has got %d calls", n)
			}
			if s = g.send(g.route(setup{native: tc.dialect, models: models}), q); s.status() != http.StatusOK {
				t.Fatalf("a Route without one answers %d %s, want 200", s.status(), s.code())
			}
			if got := string(g.call("acme", 0).Body); !strings.Contains(got, tc.names) {
				t.Errorf("the provider reads %s, want %s in it", got, tc.names)
			}
		})
	}
}

// TestDecodeOrder: a request with every fault at once learns of them one by one, in
// the order of docs/architecture/06-ai-llm-gateway.md "Surface decoder".
func TestDecodeOrder(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	spec := limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(2))})
	spec.AllowedRegions = []v1alpha1.RegionName{"us-east-1"}
	r := g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme")}})
	const words = `"messages":[{"role":"user","content":"Many more words than the model takes."}]`
	for _, step := range []struct{ body, region, code string }{
		{`{"model":"other",` + words + `,"n":2}`, "eu-west-1", "RZ-AI-002"},
		{`{"model":"other",` + words + `}`, "eu-west-1", "RZ-AI-001"},
		{`{"model":"chat",` + words + `}`, "eu-west-1", "RZ-AI-015"},
		{`{"model":"chat",` + words + `}`, "", "RZ-AI-015"},
		{`{"model":"chat",` + words + `}`, "us-east-1", "RZ-AI-003"},
		{`{"model":"chat","messages":[{"role":"user","content":""}]}`, "us-east-1", ""},
	} {
		g.env.Region = step.region
		if s := g.send(r, request{body: step.body}); s.code() != step.code {
			t.Errorf("in Region %q the body %s ends with %q, want %q", step.region, step.body, s.code(), step.code)
		}
	}
}

// TestDecodeMemory: what the decoder takes beside the body is reserved, stays so
// until the request is over, and goes back at once with a refusal. A body that would
// take more than its bound is refused like one that is too long, and one for which
// the Node has no memory is not refused for good.
func TestDecodeMemory(t *testing.T) {
	const many = 4000
	short := `{"model":"chat","messages":[` + strings.Repeat(`{"role":"user","content":"a"},`, many) + `{"role":"user","content":"a"}]}`
	for _, tc := range []struct {
		name, body string
		// limit is limits.maxRequestBodyBytes, and room what the Node can reserve.
		limit, room int64
		status      int
		code        string
	}{
		{name: "a request", body: chat(""), status: 200},
		{name: "a refused request", body: chat(`"n":2`), status: 400, code: "RZ-AI-002"},
		{name: "a refusal behind the decoder", body: strings.Replace(chat(""), `"chat"`, `"other"`, 1), status: 404, code: "RZ-AI-001"},
		{name: "more than the decoder may note", body: short, limit: int64(len(short)), status: 413, code: "RZ-RT-003"},
		{name: "more than the Node has", body: short, room: 64 << 10, status: 503, code: "RZ-RT-004"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			if tc.limit != 0 {
				g.env.Limits.RequestBody = tc.limit
			}
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}})
			x := &filtertest.Exchange{
				MethodV: http.MethodPost, PathV: "/v1/chat/completions", Hdr: http.Header{}, VarsV: &expr.Vars{},
				Msg: &filtertest.Message{Hdr: http.Header{}, Raw: []byte(tc.body), PathV: "/v1/chat/completions"},
			}
			x.Budget.Limit = tc.room
			v, refused := r.Decode(t.Context(), x)
			calls, _ := v.(*modelcall.Calls)
			switch {
			case calls == nil:
				t.Fatal("the decoder returned no Calls, which give the refusal its form")
			case refused == nil:
				if tc.status != 200 {
					t.Fatalf("not refused, want %d %s", tc.status, tc.code)
				}
				x.ProtocolV = v
				request, err := calls.One().Request(t.Context(), x)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := x.Budget.Reserved, request.Decoded.Cost(); got != want || want == 0 {
					t.Errorf("%d bytes are reserved for a request that takes %d", got, want)
				}
			default:
				if refused.Status != tc.status || refused.Code != tc.code {
					t.Errorf("refused with %d %s, want %d %s", refused.Status, refused.Code, tc.status, tc.code)
				}
				if n := x.Budget.Reserved; n != 0 {
					t.Errorf("%d bytes stay reserved for a refused request", n)
				}
			}
		})
	}
}

// TestDecodeEstimates: the input is estimated where something reads the estimate,
// and nowhere else, since it costs time for every KiB.
func TestDecodeEstimates(t *testing.T) {
	when := func(src string) func(*testing.T) expr.Program {
		return func(t *testing.T) expr.Program {
			return celtest.Program(t, celtest.At(expr.PlaceCandidateWhen), src)
		}
	}
	for _, tc := range []struct {
		name    string
		options Options
		spec    v1alpha1.AIModelSpec
		when    func(*testing.T) expr.Program
		want    bool
	}{
		{name: "nobody asks"},
		{name: "a Token Budget", options: Options{Budgeted: true}, want: true},
		{name: "an expression of the Route", options: Options{Estimated: true}, want: true},
		{name: "a limit for the input", spec: limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(100))}), want: true},
		{name: "a limit for the output", spec: limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(100))})},
		{name: "the strategy cost", spec: v1alpha1.AIModelSpec{Strategy: v1alpha1.AIModelStrategyCost}, want: true},
		{name: "a condition that reads it", when: when(`ai.estimatedInputTokens < 1000`), want: true},
		{name: "a condition that does not", when: when(`!ai.stream`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			m := g.model("chat", tc.spec, "acme")
			if tc.when != nil {
				m.Candidates[0].When = tc.when(t)
			}
			s := g.send(g.route(setup{options: tc.options, models: []*modelcall.Model{m}}), request{body: chat("")})
			if s.status() != http.StatusOK {
				t.Fatalf("answered %d %s", s.status(), s.code())
			}
			n, estimated := s.calls.One().Input()
			if estimated != tc.want || (n > 0) != tc.want {
				t.Errorf("Input = %d, %v; want an estimate %v", n, estimated, tc.want)
			}
		})
	}
}

// TestDecodeVars: ai says what the request asks for, with the cap that the Node
// writes into it, and a stream counts as a long-lived operation.
func TestDecodeVars(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	g.provider("claude", v1alpha1.AIDialectAnthropic)
	g.provider("bedrock", v1alpha1.AIDialectBedrock)
	capped := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(500))})
	facade := g.route(setup{options: Options{Estimated: true}, models: []*modelcall.Model{g.model("chat", capped, "acme"), g.model("open", v1alpha1.AIModelSpec{}, "acme")}})
	native := g.route(setup{native: v1alpha1.AIDialectAnthropic, models: []*modelcall.Model{g.model("chat", capped, "claude")}})
	invoke := g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{g.model("chat", capped, "bedrock")}})
	for _, tc := range []struct {
		name   string
		route  *Route
		q      request
		want   expr.AI
		stream bool
	}{
		{"no cap of the client", facade, request{body: chat("")}, expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 500}, false},
		{"a smaller cap", facade, request{body: chat(`"max_tokens":20`)}, expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 20}, false},
		{"a larger cap is lowered", facade, request{body: chat(`"max_completion_tokens":9000`)}, expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 500}, false},
		{"a stream", facade, request{body: chat(`"stream":true`)}, expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 500, Stream: true}, true},
		{"no cap at all", facade, request{body: strings.Replace(chat(""), `"chat"`, `"open"`, 1)}, expr.AI{Model: "open", EstimatedInputTokens: -1}, false},
		{"Responses without a cap of the client", facade, respond(""), expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 500}, false},
		{"Responses with a smaller cap", facade, respond(`"max_output_tokens":20`), expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 20}, false},
		{"a stream of Responses with a larger one", facade, respond(`"max_output_tokens":9000,"stream":true`), expr.AI{Model: "chat", EstimatedInputTokens: -1, MaxOutputTokens: 500, Stream: true}, true},
		{"embeddings", facade, request{path: "/v1/embeddings", body: `{"model":"open","input":"Some words."}`}, expr.AI{Model: "open", EstimatedInputTokens: -1}, false},
		{"the model list of the façade", facade, request{method: http.MethodGet, path: "/v1/models"}, expr.AI{}, false},
		{
			"a native API", native,
			request{
				path: "/v1/messages", header: http.Header{"Anthropic-Version": {"2023-06-01"}},
				body: `{"model":"chat","max_tokens":600,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			},
			expr.AI{Model: "chat", MaxOutputTokens: 500, Stream: true},
			true,
		},
		{
			"a model and a stream in the path", invoke,
			request{
				path: "/model/chat/invoke-with-response-stream",
				body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":600,"messages":[{"role":"user","content":"hi"}]}`,
			},
			expr.AI{Model: "chat", MaxOutputTokens: 500, Stream: true},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := g.send(tc.route, tc.q)
			if s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			got := *s.x.VarsV.AI
			if tc.want.EstimatedInputTokens < 0 {
				if got.EstimatedInputTokens <= 0 {
					t.Error("there is no estimate")
				}
				got.EstimatedInputTokens = -1
			}
			if got != tc.want {
				t.Errorf("ai = %+v, want %+v", got, tc.want)
			}
			if s.calls.Streamed() != tc.stream {
				t.Errorf("Streamed = %v, want %v", s.calls.Streamed(), tc.stream)
			}
		})
	}
}

// TestDecodeRegion: a model without allowedRegions is served anywhere, and one with
// them only where the Node says that it runs in one.
func TestDecodeRegion(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	free := g.route(setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}})
	bound := g.route(setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{AllowedRegions: []v1alpha1.RegionName{"eu-central-1", "eu-west-1"}}, "acme")}})
	for _, tc := range []struct {
		name, region string
		route        *Route
		status       int
	}{
		{"no list, no Region", "", free, 200},
		{"no list", "eu-west-1", free, 200},
		{"a Region of the list", "eu-west-1", bound, 200},
		{"another Region", "eu-west-2", bound, 403},
		{"a list, no Region", "", bound, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g.env.Region = tc.region
			if s := g.send(tc.route, request{body: chat("")}); s.status() != tc.status {
				t.Errorf("answered %d %s, want %d", s.status(), s.code(), tc.status)
			}
		})
	}
}
