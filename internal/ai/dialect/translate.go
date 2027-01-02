// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// anthropicVersion is the version of its API that the façade speaks with
// anthropic. The later 2026-10-21 takes no sampling parameters
// (https://platform.claude.com/docs/en/api/versioning).
const anthropicVersion = "2023-06-01"

// translate returns the call that asks the provider of a in its own format
// for what the client has asked the façade for
// (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade"). The
// error is a Refusal that names the field for which the dialect has no
// counterpart, or matches jsonval.ErrTooLarge.
//
// The body is read once more for every attempt, and nothing of it is kept from
// one to the next. What that takes is in Request.CallCost.
func (r *Request) translate(header http.Header, a Attempt) (*Call, error) {
	to := translated(Endpoint{Dialect: a.Provider.Dialect, Operation: r.Operation, Stream: r.Stream})
	c := &Call{Method: to.Method(), Header: translatedHeader(to, header, a.Provider.AllowedBetas)}
	c.Format = Format{
		Dialect: to.Dialect, API: to.API, Operation: to.Operation, Stream: to.Stream,
		HideUsage: r.API == APIChat && r.Stream && !r.IncludeUsage, client: r.API, model: a.Model,
	}
	var err error
	switch r.Operation {
	case OpModels:
		err = listModels(to, c)
	case OpEmbed:
		err = r.translateEmbeddings(to, a, c)
	default:
		err = r.translateBody(to, a, c)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// translated returns to with the API of its dialect that the façade speaks.
func translated(to Endpoint) Endpoint {
	switch to.Dialect {
	case v1alpha1.AIDialectAnthropic:
		to.API = APIMessages
	case v1alpha1.AIDialectGemini:
		to.API = APIGemini
	case v1alpha1.AIDialectBedrock:
		to.API = APIConverse
	default:
		// Mistral and Ollama have a surface in the format of OpenAI.
		to.API = APIChat
	}
	return to
}

// translateBody writes the body of a request to a model, of Chat Completions or of
// Responses, for the operation to.
func (r *Request) translateBody(to Endpoint, a Attempt, c *Call) error {
	f, err := newForm(r, to, a)
	if err != nil {
		return err
	}
	if f.read(r.size); f.err != nil {
		return f.err
	}
	if c.Body, err = a.body(f.write); err != nil {
		return err
	}
	c.Path, c.DroppedMarkers = to.Path(a.Model), f.dropped()
	c.Format.legacy = f.legacy
	if r.API == APIResponses {
		if c.Echo, err = f.echoed(a); err != nil {
			return err
		}
		c.Format.reasons, c.Format.summary, c.Format.logprobs = f.reasons(), f.summary != 0, f.logprobs
		c.Format.maker, c.Format.state = f.maker, f.state
	}
	switch {
	case to.API == APIGemini && to.Stream:
		c.Query = "alt=sse"
	case to.API == APIConverse:
		c.InBody = guardrailFields()
	}
	return nil
}

// write writes the body of the request in the format of the dialect. It is
// called twice, as written does it.
func (f *form) write(w *writer) {
	f.kept = 0
	switch f.to.API {
	case APIMessages:
		f.messagesRequest(w)
	case APIGemini:
		f.geminiRequest(w)
	case APIConverse:
		f.converseRequest(w)
	default:
		f.chatRequest(w)
	}
	if f.checked = true; f.err != nil {
		w.err = f.err
	}
}

// translatedHeader returns the header fields of a call that the façade writes
// itself. Of the client's own it takes the betas of Anthropic that the
// operator allows.
func translatedHeader(to Endpoint, in http.Header, allowedBetas []string) http.Header {
	out := http.Header{}
	accept := "application/json"
	switch {
	case !to.Stream:
	case to.API == APIConverse:
		accept = eventstream.ContentType
	default:
		accept = FramingSSE.String()
	}
	out.Set("Accept", accept)
	if to.Operation != OpModels {
		out.Set("Content-Type", "application/json")
	}
	if to.API == APIMessages {
		out.Set("Anthropic-Version", anthropicVersion)
		if betas := ProviderHeader(in, allowedBetas).Values("Anthropic-Beta"); len(betas) > 0 {
			out.Set("Anthropic-Beta", strings.Join(betas, ","))
		}
	}
	return out
}
