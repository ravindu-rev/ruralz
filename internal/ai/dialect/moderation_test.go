// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestModerationCall: a moderation asks the operation of openai and of mistral for
// all texts in one body, and no other dialect has one.
func TestModerationCall(t *testing.T) {
	texts := [][]byte{[]byte("one"), []byte("a \"b\"\n\u00e9"), nil}
	const want = `{"model":"omni-moderation-latest","input":["one","a \"b\"\n` + "\u00e9" + `",""]}`
	for d, ok := range map[v1alpha1.AIDialect]bool{
		v1alpha1.AIDialectOpenAI: true, v1alpha1.AIDialectMistral: true, v1alpha1.AIDialectAnthropic: false,
		v1alpha1.AIDialectGemini: false, v1alpha1.AIDialectBedrock: false, v1alpha1.AIDialectOllama: false,
	} {
		a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: d}, Model: "omni-moderation-latest", MaxBody: int64(len(want))}
		c, err := ModerationCall(a, slices.Values(texts))
		if !ok {
			if refusal := new(Refusal); !errors.As(err, &refusal) {
				t.Errorf("%s: %v, %v, want a refusal", d, c, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", d, err)
			continue
		}
		if c.Method != http.MethodPost || c.Path != "/v1/moderations" || c.Query != "" || string(c.Body) != want {
			t.Errorf("%s: %s %s?%s %s, want POST /v1/moderations %s", d, c.Method, c.Path, c.Query, c.Body, want)
		}
		if c.Format.texts != len(texts) {
			t.Errorf("%s: a call of %d texts says %d", d, len(texts), c.Format.texts)
		}
		if got := c.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("%s: Content-Type %q", d, got)
		}
		if f := c.Format.Classify(http.StatusTooManyRequests, nil, nil); f == nil || f.Class != FailureRateLimit {
			t.Errorf("%s: a 429 is %+v, want a rate limit", d, f)
		}
		a.MaxBody--
		if _, err := ModerationCall(a, slices.Values(texts)); !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("%s: with one byte less: %v, want %v", d, err, jsonval.ErrTooLarge)
		}
		if refusal := new(Refusal); !errors.As(errorOf(ModerationCall(a, slices.Values([][]byte{[]byte("\xff")}))), &refusal) {
			t.Errorf("%s: a text that is no UTF-8 is no refusal", d)
		}
	}
}

// errorOf returns the error of a call.
func errorOf(_ *Call, err error) error { return err }

// TestFlagged: openai says of each text whether it is flagged, and mistral says it
// of each category.
func TestFlagged(t *testing.T) {
	const openai, mistral = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral
	for _, c := range []struct {
		name, body string
		dialect    v1alpha1.AIDialect
		texts      int
		flagged    bool
		usage      ai.Usage
		state      UsageState
		err        error
	}{
		{"openai, none", `{"id":"m","model":"o","results":[{"flagged":false,"categories":{"hate":false}}]}`, openai, 1, false, ai.Usage{}, UsageNone, nil},
		{"openai, the second", `{"results":[{"flagged":false},{"flagged":true}]}`, openai, 2, true, ai.Usage{}, UsageNone, nil},
		{"openai, a category alone", `{"results":[{"flagged":false,"categories":{"hate":true}}]}`, openai, 1, false, ai.Usage{}, UsageNone, nil},
		{"mistral, none", `{"results":[{"categories":{"pii":false,"law":false},"category_scores":{"pii":0.9}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, nil},
		{"mistral, one of the second", `{"results":[{"categories":{"pii":false}},{"categories":{"pii":false,"law":true}}]}`, mistral, 2, true, ai.Usage{}, UsageNone, nil},
		{"mistral with a usage", `{"results":[{"categories":{"pii":true}}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}`, mistral, 1, true, ai.Usage{Input: 12, Output: 1}, UsageFinal, nil},
		{"no results", `{"results":[]}`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"results that are none", `{"results":{"flagged":false}}`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, two texts with one result", `{"results":[{"flagged":false}]}`, openai, 2, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, two texts with three", `{"results":[{"flagged":false},{"flagged":false},{"flagged":true}]}`, openai, 2, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, a result that says nothing", `{"results":[{"flagged":true},{}]}`, openai, 2, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, a result of null", `{"results":[{"flagged":null}]}`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, a result in a string", `{"results":[{"flagged":"false"}]}`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"openai, a result in a number", `{"results":[{"flagged":0}]}`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, two texts with one result", `{"results":[{"categories":{"pii":false}}]}`, mistral, 2, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, two texts with three", `{"results":[{"categories":{"pii":false}},{"categories":{"pii":false}},{"categories":{"pii":true}}]}`, mistral, 2, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, empty categories", `{"results":[{"flagged":true,"categories":{}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, no categories", `{"results":[{"category_scores":{"pii":0.1}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, a category of null", `{"results":[{"categories":{"pii":false,"law":null,"hate":false}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, a category in a string", `{"results":[{"categories":{"pii":false,"law":"true"}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, a category in a number", `{"results":[{"categories":{"pii":1,"law":false}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"mistral, a broken one beside one that is true", `{"results":[{"categories":{"pii":true,"law":null}}]}`, mistral, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
		{"no JSON", `<html>`, openai, 1, false, ai.Usage{}, UsageNone, ErrMalformed},
	} {
		flagged, u, state, err := Format{Dialect: c.dialect, API: APIChat, texts: c.texts}.Flagged([]byte(c.body), 1<<20, nil)
		if flagged != c.flagged || u != c.usage || state != c.state || !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
			t.Errorf("%s: Flagged = %t, %+v, %d, %v, want %t, %+v, %d, %v", c.name, flagged, u, state, err, c.flagged, c.usage, c.state, c.err)
		}
	}
	large := []byte(`{"results":[` + strings.Repeat(`{"flagged":false},`, 1000) + `{"flagged":false}]}`)
	if _, _, _, err := (Format{Dialect: openai, API: APIChat, texts: 1001}).Flagged(large, 1<<10, nil); !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("an answer over its bound: %v, want %v", err, jsonval.ErrTooLarge)
	}
}
