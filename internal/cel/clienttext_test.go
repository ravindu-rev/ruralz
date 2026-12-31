// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import "testing"

// TestClientText: which transform.request bodies write text of a client as
// it is. The type of the result decides whether text is written as it is, and
// the values that it is made of whether a client's text is in it.
func TestClientText(t *testing.T) {
	const prompt = `'{"model": "chat", "messages": [{"role": "user", "content": "'`
	tests := []struct {
		name string
		body string
		want bool
	}{
		// Text of a client.
		{name: "a body field between pieces of JSON", body: prompt + ` + request.body.question + '"}]}'`, want: true},
		{name: "a header field", body: prompt + ` + request.headers["x-question"] + '"}]}'`, want: true},
		{name: "a claim", body: prompt + ` + string(auth.claims.name) + '"}]}'`, want: true},
		{name: "the name of the Consumer", body: prompt + ` + consumer.name + '"}]}'`, want: true},
		{name: "a string alone", body: `string(request.body.request)`, want: true},
		{name: "a field that is known to be a string", body: `request.path`, want: true},
		{name: "bytes", body: `bytes(request.body.question)`, want: true},
		{name: "decoded bytes", body: `base64.decode(request.headers["x-request"])`, want: true},
		{name: "a format", body: `'{"input": "%s"}'.format([request.body.question])`, want: true},
		{name: "a placeholder that is replaced", body: `'{"input": "QUESTION"}'.replace("QUESTION", request.body.question)`, want: true},
		{name: "a list that is joined", body: `["{", request.body.fields, "}"].join("")`, want: true},
		{name: "a map that is read", body: `'{"input": "' + {"a": request.body.question}["a"] + '"}'`, want: true},
		{name: "a map whose keys are joined", body: `'{"' + {request.path: 1}.map(k, k).join("") + '": 1}'`, want: true},
		{name: "a macro over the messages", body: `'{"input": "' + request.body.messages.map(m, m.content).join(" ") + '"}'`, want: true},
		{name: "a macro that adds the text", body: `'{"input": "' + ["a", "b"].map(n, n + request.query["q"]).join(" ") + '"}'`, want: true},
		{name: "a macro in a macro", body: `'{"input": "' + [1].map(i, [2].map(j, request.path).join("")).join("") + '"}'`, want: true},
		{name: "a macro variable with the name of a variable", body: `'{"input": "' + request.query.map(route, route).join("") + '"}'`, want: true},
		{name: "one branch of a ternary", body: `has(request.body.question) ? '{"input": "' + request.body.question + '"}' : '{"input": ""}'`, want: true},
		{name: "a branch beside one that is written as JSON", body: `request.query["raw"] == "1" ? dyn('{"input": "' + request.body.question + '"}') : dyn({"input": request.body.question})`, want: true},
		{name: "a branch of a branch", body: `source.port > 0 ? dyn(request.body) : (source.port == 0 ? dyn("{" + request.body.fields + "}") : dyn(null))`, want: true},
		{name: "a ternary within the text", body: `'{"input": "' + (source.port > 0 ? request.body.question : "none") + '"}'`, want: true},

		// Values that are written as JSON.
		{name: "a map", body: `{"model": "chat", "messages": [{"role": "user", "content": request.body.question}]}`},
		{name: "a map with joined text in it", body: `{"input": "Explain " + request.body.topic}`},
		{name: "a list", body: `[request.body.question]`},
		{name: "a map in each branch", body: `has(request.body.question) ? {"input": request.body.question} : {"input": ""}`},
		{name: "a number", body: `int(request.body.n)`},

		// A value of the client's own, with nothing around it.
		{name: "the body", body: `request.body`},
		{name: "a field of the body", body: `request.body.request`},

		// Text without anything of a client.
		{name: "a constant", body: `'{"model": "chat", "messages": []}'`},
		{name: "constant bytes", body: `b'{}'`},
		{name: "names of the operator", body: `'{"model": "' + upstream.name + '", "user": "' + route.name + '"}'`},
		{name: "a time", body: `'{"input": "It is ' + string(now) + '"}'`},
		{name: "a number of the client", body: `'{"max_tokens": ' + string(int(request.body.n)) + ', "stream": ' + string(request.body.stream == true) + '}'`},
		{name: "the size of a list of the client", body: `'{"n": ' + string(request.body.messages.size()) + '}'`},
		{name: "a choice between constants", body: `request.headers["accept-language"].startsWith("de") ? '{"input": "Hallo"}' : '{"input": "Hello"}'`},
		{name: "a choice within the text", body: `'{"input": "' + (request.query["lang"] == "de" ? "Hallo" : "Hello") + '"}'`},
		{name: "a macro over constants", body: `'{"input": "' + ["a", "b"].map(request, request + "!").join(" ") + '"}'`},
	}
	c := newCompiler(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := c.ClientText(tc.body); err != nil || got != tc.want {
				t.Errorf("ClientText(%q) = %v, %v, want %v", tc.body, got, err, tc.want)
			}
		})
	}
}

// TestClientTextNeedsAnExpression: a source that does not check at the place
// is an error, not a body without text of a client.
func TestClientTextNeedsAnExpression(t *testing.T) {
	c := newCompiler(t)
	for name, src := range map[string]string{
		"a syntax error":              `"{" +`,
		"a variable of another place": `"{" + response.body.answer + "}"`,
		"an unknown field":            `request.question`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := c.ClientText(src); err == nil {
				t.Errorf("ClientText(%q) = %v, want an error", src, got)
			}
		})
	}
}
