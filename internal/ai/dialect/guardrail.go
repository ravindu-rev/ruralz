// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A client of the API of OpenAI at Amazon Bedrock names a guardrail of the account in the
// header of its request, as one of InvokeModel does
// (https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html,
// https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-mantle.html). The façade
// writes it into the body for Converse. Any other provider answers without it, and says
// nothing of that.

// Guardrail is a guardrail of Bedrock as the header of a request in the API of OpenAI names
// it: its ID, its version, and the word that asks for its trace. What the header does not
// have is "".
type Guardrail struct{ ID, Version, Trace string }

// GuardrailOf returns the guardrail that the header in names, and the zero Guardrail for a
// header without one. Trace asks for nothing by itself.
func GuardrailOf(in http.Header) Guardrail {
	// What a Policy writes may be no UTF-8, and a body has nothing else.
	value := func(name string) string { return strings.ToValidUTF8(in.Get(name), "?") }
	g := Guardrail{ID: value(headerGuardrail), Version: value(headerRelease), Trace: value(headerTrace)}
	if g.ID == "" && g.Version == "" {
		return Guardrail{}
	}
	return g
}

// named reports whether there is a guardrail.
func (g Guardrail) named() bool { return g != Guardrail{} }

// whole refuses an ID without its version, and a version without its ID. The API of OpenAI at
// Bedrock requires both
// (https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html).
func (g Guardrail) whole() error {
	switch {
	case g.ID == "" && g.Version != "":
		return refuseField(headerGuardrail, "is missing beside the version of a guardrail")
	case g.ID != "" && g.Version == "":
		return refuseField(headerRelease, "is missing beside the ID of a guardrail")
	default:
		return nil
	}
}

// guardrailFields returns the header fields that name a guardrail and its version, and that
// ask for its trace.
func guardrailFields() []string { return []string{headerGuardrail, headerRelease, headerTrace} }

// namesGuardrail reports whether the header in of a request to the endpoint names a
// guardrail. Neither a trace nor an empty field does.
func (e Endpoint) namesGuardrail(in http.Header) bool {
	if e.Dialect != v1alpha1.AIDialectOpenAI || e.Operation != OpGenerate {
		return false
	}
	return slices.ContainsFunc([]string{headerGuardrail, headerRelease}, func(name string) bool {
		return strings.Join(in.Values(name), "") != ""
	})
}

// checkGuardrail refuses a guardrail of another account, a field that the provider would not
// get as it is, by the rules of InvokeModel, and a guardrail without its version.
func checkGuardrail(in http.Header) error {
	for _, name := range guardrailFields() {
		if why := invokeProblem(name, in); why != "" {
			return refuseField(name, why)
		}
	}
	return GuardrailOf(in).whole()
}

// refuseField returns the Refusal of the header field with the canonical name.
func refuseField(name, why string) error { return refuse("header."+strings.ToLower(name), why) }

// guards reports whether the provider to runs the guardrail that the request names, if it
// names one: Bedrock does, in the API of OpenAI and, for the façade, in Converse.
func (r *Request) guards(to *v1alpha1.AIProviderSpec) bool {
	return !r.guardrail.named() || provider.RunsGuardrails(to) || r.Facade && to.Dialect == v1alpha1.AIDialectBedrock
}

// traceWords are those with which a header asks for a trace or for none. Converse has the
// same ones in lower case
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailConfiguration.html).
const traceWords = "ENABLED DISABLED ENABLED_FULL"

// converseGuardrail writes the guardrail of the request where Converse reads it. A stream
// gets no streamProcessingMode, for which the header has no field, so Bedrock checks each
// piece of text before it sends that
// (https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-streaming.html).
func (f *form) converseGuardrail(w *writer) {
	g := f.guardrail
	if !g.named() || f.err != nil {
		return
	}
	if f.err = g.whole(); f.err == nil && g.Trace != "" && !has(traceWords, g.Trace) {
		f.err = refuseField(headerTrace, "has no counterpart in dialect "+string(f.to.Dialect))
	}
	if f.err != nil {
		return
	}
	w.field("guardrailConfig").object(func() {
		w.field("guardrailIdentifier").string(g.ID)
		w.field("guardrailVersion").string(g.Version)
		if g.Trace != "" {
			w.field("trace").string(strings.ToLower(g.Trace))
		}
	})
}
