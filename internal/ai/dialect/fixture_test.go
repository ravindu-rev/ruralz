// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// fixture is one request of testdata/requests, which holds every field and
// every part that the provider documents for the operation.
type fixture struct {
	name    string
	dialect v1alpha1.AIDialect
	facade  bool
	path    string
}

// fixtures returns one request per API and operation with a body, in the
// format of each dialect, and those of the façade.
func fixtures() []fixture {
	return []fixture{
		{"openai-chat", v1alpha1.AIDialectOpenAI, false, "/v1/chat/completions"},
		{"openai-embeddings", v1alpha1.AIDialectOpenAI, false, "/v1/embeddings"},
		{"openai-responses", v1alpha1.AIDialectOpenAI, false, "/v1/responses"},
		{"anthropic-messages", v1alpha1.AIDialectAnthropic, false, "/v1/messages"},
		{"gemini-generate", v1alpha1.AIDialectGemini, false, "/v1beta/models/assistant:generateContent"},
		{"gemini-embed", v1alpha1.AIDialectGemini, false, "/v1beta/models/vectors:embedContent"},
		{"bedrock-converse", v1alpha1.AIDialectBedrock, false, "/model/assistant/converse"},
		{"mistral-chat", v1alpha1.AIDialectMistral, false, "/v1/chat/completions"},
		{"mistral-embeddings", v1alpha1.AIDialectMistral, false, "/v1/embeddings"},
		{"ollama-chat", v1alpha1.AIDialectOllama, false, "/api/chat"},
		{"ollama-embed", v1alpha1.AIDialectOllama, false, "/api/embed"},
		{"facade-chat", v1alpha1.AIDialectOpenAI, true, "/v1/chat/completions"},
		{"facade-embeddings", v1alpha1.AIDialectOpenAI, true, "/v1/embeddings"},
		{"bedrock-invoke", v1alpha1.AIDialectBedrock, false, "/model/assistant/invoke"},
		{"facade-responses", v1alpha1.AIDialectOpenAI, true, "/v1/responses"},
	}
}

// body returns the text of the fixture.
func (f fixture) body(tb testing.TB) []byte {
	tb.Helper()
	return readTestdata(tb, "requests", f.name+".json")
}

// decode decodes body as a request to the operation of the fixture.
func (f fixture) decode(body []byte) (*Request, error) {
	in := Input{Method: "POST", Path: f.path, Body: body}
	if f.facade {
		return DecodeFacade(in, Options{})
	}
	return Decode(f.dialect, in, Options{})
}

// readTestdata returns a file under testdata.
func readTestdata(tb testing.TB, path ...string) []byte {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, path...)...))
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

// golden compares got with a file under testdata, or rewrites it with
// -update.
func golden(t *testing.T, got []byte, path ...string) {
	t.Helper()
	name := filepath.Join(append([]string{"testdata"}, path...)...)
	if *update {
		if err := os.WriteFile(name, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := readTestdata(t, path...)
	if bytes.Equal(got, want) {
		return
	}
	g, w := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := range max(len(g), len(w)) {
		var a, b []byte
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if !bytes.Equal(a, b) {
			t.Errorf("%s:%d:\n got %s\nwant %s\n(go test -update rewrites it)", name, i+1, a, b)
			return
		}
	}
}
