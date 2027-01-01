// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A client of the API of OpenAI at Amazon Bedrock names a guardrail of the account in the
// header of its request, as one of InvokeModel does
// (https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html,
// https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-mantle.html). Any other
// provider of that API answers without it, and says nothing of that.

// guardrailFields returns the header fields that name a guardrail and its version, and that
// ask for its trace.
func guardrailFields() []string { return []string{headerGuardrail, headerRelease, headerTrace} }

// namesGuardrail reports whether the header in of a request to the endpoint names a
// guardrail. Trace asks for nothing by itself, and neither does an empty field.
func (e Endpoint) namesGuardrail(in http.Header) bool {
	if e.Dialect != v1alpha1.AIDialectOpenAI || e.Operation != OpGenerate {
		return false
	}
	return slices.ContainsFunc([]string{headerGuardrail, headerRelease}, func(name string) bool {
		return strings.Join(in.Values(name), "") != ""
	})
}

// checkGuardrail refuses a guardrail of another account, and a field that the provider would
// not get as it is, by the rules of InvokeModel.
func checkGuardrail(in http.Header) error {
	for _, name := range guardrailFields() {
		if why := invokeProblem(name, in); why != "" {
			return refuse("header."+strings.ToLower(name), why)
		}
	}
	return nil
}
