// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents of the rules of the AI dialects.
const (
	severalModelsDoc  = "docs/architecture/06-ai-llm-gateway.md#several-models-in-one-route"
	facadeDoc         = "docs/architecture/06-ai-llm-gateway.md#openai-compatible-façade"
	passthroughDoc    = "docs/architecture/06-ai-llm-gateway.md#native-passthrough"
	modelStreamsDoc   = "docs/architecture/06-ai-llm-gateway.md#streaming"
	modelErrorsDoc    = "docs/architecture/06-ai-llm-gateway.md#error-answers"
	promptCacheDoc    = "docs/architecture/06-ai-llm-gateway.md#prompt-cache"
	sharedAccountsDoc = "docs/architecture/06-ai-llm-gateway.md#shared-provider-accounts"
	residencyDoc      = "docs/architecture/06-ai-llm-gateway.md#data-residency-routing"
)

// The hosts of the Routes. A dialect has one for its own API, such as
// gemini.models.test, and the façade is a name of its own beside them. A Route of
// callersHost has the auth-class Policy callers.
const (
	modelsHost  = ".models.test"
	callersHost = ".callers.test"
	facadeName  = "facade"
	stepsHost   = "steps" + modelsHost
)

// The output caps of the cases: C of every AIModel, and what a client asks for that
// wants more.
const (
	nodeCap   = "40"
	clientCap = "50"
)

// allowedBeta is the one beta of the clients that the operator allows.
const allowedBeta = "allowed-beta-2026-01-01"

// answerLimit is limits.maxResponseBodyBytes of the Bundle.
const answerLimit = 64 << 10

// dialectAccount is an AIProvider of the cases, which has the name of its dialect, and
// the account behind it.
type dialectAccount struct {
	// model is what the provider calls the AIModel that has the name of the dialect.
	model string
	mock  *mockai.Server
	// twin is a provider of the same dialect that the Node does not know, so a case
	// learns from it what such a provider answers.
	twin *mockai.Server
	// spec are the lines of the credentials.
	spec string
	// auth is how a call shows the credential of the account, and fields are the header
	// fields that have it.
	auth   mockai.Auth
	fields []string
}

// dialectNode is a Node with an account of every dialect: each behind an Upstream with
// surface native, and all of them behind one façade.
type dialectNode struct {
	*gateway
	accounts map[v1alpha1.AIDialect]*dialectAccount
	// keys are the API keys of the Consumers ann and bob.
	keys map[string]string
	// secret is in every request of a client, wherever a credential could be.
	secret string
}

// spoken returns the dialects of an AIProvider.
func spoken() []v1alpha1.AIDialect {
	return []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini,
		v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	}
}

// startDialects starts one Node with an account of every dialect. They take the
// credentials that an AIProvider can have: an API key, a token of an identity provider
// for gemini, a signature for bedrock, and none for ollama.
func startDialects(t *testing.T) *dialectNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	top := newTopology(t)
	n := &dialectNode{
		gateway: &gateway{top: top, tls: top.ClientTLS()}, accounts: map[v1alpha1.AIDialect]*dialectAccount{},
		keys: map[string]string{"ann": top.Canary(), "bob": top.Canary()}, secret: top.Canary(),
	}
	secrets := listenerSecrets(t, top)
	keep := func(name, value string) string {
		path := "/etc/ruralz/ai/" + name
		secrets["file:"+path] = []byte(value)
		return "{secretRef: {provider: file, name: " + path + "}}"
	}
	clientSecret := top.Canary()
	idp, err := top.StartIDP(mockidp.Config{Clients: map[string]string{"ruralz": clientSecret}})
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	start := func(cfg mockai.Config) *mockai.Server {
		s, err := mockai.Start(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	for d, model := range map[v1alpha1.AIDialect]string{
		v1alpha1.AIDialectOpenAI: "gpt-of-acme", v1alpha1.AIDialectAnthropic: "claude-of-acme",
		// From this version on a model refuses its own call without the signature of it.
		v1alpha1.AIDialectGemini: "gemini-3-of-acme",
		// The names of Bedrock have characters that a path can hold in two ways.
		v1alpha1.AIDialectBedrock: "eu.anthropic.claude-of-acme-20260101-v1:0",
		v1alpha1.AIDialectMistral: "mistral-of-acme", v1alpha1.AIDialectOllama: "llama-of-acme:70b",
	} {
		a := &dialectAccount{model: model, auth: mockai.AuthKey, fields: []string{"Authorization"}}
		cfg := mockai.Config{Dialect: d, TLS: trusted, Account: string(d)}
		switch d {
		case v1alpha1.AIDialectGemini:
			a.auth = mockai.AuthToken
			a.spec = "\n  credentials:\n    oauth2: {tokenUrl: \"" + idp.TokenURL() + "\", clientId: ruralz, clientSecret: " + keep("client.secret", clientSecret) + "}"
			cfg.Credentials.Token = func(token string) bool {
				return slices.ContainsFunc(idp.TokenRequests(), func(r mockidp.TokenRequest) bool { return token != "" && r.AccessToken == token })
			}
		case v1alpha1.AIDialectBedrock:
			a.auth, a.fields = mockai.AuthSignature, []string{"Authorization", "X-Amz-Content-Sha256", "X-Amz-Date"}
			cfg.Credentials.AWS, cfg.Credentials.Region = awssig.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: top.Canary()}, "eu-central-1"
			a.spec = "\n  credentials:\n    sigv4: {region: eu-central-1, source: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: " + keep("aws.key", cfg.Credentials.AWS.SecretAccessKey) + "}"
		case v1alpha1.AIDialectOllama:
			a.auth, a.fields = mockai.AuthNone, nil
		default:
			if d == v1alpha1.AIDialectAnthropic {
				a.fields = []string{"X-Api-Key"}
			}
			cfg.Credentials.APIKey = top.Canary()
			a.spec = "\n  credentials:\n    apiKey: " + keep(string(d)+".key", cfg.Credentials.APIKey)
		}
		a.mock = start(cfg)
		twin := mockai.Config{Dialect: d}
		if d != v1alpha1.AIDialectOllama {
			twin.Credentials.APIKey = "twin"
		}
		a.twin = start(twin)
		n.accounts[d] = a
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: n.bundle(), Secrets: secrets, MACKey: []byte(top.Canary())})
	if err != nil {
		t.Fatal(err)
	}
	n.node = nodes[0]
	return n
}

// document renders a document of a Bundle, whose spec are the lines of spec.
func document(kind, name, spec string) string {
	return "---\napiVersion: ruralz/v1beta1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec:" + spec + "\n"
}

// bundle renders the Bundle of the Node. An AIModel with the name of a dialect asks its
// account for one of its models. The one with -bare behind the name does so without a
// Prompt Cache, and the one with -short takes no prompt of more than one token.
func (n *dialectNode) bundle() []byte {
	var b strings.Builder
	doc := func(kind, name, spec string) { b.WriteString(document(kind, name, spec)) }
	doc("Gateway", "dialects", `
  admin:
    port: 9901
  limits:
    maxResponseBodyBytes: 64Ki
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443`+http3Lines()+`
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}`)
	for _, name := range slices.Sorted(maps.Keys(n.keys)) {
		doc("Consumer", name, "\n  credentials:\n    apiKeys:\n      - {name: primary, hash: \""+apiKeyHash(n.keys[name])+"\"}")
	}
	doc("Policy", "callers", "\n  type: auth.api-key\n  config: {header: x-api-key}")
	upstream := func(name, surface, more string, models ...string) {
		doc("Upstream", name, "\n  protocol: ai\n  ai:\n    surface: "+surface+"\n    models: [{name: "+strings.Join(models, "}, {name: ")+"}]"+more)
	}
	route := func(name, upstream string) {
		doc("Route", name, "\n  match:\n    hosts: [\""+name+modelsHost+"\"]\n    path: {prefix: /}\n  upstreams:\n    - name: "+upstream)
		doc("Route", name+"-callers", "\n  match:\n    hosts: [\""+name+callersHost+"\"]\n    path: {prefix: /}\n  policies:\n    - name: callers\n  upstreams:\n    - name: "+upstream)
	}
	var all []string
	for _, d := range spoken() {
		name, a := string(d), n.accounts[d]
		betas := ""
		if d == v1alpha1.AIDialectOpenAI || d == v1alpha1.AIDialectAnthropic || d == v1alpha1.AIDialectBedrock {
			betas = "\n  allowedBetas: [" + allowedBeta + "]"
		}
		doc("AIProvider", name, "\n  dialect: "+name+"\n  baseUrl: "+a.mock.URL()+betas+a.spec)
		candidates := "\n  candidates:\n    - {name: only, provider: " + name + ", model: \"" + a.model + "\"}"
		doc("AIModel", name, "\n  strategy: fallback\n  limits: {maxOutputTokens: "+nodeCap+"}"+candidates)
		doc("AIModel", name+"-bare", "\n  strategy: fallback\n  limits: {maxOutputTokens: "+nodeCap+"}\n  cache: {prompt: {mode: disabled}}"+candidates)
		doc("AIModel", name+"-short", "\n  strategy: fallback\n  limits: {maxInputTokens: 1, maxOutputTokens: "+nodeCap+"}"+candidates)
		models := []string{name, name + "-bare", name + "-short"}
		upstream("native-"+name, "native", "", models...)
		route(name, "native-"+name)
		all = append(all, models...)
	}
	upstream(facadeName, "openai", "", all...)
	route(facadeName, facadeName)
	for _, d := range twoModels() {
		name := string(d)
		doc("Policy", "choose-"+name, "\n  type: transform.request\n  config:\n    set:\n      - {target: body, name: model, valueExpression: \"'"+name+"'\"}")
		upstream("ask-"+name, "openai", "\n  policies:\n    - name: choose-"+name, name)
	}
	for _, a := range digestAPIs() {
		steps := ""
		for _, d := range twoModels() {
			steps += "\n      - {name: " + string(d) + ", upstream: ask-" + string(d) + ", path: \"" + a.path + "?\", group: " + string(d) + "}"
		}
		doc("Route", a.name, "\n  match:\n    hosts: ["+stepsHost+"]\n    path: {exact: /"+a.name+"}\n    methods: [POST]\n  composition:\n    mode: aggregate\n    steps:"+steps)
	}
	b.WriteString(stepDocuments())
	b.WriteString(pictureDocuments(n))
	return []byte(b.String())
}

// enqueue has the provider of dialect d answer the next call of op with a.
func (n *dialectNode) enqueue(t testing.TB, d v1alpha1.AIDialect, op mockai.Operation, a mockai.Answer) {
	t.Helper()
	if err := n.accounts[d].mock.Enqueue(op, a); err != nil {
		t.Fatal(err)
	}
}

// count returns how many calls the provider of dialect d has got.
func (n *dialectNode) count(d v1alpha1.AIDialect) int { return n.accounts[d].mock.Stats().Received }

// called returns the newest call that the provider of dialect d has got, and fails the
// test where that has a fault, or shows another credential than that of the account, or
// has a header field that no provider may see.
func (n *dialectNode) called(t testing.TB, d v1alpha1.AIDialect) mockai.Call {
	t.Helper()
	a := n.accounts[d]
	calls := a.mock.Calls()
	if len(calls) == 0 {
		t.Fatal("the provider has got no call")
	}
	c := calls[len(calls)-1]
	if c.Problem != "" || c.Auth != a.auth {
		t.Errorf("the provider finds the fault %q in a call with the credential %q, want none in one with %q", c.Problem, c.Auth, a.auth)
	}
	allowed := append([]string{"Accept", "Accept-Encoding", "Content-Length", "Content-Type", "Traceparent", "Tracestate"}, a.fields...)
	switch d {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock:
		// allowedBetas names values, in whichever of the two fields a client has them.
		allowed = append(allowed, "Openai-Beta", "Anthropic-Beta", "Anthropic-Version")
	default:
	}
	if d == v1alpha1.AIDialectBedrock {
		// InvokeModel has in its header what Converse has in its body.
		for _, name := range []string{"Accept", "Trace", "Guardrailidentifier", "Guardrailversion", "Performanceconfig-Latency", "Service-Tier", "Request-Metadata"} {
			allowed = append(allowed, "X-Amzn-Bedrock-"+name)
		}
	}
	for name, values := range c.Header {
		if !slices.Contains(allowed, name) {
			t.Errorf("the provider gets %s: %q, which no provider may see", name, values)
		}
	}
	for _, name := range []string{"Openai-Beta", "Anthropic-Beta"} {
		if got := c.Header.Values(name); len(got) > 0 && !slices.Equal(got, []string{allowedBeta}) {
			t.Errorf("the provider gets %s: %q, want %s alone", name, got, allowedBeta)
		}
	}
	if got := c.Header.Values("Accept-Encoding"); len(got) > 0 && !slices.Equal(got, []string{"identity"}) {
		t.Errorf("the provider may answer in the codings %q, which the Node cannot read", got)
	}
	return c
}

// burden returns header fields of a client that are its own business or that a client
// must not decide: credentials in every place of one, organizations and projects,
// where it comes from, and betas.
func (n *dialectNode) burden() [][2]string {
	return [][2]string{
		{"Authorization", "Bearer " + n.secret},
		{"X-Api-Key", n.secret},
		{"X-Goog-Api-Key", n.secret},
		{"Api-Key", n.secret},
		{"X-Amz-Security-Token", n.secret},
		{"X-Amz-Date", "20200101T000000Z"},
		{"Proxy-Authorization", "Basic " + n.secret},
		{"Cookie", "session=" + n.secret},
		{"OpenAI-Organization", "org-of-the-client"},
		{"OpenAI-Project", "project-of-the-client"},
		{"X-Goog-User-Project", "project-of-the-client"},
		{"User-Agent", "client/1.0"},
		{"X-Forwarded-For", "203.0.113.7"},
		{"X-Of-The-Client", "1"},
		{"Accept", "application/json"},
		{"Accept-Encoding", "gzip"},
		{"Anthropic-Beta", allowedBeta + ", other-beta"},
		{"OpenAI-Beta", "other-beta," + allowedBeta},
	}
}

// nativeCall is a request of the API of a dialect. In path and body, %m is where the
// model stands and %c where the output is limited.
type nativeCall struct {
	name       string
	dialect    v1alpha1.AIDialect
	op         mockai.Operation
	path, body string
	// asks is what the client writes for %c, and sent what the provider has to get there.
	asks, sent string
	// header are the header fields of the operation, which the provider gets as they are.
	header [][2]string
	// stream reports a call whose answer streams, and usage one of Chat Completions whose
	// client has asked for the usage in it.
	stream, usage bool
}

// nativeCalls returns a call for every operation that the Node forwards
// (docs/architecture/06-ai-llm-gateway.md "Native APIs, caps and events"), streamed and
// not, with white space, an order of the members and a field that are the client's own.
func nativeCalls() []nativeCall {
	const (
		openai, anthropic, gemini    = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		bedrock, mistral, ollama     = v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
		generate, embed, list        = mockai.Generate, mockai.Embed, mockai.ListModels
		chat, responses, messages    = "/v1/chat/completions", "/v1/responses", "/v1/messages"
		said                         = `"messages": [{"role":"user","content":"Say hello."}]`
		contents                     = `"contents": [{"parts":[{"text":"Say hello."}]}], "labels":{"b":"1","a":"2"}`
		blocks                       = `"messages": [{"role":"user","content":[{"text":"Say hello."}]}], "requestMetadata":{"b":"1","a":"2"}`
		gets, wants                  = `"generationConfig":{"maxOutputTokens":` + nodeCap + `}`, `"generationConfig":{"maxOutputTokens":` + clientCap + `}`
		maxTokens, nodeTokens        = `"max_tokens":` + clientCap, `"max_tokens":` + nodeCap
		completionTokens, askedUsage = `"max_completion_tokens":` + nodeCap, `"stream_options":{"include_usage":true}`
		texts                        = `{"input":["one two","three"], "model":"%m"}`
		version                      = `"anthropic_version": "bedrock-2023-05-31"`
	)
	return []nativeCall{
		{name: "chat of openai", dialect: openai, op: generate, path: chat, body: `{ ` + said + `, "model":"%m","added_later":{"b":1,"a":[2]},%c }`, asks: maxTokens, sent: completionTokens},
		{name: "chat of openai without a cap", dialect: openai, op: generate, path: chat, body: `{` + said + `,"model":"%m"%c}`, sent: `,` + completionTokens},
		{name: "chat of openai, streamed", dialect: openai, op: generate, path: chat, stream: true, body: `{` + said + `,"stream":true,"model":"%m"%c}`, sent: `,` + completionTokens + `,` + askedUsage},
		{name: "chat of openai, streamed with its usage", dialect: openai, op: generate, path: chat, stream: true, usage: true, body: `{` + said + `,` + askedUsage + `,"stream":true,"model":"%m"%c}`, sent: `,` + completionTokens},
		{name: "embeddings of openai", dialect: openai, op: embed, path: "/v1/embeddings", body: texts},
		{name: "models of openai", dialect: openai, op: list, path: "/v1/models"},
		{name: "a page of the models of openai", dialect: openai, op: list, path: "/v1/models?order=asc&limit=5&after=gpt-of-acme"},
		{name: "responses", dialect: openai, op: generate, path: responses, body: `{"input":"Say hello.","background":false, "model":"%m",%c}`, asks: `"max_output_tokens":` + clientCap, sent: `"max_output_tokens":` + nodeCap},
		{name: "responses, streamed", dialect: openai, op: generate, path: responses, stream: true, body: `{"input":"Say hello.","stream":true, "model":"%m"%c}`, sent: `,"max_output_tokens":` + nodeCap},
		{name: "messages", dialect: anthropic, op: generate, path: messages, body: `{%c, ` + said + `,"fallbacks":null,"model":"%m","metadata":{"user_id":"7"}}`, asks: maxTokens, sent: nodeTokens},
		{name: "messages, streamed", dialect: anthropic, op: generate, path: messages, stream: true, body: `{%c, ` + said + `,"stream":true,"model":"%m"}`, asks: maxTokens, sent: nodeTokens},
		{name: "messages of a beta call", dialect: anthropic, op: generate, path: messages + "?beta=true", body: `{` + said + `,"model":"%m"%c}`, sent: `,` + nodeTokens},
		{name: "messages of a beta call, streamed", dialect: anthropic, op: generate, path: messages + "?beta=true", stream: true, body: `{%c, ` + said + `,"stream":true,"model":"%m"}`, asks: maxTokens, sent: nodeTokens},
		{name: "models of anthropic", dialect: anthropic, op: list, path: "/v1/models"},
		{name: "a page of the models of anthropic", dialect: anthropic, op: list, path: "/v1/models?limit=5&after_id=claude-of-acme"},
		{name: "the page before of the models of anthropic", dialect: anthropic, op: list, path: "/v1/models?before_id=claude-of-acme"},
		{name: "the models of anthropic of a beta call", dialect: anthropic, op: list, path: "/v1/models?beta=true&limit=5"},
		{name: "the models of anthropic in two stages", dialect: anthropic, op: list, path: "/v1/models?lifecycle[]=active&limit=5&lifecycle[]=retired"},
		{name: "generateContent", dialect: gemini, op: generate, path: "/v1beta/models/%m:generateContent", body: `{` + contents + `,%c}`, asks: wants, sent: gets},
		{name: "streamGenerateContent as events", dialect: gemini, op: generate, path: "/v1beta/models/%m:streamGenerateContent?alt=sse", stream: true, body: `{` + contents + `,%c}`, asks: wants, sent: gets},
		{name: "streamGenerateContent as an array", dialect: gemini, op: generate, path: "/v1/models/%m:streamGenerateContent", stream: true, body: `{` + contents + `%c}`, sent: `,` + gets},
		{name: "embedContent", dialect: gemini, op: embed, path: "/v1beta/models/%m:embedContent", body: `{"content":{"parts":[{"text":"one two"}]}, "taskType":"RETRIEVAL_QUERY"}`},
		{name: "models of gemini", dialect: gemini, op: list, path: "/v1beta/models"},
		{name: "a page of the models of gemini", dialect: gemini, op: list, path: "/v1beta/models?pageToken=next&pageSize=5"},
		{name: "converse", dialect: bedrock, op: generate, path: "/model/%m/converse", body: `{` + blocks + `, "projectIdentifier":null,"inferenceConfig":{"maxTokens":%c}}`, asks: clientCap, sent: nodeCap},
		{name: "converse-stream", dialect: bedrock, op: generate, path: "/model/%m/converse-stream", stream: true, body: `{` + blocks + `%c}`, sent: `,"inferenceConfig":{"maxTokens":` + nodeCap + `}`},
		{
			name: "converse with betas", dialect: bedrock, op: generate, path: "/model/%m/converse", body: `{` + blocks + `, %c}`,
			asks: `"inferenceConfig":{"maxTokens":` + clientCap + `}, "additionalModelRequestFields":{"anthropic_beta":["` + allowedBeta + `", "other-beta"]}`,
			sent: `"inferenceConfig":{"maxTokens":` + nodeCap + `}, "additionalModelRequestFields":{"anthropic_beta":["` + allowedBeta + `"]}`,
		},
		{
			name: "invoke", dialect: bedrock, op: generate, path: "/model/%m/invoke", body: `{ ` + version + `, ` + said + `,"fallbacks":null,%c,"metadata":{"user_id":"7"}}`,
			asks: maxTokens + `, "anthropic_beta":["` + allowedBeta + `", "other-beta"]`, sent: nodeTokens + `, "anthropic_beta":["` + allowedBeta + `"]`,
			header: [][2]string{
				{"X-Amzn-Bedrock-Trace", "ENABLED"},
				{"X-Amzn-Bedrock-GuardrailIdentifier", "abc123"},
				{"X-Amzn-Bedrock-GuardrailVersion", "DRAFT"},
				{"X-Amzn-Bedrock-PerformanceConfig-Latency", "optimized"},
				{"X-Amzn-Bedrock-Service-Tier", "flex"},
				{"X-Amzn-Bedrock-Request-Metadata", `{"b": "1", "a": "2"}`},
			},
		},
		{
			name: "invoke, streamed", dialect: bedrock, op: generate, path: "/model/%m/invoke-with-response-stream", stream: true,
			body: `{` + said + `, ` + version + `%c}`, sent: `,` + nodeTokens,
			header: [][2]string{{"X-Amzn-Bedrock-Accept", "application/json"}, {"X-Amzn-Bedrock-Service-Tier", "priority"}},
		},
		{name: "chat of mistral", dialect: mistral, op: generate, path: chat, body: `{` + said + `, "model":"%m","safe_prompt":false,%c}`, asks: maxTokens, sent: nodeTokens},
		{name: "chat of mistral, streamed", dialect: mistral, op: generate, path: chat, stream: true, body: `{` + said + `,"stream":true,"model":"%m"%c}`, sent: `,` + nodeTokens},
		{name: "embeddings of mistral", dialect: mistral, op: embed, path: "/v1/embeddings", body: texts},
		{name: "models of mistral", dialect: mistral, op: list, path: "/v1/models"},
		{name: "the models of mistral of one name and provider", dialect: mistral, op: list, path: "/v1/models?provider=acme&model=mistral-of-acme"},
		{name: "chat of ollama", dialect: ollama, op: generate, path: "/api/chat", body: `{` + said + `,"stream":false, "model":"%m","options":{"num_ctx":4096,%c}}`, asks: `"num_predict":` + clientCap, sent: `"num_predict":` + nodeCap},
		{name: "chat of ollama, streamed", dialect: ollama, op: generate, path: "/api/chat", stream: true, body: `{` + said + `, "model":"%m"%c}`, sent: `,"options":{"num_predict":` + nodeCap + `}`},
		{name: "embeddings of ollama", dialect: ollama, op: embed, path: "/api/embed", body: texts},
		{name: "models of ollama", dialect: ollama, op: list, path: "/api/tags"},
	}
}

// method returns the method of the call.
func (c nativeCall) method() string {
	if c.op == mockai.ListModels {
		return http.MethodGet
	}
	return http.MethodPost
}

// written returns text with the model and what limits the output in their places.
func written(text, model, limit string) string {
	return strings.NewReplacer("%m", model, "%c", limit).Replace(text)
}

// request returns the call as a client sends it that asks for the AIModel model.
func (c nativeCall) request(model string, header ...[2]string) request {
	r := request{Method: c.method(), Target: written(c.path, model, ""), Host: string(c.dialect) + modelsHost, Header: slices.Concat(c.header, header)}
	if c.op != mockai.ListModels {
		r.Header, r.Body = append(r.Header, [2]string{"Content-Type", "application/json"}), []byte(written(c.body, model, c.asks))
	}
	if c.dialect == v1alpha1.AIDialectAnthropic {
		r.Header = append(r.Header, [2]string{"Anthropic-Version", "2023-06-01"})
	}
	return r
}

// accountOnly are header fields that a provider answers with and that say something of
// the account, which all callers share, or of the connection between it and the Node.
func accountOnly() http.Header {
	return http.Header{
		"Openai-Organization": {"org-of-the-account"}, "Anthropic-Organization-Id": {"org-of-the-account"}, "X-Ratelimit-Remaining-Tokens": {"17"},
		"Anthropic-Ratelimit-Tokens-Remaining": {"17"}, "Set-Cookie": {"__cf_bm=of-the-account"}, "Server": {"a-proxy"}, "X-Internal": {"1"},
	}
}

// answerFields are the header fields of an answer that a client gets as the provider has
// them: the type of the content, and what InvokeModel says of the events in a stream, of
// how the model has served the request and of the tokens that it has counted.
func answerFields() []string {
	return []string{
		"Content-Type", "X-Amzn-Bedrock-Content-Type", "X-Amzn-Bedrock-Performanceconfig-Latency", "X-Amzn-Bedrock-Service-Tier",
		"X-Amzn-Bedrock-Input-Token-Count", "X-Amzn-Bedrock-Output-Token-Count", "X-Amzn-Bedrock-Invocation-Latency",
		"X-Amzn-Bedrock-Cache-Read-Input-Token-Count", "X-Amzn-Bedrock-Cache-Write-Input-Token-Count",
	}
}

// recorded asks the twin of the provider for what the Node has to send for c, and
// returns its answer for the provider to repeat, cut into pieces that end anywhere, and
// what a client has to get of it: all, but for the usage in a stream of Chat Completions
// that it has not asked for.
func (n *dialectNode) recorded(t testing.TB, c nativeCall) (answer mockai.Answer, want []byte) {
	t.Helper()
	a := n.accounts[c.dialect]
	r := c.request(a.model)
	r.Body = []byte(written(c.body, a.model, c.sent))
	q, err := http.NewRequestWithContext(guard(t, exchangeGuard), r.Method, a.twin.URL()+r.Target, bytes.NewReader(r.Body))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range r.Header {
		q.Header.Set(f[0], f[1])
	}
	switch c.dialect {
	case v1alpha1.AIDialectAnthropic:
		q.Header.Set("X-Api-Key", "twin")
	case v1alpha1.AIDialectGemini:
		q.Header.Set("X-Goog-Api-Key", "twin")
	case v1alpha1.AIDialectOllama:
	default:
		q.Header.Set("Authorization", "Bearer twin")
	}
	resp, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the twin answers %d %s (%v) to %s", resp.StatusCode, b, err, r.Body)
	}
	answer = mockai.Answer{Raw: &mockai.Raw{Writes: slices.Collect(slices.Chunk(b, 97))}, Header: accountOnly()}
	for _, name := range answerFields() {
		if of := resp.Header.Get(name); of != "" {
			answer.Header.Set(name, of)
		}
	}
	answer.Header.Set("X-Request-Id", "req-of-the-provider")
	if !c.stream || c.usage || c.dialect != v1alpha1.AIDialectOpenAI || !strings.Contains(c.path, "chat") {
		return answer, b
	}
	for event := range bytes.SplitAfterSeq(b, []byte("\n\n")) {
		if !bytes.Contains(event, []byte(`"choices":[]`)) {
			want = append(want, event...)
		}
	}
	if len(want) == len(b) {
		t.Fatalf("the twin sends no usage in %s", b)
	}
	return answer, want
}

// TestDialects checks the two surfaces of an ai Upstream with a provider of every
// dialect behind it, against one Node.
func TestDialects(t *testing.T) {
	t.Parallel()
	n := startDialects(t)
	for _, c := range []struct {
		name, rule string
		run        func(t *testing.T, n *dialectNode)
	}{
		{"native", passthroughDoc, caseNativeCalls},
		{"façade", facadeDoc, caseFacadeCalls},
		{"tools through the façade", facadeDoc, caseFacadeTools},
		{"embeddings and models through the façade", facadeDoc, caseFacadeOthers},
		{"a guardrail through the façade", facadeDoc, caseFacadeGuardrail},
		{"Responses through the façade", facadeDoc, caseResponsesCalls},
		{"the bytes of openai through the façade", facadeDoc, caseResponsesBytes},
		{"an agent that holds its conversation", reasoningDoc, caseResponsesAgent},
		{"what OpenAI alone can answer", facadeDoc, caseResponsesRefused},
		{"a stream as it comes", modelStreamsDoc, caseStreamWaits},
		{"a stream that breaks off", modelErrorsDoc, caseStreamBreaks},
		{"a document that breaks off", modelErrorsDoc, caseDocumentBreaks},
		{"a stream over the cap", modelErrorsDoc, caseStreamOverCap},
		{"a client that leaves a stream", modelStreamsDoc, caseReaderLeaves},
		{"errors", modelErrorsDoc, caseModelErrors},
		{"two models in one Route", severalModelsDoc, caseTwoModels},
		{"a step in every API", promptTemplatesDoc, caseStepOfEach},
		{"one budget for a step in every API", severalModelsDoc, caseBudgetOfEach},
		{"a picture by reference for two models", severalModelsDoc, casePictures},
		{"a model that chooses the next", severalModelsDoc, caseStepChooses},
		{"a step that fails beside another", severalModelsDoc, caseStepFails},
		{"callers on one account", sharedAccountsDoc, caseSharedAccount},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Logf("rule: %s", c.rule)
			c.run(t, n)
		})
	}
}

// caseNativeCalls checks that a provider gets the client's own bytes with nothing but the
// edits of the Node, whatever the client burdens the request with, and that the client gets
// the answer byte for byte, however the network cuts it.
func caseNativeCalls(t *testing.T, n *dialectNode) {
	for _, c := range nativeCalls() {
		t.Run(c.name, func(t *testing.T) {
			answer, want := n.recorded(t, c)
			model := n.accounts[c.dialect].model
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				n.enqueue(t, c.dialect, c.op, answer)
				r := n.do(t, p, c.request(string(c.dialect), n.burden()...))
				if r.Status != http.StatusOK || r.Broken != nil || r.WasReset || !bytes.Equal(r.Body, want) {
					t.Fatalf("response %v, want %s", r, brief(want))
				}
				for _, name := range answerFields() {
					if got := r.Header.Get(name); got != answer.Header.Get(name) {
						t.Errorf("the client gets %s: %q, want %q", name, got, answer.Header.Get(name))
					}
				}
				if got := r.Header.Get("X-Request-Id"); got != "req-of-the-provider" {
					t.Errorf("the client gets the request ID %q, want that of the provider", got)
				}
				for name := range accountOnly() {
					if got := r.Header.Values(name); len(got) > 0 {
						t.Errorf("the client gets %s: %q, which is for the Node alone", name, got)
					}
				}
				got := n.called(t, c.dialect)
				if target, err := url.PathUnescape(got.URI); err != nil || got.Method != c.method() || target != written(c.path, model, "") {
					t.Errorf("the provider gets %s %s (%v), want %s %s", got.Method, got.URI, err, c.method(), written(c.path, model, ""))
				}
				if sent := written(c.body, model, c.sent); string(got.Body) != sent {
					t.Errorf("the provider reads\n%s, want\n%s", got.Body, sent)
				}
				for _, f := range append([][2]string{{"Accept", "application/json"}}, c.header...) {
					if values := got.Header.Values(f[0]); !slices.Equal(values, []string{f[1]}) {
						t.Errorf("the provider gets %s: %q, want %q of the client", f[0], values, f[1])
					}
				}
			})
		})
	}
	// What a client puts into the query beside the parameters of the operation, or into the
	// path beside the model, never gets as far as a provider.
	const content = "/v1beta/models/%m:generateContent"
	for _, c := range []nativeCall{
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: content + "?key=" + n.secret},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: content + "?access_token=" + n.secret},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: content + "?fields=candidates"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: content + "?alt=json&alt=json"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: content + "?pageSize=5"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: "/v1beta/models/%m:countTokens"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: "/v1beta/files"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.Generate, path: "/v2/models/%m:generateContent"},
		{dialect: v1alpha1.AIDialectGemini, op: mockai.ListModels, path: "/v1beta/models?pageSize=5&key=" + n.secret},
		{dialect: v1alpha1.AIDialectAnthropic, op: mockai.Generate, path: "/v1/messages?beta=false"},
		{dialect: v1alpha1.AIDialectAnthropic, op: mockai.Generate, path: "/v1/messages?beta=true&beta=true"},
		{dialect: v1alpha1.AIDialectAnthropic, op: mockai.Generate, path: "/v1/messages?beta=true&limit=5"},
		{dialect: v1alpha1.AIDialectAnthropic, op: mockai.ListModels, path: "/v1/models?beta=false"},
		{dialect: v1alpha1.AIDialectAnthropic, op: mockai.ListModels, path: "/v1/models?limit=5&limit=6"},
		{dialect: v1alpha1.AIDialectOpenAI, op: mockai.ListModels, path: "/v1/models?after_id=gpt-of-acme"},
		{dialect: v1alpha1.AIDialectMistral, op: mockai.ListModels, path: "/v1/models?limit=5"},
		{dialect: v1alpha1.AIDialectMistral, op: mockai.ListModels, path: "/v1/models?model=a&model=b"},
		{dialect: v1alpha1.AIDialectOpenAI, op: mockai.ListModels, path: "/v1/models?lifecycle[]=active"},
		{dialect: v1alpha1.AIDialectBedrock, op: mockai.Generate, path: "/model/%m/invoke?trace=ENABLED"},
		{dialect: v1alpha1.AIDialectBedrock, op: mockai.Generate, path: "/model/%m/invoke-with-bidirectional-stream"},
	} {
		t.Run("refused "+string(c.dialect)+" "+strings.ReplaceAll(c.path, n.secret, "secret"), func(t *testing.T) {
			before := n.count(c.dialect)
			switch {
			case c.op == mockai.ListModels:
			case c.dialect == v1alpha1.AIDialectAnthropic:
				c.body = `{"model":"%m","max_tokens":5,"messages":[{"role":"user","content":"Say hello."}]}`
			case c.dialect == v1alpha1.AIDialectBedrock:
				c.body = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"messages":[{"role":"user","content":"Say hello."}]}`
			default:
				c.body = `{"contents":[{"parts":[{"text":"Say hello."}]}]}`
			}
			wantProblem(t, n.do(t, h2c, c.request(string(c.dialect))), http.StatusBadRequest, "RZ-AI-002")
			if got := n.count(c.dialect) - before; got != 0 {
				t.Errorf("the provider has got %d calls", got)
			}
		})
	}
	// Nor does a field of the body with which a request goes around the configuration of the
	// operator. The client learns which one it is.
	const said, blocks = `"messages":[{"role":"user","content":"Say hello."}]`, `"messages":[{"role":"user","content":[{"text":"Say hello."}]}]`
	const contents = `"contents":[{"parts":[{"text":"Say hello."}]}]`
	// invoking returns a request of InvokeModel with the members.
	invoking := func(members string) nativeCall {
		return nativeCall{dialect: v1alpha1.AIDialectBedrock, path: "/model/%m/invoke", body: `{"max_tokens":5,` + members + `}`}
	}
	const version = `"anthropic_version":"bedrock-2023-05-31",`
	for field, c := range map[string]nativeCall{
		"anthropic_version": invoking(said),
		"model":             invoking(version + said + `,"model":"claude-of-the-client"`),
		"stream":            invoking(version + said + `,"stream":true`),
		"prompt":            invoking(version + `"prompt":"\n\nHuman: Say hello.\n\nAssistant:"`),
		"background":        {dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses", body: `{"model":"%m","input":"Say hello.","background":true}`},
		"moderation.model":  {dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"%m",` + said + `,"moderation":{"model":"moderation-of-the-client"}}`},
		"tools[0].model":    {dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses", body: `{"model":"%m","input":"Say hello.","tools":[{"type":"image_generation","model":"image-of-the-client"}]}`},
		"fallbacks":         {dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"%m","max_tokens":5,` + said + `,"fallbacks":[{"model":"claude-of-the-client"}]}`},
		"projectIdentifier": {dialect: v1alpha1.AIDialectBedrock, path: "/model/%m/converse", body: `{` + blocks + `,"projectIdentifier":"project-of-the-client"}`},
		"additionalModelRequestFields.fallbacks": {
			dialect: v1alpha1.AIDialectBedrock, path: "/model/%m/converse", body: `{` + blocks + `,"additionalModelRequestFields":{"fallbacks":"default"}}`,
		},
		"billing_policy.bill_to": {
			dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"%m","max_tokens":5,` + said + `,"billing_policy":{"type":"billing_policy","bill_to":"user_profile"}}`,
		},
		"guardrailConfig.guardrailIdentifier": {
			dialect: v1alpha1.AIDialectBedrock, path: "/model/%m/converse",
			body: `{` + blocks + `,"guardrailConfig":{"guardrailIdentifier":"arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc","guardrailVersion":"1"}}`,
		},
		"generationConfig.routingConfig": {
			dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/%m:generateContent",
			body: `{` + contents + `,"generationConfig":{"routingConfig":{"manualMode":{"modelName":"gemini-of-the-client"}}}}`,
		},
		"tools[0].retrieval.vertexAiSearch.datastore": {
			dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/%m:generateContent",
			body: `{` + contents + `,"tools":[{"retrieval":{"vertexAiSearch":{"datastore":"projects/p/locations/l/collections/c/dataStores/d"}}}]}`,
		},
		"guardrails[0].moderation_llm_v2.model_name": {
			dialect: v1alpha1.AIDialectMistral, path: "/v1/chat/completions", body: `{"model":"%m",` + said + `,"guardrails":[{"moderation_llm_v2":{"model_name":"moderation-of-the-client"}}]}`,
		},
	} {
		t.Run("refused "+string(c.dialect)+" "+field, func(t *testing.T) {
			before := n.count(c.dialect)
			r := n.do(t, h2c, c.request(string(c.dialect)))
			wantProblem(t, r, http.StatusBadRequest, "RZ-AI-002")
			all := wantAPIError(t, string(c.dialect), r.Body, http.StatusBadRequest, "RZ-AI-002", field)
			if detail, _ := all["detail"].(string); !strings.HasPrefix(detail, field+" ") {
				t.Errorf("the detail is %q, want one that names %s", detail, field)
			}
			if got := n.count(c.dialect) - before; got != 0 {
				t.Errorf("the provider has got %d calls", got)
			}
		})
	}
}

// chatRequest returns a request to the façade for a completion of the AIModel model, whose
// body has the members more.
func chatRequest(model, more string, header ...[2]string) request {
	return request{
		Method: http.MethodPost, Target: "/v1/chat/completions", Host: facadeName + modelsHost,
		Header: append([][2]string{{"Content-Type", "application/json"}}, header...),
		Body:   []byte(`{"model":"` + model + `","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"Say hello."}]` + more + `}`),
	}
}

// chatAnswer is what a client reads in an answer of Chat Completions.
type chatAnswer struct {
	// role is that of the first message or delta, and finish every reason to stop.
	role, text, finish string
	// tool and arguments are the calls of functions, one behind the other.
	tool, arguments string
	usage           *chatUsage
}

// chatUsage is the usage in an answer of Chat Completions.
type chatUsage struct {
	Prompt int64 `json:"prompt_tokens"`
	Output int64 `json:"completion_tokens"`
	Total  int64 `json:"total_tokens"`
}

// readChat reads r, a completion or a stream of one, as a client of the OpenAI API does.
func readChat(t testing.TB, r *response, stream bool) chatAnswer {
	t.Helper()
	media, object, documents := "application/json", "chat.completion", []string{string(r.Body)}
	if stream {
		media, object, documents = "text/event-stream", "chat.completion.chunk", nil
		body, whole := strings.CutSuffix(string(r.Body), "data: [DONE]\n\n")
		if !whole {
			t.Fatalf("response %v, want a stream that ends with [DONE]", r)
		}
		for event := range strings.SplitAfterSeq(body, "\n\n") {
			d, ok := strings.CutPrefix(strings.TrimSuffix(event, "\n\n"), "data: ")
			if event != "" && !ok {
				t.Fatalf("the stream has the event %q, want nothing but data", event)
			}
			if event != "" {
				documents = append(documents, d)
			}
		}
	}
	if r.Status != http.StatusOK || r.Broken != nil || r.WasReset || !strings.HasPrefix(r.Header.Get("Content-Type"), media) {
		t.Fatalf("response %v of the type %s, want a whole %s", r, r.Header.Get("Content-Type"), media)
	}
	var out chatAnswer
	for _, d := range documents {
		type message struct {
			Role, Content string
			Calls         []struct {
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		var v struct {
			ID, Object string
			Choices    []struct {
				Message, Delta message
				Finish         string `json:"finish_reason"`
			}
			Usage *chatUsage
		}
		if err := json.Unmarshal([]byte(d), &v); err != nil {
			t.Fatalf("%v in %s", err, d)
		}
		if v.Object != object || v.ID == "" {
			t.Errorf("the client gets the %q %q, want a %q with an ID", v.Object, v.ID, object)
		}
		for _, c := range v.Choices {
			for _, m := range []message{c.Message, c.Delta} {
				if out.role == "" {
					out.role = m.Role
				}
				out.text += m.Content
				for _, call := range m.Calls {
					out.tool += call.Function.Name
					out.arguments += call.Function.Arguments
				}
			}
			out.finish += c.Finish
		}
		if v.Usage != nil {
			out.usage = v.Usage
		}
	}
	return out
}

// capIn returns the output cap in the body that a provider of dialect d gets for a request
// of the façade, as it stands there.
func capIn(t testing.TB, d v1alpha1.AIDialect, body []byte) string {
	t.Helper()
	at := map[v1alpha1.AIDialect][]string{
		v1alpha1.AIDialectOpenAI: {"max_completion_tokens"}, v1alpha1.AIDialectAnthropic: {"max_tokens"}, v1alpha1.AIDialectGemini: {"generationConfig", "maxOutputTokens"},
		v1alpha1.AIDialectBedrock: {"inferenceConfig", "maxTokens"}, v1alpha1.AIDialectMistral: {"max_tokens"}, v1alpha1.AIDialectOllama: {"max_tokens"},
	}
	for _, name := range at[d] {
		var o map[string]json.RawMessage
		if err := json.Unmarshal(body, &o); err != nil {
			t.Fatalf("%v in %s", err, body)
		}
		if _, responses := o["input"]; responses {
			name = "max_output_tokens"
		}
		body = o[name]
	}
	return string(body)
}

// facadeEndpoint returns the operation of a provider of dialect d that answers a completion of
// the façade.
func facadeEndpoint(d v1alpha1.AIDialect, stream bool) string {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return "POST /v1/messages"
	case v1alpha1.AIDialectGemini:
		if stream {
			return "POST /v1beta/models/{model}:streamGenerateContent"
		}
		return "POST /v1beta/models/{model}:generateContent"
	case v1alpha1.AIDialectBedrock:
		if stream {
			return "POST /model/{modelId}/converse-stream"
		}
		return "POST /model/{modelId}/converse"
	default:
		return "POST /v1/chat/completions"
	}
}

// caseFacadeCalls checks that a client of the façade speaks Chat Completions to a provider
// of any dialect, streamed and not. The provider gets the model that it knows, C and no
// more of the client than the request, and the client the usage where it has asked for it.
func caseFacadeCalls(t *testing.T, n *dialectNode) {
	for _, d := range spoken() {
		for _, form := range []struct {
			name, more    string
			stream, usage bool
		}{
			{"a document", `,"max_completion_tokens":` + clientCap, false, true},
			{"a stream", `,"max_tokens":` + clientCap + `,"stream":true`, true, false},
			{"a stream with its usage", `,"stream":true,"stream_options":{"include_usage":true}`, true, true},
		} {
			t.Run(string(d)+", "+form.name, func(t *testing.T) {
				eachProto(t, servedProtos(), func(t *testing.T, p proto) {
					a := mockai.Answer{Text: []string{"Hello ", "from ", string(d)}, Usage: &ai.Usage{Input: 11, Output: 3}, Header: accountOnly()}
					n.enqueue(t, d, mockai.Generate, a)
					r := n.do(t, p, chatRequest(string(d), form.more, n.burden()...))
					got := readChat(t, r, form.stream)
					if want := "Hello from " + string(d); got.role != "assistant" || got.text != want || got.finish != "stop" {
						t.Errorf("the client reads %+v, want %q of an assistant that stops", got, want)
					}
					if want := (chatUsage{Prompt: 11, Output: 3, Total: 14}); (got.usage != nil) != form.usage || got.usage != nil && *got.usage != want {
						t.Errorf("the client reads the usage %+v, want %+v: %v", got.usage, want, form.usage)
					}
					for name := range accountOnly() {
						if got := r.Header.Values(name); len(got) > 0 {
							t.Errorf("the client gets %s: %q, which is for the Node alone", name, got)
						}
					}
					c := n.called(t, d)
					if c.Endpoint != facadeEndpoint(d, form.stream) || c.Model != n.accounts[d].model || c.Stream != form.stream {
						t.Errorf("the provider gets %s for %q, a stream: %v, want %s for %q", c.Endpoint, c.Model, c.Stream, facadeEndpoint(d, form.stream), n.accounts[d].model)
					}
					if got := capIn(t, d, c.Body); got != nodeCap {
						t.Errorf("the provider may write %s tokens, want %s, in %s", got, nodeCap, c.Body)
					}
					if asked := strings.Contains(string(c.Body), `"include_usage":true`); d == v1alpha1.AIDialectOpenAI && asked != form.stream {
						t.Errorf("the provider is asked for the usage of a stream: %v, want %v, in %s", asked, form.stream, c.Body)
					}
				})
			})
		}
	}
}

// caseFacadeTools checks that a provider of any dialect can call a function of a client of
// the façade.
func caseFacadeTools(t *testing.T, n *dialectNode) {
	const more = `,"tools":[{"type":"function","function":{"name":"weather","description":"The weather of a city","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]`
	for _, d := range spoken() {
		for name, stream := range map[string]bool{"a document": false, "a stream": true} {
			t.Run(string(d)+", "+name, func(t *testing.T) {
				n.enqueue(t, d, mockai.Generate, mockai.Answer{ToolCalls: []mockai.ToolCall{{Name: "weather", Arguments: []string{`{"city":`, `"Oslo"}`}}}})
				body := more
				if stream {
					body += `,"stream":true`
				}
				got := readChat(t, n.do(t, h2TLS, chatRequest(string(d), body)), stream)
				var arguments struct{ City string }
				if err := json.Unmarshal([]byte(got.arguments), &arguments); err != nil || got.tool != "weather" || arguments.City != "Oslo" || got.finish != "tool_calls" {
					t.Errorf("the client reads %+v (%v), want a call of weather for Oslo", got, err)
				}
				if c := n.called(t, d); !strings.Contains(string(c.Body), "The weather of a city") {
					t.Errorf("the provider reads %s, want the function of the client", c.Body)
				}
			})
		}
	}
}

// caseFacadeOthers checks the operations of the façade beside a completion: embeddings, for
// the dialects that have them, and the list of models, which the Node answers itself.
func caseFacadeOthers(t *testing.T, n *dialectNode) {
	for _, d := range spoken() {
		t.Run("embeddings of "+string(d), func(t *testing.T) {
			before := n.count(d)
			r := n.do(t, h2c, request{
				Method: http.MethodPost, Target: "/v1/embeddings", Host: facadeName + modelsHost,
				Header: append(n.burden(), [2]string{"Content-Type", "application/json"}), Body: []byte(`{"model":"` + string(d) + `","input":["one two","three"]}`),
			})
			if d == v1alpha1.AIDialectAnthropic || d == v1alpha1.AIDialectBedrock {
				wantProblem(t, r, http.StatusBadRequest, "RZ-AI-002")
				if got := n.count(d) - before; got != 0 {
					t.Errorf("the provider has got %d calls, although it cannot embed", got)
				}
				return
			}
			var got struct {
				Object string
				Data   []struct {
					Index     int
					Embedding []float64
				}
			}
			if err := json.Unmarshal(r.Body, &got); err != nil || r.Status != http.StatusOK {
				t.Fatalf("response %v (%v), want two vectors", r, err)
			}
			if got.Object != "list" || len(got.Data) != 2 || got.Data[1].Index != 1 || len(got.Data[0].Embedding) == 0 || len(got.Data[1].Embedding) == 0 {
				t.Errorf("the client reads %s, want a vector for each text", brief(r.Body))
			}
			if c := n.called(t, d); c.Operation != mockai.Embed || c.Model != n.accounts[d].model {
				t.Errorf("the provider is asked to %s with %q", c.Operation, c.Model)
			}
		})
	}
	t.Run("the list of models", func(t *testing.T) {
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			before := 0
			for _, d := range spoken() {
				before += n.count(d)
			}
			r := n.do(t, p, request{Target: "/v1/models", Host: facadeName + modelsHost, Header: n.burden()})
			var got struct {
				Data []struct {
					ID, Object string
					Owner      string `json:"owned_by"`
				}
			}
			if err := json.Unmarshal(r.Body, &got); err != nil || r.Status != http.StatusOK {
				t.Fatalf("response %v (%v), want a list", r, err)
			}
			names, want := map[string]bool{}, map[string]bool{}
			for _, m := range got.Data {
				names[m.ID] = true
				if m.Object != "model" || m.Owner != "ruralz" {
					t.Errorf("the client reads %+v, want a model of the Node", m)
				}
			}
			for _, d := range spoken() {
				want[string(d)], want[string(d)+"-bare"], want[string(d)+"-short"] = true, true, true
				before -= n.count(d)
			}
			if !maps.Equal(names, want) || before != 0 {
				t.Errorf("the client reads the names %v after %d calls, want %v and none", names, -before, want)
			}
		})
	})
}

// twoModels returns the dialects of the two models of a composition.
func twoModels() []v1alpha1.AIDialect {
	return []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic}
}

// digestAPI is an API of the façade in which the steps of a composition ask two models.
type digestAPI struct {
	// name is that of the Route and its path, and path the one of the operation.
	name, path string
	// body is the request of the client without its end.
	body string
	// read returns the text of an answer of the provider of dialect d.
	read func(t testing.TB, d v1alpha1.AIDialect, r *response) string
}

// digestAPIs returns both APIs of the façade that have a completion.
func digestAPIs() []digestAPI {
	return []digestAPI{
		{
			"digest", "/v1/chat/completions", `{"messages":[{"role":"user","content":"Say hello."}],"max_tokens":` + clientCap,
			func(t testing.TB, _ v1alpha1.AIDialect, r *response) string { return readChat(t, r, false).text },
		},
		{
			"digest-of-responses", "/v1/responses", `{"input":"Say hello.","max_output_tokens":` + clientCap,
			func(t testing.TB, d v1alpha1.AIDialect, r *response) string {
				return readResponse(t, d, r, false).Text()
			},
		},
	}
}

// caseTwoModels checks a composition whose steps ask a model each, of two providers: one
// request of the client gets both answers in one document, on every client protocol and in
// both APIs of the façade. A step has no stream, so a request for one is refused.
func caseTwoModels(t *testing.T, n *dialectNode) {
	both := twoModels()
	for _, a := range digestAPIs() {
		ask := func(more string) request {
			return request{
				Method: http.MethodPost, Target: "/" + a.name, Host: stepsHost, Header: append(n.burden(), [2]string{"Content-Type", "application/json"}),
				Body: []byte(a.body + more + `}`),
			}
		}
		t.Run(a.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				for _, d := range both {
					n.enqueue(t, d, mockai.Generate, mockai.Answer{Text: []string{"Hello from " + string(d)}})
				}
				r := n.do(t, p, ask(""))
				var got map[string]json.RawMessage
				if err := json.Unmarshal(r.Body, &got); err != nil || r.Status != http.StatusOK || len(got) != len(both) {
					t.Fatalf("response %v (%v), want the answers of two models", r, err)
				}
				for _, d := range both {
					answer := a.read(t, d, &response{Status: r.Status, Header: r.Header, Body: got[string(d)]})
					if want := "Hello from " + string(d); answer != want {
						t.Errorf("the client reads %q of %s, want %q", answer, d, want)
					}
					if c := n.called(t, d); c.Model != n.accounts[d].model || capIn(t, d, c.Body) != nodeCap {
						t.Errorf("the provider is asked for %q with %s, want %q and %s tokens", c.Model, c.Body, n.accounts[d].model, nodeCap)
					}
				}
			})
			t.Run("a stream", func(t *testing.T) {
				before := n.count(both[0]) + n.count(both[1])
				wantProblem(t, n.do(t, h2c, ask(`,"stream":true`)), http.StatusBadRequest, "RZ-AI-002")
				if got := n.count(both[0]) + n.count(both[1]) - before; got != 0 {
					t.Errorf("the providers have got %d calls", got)
				}
			})
		})
	}
}
