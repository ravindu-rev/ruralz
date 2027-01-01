// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestModelStreamEnds: whatever ends the stream of an AI Route, the call of its provider
// ends with it, and its attempt is settled when the onLog Policies read what the request has
// cost (docs/architecture/06-ai-llm-gateway.md "Settlement"). A client that can still be
// told gets the reason in one more event, as its API has errors, and the access record has
// it. A Drain lets a completion come to its end, until its deadline
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Long-lived WebSocket and SSE
// connections").
func TestModelStreamEnds(t *testing.T) {
	words := append([]string{"hello"}, slices.Repeat([]string{" hello"}, 60)...)
	held := func(gate *mockai.Gate, fault *mockai.Fault) mockai.Answer {
		return mockai.Answer{Text: []string{"hello", " again"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}, Fault: fault}
	}
	for _, tt := range []struct {
		name string
		// answer is that of the provider, which waits for gate behind its first word.
		answer func(gate *mockai.Gate) mockai.Answer
		// chunk is what a Policy says of an event of the stream, nil without one.
		chunk func(c filter.Chunk) filter.Result
		// end ends the stream once the client has the first word.
		end     func(n *modelNode, s *snapshot.Snapshot, gate *mockai.Gate, leave context.CancelFunc)
		code    string
		settled usage.Settlement
		outcome mockai.Outcome
		// cut is set where the client is told nothing: its response just stops.
		cut bool
	}{
		{
			name: "the answer", end: func(_ *modelNode, _ *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) { gate.Open() },
			settled: usage.SettlementReported, outcome: mockai.Finished,
		},
		{
			name: "a provider that breaks off",
			answer: func(gate *mockai.Gate) mockai.Answer {
				return held(gate, &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut})
			},
			end:  func(_ *modelNode, _ *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) { gate.Open() },
			code: "RZ-AI-009", settled: usage.SettlementInterrupted, outcome: mockai.Faulted,
		},
		{
			name: "a provider that reports an error",
			answer: func(gate *mockai.Gate) mockai.Answer {
				return held(gate, &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Report, Failure: mockai.Overloaded})
			},
			end:  func(_ *modelNode, _ *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) { gate.Open() },
			code: "RZ-AI-009", settled: usage.SettlementInterrupted, outcome: mockai.Faulted,
		},
		{
			name: "a provider that writes past the cap",
			answer: func(gate *mockai.Gate) mockai.Answer {
				return mockai.Answer{Text: words, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}, {At: mockai.AfterPiece(50), Gate: mockai.NewGate()}}}
			},
			end:  func(_ *modelNode, _ *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) { gate.Open() },
			code: "RZ-AI-008", settled: usage.SettlementInterrupted, outcome: mockai.Abandoned,
		},
		{
			name: "a Policy that ends it",
			answer: func(gate *mockai.Gate) mockai.Answer {
				return mockai.Answer{Text: []string{"hello", " again", " more"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}, {At: mockai.AfterPiece(2), Gate: mockai.NewGate()}}}
			},
			chunk: func(c filter.Chunk) filter.Result {
				if strings.Contains(string(c.Data()), "again") {
					c.End("RZ-AI-010")
				}
				return filter.Next()
			},
			end:  func(_ *modelNode, _ *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) { gate.Open() },
			code: "RZ-AI-010", settled: usage.SettlementInterrupted, outcome: mockai.Abandoned,
		},
		{
			name: "the timeout of the Route",
			end: func(n *modelNode, _ *snapshot.Snapshot, _ *mockai.Gate, _ context.CancelFunc) {
				n.clk.Advance(9 * time.Minute)
			},
			code: "RZ-AI-009", settled: usage.SettlementInterrupted, outcome: mockai.Abandoned,
		},
		{
			name: "a retired snapshot",
			end: func(n *modelNode, s *snapshot.Snapshot, _ *mockai.Gate, _ context.CancelFunc) {
				goodbyes(n.kit, s)[codeGrace]()
			},
			code: codeGrace, settled: usage.SettlementInterrupted, outcome: mockai.Abandoned,
		},
		{
			name: "the answer during a Drain",
			end: func(n *modelNode, s *snapshot.Snapshot, gate *mockai.Gate, _ context.CancelFunc) {
				goodbyes(n.kit, s)[codeDrain]()
				gate.Open()
			},
			settled: usage.SettlementReported, outcome: mockai.Finished,
		},
		{
			name: "the deadline of a Drain",
			end: func(n *modelNode, _ *snapshot.Snapshot, _ *mockai.Gate, _ context.CancelFunc) {
				n.ended(n.t.Context())
			},
			code: codeDrain, settled: usage.SettlementInterrupted, outcome: mockai.Abandoned, cut: true,
		},
		{
			name:    "a client that leaves",
			end:     func(_ *modelNode, _ *snapshot.Snapshot, _ *mockai.Gate, leave context.CancelFunc) { leave() },
			settled: usage.SettlementDisconnect, outcome: mockai.Abandoned, cut: true,
		},
	} {
		for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
			for _, a := range modelAPIs() {
				t.Run(tt.name+", "+a.name+", "+string(d), func(t *testing.T) {
					n := newModelNode(t, "")
					mock, gate := n.provider("acme", d, ""), mockai.NewGate()
					answer := held(gate, nil)
					if tt.answer != nil {
						answer = tt.answer(gate)
					}
					if err := mock.SetAnswer(mockai.Generate, answer); err != nil {
						t.Fatal(err)
					}
					books, policies := &judge{}, []string{"books"}
					n.scripts["books"] = books
					docs := []string{aiModel("chat", "limits: {maxOutputTokens: 40}", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "chat"), bookkeeping()}
					if tt.chunk != nil {
						policies = append(policies, "guard")
						docs = append(docs, document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: none, denyList: [none]}]}}"))
						n.scripts["guard"] = filterFunc(func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
							if p != phase.OnChunk {
								return filter.Next()
							}
							return tt.chunk(x.Chunk())
						})
					}
					s := n.serve(append(docs, aiRoute("timeout: 9m", policies...))...)
					ctx, leave := context.WithCancel(t.Context())
					defer leave()
					c := n.liveDo(a.request(n, a.asking("chat", `"stream":true`)).WithContext(ctx))
					for got := ""; !strings.Contains(got, "hello"); {
						got = c.next()
					}
					tt.end(n, s, gate, leave)
					got, aborted := c.ends()

					if err := mock.WaitEnded(t.Context(), 1); err != nil {
						t.Fatal(err)
					}
					if calls := mock.Calls(); calls[0].Outcome != tt.outcome {
						t.Errorf("the call of the provider ends as %q, want %q", calls[0].Outcome, tt.outcome)
					}
					if attempts, want := attemptsOf(books.records), []string{": acme " + string(tt.settled)}; !slices.Equal(attempts, want) {
						t.Errorf("the onLog Policies read the attempts %q, want %q", attempts, want)
					}
					if rec := n.record(); rec.Status != http.StatusOK || rec.Code != tt.code || rec.Attempts != 1 {
						t.Errorf("the access record has %d %q after %d attempts, want 200 %q after one", rec.Status, rec.Code, rec.Attempts, tt.code)
					}
					if aborted != tt.cut {
						t.Errorf("the response is cut off: %t, want %t", aborted, tt.cut)
					}
					switch _, last, failed := strings.Cut(got, "event: error\ndata: "); {
					case tt.cut:
						if failed || a.over(got) {
							t.Errorf("the client gets %q, want it to stop", got)
						}
					case tt.code == "":
						if failed || !a.over(got) {
							t.Errorf("the client gets %q, want the whole answer", got)
						}
					default:
						var doc struct {
							Code  string
							Error struct{ Code string }
						}
						if err := json.Unmarshal([]byte(last), &doc); err != nil || doc.Code != tt.code || doc.Error.Code != tt.code {
							t.Errorf("the client gets %q (%v), want an error with %s at the end", got, err, tt.code)
						}
					}
				})
			}
		}
	}
}

// underAPolicy gives n the model chat, whose candidates speak d and each give one of the
// answers, and a Policy of the Upstream with the failureMode mode, which calls begins, reads
// the answer whole and says Howdy for its Hello. It returns what the onLog Policies keep.
func underAPolicy(n *modelNode, surface v1alpha1.AISurface, d v1alpha1.AIDialect, mode v1alpha1.FailureMode, begins func(), answers ...mockai.Answer) *judge {
	n.t.Helper()
	var names []string
	for i, answer := range answers {
		names = append(names, fmt.Sprintf("p%d", i+1))
		if err := n.provider(names[i], d, "").SetAnswer(mockai.Generate, answer); err != nil {
			n.t.Fatal(err)
		}
	}
	books := &judge{}
	n.scripts["books"] = books
	n.scripts["reads"] = filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		begins()
		b, err := x.Message().Body(ctx)
		if err == nil {
			err = x.Message().SetBody(ctx, bytes.ReplaceAll(b, []byte("Hello"), []byte("Howdy")))
		}
		if err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	})
	n.serve(
		aiModel("chat", "limits: {maxOutputTokens: 40}", names...), aiUpstream(surface, "policies: [{name: reads}], retries: {attempts: 0}", "chat"), bookkeeping(),
		document("Policy", "reads", "{type: transform.response, failureMode: "+string(mode)+", config: {remove: [{target: body, name: secret}]}}"),
		aiRoute("timeout: 9m", "books"),
	)
	return books
}

// TestAnswerFailsUnderAPolicy: nothing of an answer has gone to the client as long as a
// Policy of the Upstream reads it whole, so where one breaks off meanwhile the next candidate
// answers (docs/architecture/06-ai-llm-gateway.md "Streaming"), whatever the failureMode of
// that Policy says of an answer that it cannot read. The client gets one that it has read.
func TestAnswerFailsUnderAPolicy(t *testing.T) {
	chat, responses := modelAPIs()[0], modelAPIs()[1]
	for _, tt := range []struct {
		name    string
		surface v1alpha1.AISurface
		dialect v1alpha1.AIDialect
		api     modelAPI
		more    string
		at      mockai.Position
	}{
		{"a stream", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, chat, `"stream":true`, mockai.AfterPiece(1)},
		{"a stream of Responses", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, responses, `"stream":true`, mockai.AfterPiece(1)},
		{"a native stream", v1alpha1.AISurfaceNative, v1alpha1.AIDialectOpenAI, chat, `"stream":true`, mockai.AfterPiece(1)},
		{"a native document", v1alpha1.AISurfaceNative, v1alpha1.AIDialectOpenAI, chat, "", mockai.BeforeUsage()},
	} {
		for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen} {
			for _, answers := range [][]mockai.Answer{{{}}, {{}, {Text: []string{"Hello", " again"}}}} {
				t.Run(fmt.Sprintf("%s, failing %s, %d candidates", tt.name, mode, len(answers)), func(t *testing.T) {
					n := newModelNode(t, "")
					broken := mockai.Answer{Text: []string{"Hello", " there"}, Fault: &mockai.Fault{At: tt.at, Kind: mockai.Cut}}
					books := underAPolicy(n, tt.surface, tt.dialect, mode, func() {}, append([]mockai.Answer{broken}, answers[1:]...)...)
					res := n.do(tt.api.request(n, tt.api.asking("chat", tt.more)))
					want, code := []string{": p1 interrupted"}, "RZ-AI-005"
					if len(answers) == 1 {
						wantProblem(t, res, http.StatusBadGateway, code)
					} else {
						want, code = append(want, ": p2 reported"), ""
						if got := res.Body.String(); res.Code != http.StatusOK || !strings.Contains(got, "Howdy") || !strings.Contains(got, "again") || strings.Contains(got, "there") {
							t.Errorf("%d %s, want the answer of the second candidate as the Policy has left it", res.Code, got)
						}
					}
					if got := attemptsOf(books.records); !slices.Equal(got, want) {
						t.Errorf("the onLog Policies read the attempts %q, want %q", got, want)
					}
					if rec := n.record(); rec.Code != code || rec.Attempts != len(want) || rec.Status != res.Code {
						t.Errorf("the access record has %d %q after %d attempts, want %d %q after %d", rec.Status, rec.Code, rec.Attempts, res.Code, code, len(want))
					}
				})
			}
		}
	}
}

// TestTimeoutUnderAPolicy: the end of the Route timeout while a Policy of the Upstream reads
// an answer is that end, and no failure of the Policy
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines").
func TestTimeoutUnderAPolicy(t *testing.T) {
	chat, responses := modelAPIs()[0], modelAPIs()[1]
	for _, tt := range []struct {
		name    string
		surface v1alpha1.AISurface
		dialect v1alpha1.AIDialect
		api     modelAPI
		more    string
		// phase says that the Policy reads the answer as the provider sends it. The Node
		// holds a document before it runs the Policy.
		phase bool
		code  string
	}{
		{"a stream", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, chat, `"stream":true`, true, "RZ-RT-034"},
		{"a stream of Responses", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, responses, `"stream":true`, true, "RZ-RT-034"},
		{"a native document", v1alpha1.AISurfaceNative, v1alpha1.AIDialectOpenAI, chat, "", false, "RZ-UP-003"},
	} {
		for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen} {
			t.Run(tt.name+", failing "+string(mode), func(t *testing.T) {
				n := newModelNode(t, "")
				gate, begun := mockai.NewGate(), make(chan struct{}, 2)
				defer gate.Open()
				waits := mockai.Answer{Text: []string{"Hello", " there"}, Holds: []mockai.Hold{{At: mockai.BeforeUsage(), Gate: gate}}}
				books := underAPolicy(n, tt.surface, tt.dialect, mode, func() { begun <- struct{}{} }, waits, mockai.Answer{})
				go func() {
					if tt.phase {
						select {
						case <-begun:
						case <-t.Context().Done():
						}
					}
					if gate.Wait(t.Context(), 1) == nil {
						n.clk.Advance(9 * time.Minute)
					}
				}()
				wantProblem(t, n.do(tt.api.request(n, tt.api.asking("chat", tt.more))), http.StatusGatewayTimeout, tt.code)
				if got := attemptsOf(books.records); !slices.Equal(got, []string{": p1 interrupted"}) {
					t.Errorf("the onLog Policies read the attempts %q, want one that was interrupted", got)
				}
				if rec := n.record(); rec.Code != tt.code || rec.Attempts != 1 {
					t.Errorf("the access record has %q after %d attempts, want %q after one", rec.Code, rec.Attempts, tt.code)
				}
			})
		}
	}
}
