// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// dump writes down everything a decoded request says.
func dump(r *Request) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	number := func(v *int64) string {
		if v == nil {
			return "none"
		}
		return fmt.Sprint(*v)
	}
	line("%s %s, model %q, stream %v, usage chunk %v", r.API, r.Operation, r.Model, r.Stream, r.IncludeUsage)
	line("cap %s, choices 1, cache key %q %v, extended cache %v, %d markers",
		number(r.OutputCap), r.PromptCacheKey, r.HasCacheKey, r.ExtendedCache, r.CacheMarkers)
	line("approximate %v", r.Approximate())
	for _, t := range r.Tools {
		kind := "function"
		if t.Server {
			kind = "server"
		}
		line("tool %s %q at %s", kind, t.Name, r.Field(t.Value))
	}
	for _, id := range r.StoredIDs {
		kind := "foreign"
		if id.Returned {
			kind = "returned"
		}
		line("stored ID %s %q at %s", kind, id.ID, r.Field(id.Value))
	}
	for _, item := range r.Items {
		kind := "item"
		if item.reasoning {
			kind = "reasoning"
		}
		if item.bare {
			kind = "bare reasoning"
		}
		line("%s %q at %s", kind, item.ID, r.Field(item.value))
	}
	for _, s := range r.foreign {
		line("for the façade alone: %s", r.Raw(s.Span))
	}
	dumpContent(&b, &r.Content)
	return b.String()
}

// dumpContent writes down the parts of c with their texts.
func dumpContent(b *strings.Builder, c *Content) {
	next := 0
	for i, p := range c.Parts {
		fmt.Fprintf(b, "%d.%d %s %s", p.Message, p.Block, p.Role, p.Kind)
		if class := p.Kind.Class(); class != "" {
			fmt.Fprintf(b, " (%s)", class)
		}
		fmt.Fprintf(b, " %s", p.Type)
		if p.Value.End > 0 {
			fmt.Fprintf(b, " at %s", c.Field(p.Value))
		}
		if p.ID.End > 0 {
			fmt.Fprintf(b, ", id %s", c.Raw(p.ID))
		}
		if p.Name.End > 0 {
			fmt.Fprintf(b, ", name %s", c.Raw(p.Name))
		}
		if p.Tokens > 0 {
			fmt.Fprintf(b, ", %d tokens", p.Tokens)
		}
		if p.Repeat {
			b.WriteString(", repeats")
		}
		if p.Source {
			b.WriteString(", a source")
		}
		if p.Echo {
			b.WriteString(", echo")
		}
		b.WriteByte('\n')
		for ; next < len(c.Texts) && int(c.Texts[next].Part) == i; next++ {
			t := c.Texts[next]
			form := map[Form]string{
				FormString: "text", FormJSON: "JSON", FormName: "name", FormNumber: "number", FormPartial: "partial JSON",
			}[t.Form]
			fmt.Fprintf(b, "\t%s %q\n", form, c.TextBytes(nil, t))
		}
	}
	if next != len(c.Texts) {
		fmt.Fprintf(b, "%d texts out of order\n", len(c.Texts)-next)
	}
}

// TestDecodeFixtures decodes a request with every field that the provider
// documents, per API and operation, and compares all that the Node takes
// from it with a golden file.
func TestDecodeFixtures(t *testing.T) {
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			r, err := f.decode(f.body(t))
			if err != nil {
				t.Fatal(err)
			}
			golden(t, []byte(dump(r)), "requests", f.name+".decoded.txt")
		})
	}
}

// TestDecodeCost: a request counts every string that it keeps, it keeps none
// that is no word of the API and of no use to the Node, and a decode ends at its
// budget with an error that is no Refusal.
func TestDecodeCost(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	for name, c := range map[string]struct {
		body string
		kept bool
	}{
		"model":            {`{"model":"` + long + `"}`, true},
		"prompt cache key": {`{"model":"m","prompt_cache_key":"` + long + `"}`, true},
		"tool name":        {`{"model":"m","tools":[{"type":"function","function":{"name":"` + long + `"}}]}`, true},
		"stored ID":        {`{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"` + long + `"}}]}]}`, true},
		"unknown member":   {`{"model":"m","` + long + `":"a b"}`, false},
		"unknown type":     {`{"model":"m","messages":[{"role":"user","content":[{"type":"` + long + `"}]}],"tools":[{"type":"` + long + `"}]}`, false},
		"text":             {`{"model":"m","messages":[{"role":"user","content":"` + long + `\n"}]}`, false},
	} {
		in := Input{Method: "POST", Path: "/v1/chat/completions", Body: []byte(c.body)}
		r, err := Decode(v1alpha1.AIDialectOpenAI, in, Options{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if kept := r.Cost() >= int64(len(long)); kept != c.kept {
			t.Errorf("%s: %d bytes make a cost of %d", name, len(long), r.Cost())
		}
		if _, err = Decode(v1alpha1.AIDialectOpenAI, in, Options{MaxCost: r.Cost()}); !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("%s: over its budget the decode returns %v", name, err)
		}
		var refusal *Refusal
		if errors.As(err, &refusal) {
			t.Errorf("%s: a body over the budget of the Node is refused as the client's mistake", name)
		}
	}
}

// TestDecodeOddTypes: a type that is no plain word is none that an API has,
// so what has it is by reference or a server tool, and its name shows
// nothing of what the client wrote.
func TestDecodeOddTypes(t *testing.T) {
	for _, odd := range []string{"a b", "web_search a", strings.Repeat("x", 129)} {
		body := `{"model":"m","messages":[{"role":"user","content":[{"type":"` + odd + `"}]}],"tools":[{"type":"` + odd + `"}]}`
		r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: "/v1/chat/completions", Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Parts) != 1 || r.Parts[0].Kind != KindReference || r.Parts[0].Type != "*" {
			t.Errorf("a part of type %.20q reads as %+v", odd, r.Parts)
		}
		if got := r.ServerTools(); len(got) != 1 || got[0] != "*" {
			t.Errorf("a tool of type %.20q reads as the server tools %q", odd, got)
		}
	}
}

// refused is a request that Decode refuses.
type refused struct {
	name    string
	dialect v1alpha1.AIDialect
	path    string
	body    string
	// field is the one the refusal names.
	field string
}

const (
	chatPath      = "/v1/chat/completions"
	embedPath     = "/v1/embeddings"
	responsesPath = "/v1/responses"
	messagesPath  = "/v1/messages"
	geminiPath    = "/v1beta/models/m:generateContent"
	geminiEmbed   = "/v1beta/models/m:embedContent"
	conversePath  = "/model/m/converse"
	ollamaPath    = "/api/chat"
	ollamaEmbed   = "/api/embed"
)

// refusals are requests that are invalid or that two parsers may read in two ways.
func refusals() []refused {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	deep := strings.Repeat(`{"a":`, 64) + "1" + strings.Repeat("}", 64)
	return append(slices.Concat(operators(), invokeRefusals()), []refused{
		{"no JSON", openai, chatPath, `model=m`, ""},
		{"no object", openai, chatPath, `[{"model":"m"}]`, ""},
		{"two documents", openai, chatPath, `{"model":"m"}{}`, ""},
		{"invalid UTF-8", openai, chatPath, "{\"model\":\"m\",\"user\":\"\xff\"}", ""},
		{"nesting past 64", openai, chatPath, `{"model":"m","metadata":` + deep + `}`, ""},
		{"a name twice", openai, chatPath, `{"model":"m","model":"m"}`, ""},
		{"a name twice, once escaped", openai, chatPath, `{"model":"m","\u006dodel":"n"}`, ""},
		{"a name twice in an unknown field", openai, chatPath, `{"model":"m","x":{"a":1,"a":2}}`, ""},
		{"no model", openai, chatPath, `{"messages":[]}`, "model"},
		{"empty model", openai, chatPath, `{"model":""}`, "model"},
		{"null model", openai, chatPath, `{"model":null}`, "model"},
		{"model of another kind", openai, chatPath, `{"model":7}`, "model"},

		// A name that some parsers take for the field and others do not.
		{"case Chat", openai, chatPath, `{"model":"m","Max_Tokens":5}`, "Max_Tokens"},
		{"case Chat message", openai, chatPath, `{"model":"m","messages":[{"role":"user","Content":"x"}]}`, "messages[0].Content"},
		{"case Chat part", openai, chatPath, `{"model":"m","messages":[{"role":"user","content":[{"type":"text","Text":"x"}]}]}`, "messages[0].content[0].Text"},
		{"case Chat tool", openai, chatPath, `{"model":"m","tools":[{"type":"function","Function":{}}]}`, "tools[0].Function"},
		{"case Chat usage", openai, chatPath, `{"model":"m","stream_options":{"Include_Usage":true}}`, "stream_options.Include_Usage"},
		{"case beyond ASCII", openai, chatPath, `{"model":"m","max_to\u212aens":5}`, "*"},
		{"case embeddings", openai, embedPath, `{"model":"m","Input":"x"}`, "Input"},
		{"case Mistral", mistral, chatPath, `{"model":"m","messages":[{"role":"tool","Tool_Call_ID":"x"}]}`, "messages[0].Tool_Call_ID"},
		{"case Responses", openai, responsesPath, `{"model":"m","Instructions":"x"}`, "Instructions"},
		{"case Responses item", openai, responsesPath, `{"model":"m","input":[{"type":"message","Role":"user"}]}`, "input[0].Role"},
		{"case Responses part", openai, responsesPath, `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","Text":"x"}]}]}`, "input[0].content[0].Text"},
		{"case Anthropic", anthropic, messagesPath, `{"model":"m","System":"x"}`, "System"},
		{"case Anthropic block", anthropic, messagesPath, `{"model":"m","messages":[{"role":"user","content":[{"type":"text","Text":"x"}]}]}`, "messages[0].content[0].Text"},
		{"case Anthropic tool", anthropic, messagesPath, `{"model":"m","tools":[{"Name":"x"}]}`, "tools[0].Name"},
		{"case Gemini", gemini, geminiPath, `{"Contents":[]}`, "Contents"},
		{"case Gemini snake", gemini, geminiPath, `{"Generation_Config":{}}`, "Generation_Config"},
		{"case Gemini part", gemini, geminiPath, `{"contents":[{"parts":[{"Text":"x"}]}]}`, "contents[0].parts[0].Text"},
		{"case Gemini cap", gemini, geminiPath, `{"generationConfig":{"maxoutputtokens":5}}`, "generationConfig.maxoutputtokens"},
		{"case Gemini embedding", gemini, geminiEmbed, `{"Content":{}}`, "Content"},
		{"case Bedrock", bedrock, conversePath, `{"InferenceConfig":{}}`, "InferenceConfig"},
		{"case Bedrock cap", bedrock, conversePath, `{"inferenceConfig":{"maxtokens":5}}`, "inferenceConfig.maxtokens"},
		{"case Bedrock block", bedrock, conversePath, `{"messages":[{"content":[{"Text":"x"}]}]}`, "messages[0].content[0].Text"},
		{"case Bedrock model field", bedrock, conversePath, `{"additionalModelRequestFields":{"Max_Tokens":5}}`, "additionalModelRequestFields.Max_Tokens"},
		{"case Ollama", ollama, ollamaPath, `{"Model":"m"}`, "Model"},
		{"case Ollama cap", ollama, ollamaPath, `{"model":"m","options":{"Num_Predict":5}}`, "options.Num_Predict"},
		{"case Ollama message", ollama, ollamaPath, `{"model":"m","messages":[{"role":"user","Content":"x"}]}`, "messages[0].Content"},
		{"case Ollama embedding", ollama, ollamaEmbed, `{"model":"m","INPUT":"x"}`, "INPUT"},

		// A field of Gemini under both of its names.
		{"both names", gemini, geminiPath, `{"generationConfig":{},"generation_config":{}}`, "generation_config"},
		{"both names, null", gemini, geminiPath, `{"systemInstruction":null,"system_instruction":null}`, "system_instruction"},
		{"both names of a part", gemini, geminiPath, `{"contents":[{"parts":[{"file_data":{},"fileData":{}}]}]}`, "contents[0].parts[0].fileData"},
		{"both names of the cap", gemini, geminiPath, `{"generationConfig":{"maxOutputTokens":5,"max_output_tokens":6}}`, "generationConfig.max_output_tokens"},
		{"both names of a tool", gemini, geminiPath, `{"tools":[{"function_declarations":[],"functionDeclarations":[]}]}`, "tools[0].functionDeclarations"},
		{"another model than the path", gemini, geminiPath, `{"model":"models/other"}`, "model"},

		// More than one choice.
		{"n Chat", openai, chatPath, `{"model":"m","n":2}`, "n"},
		{"n Mistral", mistral, chatPath, `{"model":"m","n":2}`, "n"},
		{"n Responses", openai, responsesPath, `{"model":"m","n":2}`, "n"},
		{"n Anthropic", anthropic, messagesPath, `{"model":"m","n":2}`, "n"},
		{"candidateCount", gemini, geminiPath, `{"generationConfig":{"candidateCount":2}}`, "generationConfig.candidateCount"},
		{"candidate_count in a string", gemini, geminiPath, `{"generation_config":{"candidate_count":"2"}}`, "generation_config.candidate_count"},
		{"choices of a Bedrock model", bedrock, conversePath, `{"additionalModelRequestFields":{"num_generations":3}}`, "additionalModelRequestFields.num_generations"},
		{"choices in a config", bedrock, conversePath, `{"additionalModelRequestFields":{"generationConfig":{"candidateCount":3}}}`, "additionalModelRequestFields.generationConfig.candidateCount"},
		{"n of another kind", openai, chatPath, `{"model":"m","n":"many"}`, "n"},
		{"n with a fraction", openai, chatPath, `{"model":"m","n":1.5}`, "n"},

		// What goes around the configuration of the operator.
		{"background", openai, responsesPath, `{"model":"m","background":true}`, "background"},
		{"background of a stream", openai, responsesPath, `{"model":"m","stream":true,"background":true}`, "background"},
		{"background of another kind", openai, responsesPath, `{"model":"m","background":"true"}`, "background"},
		{"case background", openai, responsesPath, `{"model":"m","Background":true}`, "Background"},
		{"fallbacks", anthropic, messagesPath, `{"model":"m","fallbacks":[{"model":"n"}]}`, "fallbacks"},
		{"the fallbacks of the provider", anthropic, messagesPath, `{"model":"m","fallbacks":"default"}`, "fallbacks"},
		{"a list without fallbacks", anthropic, messagesPath, `{"model":"m","fallbacks":[]}`, "fallbacks"},
		{"case fallbacks", anthropic, messagesPath, `{"model":"m","Fallbacks":"default"}`, "Fallbacks"},
		{
			"fallbacks for the model of Bedrock", bedrock, conversePath,
			`{"additionalModelRequestFields":{"fallbacks":[{"model":"n"}]}}`, "additionalModelRequestFields.fallbacks",
		},
		{
			"case fallbacks for the model of Bedrock", bedrock, conversePath,
			`{"additionalModelRequestFields":{"FALLBACKS":"default"}}`, "additionalModelRequestFields.FALLBACKS",
		},
		{"a project", bedrock, conversePath, `{"projectIdentifier":"proj_1"}`, "projectIdentifier"},
		{"the default project", bedrock, conversePath, `{"projectIdentifier":"default"}`, "projectIdentifier"},
		{"a project of a stream", bedrock, "/model/m/converse-stream", `{"projectIdentifier":"proj_1"}`, "projectIdentifier"},
		{"case project", bedrock, conversePath, `{"ProjectIdentifier":"proj_1"}`, "ProjectIdentifier"},

		// Caps the Node cannot compare with its own.
		{"cap below zero", openai, chatPath, `{"model":"m","max_tokens":-1}`, "max_tokens"},
		{"cap with a fraction", anthropic, messagesPath, `{"model":"m","max_tokens":1.5}`, "max_tokens"},
		{"cap in a string", bedrock, conversePath, `{"inferenceConfig":{"maxTokens":"5"}}`, "inferenceConfig.maxTokens"},

		// Values of a kind the API does not take, where the Node has to read.
		{"messages", openai, chatPath, `{"model":"m","messages":"x"}`, "messages"},
		{"a message", openai, chatPath, `{"model":"m","messages":["x"]}`, "messages[0]"},
		{"content", openai, chatPath, `{"model":"m","messages":[{"role":"user","content":7}]}`, "messages[0].content"},
		{"a part", openai, chatPath, `{"model":"m","messages":[{"role":"user","content":["x"]}]}`, "messages[0].content[0]"},
		{"stream", openai, chatPath, `{"model":"m","stream":"yes"}`, "stream"},
		{"tools", openai, chatPath, `{"model":"m","tools":{}}`, "tools"},
		{"input", openai, embedPath, `{"model":"m","input":7}`, "input"},
		{"an input", openai, embedPath, `{"model":"m","input":[{}]}`, "input[0]"},
		{"a token", openai, embedPath, `{"model":"m","input":[[1,"x"]]}`, "input[0][1]"},
		{"contents", gemini, geminiPath, `{"contents":"x"}`, "contents"},
		{"options", ollama, ollamaPath, `{"model":"m","options":[]}`, "options"},

		// An object that holds one of several things holds one.
		{
			"marker beside content", bedrock, conversePath,
			`{"messages":[{"role":"user","content":[{"cachePoint":{"type":"default"},"toolResult":{"toolUseId":"a","content":[{"cachePoint":{"type":"default"}}]}}]}]}`,
			"messages[0].content[0].toolResult",
		},
		{
			"marker beside a tool", bedrock, conversePath,
			`{"toolConfig":{"tools":[{"toolSpec":{"name":"f"},"cachePoint":{"type":"default"}}]}}`,
			"toolConfig.tools[0].cachePoint",
		},
		{
			"marker beside the system prompt", bedrock, conversePath,
			`{"system":[{"cachePoint":{"type":"default"},"text":"x"}]}`, "system[0].text",
		},
		{
			"two sources", bedrock, conversePath,
			`{"messages":[{"content":[{"image":{"source":{"bytes":"aa","s3Location":{"uri":"s3://b/c"}}}}]}]}`,
			"messages[0].content[0].image.source.s3Location",
		},
		{
			"two guarded contents", bedrock, conversePath,
			`{"messages":[{"content":[{"guardContent":{"text":{"text":"x"},"image":{}}}]}]}`,
			"messages[0].content[0].guardContent.image",
		},
		{
			"two reasonings", bedrock, conversePath,
			`{"messages":[{"content":[{"reasoningContent":{"redactedContent":"aa","reasoningText":{"text":"x"}}}]}]}`,
			"messages[0].content[0].reasoningContent.reasoningText",
		},
		{
			"a known and an unknown content", bedrock, conversePath,
			`{"messages":[{"content":[{"text":"x","addedLater":"y"}]}]}`, "messages[0].content[0].addedLater",
		},
	}...)
}

// TestDecodeRefuses: every request that is invalid or that two parsers may
// read in two ways is RZ-AI-002, and the refusal names the field.
func TestDecodeRefuses(t *testing.T) {
	for _, c := range refusals() {
		t.Run(c.name, func(t *testing.T) {
			_, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			checkRefusal(t, err, c.field)
		})
	}
}

// checkRefusal checks that err is RZ-AI-002 about the field, and that it
// quotes nothing of the request.
func checkRefusal(t *testing.T, err error, field string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("got %v, want a refusal", err)
	}
	if code, ok := errcode.CodeOf(err); !ok || code != "RZ-AI-002" {
		t.Errorf("the code is %q", code)
	}
	if r.Field != field {
		t.Errorf("the refusal is about %q, want %q (%v)", r.Field, field, err)
	}
	if r.Reason == "" {
		t.Error("the refusal gives no reason")
	}
}

// TestDecodeAccepts: what the design lets pass, with what the Node reads of
// it.
func TestDecodeAccepts(t *testing.T) {
	type want struct {
		model  string
		stream bool
		limit  int64
	}
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		want    want
	}{
		{"unknown fields at every level", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","new":{"a":[1]},"messages":[{"role":"user","content":"x","new":1}]}`, want{"m", false, -1}},
		{"null for a field that was not sent", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","n":null,"stream":null,"tools":null,"max_tokens":null,"stream_options":null,"messages":null}`, want{"m", false, -1}},
		{"one choice", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","n":1}`, want{"m", false, -1}},
		{"no choice", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","n":0}`, want{"m", false, -1}},
		{"nesting of 64", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","metadata":` + strings.Repeat(`{"a":`, 63) + "1" + strings.Repeat("}", 63) + `}`, want{"m", false, -1}},
		{"the smaller of two caps", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","max_tokens":500,"max_completion_tokens":400}`, want{"m", false, 400}},
		{"a cap written as a real number", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","max_tokens":5e2}`, want{"m", false, 500}},
		{"a cap over every integer", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","max_tokens":1e30}`, want{"m", false, math.MaxInt64}},
		{"a cap of zero", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","max_tokens":0}`, want{"m", false, 0}},
		{"a stream", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","stream":true}`, want{"m", true, -1}},
		{"an escaped model", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"\u006d\/n"}`, want{"m/n", false, -1}},
		{"the model of the path in the body", v1alpha1.AIDialectGemini, geminiPath, `{"model":"models/m"}`, want{"m", false, -1}},
		{"the bare model of the path in the body", v1alpha1.AIDialectGemini, geminiPath, `{"model":"m"}`, want{"m", false, -1}},
		{"snake case", v1alpha1.AIDialectGemini, geminiPath, `{"generation_config":{"max_output_tokens":7}}`, want{"m", false, 7}},
		{"digits in a string", v1alpha1.AIDialectGemini, geminiPath, `{"generationConfig":{"maxOutputTokens":"7"}}`, want{"m", false, 7}},
		{"an empty body object", v1alpha1.AIDialectGemini, geminiPath, `{}`, want{"m", false, -1}},
		{"a stream by its path", v1alpha1.AIDialectGemini, "/v1beta/models/m:streamGenerateContent", `{}`, want{"m", true, -1}},
		{"a cap for the model of Bedrock", v1alpha1.AIDialectBedrock, conversePath, `{"inferenceConfig":{"maxTokens":9},"additionalModelRequestFields":{"max_tokens":8,"textGenerationConfig":{"maxTokenCount":7}}}`, want{"m", false, 7}},
		{"a union with a null member", v1alpha1.AIDialectBedrock, conversePath, `{"messages":[{"content":[{"text":"x","image":null}]}]}`, want{"m", false, -1}},
		{"a stream of Bedrock", v1alpha1.AIDialectBedrock, "/model/m/converse-stream", `{}`, want{"m", true, -1}},
		{"Ollama streams by default", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m"}`, want{"m", true, -1}},
		{"Ollama streams with null", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","stream":null}`, want{"m", true, -1}},
		{"Ollama told not to stream", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","stream":false}`, want{"m", false, -1}},
		{"no cap of Ollama", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","options":{"num_predict":-1}}`, want{"m", true, -1}},
		{"an answer that is not in the background", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","background":false}`, want{"m", false, -1}},
		{"null for the background", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","background":null}`, want{"m", false, -1}},
		{"the background of an image", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","tools":[{"type":"image_generation","background":"transparent"}]}`, want{"m", false, -1}},
		{"null for fallbacks", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","fallbacks":null}`, want{"m", false, -1}},
		{"null for a project and for the fallbacks of its model", v1alpha1.AIDialectBedrock, conversePath, `{"projectIdentifier":null,"additionalModelRequestFields":{"fallbacks":null}}`, want{"m", false, -1}},
		{"the same names in the client's own data", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","metadata":{"background":true,"fallbacks":"x","projectIdentifier":"y"}}`, want{"m", false, -1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			got := want{r.Model, r.Stream, -1}
			if r.OutputCap != nil {
				got.limit = *r.OutputCap
			}
			if got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestDecodeRefusesBeforeTheBody: the operation, its method, its query and
// the coding of the body are checked first.
func TestDecodeRefusesBeforeTheBody(t *testing.T) {
	for _, c := range []struct {
		name          string
		dialect       v1alpha1.AIDialect
		method        string
		path, query   string
		coding, field string
	}{
		{"unknown path", v1alpha1.AIDialectOpenAI, "POST", "/v1/files", "", "", "path"},
		{"path of another dialect", v1alpha1.AIDialectAnthropic, "POST", chatPath, "", "", "path"},
		{"Responses of mistral", v1alpha1.AIDialectMistral, "POST", responsesPath, "", "", "path"},
		{"an operation of Bedrock that the Node does not have", v1alpha1.AIDialectBedrock, "POST", "/model/m/invoke-with-bidirectional-stream", "", "", "path"},
		{"Gemini version", v1alpha1.AIDialectGemini, "POST", "/v2/models/m:generateContent", "", "", "path"},
		{"Gemini verb", v1alpha1.AIDialectGemini, "POST", "/v1beta/models/m:countTokens", "", "", "path"},
		{"Gemini without a model", v1alpha1.AIDialectGemini, "POST", "/v1beta/models/:generateContent", "", "", "path"},
		{"Gemini tuned model", v1alpha1.AIDialectGemini, "POST", "/v1beta/tunedModels/m:generateContent", "", "", "path"},
		{"method", v1alpha1.AIDialectOpenAI, "GET", chatPath, "", "", "method"},
		{"method of the model list", v1alpha1.AIDialectOpenAI, "POST", "/v1/models", "", "", "method"},
		{"query", v1alpha1.AIDialectOpenAI, "POST", chatPath, "api-version=1", "", "query"},
		{"access_token", v1alpha1.AIDialectGemini, "POST", geminiPath, "access_token=x", "", "query"},
		{"key", v1alpha1.AIDialectGemini, "POST", geminiPath, "alt=json&key=x", "", "query"},
		{"fields", v1alpha1.AIDialectGemini, "POST", geminiPath, "fields=candidates", "", "query"},
		{"malformed query", v1alpha1.AIDialectGemini, "POST", geminiPath, "alt=%zz", "", "query"},
		{"alt twice", v1alpha1.AIDialectGemini, "POST", geminiPath, "alt=json&alt=json", "", "query.alt"},
		{"alt=proto", v1alpha1.AIDialectGemini, "POST", geminiPath, "alt=proto", "", "query.alt"},
		{"alt=sse without a stream", v1alpha1.AIDialectGemini, "POST", geminiPath, "alt=sse", "", "query.alt"},
		{"beta=false", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "beta=false", "", "query.beta"},
		{"beta without a value", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "beta", "", "query.beta"},
		{"beta twice", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "beta=true&beta=true", "", "query.beta"},
		{"beta beside a key", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "beta=true&key=x", "", "query"},
		{"beta of another name", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "Beta=true", "", "query"},
		{"beta=false at the model list", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "limit=5&beta=false", "", "query.beta"},
		{"beta without a value at the model list", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "beta", "", "query.beta"},
		{"beta twice at the model list", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "beta=true&beta=true", "", "query.beta"},
		{"beta of another name at the model list", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "BETA=true", "", "query"},
		{"beta of the models of openai", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "beta=true", "", "query"},
		{"beta of the models of mistral", v1alpha1.AIDialectMistral, "GET", "/v1/models", "beta=true", "", "query"},
		{"beta of the models of gemini", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "beta=true", "", "query"},
		{"beta of the models of ollama", v1alpha1.AIDialectOllama, "GET", "/api/tags", "beta=true", "", "query"},
		{"beta of Responses", v1alpha1.AIDialectOpenAI, "POST", responsesPath, "beta=true", "", "query"},
		{"a page of messages", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "limit=5", "", "query"},
		{"a page of chats", v1alpha1.AIDialectOpenAI, "POST", chatPath, "limit=5", "", "query"},
		{"a page of contents", v1alpha1.AIDialectGemini, "POST", geminiPath, "pageSize=5", "", "query"},
		{"a page of openai twice", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "after=a&limit=5&after=b", "", "query.after"},
		{"a page of anthropic twice", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "limit=5&limit=6", "", "query.limit"},
		{"a page of gemini twice", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "pageToken=a&pageToken=a", "", "query.pageToken"},
		{"a page of openai at anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "after=a", "", "query"},
		{"a page of anthropic at gemini", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "limit=5", "", "query"},
		{"a page of mistral", v1alpha1.AIDialectMistral, "GET", "/v1/models", "limit=5", "", "query"},
		{"a page of ollama", v1alpha1.AIDialectOllama, "GET", "/api/tags", "limit=5", "", "query"},
		{"a fourth stage of the models of anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle[]=active&lifecycle[]=deprecated&lifecycle%5B%5D=retired&lifecycle[]=active", "", "query.lifecycle[]"},
		{"a stage that is too long", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle[]=active&lifecycle[]=" + strings.Repeat("a", 257), "", "query.lifecycle[]"},
		{"stages without brackets", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle=active", "", "query"},
		{"a stage with its number", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle[0]=active", "", "query"},
		{"stages in capitals", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "LIFECYCLE[]=active", "", "query"},
		{"stages of messages", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "lifecycle[]=active", "", "query"},
		{"stages of the models of openai", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "lifecycle[]=active", "", "query"},
		{"stages of the models of mistral", v1alpha1.AIDialectMistral, "GET", "/v1/models", "lifecycle[]=active", "", "query"},
		{"stages of the models of gemini", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "lifecycle[]=active", "", "query"},
		{"two providers of the models of mistral", v1alpha1.AIDialectMistral, "GET", "/v1/models", "provider=a&provider=b", "", "query.provider"},
		{"a name of the models of mistral twice", v1alpha1.AIDialectMistral, "GET", "/v1/models", "model=a&provider=b&model=a", "", "query.model"},
		{"a provider that is too long", v1alpha1.AIDialectMistral, "GET", "/v1/models", "provider=" + strings.Repeat("%61", 257), "", "query.provider"},
		{"a name that is too long", v1alpha1.AIDialectMistral, "GET", "/v1/models", "provider=a&model=" + strings.Repeat("a", 257), "", "query.model"},
		{"a space in a name", v1alpha1.AIDialectMistral, "GET", "/v1/models", "model=a b", "", "query"},
		{"a byte outside ASCII in a name", v1alpha1.AIDialectMistral, "GET", "/v1/models", "model=\xe9", "", "query"},
		{"a name that is malformed", v1alpha1.AIDialectMistral, "GET", "/v1/models", "model=%zz", "", "query"},
		{"the name of a chat of mistral", v1alpha1.AIDialectMistral, "POST", chatPath, "model=a", "", "query"},
		{"a provider of the models of openai", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "provider=a", "", "query"},
		{"a name of the models of anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "model=a", "", "query"},
		{"a name of the models of ollama", v1alpha1.AIDialectOllama, "GET", "/api/tags", "model=a", "", "query"},
		{"a key at the model list", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "pageSize=5&key=x", "", "query"},
		{"alt=sse at the model list", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "alt=sse&pageSize=5", "", "query.alt"},
		{"a space in the query", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "limit=5 HTTP/1.1", "", "query"},
		{"a byte outside ASCII in the query", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "after_id=\xe9", "", "query"},
		{"coding", v1alpha1.AIDialectOpenAI, "POST", chatPath, "", "gzip", "header.content-encoding"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := Input{Method: c.method, Path: c.path, Query: c.query, Header: http.Header{}, Body: []byte(`{`)}
			if c.coding != "" {
				in.Header.Set("Content-Encoding", c.coding)
			}
			_, err := Decode(c.dialect, in, Options{})
			checkRefusal(t, err, c.field)
		})
	}
}

// TestDecodeFacadeRefuses: the façade has the operations of openai and no
// other.
func TestDecodeFacadeRefuses(t *testing.T) {
	for _, path := range []string{messagesPath, geminiPath, "/v1/files", responsesPath + "/resp_1"} {
		_, err := DecodeFacade(Input{Method: "POST", Path: path, Body: []byte(`{"model":"m"}`)}, Options{})
		checkRefusal(t, err, "path")
	}
	r, err := DecodeFacade(Input{Method: "GET", Path: "/v1/models"}, Options{})
	if err != nil || r.Operation != OpModels || !r.Facade {
		t.Errorf("the model list is %+v, %v", r, err)
	}
	// The Node answers the list itself, and whole.
	for _, query := range []string{"limit=5", "beta=true", "lifecycle[]=active", "provider=a", "model=a"} {
		_, err = DecodeFacade(Input{Method: "GET", Path: "/v1/models", Query: query}, Options{})
		checkRefusal(t, err, "query")
	}
}

// texts returns what the texts of r read as.
func texts(r *Request) []string {
	var out []string
	for _, t := range r.Texts {
		out = append(out, string(r.TextBytes(nil, t)))
	}
	return out
}

// TestDecodeSeesText: places where a text has a neighbor that decides how
// the field is read.
func TestDecodeSeesText(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
	}{
		{"partialArgs beside args", v1alpha1.AIDialectGemini, geminiPath, `{"contents":[{"parts":[{"functionCall":{"name":"f","args":{},"partialArgs":[{"jsonPath":"$.a","stringValue":"a secret"}]}}]}]}`},
		{"partialArgs beside null args", v1alpha1.AIDialectGemini, geminiPath, `{"contents":[{"parts":[{"functionCall":{"name":"f","args":null,"partial_args":[{"jsonPath":"$.a","stringValue":"a secret"}]}}]}]}`},
		{"args beside partialArgs", v1alpha1.AIDialectGemini, geminiPath, `{"contents":[{"parts":[{"functionCall":{"name":"f","args":{"a":"a secret"},"partialArgs":[]}}]}]}`},
		{"text in a config of a Bedrock model", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"textGenerationConfig":{"maxTokenCount":5,"stopSequences":["a secret"]}}}`},
		{"text in an inferenceConfig of a Bedrock model", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"inferenceConfig":{"system":"a secret"}}}`},
		{"a system prompt for a Bedrock model", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"system":"a secret"}}`},
		{"a tool added by an item", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"additional_tools","tools":[{"type":"function","name":"f","description":"a secret"}]}]}`},
		{"a tool added by an update", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"configuration_update","tools":{"replace":[{"definition":{"type":"function","name":"f","description":"a secret"}}]}}]}`},
		{"a tool added by a system message", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"f","description":"a secret"}}}]}]}`},
		{"the ID of an inline item", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"function_call","id":"a secret","call_id":"c","name":"f","arguments":"{}"}]}`},
		{"a role", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","messages":[{"role":"a secret","content":""}]}`},
		{"a marker", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","cache_control":{"type":"ephemeral","note":"a secret"}}`},
		{"a token of a log probability", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"x","logprobs":[{"token":"a secret","logprob":-1}]}]}]}`},
		{"a setting", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","reasoning_effort":"a secret"}`},
		{"a list of settings", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","modalities":["text","a secret"]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(texts(r), "a secret") {
				t.Errorf("the texts are %q", texts(r))
			}
		})
	}
}

// TestDecodeSeesReasoning: what an item or a part of reasoning says is reasoning, in the
// list that the API defines for it and in a string that stands there instead.
func TestDecodeSeesReasoning(t *testing.T) {
	const thought = "a thought"
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		typ     string
		body    string
		list    string
	}{
		{
			"the text of an item", v1alpha1.AIDialectOpenAI, responsesPath, "reasoning",
			`{"model":"m","input":[{"type":"reasoning","content":%s},{"role":"user","content":"Well?"}]}`, `[{"type":"reasoning_text","text":"a thought"}]`,
		},
		{
			"the summary of an item", v1alpha1.AIDialectOpenAI, responsesPath, "reasoning",
			`{"model":"m","input":[{"type":"reasoning","summary":%s},{"role":"user","content":"Well?"}]}`, `[{"type":"summary_text","text":"a thought"}]`,
		},
		{
			"a part of a message", v1alpha1.AIDialectMistral, chatPath, "thinking",
			`{"model":"m","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":%s},{"type":"text","text":"Well."}]}]}`, `[{"type":"text","text":"a thought"}]`,
		},
	} {
		for _, value := range []string{c.list, `"` + thought + `"`} {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: fmt.Appendf(nil, c.body, value)}, Options{})
			if err != nil {
				t.Fatalf("%s, %s: %v", c.name, value, err)
			}
			if !slices.Contains(texts(r), thought) {
				t.Errorf("%s, %s: the texts are %q", c.name, value, texts(r))
			}
			for _, s := range r.Texts {
				text, p, want := string(r.TextBytes(nil, s)), r.Parts[s.Part], KindText
				if text == thought {
					want = KindReasoning
				}
				if p.Kind != want || want == KindReasoning && (p.Type != c.typ || p.Role != RoleAssistant) {
					t.Errorf("%s, %s: %q is %v of the type %q and the role %v, want %v", c.name, value, text, p.Kind, p.Type, p.Role, want)
				}
			}
		}
	}
}

// TestDecodeToolsOfAConversation: a tool that a request adds in the middle
// of a conversation is a tool like those of its tools field.
func TestDecodeToolsOfAConversation(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		server  []string
	}{
		{"Responses item", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"additional_tools","tools":[{"type":"web_search"},{"type":"function","name":"f"}]}]}`, []string{"web_search"}},
		{"Responses update", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"configuration_update","tools":{"add":[{"definition":{"type":"mcp","server_url":"x"}}]}}]}`, []string{"mcp"}},
		{"Responses list of an MCP server", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","input":[{"type":"mcp_list_tools","tools":[{"name":"send"}]}]}`, nil},
		{"Anthropic addition", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"type":"code_execution_20260120","name":"code_execution"}}}]}]}`, []string{"code_execution_20260120"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.ServerTools(); !slices.Equal(got, c.server) {
				t.Errorf("the server tools are %q, want %q", got, c.server)
			}
		})
	}
}
