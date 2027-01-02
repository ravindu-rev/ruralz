// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The fields of the body that InvokeModel takes for a Claude model: those of Anthropic
// Messages but for model and stream, which the path says, with the version and the betas
// that the API of Anthropic has in its header, and the settings of a guardrail of
// Bedrock
// (https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html,
// https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-tagging.html).
//
// The older body of Text Completions has a text and a cap of its own, and some clients
// send the version with it as well
// (https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-text-completion.html).
const (
	invokeVersion   = "anthropic_version"
	invokeGuardrail = "amazon-bedrock-guardrailConfig"
	invokeOlder     = "prompt max_tokens_to_sample"
	invokeFields    = invokeVersion + " anthropic_beta " + invokeGuardrail + " " + invokeOlder + " " + messagesFields
)

// invoke reads the body of an InvokeModel or InvokeModelWithResponseStream request, which
// is one for a Claude model. Any other model has a body of its own, in which the Node
// knows neither the cap nor the texts. None of them has a version.
func (d *decoder) invoke() {
	if !d.present(d.get(0, invokeVersion)) && !d.draft {
		d.err = refuse(invokeVersion, "is missing, and only the body of a Claude model, which has it, goes with InvokeModel")
		return
	}
	d.r.cap = d.topField("max_tokens")
	for k, v := range d.members(0) {
		switch name := d.name(k, invokeFields); name {
		case invokeVersion:
			if d.string(v) {
				d.setting(v)
			}
		case "anthropic_beta":
			d.converseBetas(d.member(0, k, v), v)
		case invokeGuardrail:
			if d.object(v) {
				d.shape(v, "", "tagSuffix streamProcessingMode")
			}
		case "model":
			d.forbid(v, "is no field of InvokeModel, whose path names the model")
			d.claim(v)
		case "stream":
			d.forbid(v, "is no field of InvokeModel, whose path asks for a stream")
		case "prompt", "max_tokens_to_sample":
			d.forbid(v, "is a field of Text Completions, which the Node does not forward")
		default:
			d.messagesField(name, k, v)
		}
	}
}

// The header fields of InvokeModel, which hold what Converse has in its body
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModelWithResponseStream.html),
// as http.Header has their names.
const (
	invokeHeader    = "X-Amzn-Bedrock-"
	headerAccept    = invokeHeader + "Accept"
	headerTrace     = invokeHeader + "Trace"
	headerGuardrail = invokeHeader + "Guardrailidentifier"
	headerRelease   = invokeHeader + "Guardrailversion"
	headerLatency   = invokeHeader + "Performanceconfig-Latency"
	headerTier      = invokeHeader + "Service-Tier"
	headerLabels    = invokeHeader + "Request-Metadata"
	headerProject   = invokeHeader + "Projectidentifier"
	// headerContent is a field of an answer, the type of what a stream holds.
	headerContent = invokeHeader + "Content-Type"
	// The next ones are of an answer that is a document: the tokens that Bedrock has
	// counted, and how many milliseconds the model took.
	headerInput      = invokeHeader + "Input-Token-Count"
	headerOutput     = invokeHeader + "Output-Token-Count"
	headerCacheRead  = invokeHeader + "Cache-Read-Input-Token-Count"
	headerCacheWrite = invokeHeader + "Cache-Write-Input-Token-Count"
	headerTook       = invokeHeader + "Invocation-Latency"
)

// invokeSettings returns the header fields of InvokeModel that the answer depends on.
func invokeSettings() []string {
	return []string{headerTrace, headerGuardrail, headerRelease, headerLatency, headerTier}
}

// ProviderHeader returns what the function of that name does, and for InvokeModel the
// header fields of that API too, which the decoder has held to its rules. A request in the
// API of OpenAI that names a guardrail has the fields that do so, since no provider gets it
// but one that runs the guardrail (Suits): one of that API in these fields, and one of
// Converse in the body of its Call. To any other request they mean nothing.
func (e Endpoint) ProviderHeader(in http.Header, allowedBetas []string) http.Header {
	out := ProviderHeader(in, allowedBetas)
	var more []string
	switch {
	case e.API == APIInvoke:
		more = append(invokeSettings(), headerAccept, headerLabels)
	case e.namesGuardrail(in):
		more = guardrailFields()
	}
	for _, name := range more {
		if v := in.Values(name); len(v) > 0 {
			out[name] = slices.Clone(v)
		}
	}
	return out
}

// checkInvoke refuses a header field of InvokeModel that asks for what is up to the
// operator, or that a provider would not get as it is
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
func checkInvoke(in http.Header) error {
	for _, name := range slices.Sorted(maps.Keys(in)) {
		rest, ok := strings.CutPrefix(name, invokeHeader)
		if !ok {
			continue
		}
		if why := invokeProblem(name, in); why != "" {
			if !plainWord([]byte(rest)) {
				name = invokeHeader + "*"
			}
			return refuseField(name, why)
		}
	}
	return nil
}

// invokeProblem says what is wrong with the header field name of InvokeModel, or "". An
// empty one asks for nothing.
func invokeProblem(name string, in http.Header) string {
	value := in.Get(name)
	switch name {
	case headerAccept:
		if value != "" && !takesJSON(value) {
			return "asks for an answer format this operation does not have"
		}
	case headerGuardrail:
		// An ID, which is letters and digits, names a guardrail of the operator's account,
		// and an ARN may name one of another account.
		if strings.Trim(value, alphanumeric) != "" {
			return otherAccount
		}
	case headerTrace, headerRelease, headerLatency, headerTier:
		if !plainWord([]byte(value)) {
			return "is no plain word"
		}
	case headerLabels:
		if value != "" && !plainLabels(value) {
			return "is no JSON object of plain words, and no guardrail reads a text in it"
		}
	case headerProject:
		if value != "" {
			return otherProject
		}
	default:
		return "is a field that this API does not forward"
	}
	if len(in[name]) > 1 {
		return "is there more than once"
	}
	return ""
}

// takesJSON reports whether accept, a type or a range of them, takes JSON, in which a
// Claude model answers whatever its client asks for.
func takesJSON(accept string) bool {
	typ, _, _ := strings.Cut(accept, ";")
	return slices.ContainsFunc([]string{"application/json", "application/*", "*/*"}, func(t string) bool {
		return strings.EqualFold(strings.TrimSpace(typ), t)
	})
}

// The bounds of the labels under which Bedrock records a request
// (https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-request-metadata.html).
const (
	maxLabels = 8500
	maxLabel  = 256
)

// plainLabels reports whether value is a JSON object whose names and values are plain
// words. Bedrock writes them into the log of the account, and what stands in a header field
// is no text that a guardrail reads.
func plainLabels(value string) bool {
	if len(value) > maxLabels {
		return false
	}
	s := jsonval.NewScanner([]byte(value), jsonval.ScanOptions{AllowDuplicateNames: true})
	for want := jsonval.KindObjectStart; ; {
		t, err := s.Next()
		if err != nil {
			return errors.Is(err, io.EOF) && want == jsonval.KindInvalid
		}
		switch {
		case t.Kind == jsonval.KindObjectEnd:
			want = jsonval.KindInvalid
		case want == jsonval.KindObjectStart && t.Kind == want:
			want = jsonval.KindName
		case want != jsonval.KindObjectStart && (t.Kind == jsonval.KindName || t.Kind == jsonval.KindString):
			if raw := s.Bytes(t); !madeOf(raw[1:len(raw)-1], wordBytes, 0, maxLabel) {
				return false
			}
		default:
			return false
		}
	}
}

// claude is what the ID of a Claude model has in it, whatever the Region group in front of
// it (https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html).
const claude = "anthropic.claude"

// unnamed are the types of the resources of an account whose ARN does not say which model
// they stand for, and which may be one of Claude
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html).
const unnamed = "application-inference-profile provisioned-model custom-model-deployment prompt-router"

// mayBeClaude reports whether model, an ID or an ARN of Bedrock, stands for a Claude model
// as far as its name tells. The ARN of a resource that does not say its model does, since
// the operator has chosen it and the provider refuses the body of another model. Of the
// other ones no model that an account has imported, and no endpoint of SageMaker, is one,
// and a prompt that Bedrock has in store has messages that the Node does not see
// (https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-management-test.html).
func mayBeClaude(model string) bool {
	if strings.Contains(model, claude) {
		return true
	}
	// arn:partition:service:region:account:type/id
	arn := strings.SplitN(model, ":", 6)
	if len(arn) < 6 || arn[0] != "arn" || arn[2] != "bedrock" {
		return false
	}
	typ, _, _ := strings.Cut(arn[5], "/")
	return has(unnamed, typ)
}

// Suits returns the Refusal of a request that the provider to cannot be asked for with the
// model that it calls so, or nil. The body of InvokeModel is that of one family of models,
// and any other API of a native Route is the same for all models of its provider. A guardrail
// that the client names has to run, which it does at Amazon Bedrock alone: behind the API of
// OpenAI, and on the façade behind Converse too.
func (r *Request) Suits(to *v1alpha1.AIProviderSpec, model string) error {
	switch {
	case r.API == APIInvoke && !mayBeClaude(model):
		return refuse("path", "asks for InvokeModel, which goes with a Claude model alone")
	case !r.guards(to):
		return refuseField(headerGuardrail, "names a guardrail, which runs at Amazon Bedrock alone")
	default:
		return nil
	}
}
