// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"fmt"
	"iter"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// moderationsPath is the operation that a moderation detector calls, in both
// dialects that have it.
const moderationsPath = "/v1/moderations"

// ModerationCall returns the call that asks the moderation model of a what it
// makes of texts, all in one request, which has the content of each as a string.
// Texts yields UTF-8, and the same both times that it is asked. Format.Flagged
// reads the answer. The error is a Refusal for a dialect without moderation and
// for a text that is no UTF-8, and a SizeError as that of Request.Call is.
// Beside the body, which takes its own length at once, a call takes a few KiB.
func ModerationCall(a Attempt, texts iter.Seq[[]byte]) (*Call, error) {
	d := a.Provider.Dialect
	if !provider.Moderates(d) {
		return nil, refuse("", fmt.Sprintf("a provider of the dialect %s has no moderation", d))
	}
	sent := 0
	body, err := written(nil, a.MaxBody, func(w *writer) {
		sent = 0
		w.object(func() {
			w.field("model").string(a.Model)
			w.field("input").array(func() {
				for text := range texts {
					if w.inner(text); w.err != nil {
						return
					}
					sent++
				}
			})
		})
	})
	switch {
	case errors.Is(err, jsonval.ErrTooLarge):
		return nil, err
	case err != nil:
		return nil, refuseEdit(err)
	}
	to := Endpoint{Dialect: d, API: APIChat}
	return &Call{
		Method: http.MethodPost, Path: moderationsPath, Header: translatedHeader(to, http.Header{}, nil), Body: body,
		Format: Format{Dialect: d, API: APIChat, model: a.Model, texts: sent},
	}, nil
}

// Flagged reads body, the answer to a ModerationCall in the format f, that of the
// Call, and reports whether the provider objects to any of the texts: whether
// openai says so of one
// (https://github.com/openai/openai-python/blob/main/src/openai/types/moderation.py),
// and whether any category of mistral is true
// (https://docs.mistral.ai/openapi.yaml). The usage is what the provider says the
// call has used, if it does. Beside the body it takes no more than maxCost bytes,
// some 16 for each value of it.
//
// The error matches jsonval.ErrTooLarge, or ErrMalformed for an answer that does
// not say it of each text that the call has sent: no text passes that nobody has
// judged.
func (f Format) Flagged(body []byte, maxCost int64) (flagged bool, u ai.Usage, state UsageState, err error) {
	var x jsonval.Index
	b := &budget{max: maxCost}
	if _, err = openText(&x, body, b); err != nil {
		return false, ai.Usage{}, UsageNone, err
	}
	results := x.Get(0, "results")
	if x.Kind(results) != jsonval.KindArrayStart || x.Len(results) != f.texts {
		return false, ai.Usage{}, UsageNone, fmt.Errorf("%w: a moderation of %d texts without as many results", ErrMalformed, f.texts)
	}
	for _, r := range x.Elements(results) {
		one, ok := flags(&x, r, f.Dialect)
		if !ok {
			return false, ai.Usage{}, UsageNone, fmt.Errorf("%w: a result of a moderation that says nothing", ErrMalformed)
		}
		flagged = flagged || one
	}
	u, state = moderationUsage(&x)
	return flagged, u, state, nil
}

// flags returns what the result at r says of its text, and whether it says it:
// everything in it that has to be true or false is one of these.
func flags(x *jsonval.Index, r jsonval.Pos, d v1alpha1.AIDialect) (flagged, ok bool) {
	if d == v1alpha1.AIDialectOpenAI {
		return decided(x, x.Get(r, "flagged"))
	}
	categories := x.Get(r, "categories")
	if x.Kind(categories) != jsonval.KindObjectStart || x.Len(categories) == 0 {
		return false, false
	}
	for _, v := range x.Members(categories) {
		one, ok := decided(x, v)
		if !ok {
			return false, false
		}
		flagged = flagged || one
	}
	return flagged, true
}

// decided returns the boolean at p, and whether there is one.
func decided(x *jsonval.Index, p jsonval.Pos) (v, ok bool) {
	k := x.Kind(p)
	return k == jsonval.KindTrue, k == jsonval.KindTrue || k == jsonval.KindFalse
}

// moderationUsage returns the usage of the answer in x, which has the members of
// that of a chat.
func moderationUsage(x *jsonval.Index) (ai.Usage, UsageState) {
	in, ok := x.Int(x.Get(0, "usage", "prompt_tokens"))
	if !ok || in < 0 {
		return ai.Usage{}, UsageNone
	}
	out, _ := x.Int(x.Get(0, "usage", "completion_tokens"))
	return ai.Usage{Input: in, Output: max(out, 0)}, UsageFinal
}
