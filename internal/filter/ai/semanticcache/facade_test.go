// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// responses returns the last of the apis, in which the Node writes each answer itself and
// repeats the request in it.
func responses() api {
	all := apis()
	return all[len(all)-1]
}

// responds returns the document that the Node writes for a client of the Responses API on
// the façade that has asked with the body ask, where a model answers with the document
// message of Messages.
func responds(ask, message string) string {
	r, err := dialect.DecodeFacade(dialect.Input{Method: http.MethodPost, Path: "/v1/responses", Body: []byte(ask)}, dialect.Options{})
	if err != nil {
		panic(err)
	}
	call, err := r.Call(http.Header{}, dialect.Attempt{
		Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic}, Model: "m1", Account: "p1", OutputCap: ptr[int64](1000),
	})
	if err != nil {
		panic(err)
	}
	tr := dialect.NewTranslator(call.Format, dialect.FramingNone, dialect.TranslatorOptions{ID: "resp_ruralz_0123456789abcdef", Created: start(), Echo: call.Echo})
	out, err := tr.Read([]byte(message))
	if err != nil {
		panic(err)
	}
	last, err := tr.Close()
	if err != nil {
		panic(err)
	}
	var doc []byte
	for _, e := range append(out, last...) {
		b, err := e.Bytes()
		if err != nil {
			panic(err)
		}
		doc = append(doc, b...)
	}
	return string(doc)
}

// TestHitOfResponses: an answer of the Responses API that the Node has written comes back
// from the cache as it was: with the fields of its request, the reasoning of the model and
// what that is signed with, its texts and its calls. So does one that was a stream, and
// whoever asks for a stream gets the events that the SDKs make the same answer of.
func TestHitOfResponses(t *testing.T) {
	const (
		asked = `{"model":"chat","stream":%t,"instructions":"Be brief.","metadata":{"ticket":"7"},"reasoning":{"effort":"high","summary":"auto"},` +
			`"include":["reasoning.encrypted_content"],"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}],"input":"` + france + `"}`
		message = `{"id":"msg_1","type":"message","role":"assistant","model":"m1","content":[{"type":"thinking","thinking":"A capital.","signature":"c2ln"},` +
			`{"type":"text","text":"Paris."},{"type":"text","text":"And its weather?"},{"type":"tool_use","id":"toolu_1","name":"weather","input":{"city":"Paris"}},` +
			`{"type":"tool_use","id":"toolu_2","name":"weather","input":{}}],"stop_reason":"tool_use","stop_sequence":null,` +
			`"usage":{"input_tokens":3,"cache_read_input_tokens":4,"output_tokens":2}}`
	)
	read := func(t *testing.T, name string, answer []byte, stream bool) map[string]any {
		t.Helper()
		var c aiclient.Reader
		c.ReadAll(answer, stream)
		c.Check(t, name)
		return c.Final
	}
	a, doc := responses(), responds(fmt.Sprintf(asked, false), message)
	a.ask = func(_ string, stream bool) string { return fmt.Sprintf(asked, stream) }
	want := read(t, "the answer of the model", []byte(doc), false)
	if n := len(aiclient.List(want, "output")); n != 4 || !strings.Contains(doc, "c2ln") {
		t.Fatalf("the answer has %d items, want a signed reasoning, a message and two calls: %s", n, doc)
	}
	for _, learned := range []bool{false, true} {
		fx := newFixture(t, Options{})
		flt := fx.build(t, config())
		fx.begin(t, flt, a.request(france, learned)).answer(t, ending{doc: doc})
		fx.flush(t)
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("learned from a stream %v, for a stream %v", learned, stream), func(t *testing.T) {
				x := fx.begin(t, flt, a.request(france, stream))
				if got := read(t, "the answer of the cache", x.hit(t).Body, stream); !reflect.DeepEqual(got, want) {
					t.Errorf("the client reads %v, want %v", got, want)
				}
				x.end(t)
			})
		}
	}
}
