// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// operators are requests that name what is up to the operator: another model, another
// payer, or an account, a project, a secret or data of one
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
func operators() []refused {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
	)
	out := []refused{
		{"the model of the moderation of Chat", openai, chatPath, `{"model":"m","moderation":{"model":"omni-moderation-latest"}}`, "moderation.model"},
		{"the model of the moderation of Responses", openai, responsesPath, `{"model":"m","moderation":{"model":"omni-moderation-latest","policy":{"input":{"mode":"block"}}}}`, "moderation.model"},
		{"the model of a moderation, of another kind", openai, chatPath, `{"model":"m","moderation":{"model":7}}`, "moderation.model"},
		{"case the model of a moderation", openai, chatPath, `{"model":"m","moderation":{"Model":"n"}}`, "moderation.Model"},
		{"the model that makes images", openai, responsesPath, `{"model":"m","tools":[{"type":"image_generation","model":"gpt-image-2"}]}`, "tools[0].model"},
		{"the model that writes an SVG", openai, responsesPath, `{"model":"m","tools":[{"type":"image_generation","svg":{"model":"n"}}]}`, "tools[0].svg.model"},
		{"the model of a tool of a later release", openai, responsesPath, `{"model":"m","tools":[{"type":"added_later","model":"n"}]}`, "tools[0].model"},
		{"the model of a tool without a type", openai, responsesPath, `{"model":"m","tools":[{"model":"n"}]}`, "tools[0].model"},
		{"case the model that makes images", openai, responsesPath, `{"model":"m","tools":[{"type":"image_generation","Model":"n"}]}`, "tools[0].Model"},
		{"case the model that writes an SVG", openai, responsesPath, `{"model":"m","tools":[{"type":"image_generation","svg":{"MODEL":"n"}}]}`, "tools[0].svg.MODEL"},
		{
			"the model of a tool that an item adds", openai, responsesPath,
			`{"model":"m","input":[{"type":"additional_tools","tools":[{"type":"image_generation","model":"n"}]}]}`, "input[0].tools[0].model",
		},
		{
			"the model of a tool that an update adds", openai, responsesPath,
			`{"model":"m","input":[{"type":"configuration_update","tools":{"add":[{"definition":{"type":"image_generation","svg":{"model":"n"}}}]}}]}`,
			"input[0].tools.add[0].definition.svg.model",
		},

		{"the advisor", anthropic, messagesPath, `{"model":"m","tools":[{"type":"advisor_20260301","name":"advisor","model":"n"}]}`, "tools[0].model"},
		{"case the advisor", anthropic, messagesPath, `{"model":"m","tools":[{"type":"advisor_20260301","name":"advisor","MODEL":"n"}]}`, "tools[0].MODEL"},
		{
			"an advisor that a message adds", anthropic, messagesPath,
			`{"model":"m","messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"type":"advisor_20260301","name":"advisor","model":"n"}}}]}]}`,
			"messages[0].content[0].tool.definition.model",
		},
		{
			"the advisor of the model of Bedrock", bedrock, conversePath,
			`{"additionalModelRequestFields":{"tools":[{"type":"advisor_20260301","name":"advisor","model":"n"}]}}`, "additionalModelRequestFields.tools[0].model",
		},
		{"a customer who pays", anthropic, messagesPath, `{"model":"m","billing_policy":{"type":"billing_policy","bill_to":"user_profile"}}`, "billing_policy.bill_to"},
		{"a payer of a later release", anthropic, messagesPath, `{"model":"m","billing_policy":{"type":"billing_policy","bill_to":"added_later"}}`, "billing_policy.bill_to"},
		{"a payer of another kind", anthropic, messagesPath, `{"model":"m","billing_policy":{"bill_to":{"id":"org"}}}`, "billing_policy.bill_to"},
		{"case a customer who pays", anthropic, messagesPath, `{"model":"m","billing_policy":{"Bill_To":"user_profile"}}`, "billing_policy.Bill_To"},
		{"case the billing", anthropic, messagesPath, `{"model":"m","Billing_Policy":{"bill_to":"user_profile"}}`, "Billing_Policy"},
		{"case the place", anthropic, messagesPath, `{"model":"m","Inference_Geo":"us"}`, "Inference_Geo"},
		{
			"a customer who pays for the model of Bedrock", bedrock, conversePath,
			`{"additionalModelRequestFields":{"billing_policy":{"bill_to":"user_profile"}}}`, "additionalModelRequestFields.billing_policy.bill_to",
		},
		{
			"case the place of the model of Bedrock", bedrock, conversePath,
			`{"additionalModelRequestFields":{"Inference_Geo":"us"}}`, "additionalModelRequestFields.Inference_Geo",
		},

		{
			"the owner of a bucket", bedrock, conversePath,
			`{"messages":[{"content":[{"image":{"source":{"s3Location":{"uri":"s3://b/c","bucketOwner":"111122223333"}}}}]}]}`,
			"messages[0].content[0].image.source.s3Location.bucketOwner",
		},
		{
			"the owner of a bucket with the result of a tool", bedrock, conversePath,
			`{"messages":[{"content":[{"toolResult":{"toolUseId":"a","content":[{"document":{"name":"d","source":{"s3Location":{"uri":"s3://b/c","bucketOwner":"111122223333"}}}}]}}]}]}`,
			"messages[0].content[0].toolResult.content[0].document.source.s3Location.bucketOwner",
		},
		{
			"case the owner of a bucket", bedrock, conversePath,
			`{"messages":[{"content":[{"video":{"source":{"s3Location":{"uri":"s3://b/c","BucketOwner":"111122223333"}}}}]}]}`,
			"messages[0].content[0].video.source.s3Location.BucketOwner",
		},
		{
			"a guardrail of an account", bedrock, conversePath,
			`{"guardrailConfig":{"guardrailIdentifier":"arn:aws:bedrock:us-east-1:111122223333:guardrail/abc","guardrailVersion":"1"}}`,
			"guardrailConfig.guardrailIdentifier",
		},
		{
			"a guardrail of an account in a stream, escaped", bedrock, "/model/m/converse-stream",
			`{"guardrailConfig":{"guardrailIdentifier":"arn\u003aaws\u003abedrock:us-east-1:111122223333:guardrail\/abc"}}`,
			"guardrailConfig.guardrailIdentifier",
		},
		{"case a guardrail", bedrock, conversePath, `{"guardrailConfig":{"GuardrailIdentifier":"abc"}}`, "guardrailConfig.GuardrailIdentifier"},

		{
			"the model of a guardrail", mistral, chatPath,
			`{"model":"m","guardrails":[{"block_on_error":true},{"moderation_llm_v2":{"model_name":"n"}}]}`, "guardrails[1].moderation_llm_v2.model_name",
		},
		{
			"the model of a guardrail of the first version", mistral, chatPath,
			`{"model":"m","guardrails":[{"moderation_llm_v1":{"action":"none","model_name":"n"}}]}`, "guardrails[0].moderation_llm_v1.model_name",
		},
		{
			"the model of a guardrail of a later version", mistral, chatPath,
			`{"model":"m","guardrails":[{"moderation_llm_v3":{"model_name":"n"}}]}`, "guardrails[0].moderation_llm_v3.model_name",
		},
		{"case a video", gemini, geminiPath, `{"generationConfig":{"responseFormat":[{"Video":{"gcsUri":"gs://b/c"}}]}}`, "generationConfig.responseFormat[0].Video"},
		{"case the model of a guardrail", mistral, chatPath, `{"model":"m","guardrails":[{"moderation_llm_v2":{"Model_Name":"n"}}]}`, "guardrails[0].moderation_llm_v2.Model_Name"},
	}

	// Google takes a field under its camelCase and its snake_case name. These are the
	// names of the field at ~, and snake is "" for a name of one word.
	const at = "~"
	for _, f := range []struct{ name, body, field, camel, snake string }{
		{"a model router", `{"generationConfig":{"~":{"autoMode":{"modelRoutingPreference":"PRIORITIZE_COST"}}}}`, "generationConfig.~", "routingConfig", "routing_config"},
		{"a model selection", `{"generationConfig":{"~":{"featureSelectionPreference":"PRIORITIZE_QUALITY"}}}`, "generationConfig.~", "modelConfig", "model_config"},
		{"templates of Model Armor", `{"~":{"promptTemplateName":"projects/p/locations/l/templates/t"}}`, "~", "modelArmorConfig", "model_armor_config"},
		{"a bucket for the answer", `{"outputConfig":{"~":"gs://b/c"}}`, "outputConfig.~", "outputUriPrefix", "output_uri_prefix"},
		{
			"a bucket for a video", `{"generationConfig":{"responseFormat":[{"text":{"mimeType":"TEXT_PLAIN"}},{"video":{"delivery":"URI","~":"gs://b/c"}}]}}`,
			"generationConfig.responseFormat[1].video.~", "gcsUri", "gcs_uri",
		},
		{"a bucket for a video alone", `{"generationConfig":{"responseFormat":{"video":{"~":"gs://b/c"}}}}`, "generationConfig.responseFormat.video.~", "gcsUri", "gcs_uri"},
		{
			"a bucket for a format of a later release", `{"generation_config":{"response_format":[{"added_later":{"~":"gs://b/c"}}]}}`,
			"generation_config.response_format[0].added_later.~", "gcsUri", "gcs_uri",
		},
		{"a data store", `{"tools":[{"retrieval":{"vertexAiSearch":{"~":"projects/p/locations/l/collections/c/dataStores/d"}}}]}`, "tools[0].retrieval.vertexAiSearch.~", "datastore", ""},
		{"an engine", `{"tools":[{"retrieval":{"vertexAiSearch":{"~":"projects/p/locations/l/collections/c/engines/e"}}}]}`, "tools[0].retrieval.vertexAiSearch.~", "engine", ""},
		{
			"a data store of an engine", `{"tools":[{"retrieval":{"vertexAiSearch":{"dataStoreSpecs":[{"filter":"a"},{"~":"projects/p/locations/l/collections/c/dataStores/d"}]}}}]}`,
			"tools[0].retrieval.vertexAiSearch.dataStoreSpecs[1].~", "dataStore", "data_store",
		},
		{"RAG corpora", `{"tools":[{"retrieval":{"vertexRagStore":{"~":["projects/p/locations/l/ragCorpora/1"]}}}]}`, "tools[0].retrieval.vertexRagStore.~", "ragCorpora", "rag_corpora"},
		{
			"a RAG corpus", `{"tools":[{"retrieval":{"vertexRagStore":{"ragResources":[{"~":"projects/p/locations/l/ragCorpora/1"}]}}}]}`,
			"tools[0].retrieval.vertexRagStore.ragResources[0].~", "ragCorpus", "rag_corpus",
		},
		{
			"files of a RAG corpus", `{"tools":[{"retrieval":{"vertexRagStore":{"ragResources":[{"~":["1"]}]}}}]}`,
			"tools[0].retrieval.vertexRagStore.ragResources[0].~", "ragFileIds", "rag_file_ids",
		},
		{
			"the model of a ranking", `{"tools":[{"retrieval":{"vertexRagStore":{"ragRetrievalConfig":{"ranking":{"llmRanker":{"~":"gemini-3-flash"}}}}}}]}`,
			"tools[0].retrieval.vertexRagStore.ragRetrievalConfig.ranking.llmRanker.~", "modelName", "model_name",
		},
		{
			"a secret for an API", `{"tools":[{"retrieval":{"externalApi":{"apiAuth":{"apiKeyConfig":{"~":"projects/p/secrets/s/versions/1"}}}}}]}`,
			"tools[0].retrieval.externalApi.apiAuth.apiKeyConfig.~", "apiKeySecretVersion", "api_key_secret_version",
		},
		{
			"a secret for a map", `{"tools":[{"googleMaps":{"authConfig":{"apiKeyConfig":{"~":"projects/p/secrets/s/versions/1"}}}}]}`,
			"tools[0].googleMaps.authConfig.apiKeyConfig.~", "apiKeySecret", "api_key_secret",
		},
		{
			"a secret with a password", `{"tools":[{"retrieval":{"externalApi":{"authConfig":{"httpBasicAuthConfig":{"~":"projects/p/secrets/s/versions/1"}}}}}]}`,
			"tools[0].retrieval.externalApi.authConfig.httpBasicAuthConfig.~", "credentialSecret", "credential_secret",
		},
		{
			"a service account", `{"tools":[{"retrieval":{"externalApi":{"authConfig":{"oidcConfig":{"~":"a@p.iam.gserviceaccount.com"}}}}}]}`,
			"tools[0].retrieval.externalApi.authConfig.oidcConfig.~", "serviceAccount", "service_account",
		},
		{
			"the service account that a project has", `{"tools":[{"retrieval":{"externalApi":{"authConfig":{"~":{}}}}}]}`,
			"tools[0].retrieval.externalApi.authConfig.~", "googleServiceAccountConfig", "google_service_account_config",
		},
		{
			"to act as a service account", `{"tools":[{"retrieval":{"externalApi":{"authConfig":{"~":"GOOGLE_SERVICE_ACCOUNT_AUTH"}}}}]}`,
			"tools[0].retrieval.externalApi.authConfig.~", "authType", "auth_type",
		},
		{
			"to act as a service account, by its number", `{"tools":[{"googleMaps":{"authConfig":{"~":4}}}]}`,
			"tools[0].googleMaps.authConfig.~", "authType", "auth_type",
		},
	} {
		names := []string{f.camel, strings.ToUpper(f.camel)}
		if f.snake != "" {
			names = append(names, f.snake, strings.ToUpper(f.snake))
		}
		for _, name := range names {
			out = append(out, refused{f.name + " as " + name, gemini, geminiPath, strings.Replace(f.body, at, name, 1), strings.Replace(f.field, at, name, 1)})
		}
	}
	return out
}

// TestDecodeLeavesTheRestToTheClient: a field that is up to the operator passes where it
// is null, and so does what is the client's own beside it: its keys, its endpoints, and
// the same names in its own data.
func TestDecodeLeavesTheRestToTheClient(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		// named is the schema of a tool whose parameters have the names of such fields.
		named = `{"type":"object","properties":{"model":{"type":"string"},"modelName":{},"engine":{},"serviceAccount":{},"authType":{"enum":[4]}}}`
	)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
	}{
		{"no moderation", openai, chatPath, `{"model":"m","moderation":null}`},
		{"a moderation by the model of the provider", openai, chatPath, `{"model":"m","moderation":{"model":null,"policy":{"input":{"mode":"block"}}}}`},
		{"a moderation of Responses", openai, responsesPath, `{"model":"m","moderation":{"policy":{"output":{"mode":"score"}}}}`},
		{"images", openai, responsesPath, `{"model":"m","tools":[{"type":"image_generation","model":null,"output_format":"svg","svg":{"model":null,"reasoning":{"effort":"low"}}},{"type":"image_generation","svg":null}]}`},
		{"a function", openai, responsesPath, `{"model":"m","tools":[{"type":"function","name":"f","model":"n","parameters":` + named + `}]}`},
		{"a server of the client", openai, responsesPath, `{"model":"m","tools":[{"type":"mcp","server_label":"mail","server_url":"https://mail.example/mcp","authorization":"token","headers":{"Model":"n"}}]}`},
		{"names in the metadata", openai, chatPath, `{"model":"m","metadata":{"moderation":{"model":"n"},"billing_policy":"x"}}`},

		{"no billing", anthropic, messagesPath, `{"model":"m","billing_policy":null}`},
		{"a billing that says nothing", anthropic, messagesPath, `{"model":"m","billing_policy":{"type":"billing_policy"}}`},
		{"a billing of nobody", anthropic, messagesPath, `{"model":"m","billing_policy":{"type":"billing_policy","bill_to":null}}`},
		{"a billing of the operator", anthropic, messagesPath, `{"model":"m","billing_policy":{"type":"billing_policy","bill_to":"self"}}`},
		{"a billing of the operator, escaped", anthropic, messagesPath, `{"model":"m","billing_policy":{"bill_to":"s\u0065lf"}}`},
		{"a place, which is up to the AIModel", anthropic, messagesPath, `{"model":"m","inference_geo":"us"}`},
		{"tools of the client", anthropic, messagesPath, `{"model":"m","tools":[{"name":"f","model":"n","input_schema":` + named + `},{"type":"custom","name":"g","model":"n","input_schema":` + named + `}]}`},
		{"tools without a model", anthropic, messagesPath, `{"model":"m","tools":[{"type":"advisor_20260301","name":"advisor","model":null},{"type":"web_search_20260209","name":"web_search"}]}`},

		{"no router and no selection", gemini, geminiPath, `{"generationConfig":{"routingConfig":null,"model_config":null},"modelArmorConfig":null,"output_config":null}`},
		{"no bucket", gemini, geminiPath, `{"outputConfig":{"outputUriPrefix":null},"generationConfig":{"responseFormat":[{"video":{"gcsUri":null}}]}}`},
		{"formats without a bucket", gemini, geminiPath, `{"generationConfig":{"responseFormat":[{"text":{"mimeType":"APPLICATION_JSON","schema":` + named + `}},{"video":{"delivery":"INLINE","resolution":"720p"}},{"image":null}]}}`},
		{"a format that names a bucket", gemini, geminiPath, `{"generationConfig":{"responseFormat":{"text":{"schema":{"type":"object","properties":{"gcsUri":{"type":"string"}}}}}}}`},
		{"functions", gemini, geminiPath, `{"tools":[{"functionDeclarations":[{"name":"f","parametersJsonSchema":` + named + `}]}]}`},
		{"headers for a server of the client", gemini, geminiPath, `{"tools":[{"mcpServers":[{"name":"a","streamableHttpTransport":{"url":"https://mail.example/mcp","headers":{"engine":"x","authType":"y"}}}]}]}`},
		{"settings of another search", gemini, geminiPath, `{"tools":[{"parallelAiSearch":{"apiKey":"key","customConfigs":{"engine":"x","modelName":"y"}}}]}`},
		{"labels", gemini, geminiPath, `{"labels":{"engine":"x","service_account":"y"}}`},
		{"tools that name nothing", gemini, geminiPath, `{"tools":[{"retrieval":{"vertexAiSearch":{"datastore":null,"engine":null,"filter":"a","maxResults":3}}},{"google_maps":{"auth_config":{"auth_type":null,"google_service_account_config":null}}}]}`},
		{"a search of the client", gemini, geminiPath, `{"tools":[{"retrieval":{"externalApi":{"apiSpec":"ELASTIC_SEARCH","endpoint":"https://search.example","elasticSearchParams":{"index":"engine"},"authConfig":{"authType":"API_KEY_AUTH","apiKeyConfig":{"name":"serviceAccount","apiKeyString":"key"}}}}}]}`},
		{"a search without a key", gemini, geminiPath, `{"tools":[{"retrieval":{"externalApi":{"endpoint":"https://search.example","authConfig":{"authType":"NO_AUTH"}}}},{"retrieval":{"externalApi":{"authConfig":{"authType":"AUTH_TYPE_UNSPECIFIED"}}}}]}`},
		{"tokens of the client", gemini, geminiPath, `{"tools":[{"googleMaps":{"authConfig":{"authType":"OAUTH","oauthConfig":{"accessToken":"token"}}}},{"googleMaps":{"authConfig":{"authType":"OIDC_AUTH","oidcConfig":{"idToken":"token"}}}},{"googleMaps":{"authConfig":{"authType":"HTTP_BASIC_AUTH"}}}]}`},

		{"a guardrail of the operator", bedrock, conversePath, `{"guardrailConfig":{"guardrailIdentifier":"gr1abc2def3g","guardrailVersion":"DRAFT","trace":"enabled_full"}}`},
		{"no guardrail", bedrock, conversePath, `{"guardrailConfig":{"guardrailIdentifier":""}}`},
		{"null for a guardrail", bedrock, conversePath, `{"guardrailConfig":{"guardrailIdentifier":null}}`},
		{"a bucket", bedrock, conversePath, `{"messages":[{"content":[{"image":{"source":{"s3Location":{"uri":"s3://b/c","bucketOwner":null}}}}]}]}`},
		{"billing and place of the model of Bedrock", bedrock, conversePath, `{"additionalModelRequestFields":{"billing_policy":{"bill_to":"self"},"inference_geo":"us"}}`},
		{"names in the metadata of Bedrock", bedrock, conversePath, `{"requestMetadata":{"bucketOwner":"x","model":"n"}}`},

		{"guardrails of the provider", mistral, chatPath, `{"model":"m","guardrails":[{"block_on_error":true,"moderation_llm_v1":null,"moderation_llm_v2":{"model_name":null,"action":"block","custom_category_thresholds":{"pii":0.2}}}]}`},
		{"no guardrails", mistral, chatPath, `{"model":"m","guardrails":null}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{}); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestDecodeNamesWhatTheAccountHolds: what a client can only name if the operator has made
// it for somebody is a stored ID, which a Route with an auth-class Policy takes from the
// caller alone who got it from the Node
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
func TestDecodeNamesWhatTheAccountHolds(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
	)
	server := func(url string) string {
		return `{"model":"m","mcp_servers":[{"type":"url","name":"a","url":"` + url + `"}]}`
	}
	speech := func(config string) string { return `{"generationConfig":{"speechConfig":` + config + `}}` }
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		// ids are those that the request names.
		ids []string
	}{
		{"the storage of a customer", openai, responsesPath, `{"model":"m","storage_routing":{"routing_key":"customer 7"}}`, []string{"customer 7"}},
		{"the storage of nobody", openai, responsesPath, `{"model":"m","storage_routing":{"routing_key":null}}`, nil},

		{"a server behind a tunnel", anthropic, messagesPath, server(`https://docs.abc.tunnel.anthropic.com/mcp`), []string{"https://docs.abc.tunnel.anthropic.com/mcp"}},
		{"a server behind a tunnel, escaped", anthropic, messagesPath, server(`https:\/\/docs.abc.\u0074unnel.anthropic.com\/mcp`), []string{"https://docs.abc.tunnel.anthropic.com/mcp"}},
		{"a server behind a tunnel, in capitals", anthropic, messagesPath, server(`HTTPS://DOCS.ABC.TUNNEL.ANTHROPIC.COM./mcp`), []string{"HTTPS://DOCS.ABC.TUNNEL.ANTHROPIC.COM./mcp"}},
		{"a server whose host two parsers may read in two ways", anthropic, messagesPath, server(`https://mail.example@docs.abc.tunnel.anthropic.com/mcp`), []string{"https://mail.example@docs.abc.tunnel.anthropic.com/mcp"}},
		{"a server of the client", anthropic, messagesPath, server(`https://mail.example:8443/tunnel.anthropic.com?a=b`), nil},
		{"a server without a URL", anthropic, messagesPath, `{"model":"m","mcp_servers":[{"type":"url","name":"a","url":null},{"name":"b"}]}`, nil},

		{"a voice of the project", gemini, geminiPath, speech(`{"voiceConfig":{"voice":"voice_1"}}`), []string{"voice_1"}},
		{"a voice of the project by the name of a voice", gemini, geminiPath, speech(`{"voice_config":{"prebuilt_voice_config":{"voice_name":"voice_1"}}}`), []string{"voice_1"}},
		{
			"voices of several speakers", gemini, geminiPath,
			speech(`{"multiSpeakerVoiceConfig":{"speakerVoiceConfigs":[{"speaker":"voice_0","voiceConfig":{"voice":"voice_1"}},{"speaker":"b","voiceConfig":{"voice":"voice\u005f2"}}]}}`),
			[]string{"voice_1", "voice_2"},
		},
		{"voices that everybody has", gemini, geminiPath, speech(`{"voiceConfig":{"voice":"Kore","prebuiltVoiceConfig":{"voiceName":"Puck"}}}`), nil},
		{"a voice in the request itself", gemini, geminiPath, speech(`{"voiceConfig":{"voice":"voicekey_1"}}`), nil},
		{"stores of File Search", gemini, geminiPath, `{"tools":[{"fileSearch":{"fileSearchStoreNames":["fileSearchStores/a","fileSearchStores/b"]}}]}`, []string{"fileSearchStores/a", "fileSearchStores/b"}},
		{"a store of File Search by its first name", gemini, geminiPath, `{"tools":[{"file_search":{"retrieval_resources":[{"rag_store_name":"ragStores/a"}]}},{"fileSearch":{"retrievalResources":[{"ragStoreName":"ragStores/b"}]}}]}`, []string{"ragStores/a", "ragStores/b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, id := range r.StoredIDs {
				if got = append(got, id.ID); id.Returned {
					t.Errorf("%q is an ID that the Node gives to a client", id.ID)
				}
			}
			if !slices.Equal(got, c.ids) {
				t.Errorf("the stored IDs are %q, want %q", got, c.ids)
			}
		})
	}
}

// TestDecodeFindsTheInferenceGeo: whether a request may choose where the provider runs the
// model is up to the AIModel, so the decoder says where it does.
func TestDecodeFindsTheInferenceGeo(t *testing.T) {
	const (
		anthropic = v1alpha1.AIDialectAnthropic
		bedrock   = v1alpha1.AIDialectBedrock
	)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		field   string
	}{
		{"a place", anthropic, messagesPath, `{"model":"m","inference_geo":"us"}`, "inference_geo"},
		{"every place", anthropic, messagesPath, `{"model":"m","inference_geo":"global"}`, "inference_geo"},
		{"a place of another kind", anthropic, messagesPath, `{"model":"m","inference_geo":["us"]}`, "inference_geo"},
		{"no place", anthropic, messagesPath, `{"model":"m","inference_geo":null}`, ""},
		{"a place in the metadata", anthropic, messagesPath, `{"model":"m","metadata":{"inference_geo":"us"}}`, ""},
		{"a place of the model of Bedrock", bedrock, conversePath, `{"additionalModelRequestFields":{"inference_geo":"us"}}`, "additionalModelRequestFields.inference_geo"},
		{"no place of the model of Bedrock", bedrock, conversePath, `{"additionalModelRequestFields":{"inference_geo":null}}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if r.InferenceGeo.End > 0 {
				got = r.Field(r.InferenceGeo)
			}
			if got != c.field {
				t.Errorf("the place is at %q, want %q", got, c.field)
			}
		})
	}
}
