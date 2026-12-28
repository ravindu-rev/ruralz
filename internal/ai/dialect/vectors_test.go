// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// embeddingOf returns the format in which a dialect answers a request of the
// façade for embeddings.
func embeddingOf(tb testing.TB, d v1alpha1.AIDialect, body string) Format {
	tb.Helper()
	r, err := DecodeFacade(Input{Method: http.MethodPost, Path: "/v1/embeddings", Body: []byte(body)}, Options{})
	if err != nil {
		tb.Fatal(err)
	}
	c, err := r.Call(http.Header{}, Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: d}, Model: "embedder-1"})
	if err != nil {
		tb.Fatal(err)
	}
	return c.Format
}

// TestTranslatedEmbeddings: a client gets the vectors of every dialect as OpenAI
// gives them, as numbers in the very spelling of the provider or as base64, which
// the SDKs of OpenAI ask for.
func TestTranslatedEmbeddings(t *testing.T) {
	const (
		floats = `{"model":"m","input":["a","b"]}`
		coded  = `{"model":"m","input":["a","b"],"encoding_format":"base64"}`

		openai  = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[1,2]}],"model":"m","usage":{"prompt_tokens":4,"total_tokens":4}}`
		mistral = `{"id":"embd-1","object":"list","data":[{"object":"embedding","embedding":[0.5, -1.25e0,3],"index":1},{"object":"embedding","embedding":[1e-3],"index":0}],"model":"mistral-embed","usage":{"prompt_audio_seconds":null,"prompt_tokens":4,"total_tokens":4,"completion_tokens":0}}`
		gemini  = `{"embeddings":[{"values":[0.5, -1.25e0,3]},{"values":[
			1e-3 ]}],"usageMetadata":{"promptTokenCount":4}}`
	)
	// The bytes of 0.5, -1.25 and 3 as numbers of 32 bits, the low byte first.
	const long, short = "AAAAPwAAoL8AAEBA", "bxKDOg=="
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		request string
		answer  string
		want    string
	}{
		{"OpenAI", v1alpha1.AIDialectOpenAI, floats, openai, openai},
		{"OpenAI in base64", v1alpha1.AIDialectOpenAI, coded, `{"data":[{"embedding":"AACAPw=="}]}`, `{"data":[{"embedding":"AACAPw=="}]}`},
		{"Ollama", v1alpha1.AIDialectOllama, floats, openai, openai},
		{"Ollama in base64", v1alpha1.AIDialectOllama, coded, `{"data":[{"embedding":"AACAPw=="}]}`, `{"data":[{"embedding":"AACAPw=="}]}`},
		{"Mistral", v1alpha1.AIDialectMistral, floats, mistral, mistral},
		{
			"Mistral in base64", v1alpha1.AIDialectMistral, coded, mistral,
			`{"object":"list","data":[{"object":"embedding","index":1,"embedding":"` + long + `"},{"object":"embedding","index":0,"embedding":"` + short + `"}],"model":"embedder-1","usage":{"prompt_tokens":4,"total_tokens":4}}`,
		},
		{
			"Gemini", v1alpha1.AIDialectGemini, floats, gemini,
			`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5,-1.25e0,3]},{"object":"embedding","index":1,"embedding":[1e-3]}],"model":"embedder-1","usage":{"prompt_tokens":4,"total_tokens":4}}`,
		},
		{
			"Gemini in base64", v1alpha1.AIDialectGemini, coded, gemini,
			`{"object":"list","data":[{"object":"embedding","index":0,"embedding":"` + long + `"},{"object":"embedding","index":1,"embedding":"` + short + `"}],"model":"embedder-1","usage":{"prompt_tokens":4,"total_tokens":4}}`,
		},
		{
			"Gemini without its usage", v1alpha1.AIDialectGemini, floats, `{"embeddings":[{"values":[1]},{"values":[2]}]}`,
			`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[1]},{"object":"embedding","index":1,"embedding":[2]}],"model":"embedder-1"}`,
		},
	} {
		events, tr := translation(t, embeddingOf(t, c.dialect, c.request), FramingNone, options(), c.answer)
		if len(events) != 1 || events[0].Hidden || events[0].Failure != nil {
			t.Fatalf("%s: %d events", c.name, len(events))
		}
		out, err := events[0].Bytes()
		if err != nil || string(out) != c.want {
			t.Errorf("%s: the client gets\n%s, %v, want\n%s", c.name, out, err, c.want)
		}
		if u, state := tr.Outcome().Usage(); strings.Contains(c.answer, "4") != (state == UsageFinal && u.Input == 4) {
			t.Errorf("%s: the Node has the usage %+v, %s", c.name, u, state)
		}
	}
}

// TestBase64Vectors: vectors of any length in base64 are the numbers that a
// float32 has for them.
func TestBase64Vectors(t *testing.T) {
	f := embeddingOf(t, v1alpha1.AIDialectGemini, `{"model":"m","input":"a","encoding_format":"base64"}`)
	numbers := []string{"0", "-0", "1", "-1", "0.1", "1e-45", "1e-400", "3.4028234663852886e38", "16777217", "0.30000000000000004", "123456789012345678901234567890", "1.17549435E-38"}
	for n := 1; n <= len(numbers); n++ {
		events, _ := translation(t, f, FramingNone, options(), `{"embeddings":[{"values":[`+strings.Join(numbers[:n], " , ")+`]}]}`)
		var got struct {
			Data []struct{ Embedding []byte }
		}
		if err := json.Unmarshal(events[0].Body, &got); err != nil {
			t.Fatal(err)
		}
		var want []byte
		for _, s := range numbers[:n] {
			v, err := strconv.ParseFloat(s, 32)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				t.Fatal(err)
			}
			want = binary.LittleEndian.AppendUint32(want, math.Float32bits(float32(v)))
		}
		if string(got.Data[0].Embedding) != string(want) {
			t.Errorf("%q are %x, want %x", numbers[:n], got.Data[0].Embedding, want)
		}
	}
}

// TestEmbeddingsFailures: an answer that is no list of vectors ends without a
// document for the client, and an error in it is the failure that it reports.
func TestEmbeddingsFailures(t *testing.T) {
	const coded = `{"model":"m","input":"a","encoding_format":"base64"}`
	gemini, mistral := embeddingOf(t, v1alpha1.AIDialectGemini, coded), embeddingOf(t, v1alpha1.AIDialectMistral, coded)
	for name, c := range map[string]struct {
		format Format
		answer string
	}{
		"half an answer":                   {gemini, `{"embeddings":[{"values":[1]}`},
		"half an embedding":                {gemini, `{"embeddings":[{"values":[`},
		"an embedding of a comma":          {gemini, `{"embeddings":[[,]}`},
		"no answer":                        {gemini, ``},
		"no object":                        {gemini, `[]`},
		"something behind the answer":      {gemini, `{"embeddings":[{"values":[1]}]} {}`},
		"a list of something else":         {gemini, `{"embeddings":[7]}`},
		"an embedding of nothing":          {gemini, `{"embeddings":[{}]}`},
		"an embedding without a number":    {gemini, `{"embeddings":[{"values":[ ]}]}`},
		"an embedding of another shape":    {gemini, `{"embeddings":[{"values":[[1]]}]}`},
		"an embedding with a word":         {gemini, `{"embeddings":[{"values":[1,true]}]}`},
		"an embedding that is a string":    {mistral, `{"data":[{"embedding":"AACAPw==","index":0}]}`},
		"a number over that of a float32":  {gemini, `{"embeddings":[{"values":[1,1e39]}]}`},
		"a number over that of a float64":  {gemini, `{"embeddings":[{"values":[-1e400,1]}]}`},
		"an embedding of a text below one": {mistral, `{"data":[{"embedding":[1],"index":-1}]}`},
		"an embedding of no text":          {mistral, `{"data":[{"embedding":[1],"index":2048}]}`},
		"an embedding with half a number":  {mistral, `{"data":[{"embedding":[1],"index":0.5}]}`},
	} {
		tr := NewTranslator(c.format, FramingNone, options())
		if events, err := tr.Read([]byte(c.answer)); !errors.Is(err, ErrMalformed) || len(events) > 0 {
			t.Errorf("%s: %d events, %v, want %v", name, len(events), err, ErrMalformed)
		}
		if _, err := c.format.Vectors([]byte(c.answer)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: the vectors are %v, want %v", name, err, ErrMalformed)
		}
	}
	for _, f := range []Format{gemini, mistral, embeddingOf(t, v1alpha1.AIDialectOllama, coded), embeddingOf(t, v1alpha1.AIDialectOpenAI, coded)} {
		events, _ := translation(t, f, FramingNone, options(), `{"error":{"message":"slow down","code":429,"status":"RESOURCE_EXHAUSTED"}}`)
		if len(events) != 1 || !events[0].Hidden || events[0].Failure == nil || events[0].Failure.Class != FailureRateLimit {
			t.Errorf("%s: an error gives %d events, the first %+v", f.Dialect, len(events), events[0].Failure)
		}
	}
	o := options()
	o.MaxBody = 100
	var tooLarge *SizeError
	if _, err := NewTranslator(gemini, FramingNone, o).Read([]byte(`{"embeddings":[{"values":[` + strings.Repeat("1,", 50) + `1]}]}`)); !errors.As(err, &tooLarge) || tooLarge.Limit != 100 {
		t.Errorf("an answer over its limit: %v", err)
	}
}

// TestVectors: the vectors of texts come back in the order of the texts, from
// every API that has embeddings.
func TestVectors(t *testing.T) {
	want := [][]float32{{1, 2.5, -3e-3}, {4}, {5, 6}}
	const chat = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[1, 2.5, -3e-3]},{"index":2,"embedding":[5,6]},{"embedding":[4],"index":1}],"usage":{"prompt_tokens":3}}`
	for name, c := range map[string]struct {
		api    API
		answer string
	}{
		"Chat":   {APIChat, chat},
		"Gemini": {APIGemini, `{"usageMetadata":{},"embeddings":[{"values":[1, 2.5, -3e-3],"shape":[3]},{"values":[4]},{"values":[5,6]}]}`},
		"Ollama": {APIOllama, `{"model":"m","embeddings":[[1, 2.5, -3e-3],[4],[5,6]],"prompt_eval_count":3}`},
	} {
		f := Format{API: c.api, Operation: OpEmbed, texts: 3}
		if got, err := f.Vectors([]byte(c.answer)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the vectors are %v, %v, want %v", name, got, err, want)
		}
	}
	single := Format{API: APIGemini, Operation: OpEmbed, texts: 1}
	if got, err := single.Vectors([]byte(`{"embedding":{"values":[4]}}`)); err != nil || !reflect.DeepEqual(got, want[1:2]) {
		t.Errorf("one embedding of Gemini: %v, %v", got, err)
	}
	f := Format{API: APIChat, Operation: OpEmbed}
	if got, err := f.Vectors([]byte(`{"data":[]}`)); err != nil || got == nil || len(got) != 0 {
		t.Errorf("no embedding: %v, %v", got, err)
	}
	f.texts = maxEmbeddingTexts
	// As many as OpenAI takes texts, and one more.
	entry := func(i string) string { return `{"embedding":[` + i + `],"index":` + i + `},` }
	most := strings.TrimSuffix(numbered(maxEmbeddingTexts, entry), ",")
	if got, err := f.Vectors([]byte(`{"data":[` + most + `]}`)); err != nil || len(got) != maxEmbeddingTexts || got[7][0] != 7 {
		t.Errorf("%d embeddings: %d, %v", maxEmbeddingTexts, len(got), err)
	}
	if got, err := f.Vectors([]byte(`{"data":[` + most + `,{"embedding":[1],"index":1}]}`)); !errors.Is(err, ErrMalformed) || got != nil {
		t.Errorf("one more than OpenAI takes texts: %d vectors, %v, want %v", len(got), err, ErrMalformed)
	}
}

// TestVectorsOfOtherTexts: an answer that has not one embedding for each text, at
// a position of its own, is malformed for the Node and for a client of the façade:
// some text would get the vector of another one.
func TestVectorsOfOtherTexts(t *testing.T) {
	const openai, mistral, gemini, ollama = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral, v1alpha1.AIDialectGemini, v1alpha1.AIDialectOllama
	for _, c := range []struct {
		name, answer string
		dialects     []v1alpha1.AIDialect
		ok           bool
	}{
		{"both, the last first", `{"data":[{"embedding":[1],"index":1},{"embedding":[2],"index":0}]}`, []v1alpha1.AIDialect{openai, mistral}, true},
		{"one for two texts", `{"data":[{"embedding":[1],"index":0}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"three for two texts", `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":1},{"embedding":[3],"index":2}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"two of one text", `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":0}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"one of a text that is none", `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":2}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"one that does not say of which", `{"data":[{"embedding":[1],"index":0},{"embedding":[2]}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"one of no position", `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":null}]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"none", `{"data":[]}`, []v1alpha1.AIDialect{openai, mistral}, false},
		{"two of Gemini", `{"embeddings":[{"values":[1]},{"values":[2]}]}`, []v1alpha1.AIDialect{gemini}, true},
		{"one of Gemini for two texts", `{"embeddings":[{"values":[1]}]}`, []v1alpha1.AIDialect{gemini}, false},
		{"three of Gemini for two texts", `{"embeddings":[{"values":[1]},{"values":[2]},{"values":[3]}]}`, []v1alpha1.AIDialect{gemini}, false},
		{"two of Ollama", `{"embeddings":[[1],[2]]}`, []v1alpha1.AIDialect{ollama}, true},
		{"one of Ollama for two texts", `{"embeddings":[[1]]}`, []v1alpha1.AIDialect{ollama}, false},
		{"three of Ollama for two texts", `{"embeddings":[[1],[2],[3]]}`, []v1alpha1.AIDialect{ollama}, false},
	} {
		for _, d := range c.dialects {
			call, err := EmbeddingsCall(Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: d}, Model: "m"}, []string{"a", "b"}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := call.Format.Vectors([]byte(c.answer)); (err == nil) != c.ok || !c.ok && (!errors.Is(err, ErrMalformed) || got != nil) {
				t.Errorf("%s of %s: %v, %v, want an error: %t", c.name, d, got, err, !c.ok)
			}
			if d == openai || d == ollama {
				// What they answer goes to a client of the façade as it is.
				continue
			}
			tr := NewTranslator(embeddingOf(t, d, `{"model":"m","input":["a","b"],"encoding_format":"base64"}`), FramingNone, options())
			if _, err := tr.Read([]byte(c.answer)); (err == nil) != c.ok || !c.ok && !errors.Is(err, ErrMalformed) {
				t.Errorf("%s of %s for a client: %v, want an error: %t", c.name, d, err, !c.ok)
			}
		}
	}
}

// TestVectorsOfACall: the answer to an EmbeddingsCall has as many vectors as the
// call has texts, in every dialect with embeddings.
func TestVectorsOfACall(t *testing.T) {
	for _, to := range targets() {
		if embeds(to.dialect) != nil {
			continue
		}
		c, err := EmbeddingsCall(Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model}, []string{"a", "b"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		answer := `{"data":[{"embedding":[1],"index":0},{"embedding":[2],"index":1}]}`
		switch to.dialect {
		case v1alpha1.AIDialectGemini:
			answer = `{"embeddings":[{"values":[1]},{"values":[2]}]}`
		case v1alpha1.AIDialectOllama:
			answer = `{"embeddings":[[1],[2]]}`
		default:
		}
		if got, err := c.Format.Vectors([]byte(answer)); err != nil || !reflect.DeepEqual(got, [][]float32{{1}, {2}}) {
			t.Errorf("%s: the vectors are %v, %v", to.dialect, got, err)
		}
	}
}

// TestVectorsTakeLittle: the vectors of an answer take what their numbers take,
// and a few KiB, however the numbers are spelled, and a document in OpenAI's
// format takes its own length.
func TestVectorsTakeLittle(t *testing.T) {
	const n = 1 << 20
	f := embeddingOf(t, v1alpha1.AIDialectGemini, `{"model":"m","input":"a","encoding_format":"base64"}`)
	for name, c := range map[string]struct{ entry, number string }{
		"digits":        {",", "1"},
		"long numbers":  {",", "-0.012345678901234567890123456789"},
		"short vectors": {`]},{"values":[`, "1"},
	} {
		numbers := n / (len(c.number) + 1)
		body := []byte(`{"embeddings":[{"values":[` + strings.Repeat(c.number+",", numbers) + c.number + strings.Repeat(c.entry+c.number, 1000) + `]}]}`)
		f.texts = bytes.Count(body, []byte("values"))
		var got [][]float32
		var err error
		took := allocated(func() { got, err = f.Vectors(body) })
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, v := range got {
			count += len(v)
		}
		if bound := int64(4*count + 24*len(got) + 16<<10); took > bound || bound > int64(2*len(body)+48<<10) {
			t.Errorf("%s: %d numbers in %d bytes take %d, over %d", name, count, len(body), took, bound)
		}
		tr := NewTranslator(f, FramingNone, options())
		var events []*Event
		took = allocated(func() { events, err = tr.Read(body) })
		if err != nil {
			t.Fatal(err)
		}
		if bound := int64(len(events[0].Body)) + 2<<20; took > bound {
			t.Errorf("%s: a document of %d bytes takes %d, over %d", name, len(events[0].Body), took, bound)
		}
	}
}

// FuzzVectors reads an answer to a request for embeddings, whatever is in it.
// What it holds is the same as numbers and as base64, and what the client gets
// of it is strict JSON.
func FuzzVectors(f *testing.F) {
	for _, body := range []string{
		`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[1, 2.5, -3e-3]},{"index":2,"embedding":[5,6]},{"embedding":[4],"index":1}],"usage":{"prompt_tokens":3}}`,
		`{"embeddings":[{"values":[0.5,1e-45]}],"embedding":{"values":[1]},"usageMetadata":{"promptTokenCount":4}}`,
		`{"embeddings":[[1,2],[3]],"embeddings":[[4]]}`,
		`{"data":[{"embedding":[1,,2]},{"embedding":[1e39]},{"embedding":[01]},{"embedding":"AA=="}]}`,
	} {
		for api := range uint8(3) {
			for texts := range uint8(4) {
				f.Add(api, texts, []byte(body))
			}
		}
	}
	f.Fuzz(func(t *testing.T, which, texts uint8, body []byte) {
		format := []Format{
			{Dialect: v1alpha1.AIDialectMistral, API: APIChat}, {Dialect: v1alpha1.AIDialectGemini, API: APIGemini}, {Dialect: v1alpha1.AIDialectOllama, API: APIOllama},
		}[which%3]
		format.Operation, format.texts = OpEmbed, int(texts)
		var vectors [][]float32
		var err error
		if took := allocated(func() { vectors, err = format.Vectors(body) }); took > int64(2*len(body)+48<<10+fewKiB) {
			t.Errorf("%d bytes take %d", len(body), took)
		}
		if err != nil {
			if !errors.Is(err, ErrMalformed) || vectors != nil {
				t.Fatalf("%d vectors, %v", len(vectors), err)
			}
			return
		}
		if len(vectors) != int(texts) {
			t.Fatalf("%d vectors for %d texts", len(vectors), texts)
		}
		if format.API == APIOllama {
			// The façade does not speak it.
			return
		}
		format.base64 = true
		events, err := NewTranslator(format, FramingNone, options()).Read(body)
		if err != nil || len(events) != 1 {
			t.Fatalf("%d events, %v", len(events), err)
		}
		if events[0].Failure != nil {
			return
		}
		if err = jsonval.Validate(events[0].Body, jsonval.ScanOptions{}); err != nil {
			t.Fatalf("%s: %v", events[0].Body, err)
		}
		var got struct {
			Data []struct {
				Index     int
				Embedding string
			}
		}
		if err = json.Unmarshal(events[0].Body, &got); err != nil || len(got.Data) != len(vectors) {
			t.Fatalf("%d of %d embeddings, %v", len(got.Data), len(vectors), err)
		}
		for _, e := range got.Data {
			raw, err := base64.StdEncoding.DecodeString(e.Embedding)
			if err != nil || len(raw) != 4*len(vectors[e.Index]) {
				t.Fatalf("%d bytes for %d numbers, %v", len(raw), len(vectors[e.Index]), err)
			}
			for i, v := range vectors[e.Index] {
				if bits := binary.LittleEndian.Uint32(raw[4*i:]); bits != math.Float32bits(v) {
					t.Fatalf("number %d is %v, want %v", i, math.Float32frombits(bits), v)
				}
			}
		}
	})
}
