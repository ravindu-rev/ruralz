// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
)

// modelAPI is an API of the OpenAI surface in which a client asks a model for an answer.
type modelAPI struct {
	name, path string
	// question are the members of a request that ask it.
	question string
	// answer is the member of a document that has the answer, says where its text stands, and
	// last how its stream ends.
	answer, says, last string
}

// modelAPIs returns Chat Completions and the Responses API.
func modelAPIs() []modelAPI {
	return []modelAPI{
		{"Chat Completions", "/v1/chat/completions", `"messages":[{"role":"user","content":"Say hello."}]`, "choices", "choices[0].message.content", "\ndata: [DONE]\n\n"},
		{"Responses", "/v1/responses", `"input":"Say hello."`, "output", "output[0].content[0].text", "\nevent: response.completed\n"},
	}
}

// eachModelAPI runs f for each of the modelAPIs.
func eachModelAPI(t *testing.T, f func(t *testing.T, a modelAPI)) {
	t.Helper()
	for _, a := range modelAPIs() {
		t.Run(a.name, func(t *testing.T) { f(t, a) })
	}
}

// asking is a body for model, or for none that is named with "", with more members.
func (a modelAPI) asking(model, more string) string {
	if model != "" {
		model = `"model":"` + model + `",`
	}
	return "{" + model + a.question + member(more) + "}"
}

// request is a request with the body.
func (a modelAPI) request(n *modelNode, body string) *http.Request {
	r := n.chatRequest(body)
	r.URL.Path = a.path
	return r
}

// over reports whether a stream has come to the end of its answer.
func (a modelAPI) over(got string) bool { return strings.Contains(got, a.last) }

// TestBudgetOfResponsesSteps: an ai.token-budget reserves for the steps of an aggregate that
// ask in the Responses API as it does for those of Chat Completions: once for both, before a
// provider hears of either, what each may take of the input and of its own cap, and it is
// settled at what both have used.
func TestBudgetOfResponsesSteps(t *testing.T) {
	a := modelAPIs()[1]
	n, store := newBudgetedModelNode(t, "us-east-1")
	docs, gate := comparing(n), mockai.NewGate()
	defer gate.Open()
	for name, used := range map[string]ai.Usage{"one": {Input: 11, Output: 3}, "two": {Input: 20, Output: 5}} {
		if err := n.mocks[name].SetAnswer(mockai.Generate, mockai.Answer{Text: []string{"From " + name + "."}, Usage: &used, Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}); err != nil {
			t.Fatal(err)
		}
	}
	books := &judge{}
	n.scripts["books"] = books
	n.serve(append(docs, budgetPolicy("budget", "10000", "1"), stepRoute("POST", "aggregate", "policies: [{name: books}, {name: budget}]",
		modelStep("first", "quick", a.path, "group: first"), modelStep("second", "deep", a.path, "group: second")))...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer gate.Open()
		if err := gate.Wait(t.Context(), 2); err != nil {
			t.Error(err)
		}
		// The text is 3 tokens, and the other 10 bytes are a third of one each, so 7 tokens, or
		// 13 for deep, which counts twice as many by the ratio of its provider. To that come the
		// caps of 30 and 40, all at the prices of the dearer candidate.
		want := spending{7 + 30 + 13 + 40, 7*2 + 30*8 + 13*3 + 40*15}
		if got := store.spent(t, "budget"); got != want {
			t.Errorf("the budget holds %+v while the providers answer, want %+v", got, want)
		}
	}()
	res := n.do(a.request(n, a.asking("", "")))
	<-done
	if first, second := contentOf(t, res.Body.Bytes(), "first"), contentOf(t, res.Body.Bytes(), "second"); res.Code != http.StatusOK || first != "From one." || second != "From two." {
		t.Errorf("%d %s, want the merged answers of both", res.Code, res.Body)
	}
	if got, want := attemptsOf(books.records), []string{"first: one reported", "second: two reported"}; !slices.Equal(got, want) {
		t.Errorf("the attempts are %q, want %q", got, want)
	}
	store.settle(t, 1)
	if got, want := store.spent(t, "budget"), (spending{11 + 3 + 20 + 5, 11 + 3*4 + 20*3 + 5*15}); got != want {
		t.Errorf("the request is charged %+v, want %+v", got, want)
	}
	if got := store.trips.Load(); got != 1 {
		t.Errorf("%d round trips, want one for both steps", got)
	}
}
