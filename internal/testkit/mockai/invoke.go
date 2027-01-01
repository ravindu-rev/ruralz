// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// InvokeModel of bedrock for a Claude model: the body and the message of
// https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html
// with the header fields of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html
// and, for a stream, of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModelWithResponseStream.html,
// whose events are those of anthropic, each in a chunk of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_PayloadPart.html

// invokeField is what the names of the header fields of InvokeModel start with.
const invokeField = "X-Amzn-Bedrock-"

// The header fields, as http.Header has their names.
const (
	fieldAccept    = invokeField + "Accept"
	fieldTrace     = invokeField + "Trace"
	fieldGuardrail = invokeField + "Guardrailidentifier"
	fieldRelease   = invokeField + "Guardrailversion"
	fieldLatency   = invokeField + "Performanceconfig-Latency"
	fieldTier      = invokeField + "Service-Tier"
	fieldLabels    = invokeField + "Request-Metadata"
	fieldProject   = invokeField + "Projectidentifier"
	// fieldContent is one of an answer: the type of what a stream holds.
	fieldContent = invokeField + "Content-Type"
	// The others of an answer are the counts of a document and the time that the model took.
	fieldInput      = invokeField + "Input-Token-Count"
	fieldOutput     = invokeField + "Output-Token-Count"
	fieldCacheRead  = invokeField + "Cache-Read-Input-Token-Count"
	fieldCacheWrite = invokeField + "Cache-Write-Input-Token-Count"
	fieldTook       = invokeField + "Invocation-Latency"
)

// invoked is what a call of bedrock asks for beside the answer, one of InvokeModel in its
// header and one of Converse in its body.
type invoked struct {
	// guardrail is the one that the call names, and traced asks for its trace.
	guardrail string
	traced    bool
	// served are the latency and the tier of InvokeModel, which the answer repeats.
	served http.Header
}

// guard notes the guardrail of the call and whether it asks for its trace. One without its
// version is an error of InvokeModel, and a version alone is what is left of a call that has
// lost its guardrail. The mock takes neither of any operation.
func (v *invoked) guard(id, version string, traced bool) *refusal {
	if (id == "") != (version == "") {
		return refuse(Invalid, "a guardrail is named by an identifier and a version")
	}
	v.guardrail, v.traced = id, id != "" && traced
	return nil
}

// oneOf returns a rule that takes values alone.
func oneOf(values ...string) func(string) bool {
	return func(v string) bool { return slices.Contains(values, v) }
}

// guardrailNames returns the rules for the identifier of a guardrail, its ID or its ARN, and
// for its version.
func guardrailNames() (identifier, version func(string) bool) {
	return regexp.MustCompile(`^([a-z0-9]+|arn:aws(-[^:]+)?:bedrock:[a-z0-9-]{1,20}:[0-9]{12}:guardrail/[a-z0-9]+)?$`).MatchString,
		regexp.MustCompile(`^([1-9][0-9]{0,7}|DRAFT)?$`).MatchString
}

// invokeFields returns which values each header field of InvokeModel takes.
func invokeFields() map[string]func(string) bool {
	identifier, version := guardrailNames()
	return map[string]func(string) bool{
		fieldAccept:    oneOf("application/json", "application/*", "*/*"),
		fieldTrace:     oneOf("ENABLED", "DISABLED", "ENABLED_FULL"),
		fieldGuardrail: identifier,
		fieldRelease:   version,
		fieldLatency:   oneOf("standard", "optimized"),
		fieldTier:      oneOf("priority", "default", "flex", "reserved"),
		fieldLabels: func(v string) bool {
			// https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-request-metadata.html
			var labels map[string]string
			return json.Unmarshal([]byte(v), &labels) == nil && labels != nil && len(labels) <= 16
		},
		fieldProject: func(v string) bool { return v != "" },
	}
}

// readInvokeHeader reads the header fields of InvokeModel. A call of another operation
// has none of them, and with one that no operation knows the call would not get what it
// asks for.
func (q *request) readInvokeHeader(h http.Header) *refusal {
	fields := invokeFields()
	for _, name := range slices.Sorted(maps.Keys(h)) {
		if !strings.HasPrefix(name, invokeField) {
			continue
		}
		takes, known := fields[name]
		switch {
		case !known || q.wire != wireInvoke:
			return refuse(Invalid, "%s: the operation has no such header field", name)
		case len(h[name]) != 1 || !takes(h[name][0]):
			return refuse(Invalid, "%s: the field does not take %q", name, h[name])
		}
	}
	q.served = http.Header{}
	for _, name := range []string{fieldLatency, fieldTier} {
		if v := h.Get(name); v != "" {
			q.served.Set(name, v)
		}
	}
	return q.guard(h.Get(fieldGuardrail), h.Get(fieldRelease), strings.HasPrefix(h.Get(fieldTrace), "ENABLED"))
}

// readInvoke reads what the body of InvokeModel has in another way than that of
// anthropic. Its schema is closed, so what the path says has no place in it.
func (q *request) readInvoke(doc map[string]any) *refusal {
	if version, _ := get[string](doc, "anthropic_version"); version == "" {
		return refuse(Invalid, "anthropic_version: Field required")
	}
	for _, name := range []string{"model", "stream"} {
		if _, sent := doc[name]; sent {
			return refuse(Invalid, "%s: Extra inputs are not permitted", name)
		}
	}
	if !strings.Contains(q.model, "anthropic.claude") && !strings.HasPrefix(q.model, "arn:") {
		return refuse(Invalid, "Malformed input request: extraneous key [anthropic_version] is not permitted for %q", q.model)
	}
	if _, sent := doc["amazon-bedrock-guardrailConfig"]; sent && q.guardrail == "" {
		return refuse(Invalid, "amazon-bedrock-guardrailConfig: the call names no guardrail")
	}
	return nil
}

// claudeName returns the name under which anthropic knows a model of bedrock, which is
// the one in its answers. An ARN does not say it.
func claudeName(model string) string {
	_, name, ok := strings.Cut(model, "anthropic.")
	if !ok {
		return "claude-mock"
	}
	name, _, _ = strings.Cut(name, "-v1")
	return name
}

// messagesEvent frames the event o of a message, which kind names: for bedrock with what
// it adds, in a chunk. Every event has the action of a guardrail, and the last one its
// final action, its trace and the metrics of the call.
func (e *encoder) messagesEvent(kind string, o object) []byte {
	if e.q.wire != wireInvoke {
		return e.sse(kind, o)
	}
	last := kind == "message_stop"
	o = append(o, e.guarded(last)...)
	if last {
		o = append(o, member{"amazon-bedrock-invocationMetrics", object{
			{"inputTokenCount", e.use.Input},
			{"outputTokenCount", e.use.Output},
			{"invocationLatency", latencyMs},
			{"firstByteLatency", latencyMs},
			{"cacheReadInputTokenCount", e.use.CacheRead},
			{"cacheWriteInputTokenCount", e.use.CacheWrite + e.use.ExtendedCacheWrite},
		}})
	}
	return e.chunk(o)
}

// counted returns the header fields in which bedrock repeats the usage of a document of
// InvokeModel. Its reference does not list them, but clients read them, such as
// https://github.com/langchain-ai/langchain-aws/blob/main/libs/aws/langchain_aws/llms/bedrock.py
func (e *encoder) counted() http.Header {
	h := http.Header{fieldTook: {strconv.Itoa(latencyMs)}}
	if e.reported() {
		for name, n := range map[string]int64{
			fieldInput: e.use.Input, fieldOutput: e.use.Output,
			fieldCacheRead: e.use.CacheRead, fieldCacheWrite: e.use.CacheWrite + e.use.ExtendedCacheWrite,
		} {
			h.Set(name, strconv.FormatInt(n, 10))
		}
	}
	return h
}

// chunk frames o as a chunk: its JSON text in base64, and padding that hides how long
// that is.
func (e *encoder) chunk(o object) []byte {
	const padding = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	text := e.json(o)
	return eventOf("chunk", e.json(object{
		{"bytes", base64.StdEncoding.EncodeToString(text)}, {"p", padding[:1+len(text)%len(padding)]},
	}))
}

// guarded returns what bedrock says of a guardrail beside a message or an event of one,
// last if nothing follows
// (https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-test.html): nothing
// where the call names none, unless one of the account itself has ended the answer. The
// trace repeats what the model wrote.
func (e *encoder) guarded(last bool) object {
	if e.q.wire != wireInvoke {
		return nil
	}
	action := "NONE"
	if last && e.a.Stop == StopGuardrail {
		action = "INTERVENED"
	}
	return object{
		{"amazon-bedrock-guardrailAction", where(e.q.guardrail != "" || action != "NONE", action)},
		{"amazon-bedrock-trace", where(last && e.q.traced, object{{"guardrail", object{
			{"modelOutput", []string{strings.Join(e.a.Text, "")}},
			{"input", object{{e.q.guardrail, assessment()}}},
			{"outputs", []object{{{e.q.guardrail, assessment()}}}},
		}}})},
	}
}

// assessment is what a trace says of one run of a guardrail.
func assessment() object {
	return object{{"invocationMetrics", object{{"guardrailProcessingLatency", latencyMs}}}}
}
