// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// stored are requests that ask a provider for what the façade must not read
// for a client: files of the account, and URLs where data belongs. Beside
// each is what is wrong with it.
func stored() []cell {
	image := func(url string) string {
		return user(`{"type":"image_url","image_url":{"url":"` + url + `"}}`)
	}
	file := func(data string) string {
		return user(`{"type":"file","file":{"filename":"a.pdf","file_data":"` + data + `"}},{"type":"text","text":"Sum it up."}`)
	}
	sound := func(data string) string {
		return user(`{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}`)
	}
	const files = "/v1beta/files/abc"
	return []cell{
		{"file of the Gemini API", "", image("https://generativelanguage.googleapis.com" + files)},
		{"file of the Gemini API in mixed case", "", image("HTTPS://GenerativeLanguage.GoogleAPIs.com" + files)},
		{"file of the Gemini API with a trailing dot", "", image("https://generativelanguage.googleapis.com." + files)},
		{"file of the Gemini API behind user info", "", image("https://images.example@generativelanguage.googleapis.com" + files)},
		{"file of the Gemini API in front of user info", "", image("https://generativelanguage.googleapis.com" + files + "@images.example")},
		{"file of the Gemini API at a port", "", image("https://generativelanguage.googleapis.com:443" + files)},
		{"file of the Gemini API in JSON escapes", "", image(`https:\/\/\u0067enerativelanguage\u002egoogleapis.com\/v1beta\/files\/abc`)},
		{"file of the Gemini API behind space", "", image(` \n\thttps://generativelanguage.googleapis.com` + files)},
		{"file of the Gemini API in full-width letters", "", image("https://ｇｅｎｅｒａｔｉｖｅlanguage.googleapis.com" + files)},
		{"file of the Gemini API in full-width letters of a URL", "", image("https://%EF%BD%87enerativelanguage.googleapis.com" + files)},
		{"file of the Gemini API with an ideographic full stop", "", image("https://generativelanguage\u3002googleapis.com" + files)},
		{"file of the Gemini API with a soft hyphen", "", image("https://generative\u00adlanguage.googleapis.com" + files)},
		{"file of the Gemini API of a region", "", image("https://us-central1-generativelanguage.googleapis.com" + files)},
		{"file of the Gemini API behind a backslash", "", image(`https:\\\\generativelanguage.googleapis.com` + files)},
		{"file of the Gemini API with a line break", "", image(`https://generative\nlanguage.googleapis.com` + files)},
		{"host in another alphabet", "", image("https://пример.example/a.png")},
		{"image of user info", "", image("https://ann:secret@images.example/a.png")},
		{"image without a host", "", image("https:///a.png")},
		{"image at an IPv4 address", "", image("https://192.0.2.7/a.png")},
		{"image at an IPv6 address", "", image("https://[2001:db8::7]:8443/a.png")},
		{"image at an IPv6 address with a zone", "", image("https://[fe80::7%25eth0]/a.png")},
		{"image at a host with a port", "", image("https://images-2.example.:8443/a.png")},

		{"file_data that is a URL", "", file("https://docs.example/a.pdf")},
		{"file_data that is a URL behind space", "", file(strings.Repeat(" ", 100) + "https://docs.example/a.pdf")},
		{"file_data that is a URL of a file", "", file("file:///etc/passwd")},
		{"file_data that is a URL without a scheme", "", file("//docs.example/a.pdf")},
		{"file_data that is base64 alone", "", file("JVBERi0=")},
		{"file_data without a media type", "", file("data:;base64,JVBERi0=")},
		{"file_data that is no base64", "", file("data:application/pdf;base64,JVBERi0=,https://docs.example")},
		{"file_data of another character set", "", file("data:text/plain;charset=utf-16;base64,YQBiAA==")},
		{"file_data in UTF-8", "", file(`data:text/plain;charset=\"UTF-8\";base64,Y2Fmw6k=`)},
		{"input_audio that is a URL", "", sound("https://sounds.example/a.wav")},
		{"input_audio that is a URL behind space", "", sound(strings.Repeat(" ", 100) + "https://sounds.example/a.wav")},
		{"input_audio in the alphabet of URLs", "", sound("UklGRg-_")},
		{"input_audio of nothing", "", sound("")},
		{"input_audio in JSON escapes", "", sound(`UklGR\u0067\/=`)},
	}
}

// grown are requests that a careless translation makes much larger: one long
// value beside many small ones that repeat it.
func grown() []cell {
	name := strings.Repeat("f", 2000)
	call := `{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"` + name + `"}}]}`
	old := `{"role":"assistant","function_call":{"name":"` + name + `"}}`
	return []cell{
		{"second result of a call", "", saysHi + "," + callsF + "," + answerF + "," + answerF},
		{"many results of a call", "", saysHi + "," + call + strings.Repeat(`,{"role":"tool","tool_call_id":"c"}`, 100)},
		{"second result of a call without an ID", "", saysHi + "," + old + `,{"role":"function","name":"f","content":"a"},{"role":"function","name":"f","content":"b"}`},
		{"many results of a call without an ID", "", saysHi + "," + old + strings.Repeat(`,{"role":"function"}`, 100)},
		{"ID used again in a later turn", "", saysHi + "," + callsF + "," + answerF + "," + callsF + "," + answerF},
		{"many legacy functions", `"functions":[` + strings.Repeat(`{"name":"f"},`, 50) + `{"name":"g"}]`, ""},
		{"plain text of control characters as a file", "", user(`{"type":"file","file":{"file_data":"data:text/plain;base64,` + strings.Repeat("AQEB", 50) + `"}},{"type":"text","text":"x"}`)},
		{"schema of escapes", `"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":{` + strings.Repeat(`"\\\"":"\\",`, 50) + `"type":"object"}}}`, ""},
	}
}

// vectorCells are embeddings requests.
func vectorCells() []cell {
	return []cell{
		{"one text", `"input":"Hi there"`, ""},
		{"several texts", `"input":["Hi","","caf\u00e9"]`, ""},
		{"dimensions", `"input":["Hi","there"],"dimensions":256`, ""},
		{"dimensions in a long spelling", `"input":["` + strings.Repeat(`","`, 100) + `"],"dimensions":256.` + strings.Repeat("0", 5000), ""},
		{"no dimensions", `"input":"Hi","dimensions":0`, ""},
		{"too many dimensions", `"input":"Hi","dimensions":4294967296`, ""},
		{"base64", `"input":["Hi"],"encoding_format":"base64"`, ""},
		{"floats", `"input":["Hi"],"encoding_format":"float"`, ""},
		{"another format", `"input":["Hi"],"encoding_format":"int8"`, ""},
		{"tokens", `"input":[1,2,3]`, ""},
		{"lists of tokens", `"input":[[1,2],[3]]`, ""},
		{"user", `"input":"Hi","user":"u-1"`, ""},
		{"no input", `"dimensions":256`, ""},
		{"a member that OpenAI does not have", `"input":"Hi","truncate":true`, ""},
	}
}

// vectors returns the embeddings request of a cell.
func (c cell) vectors() string { return `{"model":"assistant",` + c.fields + "}" }

// routes are the ways of a façade request that FuzzTranslate takes.
func routes() []target {
	return append(targets(),
		target{v1alpha1.AIDialectGemini, "gemini-2.5-flash"},
		target{v1alpha1.AIDialectBedrock, "amazon.nova-pro-v1:0"},
	)
}

// FuzzTranslate sends a request of the façade to every dialect and reads what
// the provider gets with the decoder of the provider's own surface. What the
// Node has decided about the request of the client, it has decided about this
// one: it holds no media, no reference and no server tool that the Node has not
// seen, no ID of anything stored, and the same text. It is not much larger
// than the client's, and never larger than its limit, and the call takes no
// more memory than its caller knows before.
func FuzzTranslate(f *testing.F) {
	for i := range routes() {
		add := func(vectors bool, body string) {
			f.Add(uint8(i), vectors, []byte(body)) //nolint:gosec // one of a few targets
		}
		for _, c := range slices.Concat(cells(), stored(), grown()) {
			add(false, c.body())
		}
		for _, c := range vectorCells() {
			add(true, c.vectors())
		}
		add(false, string(readTestdata(f, "requests", "facade-chat.json")))
		add(true, string(readTestdata(f, "requests", "facade-embeddings.json")))
	}
	all := routes()
	f.Fuzz(func(t *testing.T, which uint8, vectors bool, body []byte) {
		path := chatPath
		if vectors {
			path = embedPath
		}
		checkCall(t, path, all[int(which)%len(all)], body)
	})
}

// checkCall sends the request body of the façade to the candidate to, and checks all that
// a call has to keep to. It returns nil for a request that the dialect has no way to say.
func checkCall(t *testing.T, path string, to target, body []byte) (*Request, *Call) {
	t.Helper()
	before := bytes.Clone(body)
	var a Attempt
	r, c, err := facadeCall(path, string(body), to, func(made *Attempt) { a = *made })
	if !bytes.Equal(body, before) {
		t.Fatal("the client's body has changed")
	}
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Reason == "" {
			t.Fatalf("the call fails with %v", err)
		}
		return r, nil
	}
	if !strictJSON(string(c.Body)) && jsonval.Validate(c.Body, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit}) != nil {
		t.Fatalf("no strict JSON: %s", c.Body)
	}
	checkSize(t, r, a, c)
	checkMeaning(t, to, r, c)
	return r, c
}

// checkSize checks how much larger than the client's body the body of c is, and what the
// answer repeats of it, and that a call takes its limit to the byte.
func checkSize(t *testing.T, r *Request, a Attempt, c *Call) {
	t.Helper()
	most := 8*len(r.Body) + 1<<10
	if r.Operation == OpEmbed && a.Provider.Dialect == v1alpha1.AIDialectGemini {
		most += maxEmbeddingTexts * (256 + len(a.Model))
	}
	if len(c.Body) > most || len(c.Echo) > most {
		t.Errorf("%d bytes make %d, and the answer repeats %d, more than %d", len(r.Body), len(c.Body), len(c.Echo), most)
	}
	checkCost(t, "the body", r, a)
	a.MaxBody = int64(max(len(c.Body), len(c.Echo)))
	again, err := r.Call(http.Header{}, a)
	if err != nil {
		t.Fatalf("with a limit of its own size: %v", err)
	}
	if !bytes.Equal(again.Body, c.Body) || !bytes.Equal(again.Echo, c.Echo) || again.DroppedMarkers != c.DroppedMarkers {
		t.Errorf("a second call sends\n%s, not\n%s", again.Body, c.Body)
	}
	if &c.Body[0] == &r.Body[0] {
		return
	}
	if cap(again.Body) > len(c.Body) || cap(again.Echo) > len(c.Echo) {
		t.Errorf("a body of %d bytes takes %d, and an echo of %d takes %d", len(c.Body), cap(again.Body), len(c.Echo), cap(again.Echo))
	}
	for _, limit := range []int{1, len(c.Body) / 2, len(c.Body) - 1, int(a.MaxBody) - 1} {
		a.MaxBody = int64(limit)
		var tooLarge *SizeError
		if _, err = r.Call(http.Header{}, a); !errors.As(err, &tooLarge) || tooLarge.Limit != a.MaxBody || !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("with a limit of %d of its %d bytes: %v", limit, len(c.Body), err)
		}
	}
}

// received decodes the body of a call as the surface of the provider's own API
// does. A batch of embeddings holds a body for every text.
func received(t *testing.T, to target, r *Request, c *Call) []*Request {
	t.Helper()
	e := Endpoint{Dialect: to.dialect, API: APIChat, Operation: r.Operation}
	in := Input{Method: c.Method, Path: c.Path, Query: c.Query, Header: c.Header, Body: c.Body}
	bodies := [][]byte{c.Body}
	switch {
	case to.dialect == v1alpha1.AIDialectOllama:
		// The surface of its own API is /api, and the façade asks /v1.
	case to.dialect == v1alpha1.AIDialectGemini && r.Operation == OpEmbed:
		e.API, e.Model = APIGemini, to.model
		x, err := jsonval.NewIndex(c.Body, jsonval.IndexOptions{})
		if err != nil {
			t.Fatal(err)
		}
		bodies = nil
		for _, p := range x.Elements(x.Get(0, "requests")) {
			bodies = append(bodies, x.Raw(p))
		}
	default:
		var err error
		if e, err = Match(to.dialect, c.Method, c.Path); err != nil {
			t.Fatal(err)
		}
	}
	var all []*Request
	for _, body := range bodies {
		in.Body = body
		got, err := decode(e, false, in, Options{})
		if errors.Is(err, jsonval.ErrDepth) {
			// The arguments of a call were as deep as a text may be.
			return nil
		} else if err != nil {
			t.Fatalf("the provider's own surface refuses the body: %v\n%s", err, body)
		}
		if got.Model != to.model {
			t.Errorf("the body is for the model %q", got.Model)
		}
		all = append(all, got)
	}
	return all
}

// classes returns the classes of uninspected input in a request.
func classes(rs ...*Request) map[string]bool {
	out := map[string]bool{}
	for _, r := range rs {
		for _, p := range r.Parts {
			if class := p.Kind.Class(); class != "" {
				out[class] = true
			}
		}
		if len(r.ServerTools()) > 0 {
			out[ClassServerTools] = true
		}
	}
	return out
}

// inlineText returns the texts of a request that keep takes. A text that is
// JSON gives each of the names, strings and numbers in it, since one dialect
// has an object where another one has a string that holds it.
func inlineText(keep func(Part, Text) bool, rs ...*Request) map[string]bool {
	out := map[string]bool{}
	for _, r := range rs {
		for _, s := range r.Texts {
			if !keep(r.Parts[s.Part], s) {
				continue
			}
			text := r.TextBytes(nil, s)
			x, err := jsonval.NewIndex(text, jsonval.IndexOptions{})
			if err != nil || x.Kind(0) != jsonval.KindObjectStart {
				out[string(text)] = true
				continue
			}
			for p := range x.All(0) {
				switch x.Kind(p) {
				case jsonval.KindName, jsonval.KindString:
					out[x.Text(p)] = true
				case jsonval.KindNumber:
					out[string(x.Raw(p))] = true
				default:
				}
			}
		}
	}
	return out
}

// allowed returns the texts that a provider may get in place of the request r:
// those of the client, and what the Node puts beside them.
func allowed(to target, r *Request) map[string]bool {
	out := inlineText(func(Part, Text) bool { return true }, r)
	// The names of fields that hold text and that the Node names itself, the
	// type of arguments that have none, the member that holds the text of a
	// result, the words for reasoning, for none of it and for its summary, and the
	// text that Anthropic gets with a signature of its own.
	for _, s := range []string{
		"stop", "stop_sequences", "stopSequences", "type", "object", "properties", "description", "output",
		"thinking", "disabled", "adaptive", "display", "summarized", "omitted", "",
	} {
		out[s] = true
	}
	// The IDs of calls in a form that the dialect takes, and those of calls
	// that have none.
	f := &form{to: Endpoint{Dialect: to.dialect}}
	for _, p := range r.Parts {
		if p.Kind != KindToolCall && p.Kind != KindToolResult {
			continue
		}
		if p.ID != (Span{}) {
			out[jsonval.Unescaped(f.fit(r.inside(p.ID)))] = true
		} else {
			for i := range p.Message + 1 {
				out[string(f.fit([]byte("call_"+strconv.Itoa(i))))] = true
			}
		}
	}
	// The texts of one result as a single one, where a dialect has no list of
	// them.
	joined := map[int]string{}
	for _, s := range r.Texts {
		if p := r.Parts[s.Part]; p.Kind == KindToolResult && s.Span != p.ID && s.Span != p.Name {
			joined[p.Message] += string(r.TextBytes(nil, s))
		}
	}
	for _, s := range joined {
		out[s] = true
	}
	// The text of a file of plain text, where a dialect takes it as text, and
	// the neutral names of documents.
	files := 0
	for _, p := range r.Parts {
		if p.Kind != KindMedia {
			continue
		}
		files++
		out["document-"+strconv.Itoa(files)] = true
		if _, data, ok := strings.Cut(r.String(p.Value), ","); ok {
			if text, err := base64.StdEncoding.DecodeString(data); err == nil {
				out[string(text)] = true
			}
		}
	}
	return out
}

// checkMeaning checks that what the provider gets says no more and no less
// than what the client has sent.
func checkMeaning(t *testing.T, to target, r *Request, c *Call) {
	t.Helper()
	got := received(t, to, r, c)
	if got == nil {
		return
	}
	seen := classes(r)
	for class := range classes(got...) {
		if !seen[class] {
			t.Errorf("the body has %s, and the client's has %v", class, slices.Sorted(maps.Keys(seen)))
		}
	}
	ids := 0
	for _, g := range got {
		ids += len(g.StoredIDs)
	}
	if want := len(r.StoredIDs) + len(r.Items); ids > 0 && (to.dialect != v1alpha1.AIDialectOpenAI || ids != want) {
		t.Errorf("the body names %d stored IDs, and the client's %d", ids, want)
	}
	known := allowed(to, r)
	sent := inlineText(func(Part, Text) bool { return true }, got...)
	for text := range sent {
		if !known[text] {
			t.Errorf("the client has not sent the text %q", text)
		}
	}
	// What the messages say, and the schema of the answer without its name. The
	// ID of a call may have given way to another one, and the message with a
	// result names its function once more.
	said := func(p Part, s Text) bool {
		switch p.Kind {
		case KindText, KindRefusal:
			return p.Message >= 0
		case KindToolCall:
			return s.Span != p.ID
		case KindToolResult:
			return s.Span != p.ID && s.Span != p.Name
		case KindSchema:
			return !has("response_format.json_schema.name text.format.name", []byte(r.Field(s.Span)))
		default:
			return false
		}
	}
	all := strings.Join(slices.Collect(maps.Keys(sent)), "\x00")
	for text := range inlineText(said, r) {
		if strings.TrimSpace(text) != "" && !strings.Contains(all, text) {
			t.Errorf("the provider does not get the text %q", text)
		}
	}
}
