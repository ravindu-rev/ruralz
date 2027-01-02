// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAnswerOfTheFacade: what the Node writes for a client of the Responses API shows as the
// model of another API has said it: its reasoning, its texts and its calls. The answer
// repeats the instructions, the functions and the metadata of the request, which are no words
// of a model.
func TestAnswerOfTheFacade(t *testing.T) {
	const ask = `{"model":"m","instructions":"Never say nightjar.","metadata":{"team":"nightjar"},"reasoning":{"effort":"low","summary":"auto"},` +
		`"include":["reasoning.encrypted_content"],"tools":[{"type":"function","name":"nightjar"}],"input":"Hi","stream":%t}`
	for _, c := range []struct {
		ext     string
		framing dialect.Framing
	}{{".json", dialect.FramingNone}, {".sse", dialect.FramingSSE}} {
		t.Run(c.ext, func(t *testing.T) {
			stream := c.framing != dialect.FramingNone
			g := generation{dialect: v1alpha1.AIDialectOpenAI, facade: true, path: "/v1/responses", body: fmt.Sprintf(ask, stream)}
			limit := int64(1000)
			call, err := g.request(t).Call(http.Header{}, dialect.Attempt{
				Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic}, Model: "assistant", Account: "acme", OutputCap: &limit,
			})
			if err != nil {
				t.Fatal(err)
			}
			tr := dialect.NewTranslator(call.Format, c.framing, dialect.TranslatorOptions{ID: "resp_ruralz_0123456789abcdef", Created: time.Unix(1, 0), Echo: call.Echo})
			var answer [][]byte
			add := func(events []*dialect.Event, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					b, err := e.Bytes()
					if err != nil {
						t.Fatal(err)
					}
					answer = append(answer, bytes.Clone(b))
				}
			}
			for _, f := range frames(t, c.framing, dialectFile(t, "answers", "anthropic-messages"+c.ext)) {
				add(tr.Read(f))
			}
			add(tr.Close())
			if all := bytes.Join(answer, nil); bytes.Count(all, []byte("Never say nightjar.")) != map[bool]int{false: 1, true: 3}[stream] {
				t.Fatalf("the answer repeats its request another number of times: %s", all)
			}
			got := record(t, g.request(t), c.framing, answer...)
			golden(t, "answer-facade-responses"+c.ext, got)
			if bytes.Contains(got.OutputMessages, []byte("nightjar")) {
				t.Errorf("the model is said to have said what its client did: %s", got.OutputMessages)
			}
		})
	}
}
