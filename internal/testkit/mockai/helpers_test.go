// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// apiKey is the key of every account of these tests.
const apiKey = "mock-key"

// start runs a mock in cleartext whose account takes apiKey.
func start(t *testing.T, d v1alpha1.AIDialect, change func(*Config)) *Server {
	t.Helper()
	c := Config{Dialect: d, Credentials: Credentials{APIKey: apiKey}}
	if change != nil {
		change(&c)
	}
	s, err := Start(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// newCall builds a call with the key in the field of its dialect. A body of
// "" makes a GET.
func newCall(ctx context.Context, t *testing.T, s *Server, path, body string) *http.Request {
	t.Helper()
	method, reader := http.MethodPost, io.Reader(strings.NewReader(body))
	if body == "" {
		method, reader = http.MethodGet, nil
	}
	r, err := http.NewRequestWithContext(ctx, method, s.URL()+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	switch s.cfg.Dialect {
	case v1alpha1.AIDialectAnthropic:
		r.Header.Set("X-Api-Key", apiKey)
		r.Header.Set("Anthropic-Version", "2023-06-01")
	case v1alpha1.AIDialectGemini:
		r.Header.Set("X-Goog-Api-Key", apiKey)
	default:
		r.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return r
}

// answer is a response read to its end.
type answer struct {
	status int
	header http.Header
	body   []byte
	// err is how reading the body ended; nil for a whole one.
	err error
}

// do sends r and reads the response.
func do(t *testing.T, c *http.Client, r *http.Request) answer {
	t.Helper()
	res, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, body, err}
}

// send calls path with body and reads the response.
func send(t *testing.T, s *Server, path, body string) answer {
	t.Helper()
	return do(t, http.DefaultClient, newCall(t.Context(), t, s, path, body))
}

// ended returns the calls that s has logged, once the answers to n of them in
// total have ended: a client can have the whole of an answer before the mock has
// noted its Outcome.
func ended(t *testing.T, s *Server, n int) []Call {
	t.Helper()
	if err := s.WaitEnded(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	return s.Calls()
}

// api is one API of a dialect with the path and the body of a call, and
// whether that asks for a stream.
type api struct {
	name    string
	dialect v1alpha1.AIDialect
	stream  bool
	path    string
	body    string
}

// apis are the APIs that generate, each streamed and whole.
func apis() []api {
	const messages = `"messages":[{"role":"user","content":"two words"}]`
	const parts = `{"contents":[{"role":"user","parts":[{"text":"two words"}]}]}`
	const converse = `{"messages":[{"role":"user","content":[{"text":"two words"}]}]}`
	const invoke = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,` + messages + `}`
	chat := func(d v1alpha1.AIDialect, name, options string) []api {
		return []api{
			{name + " stream", d, true, "/v1/chat/completions", `{"model":"m",` + messages + `,"stream":true` + options + `}`},
			{name, d, false, "/v1/chat/completions", `{"model":"m",` + messages + `}`},
		}
	}
	out := chat(v1alpha1.AIDialectOpenAI, "openai chat", `,"stream_options":{"include_usage":true}`)
	out = append(out, chat(v1alpha1.AIDialectMistral, "mistral chat", "")...)
	out = append(out, chat(v1alpha1.AIDialectOllama, "ollama chat completions", `,"stream_options":{"include_usage":true}`)...)
	return append(
		out,
		api{"openai responses stream", v1alpha1.AIDialectOpenAI, true, "/v1/responses", `{"model":"m","input":"two words","stream":true}`},
		api{"openai responses", v1alpha1.AIDialectOpenAI, false, "/v1/responses", `{"model":"m","input":"two words"}`},
		api{"anthropic messages stream", v1alpha1.AIDialectAnthropic, true, "/v1/messages", `{"model":"m","max_tokens":9,` + messages + `,"stream":true}`},
		api{"anthropic messages", v1alpha1.AIDialectAnthropic, false, "/v1/messages", `{"model":"m","max_tokens":9,` + messages + `}`},
		api{"gemini stream", v1alpha1.AIDialectGemini, true, "/v1beta/models/m:streamGenerateContent?alt=sse", parts},
		api{"gemini array", v1alpha1.AIDialectGemini, true, "/v1beta/models/m:streamGenerateContent", parts},
		api{"gemini", v1alpha1.AIDialectGemini, false, "/v1beta/models/m:generateContent", parts},
		api{"bedrock converse stream", v1alpha1.AIDialectBedrock, true, "/model/m/converse-stream", converse},
		api{"bedrock converse", v1alpha1.AIDialectBedrock, false, "/model/m/converse", converse},
		api{"bedrock invoke stream", v1alpha1.AIDialectBedrock, true, "/model/anthropic.claude-m/invoke-with-response-stream", invoke},
		api{"bedrock invoke", v1alpha1.AIDialectBedrock, false, "/model/anthropic.claude-m/invoke", invoke},
		api{"ollama stream", v1alpha1.AIDialectOllama, true, "/api/chat", `{"model":"m",` + messages + `}`},
		api{"ollama", v1alpha1.AIDialectOllama, false, "/api/chat", `{"model":"m",` + messages + `,"stream":false}`},
	)
}

// find returns the API called name.
func find(t *testing.T, name string) api {
	t.Helper()
	for _, a := range apis() {
		if a.name == name {
			return a
		}
	}
	t.Fatalf("no API %q", name)
	return api{}
}

// text renders a body for a golden file or a comparison: an AWS event stream
// message by message, with what a chunk holds, a carriage return as <CR>.
func text(t *testing.T, header http.Header, body []byte) string {
	t.Helper()
	if header.Get("Content-Type") != eventStreamType {
		return strings.ReplaceAll(string(body), "\r", "<CR>")
	}
	var out strings.Builder
	for len(body) > 0 {
		var headers, payload string
		headers, payload, body = message(t, body)
		if strings.HasPrefix(headers, ":event-type=chunk ") {
			payload = opened(t, payload)
		}
		_, _ = fmt.Fprintf(&out, "%s %s\n", headers, payload)
	}
	return out.String()
}

// opened returns what a chunk of InvokeModel holds, behind its padding.
func opened(t *testing.T, payload string) string {
	t.Helper()
	var envelope map[string]string
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		t.Fatalf("the chunk %s: %v", payload, err)
	}
	inner, err := base64.StdEncoding.DecodeString(envelope["bytes"])
	if err != nil || !json.Valid(inner) || len(envelope) != 2 || envelope["p"] == "" {
		t.Fatalf("the chunk %s holds %q (%v), want an event of a message and padding", payload, inner, err)
	}
	return envelope["p"] + " " + string(inner)
}

// message takes the first message off an AWS event stream and checks its
// lengths and checksums, in code that shares nothing with eventMessage.
func message(t *testing.T, b []byte) (headers, payload string, rest []byte) {
	t.Helper()
	if len(b) < 16 {
		t.Fatalf("%d bytes are no message", len(b))
	}
	total, size := int(binary.BigEndian.Uint32(b)), int(binary.BigEndian.Uint32(b[4:]))
	if total > len(b) || size+16 > total {
		t.Fatalf("a message of %d bytes with headers of %d in %d bytes", total, size, len(b))
	}
	if got, want := binary.BigEndian.Uint32(b[8:]), crc32.ChecksumIEEE(b[:8]); got != want {
		t.Errorf("prelude checksum %08x, want %08x", got, want)
	}
	if got, want := binary.BigEndian.Uint32(b[total-4:]), crc32.ChecksumIEEE(b[:total-4]); got != want {
		t.Errorf("message checksum %08x, want %08x", got, want)
	}
	var names []string
	for h := b[12 : 12+size]; len(h) > 0; {
		n := int(h[0])
		if h[1+n] != 7 {
			t.Fatalf("header type %d, want a string", h[1+n])
		}
		m := int(binary.BigEndian.Uint16(h[2+n:]))
		names = append(names, string(h[1:1+n])+"="+string(h[4+n:4+n+m]))
		h = h[4+n+m:]
	}
	return strings.Join(names, " "), string(b[12+size : total-4]), b[total:]
}

// golden compares got with the golden file name.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", strings.ReplaceAll(name, " ", "-")+".golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: a golden file of this package
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, []byte(got)) {
		t.Errorf("%s differs:\n%s\nwant:\n%s", path, got, want)
	}
}

// awsKeys are the keys of the bedrock account of these tests.
func awsKeys() awssig.Keys {
	return awssig.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"} //nolint:gosec // G101: the keys of AWS's documentation.
}

// mac is one step of the key of an AWS signature.
func mac(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(text))
	return h.Sum(nil)
}
