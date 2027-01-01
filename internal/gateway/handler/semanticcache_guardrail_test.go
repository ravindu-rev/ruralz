// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// guardedBy are the documents of a Route like that of cached with an ai.guardrail Policy in
// front of the cache, which looks for the word nightjar in what the model writes.
func (n *semanticNode) guardedBy(surface v1alpha1.AISurface, action v1alpha1.GuardrailAction, streaming v1alpha1.GuardrailStreaming) []string {
	return append(n.cached(surface, "", []string{"guard"}, "account"),
		document("Policy", "guard", fmt.Sprintf("{type: ai.guardrail, config: {action: %s, streaming: %s, detectors: [{name: words, denyList: [nightjar]}]}}", action, streaming)))
}

// writes starts the account of a, whose model answers with the pieces of a text.
func (n *semanticNode) writes(t *testing.T, a clientAPI, pieces ...string) *mockai.Server {
	t.Helper()
	account := n.provider("account", a.provider, "")
	if err := account.SetAnswer(mockai.Generate, mockai.Answer{Text: pieces}); err != nil {
		t.Fatal(err)
	}
	return account
}

// eachGuardedAnswer runs f for a document and for a stream under each config.streaming of
// ai.guardrail.
func eachGuardedAnswer(t *testing.T, f func(t *testing.T, stream bool, streaming v1alpha1.GuardrailStreaming)) {
	t.Helper()
	for _, stream := range []bool{false, true} {
		for _, streaming := range []v1alpha1.GuardrailStreaming{v1alpha1.GuardrailStreamingIncremental, v1alpha1.GuardrailStreamingBuffer} {
			t.Run(fmt.Sprintf("stream %t, streaming %s", stream, streaming), func(t *testing.T) { f(t, stream, streaming) })
		}
	}
}

// TestSemanticCacheGuardrailPolicy: ai.guardrail on a Route with ai.semantic-cache. An answer
// that it blocks is not stored, one that it redacts is stored as the client got it, and it
// reads what the cache answers with as it reads an answer of the model: whole, before the
// client has any of it.
func TestSemanticCacheGuardrailPolicy(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		t.Run("an answer that is blocked", func(t *testing.T) {
			eachGuardedAnswer(t, func(t *testing.T, stream bool, streaming v1alpha1.GuardrailStreaming) {
				n := newSemanticNode(t)
				account := n.writes(t, a, "The project is called night", "jar.")
				n.serve(n.guardedBy(a.surface, v1alpha1.GuardrailActionBlock, streaming)...)
				for i := range 2 {
					res := n.do(a.ask(t.Context(), "acme", "What is it called?", stream))
					if strings.Contains(res.Body.String(), "nightjar") || !strings.Contains(res.Body.String(), "RZ-AI-010") {
						t.Errorf("the client gets %q, want the refusal of the guardrail", res.Body)
					}
					if got, want := n.skipped(), map[string]int64{"blocked": int64(i) + 1}; !maps.Equal(got, want) {
						t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
					}
				}
				if calls := len(account.Calls()); calls != 2 {
					t.Errorf("the provider has got %d calls, want one for each request", calls)
				}
			})
		})
		t.Run("an answer that is redacted", func(t *testing.T) {
			eachGuardedAnswer(t, func(t *testing.T, stream bool, streaming v1alpha1.GuardrailStreaming) {
				n := newSemanticNode(t)
				account := n.writes(t, a, "The project is called night", "jar.")
				n.serve(n.guardedBy(a.surface, v1alpha1.GuardrailActionRedact, streaming)...)
				first := n.do(a.ask(t.Context(), "acme", "What is it called?", stream))
				want := a.said(t, first, stream)
				if text := fmt.Sprint(want); strings.Contains(text, "nightjar") || !strings.Contains(text, "called "+detect.Marker) {
					t.Fatalf("the client gets %s, want the redacted answer", text)
				}
				if entry := string(n.stored().Entry.Completion); strings.Contains(entry, "nightjar") || !strings.Contains(entry, "called "+detect.Marker) {
					t.Errorf("the entry is %s, want the answer as the client got it", entry)
				}
				for _, again := range []bool{false, true} {
					hit := n.do(a.ask(t.Context(), "acme", "What is it called?", again))
					if got := a.said(t, hit, again); !reflect.DeepEqual(got, want) {
						t.Errorf("stream %t: the hit says\n%v\nwant\n%v", again, got, want)
					}
				}
				if calls := len(account.Calls()); calls != 1 {
					t.Errorf("the provider has got %d calls, want the first one alone", calls)
				}
			})
		})
		for _, action := range []v1alpha1.GuardrailAction{v1alpha1.GuardrailActionBlock, v1alpha1.GuardrailActionRedact} {
			t.Run("a hit under "+string(action), func(t *testing.T) {
				eachGuardedAnswer(t, func(t *testing.T, stream bool, streaming v1alpha1.GuardrailStreaming) {
					n := newSemanticNode(t)
					account := n.writes(t, a, "The project is called robin.")
					n.serve(n.guardedBy(a.surface, action, streaming)...)
					if res := n.do(a.ask(t.Context(), "acme", "What is it called?", stream)); res.Code != http.StatusOK {
						t.Fatalf("the first answer is %d %s", res.Code, res.Body)
					}
					// The partition has the guardrails in it, so no entry holds what they would not
					// let through: one that somebody has written into the State Store does.
					changed := *n.stored()
					changed.Entry.Completion = bytes.ReplaceAll(changed.Entry.Completion, []byte("robin"), []byte("nightjar"))
					changed.Received = changed.Received.Add(time.Second)
					w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: &changed}
					if n.store.vectors.Write(t.Context(), []*statestore.Write{w}); !w.Applied {
						t.Fatalf("the changed entry ended as %v: %v", changed.Outcome, w.Err)
					}
					res := n.do(a.ask(t.Context(), "acme", "What is it called?", stream))
					if strings.Contains(res.Body.String(), "nightjar") {
						t.Errorf("the client gets %q, want nothing of what the guardrail looks for", res.Body)
					}
					switch text := res.Body.String(); action {
					case v1alpha1.GuardrailActionBlock:
						wantAnswer(t, res, http.StatusBadRequest, "RZ-AI-010")
					default:
						if res.Code != http.StatusOK || !strings.Contains(fmt.Sprint(a.said(t, res, stream)), "called "+detect.Marker) {
							t.Errorf("the client gets %d %q, want the redacted answer", res.Code, text)
						}
					}
					records := n.alog.Records()
					if last := records[len(records)-1]; last.Cache != "hit" {
						t.Errorf("the access record has the cache result %q, want hit", last.Cache)
					}
					if calls := len(account.Calls()); calls != 1 {
						t.Errorf("the provider has got %d calls, want the first one alone", calls)
					}
				})
			})
		}
	})
}

// TestSemanticCacheArgumentsInPieces: the client of a model that streams the arguments of a
// call in pieces gets those pieces, as ai.guardrail lets them through. The entry has the
// arguments whole, and so does every hit.
func TestSemanticCacheArgumentsInPieces(t *testing.T) {
	apis := clientAPIs()
	a := apis[slices.IndexFunc(apis, func(a clientAPI) bool { return a.name == "gemini" })]
	for _, streaming := range []v1alpha1.GuardrailStreaming{v1alpha1.GuardrailStreamingIncremental, v1alpha1.GuardrailStreamingBuffer} {
		t.Run(string(streaming), func(t *testing.T) {
			n := newSemanticNode(t)
			account := n.provider("account", a.provider, "")
			if err := account.SetAnswer(mockai.Generate, rawAnswer(a.framing, callStream("STOP",
				`{"functionCall":{"name":"f","willContinue":true}}`,
				`{"functionCall":{"partialArgs":[{"jsonPath":"$.list[0].note","stringValue":"It is called night","willContinue":true}],"willContinue":true}}`,
				`{"functionCall":{"partialArgs":[{"jsonPath":"$.list[0].note","stringValue":"jar.","willContinue":true}],"willContinue":true}}`,
				`{"functionCall":{"partialArgs":[{"jsonPath":"$.list[0].note"},{"jsonPath":"$.count","numberValue":2}],"willContinue":true}}`,
				`{"functionCall":{}}`,
			))); err != nil {
				t.Fatal(err)
			}
			n.serve(n.guardedBy(a.surface, v1alpha1.GuardrailActionRedact, streaming)...)
			first := n.do(a.ask(t.Context(), "acme", "What is it called?", true)).Body.String()
			if !strings.Contains(first, "partialArgs") || !strings.Contains(first, detect.Marker) || strings.Contains(first, "jar.") {
				t.Fatalf("the client gets %q, want redacted pieces", first)
			}
			want := `{"functionCall":{"name":"f","args":{"list":[{"note":"It is called ` + detect.Marker + `."}],"count":2}}}`
			if entry := string(n.stored().Entry.Completion); !strings.Contains(entry, want) {
				t.Errorf("the entry is %s, want the call %s", entry, want)
			}
			for _, stream := range []bool{false, true} {
				if hit := n.do(a.ask(t.Context(), "acme", "What is it called?", stream)); hit.Code != http.StatusOK || !strings.Contains(hit.Body.String(), want) {
					t.Errorf("stream %t: the hit is %d %s, want the call %s", stream, hit.Code, hit.Body, want)
				}
			}
			if calls := len(account.Calls()); calls != 1 {
				t.Errorf("the provider has got %d calls, want the first one alone", calls)
			}
		})
	}
}
