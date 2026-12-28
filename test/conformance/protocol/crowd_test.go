// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// buffersDoc is the document of the rule that a crowd checks: whatever bodies clients
// send at once, the live heap of a Node is what it holds without bodies plus
// limits.maxBufferedBytes.
const buffersDoc = "docs/architecture/02-configuration-model.md#body-buffering-and-limits"

const (
	// crowdSize is how many requests a crowd has, each on a connection of its own.
	crowdSize = 64
	// crowdBuffers is limits.maxBufferedBytes of a Node that a crowd comes to. Bodies may
	// have three quarters of it, so there is never room for all of the crowd.
	crowdBuffers = 16 << 20
	// crowdBody is the longest body that such a Node takes from either side. Those of a
	// crowd are shorter, but many times as long once something reads them.
	crowdBody = 1 << 20
	// crowdRequest is what a request takes beside the budget: the buffers of the
	// connections to both sides, its header sections and its record
	// (docs/architecture/03-data-plane.md "Bounded resources").
	crowdRequest = 64 << 10
	// crowdWindow is what a client sends on a stream of HTTP/2 before anybody reads it
	// ("HTTP/2 unread request data" there).
	crowdWindow = 64 << 10
	// crowdDense is how much of a body is made of values that take many times their own
	// length once something reads them, and crowdFilled how much is one text.
	crowdDense  = 40 << 10
	crowdFilled = 200 << 10
)

// crowdGateway writes the Gateway of a Node that a crowd comes to.
func (b *graphQLBundle) crowdGateway() {
	b.gateway("crowded", fmt.Sprintf("  limits: {maxRequestBodyBytes: %[1]d, maxResponseBodyBytes: %[1]d, maxChunkBytes: %[1]d, maxBufferedBytes: %[2]d}\n", crowdBody, crowdBuffers))
}

// patientUpstream are the lines of an Upstream that no failure of a leg ejects or shuts, and
// whose requests are sent once.
const (
	calmUpstream    = "\n  circuitBreaker: {failureWhen: 'false'}"
	patientUpstream = calmUpstream + once
)

// patientRoute are the lines of a Route that waits for its Upstream as long as a case needs.
func patientRoute() string { return "  timeout: " + callTimeout.String() + "\n" }

// crowdEnv is added to the environment of such a Node: a garbage collection stops it, so
// that what one finds in use is what was in use at that moment, without what became
// garbage while it ran.
func crowdEnv() []string { return []string{"GODEBUG=gcstoptheworld=1"} }

// crowd is many requests at once to one Node, which has room for few of them.
type crowd struct {
	*gateway
	p proto
	// kinds is how many kinds of requests there are, which come one after the other, and
	// request returns the request number i. The Upstream keeps a held one waiting until
	// release, so that the Node holds as many as it ever can, and arrived returns how many
	// requests it has got.
	kinds   int
	request func(t *testing.T, i int, held bool) request
	arrived func() int
	release func()
	// answered checks the answer to the request number i, and reports whether it is that of
	// the Upstream. Any other says that the Node has no room for the request, RZ-RT-004.
	answered func(t *testing.T, i int, r *response) bool
	// serves checks that the Node serves a request like that of any client.
	serves func(t *testing.T)
}

// alone checks that the Node serves a request of each kind when it comes by itself, and
// one like that of any client.
func (c crowd) alone(t *testing.T) {
	t.Helper()
	c.serves(t)
	for i := range c.kinds {
		if !c.answered(t, i, c.do(t, c.p, c.request(t, i, false))) {
			t.Fatalf("the Node has no room for request %d alone", i)
		}
	}
}

// come has the crowd come and go: the Node takes no more memory than its budget has and
// what each request takes beside it, refuses the others in the words of their protocol,
// and serves on with nothing of the crowd left.
func (c crowd) come(t *testing.T) {
	t.Helper()
	c.alone(t)
	ctx := guard(t, 2*holdWait)
	idle, before := c.liveHeap(ctx, t), c.arrived()
	type answer struct {
		i   int
		r   *response
		err error
	}
	answers := make(chan answer, crowdSize)
	for i := range crowdSize {
		r := c.request(t, i, true)
		go func() {
			res, err := c.send(ctx, c.p, r)
			answers <- answer{i, res, err}
		}()
	}
	var ended []answer
	var most int64
	// look takes the answers that have come, and says what the Node holds.
	look := func() int64 {
		for range len(answers) {
			ended = append(ended, <-answers)
		}
		held := c.liveHeap(ctx, t) - idle
		most = max(most, held)
		return held
	}
	var full int64
	for all := false; !all; {
		all = len(ended)+c.arrived()-before >= crowdSize
		full = look()
	}
	c.release()
	for len(ended) < crowdSize {
		look()
	}
	served := 0
	for _, a := range ended {
		if a.err != nil {
			t.Fatalf("request %d: %v", a.i, a.err)
		}
		c.capture(a.r)
		if c.answered(t, a.i, a.r) {
			served++
		}
		if t.Failed() {
			t.Fatalf("that was request %d", a.i)
		}
	}
	left := c.liveHeap(ctx, t) - idle
	t.Logf("%d of %d requests are served; at most %d bytes of heap more than without them, %d while the Upstream had them, %d afterwards", served, crowdSize, most, full, left)
	beside := crowdRequest
	if c.p != h1 {
		beside += crowdWindow
	}
	if limit := int64(crowdBuffers + crowdSize*beside); most > limit {
		t.Errorf("the Node took %d bytes, want no more than the %d of limits.maxBufferedBytes and %d for each of %d requests", most, crowdBuffers, beside, crowdSize)
	}
	// Which of them are served is a matter of time. Where each takes more once the Upstream
	// answers, it may be none.
	if served == crowdSize {
		t.Errorf("all of %d requests are served, want some that the Node has no room for", crowdSize)
	}
	for held := 1.0; held != 0; {
		var err error
		if held, err = c.metrics(ctx, t).Value(catalog.NodeBufferedBytes, nil); err != nil {
			t.Fatal(err)
		}
	}
	c.alone(t)
}

// send sends r over p, on a connection of its own, and reads the answer. Any goroutine may
// call it.
func (g *gateway) send(ctx context.Context, p proto, r request) (*response, error) {
	var protocols http.Protocols
	protocols.SetHTTP1(p == h1)
	protocols.SetUnencryptedHTTP2(p == h2c)
	tr := &http.Transport{Protocols: &protocols, DisableCompression: true}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, r.method(), p.scheme()+"://"+g.addr(p)+r.Target, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	for _, f := range r.Header {
		req.Header.Add(f[0], f[1])
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return &response{Proto: res.Proto, Status: res.StatusCode, Header: res.Header, Body: b, Trailer: res.Trailer}, nil
}

// repeated returns item so often behind the other, with a comma between, that they have
// about size bytes.
func repeated(item string, size int) string {
	return strings.TrimSuffix(strings.Repeat(item+",", max(size/(len(item)+1), 1)), ",")
}

// crowdValues returns JSON objects that take many times their own length once something
// reads them.
func crowdValues() []string {
	var members strings.Builder
	for i := 0; members.Len() < crowdDense; i++ {
		fmt.Fprintf(&members, `"%s":1,`, strconv.FormatInt(int64(i), 36))
	}
	nested := strings.Repeat(`{"":`, 30) + "1" + strings.Repeat("}", 30)
	out := []string{"{" + members.String() + `"text":"` + strings.Repeat("t", crowdFilled) + `"}`}
	for _, item := range []string{`{"a":1}`, `1`, `{}`, nested} {
		out = append(out, `{"list":[`+repeated(item, crowdDense)+`],"text":"`+strings.Repeat("t", crowdFilled)+`"}`)
	}
	return append(out, `{"list":[`+repeated(`{"a":1}`, crowdFilled)+`]}`)
}

// TestCrowdOfOperations checks a crowd of GraphQL operations with large variables, which
// a Policy reads.
func TestCrowdOfOperations(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, graphQLRoutes())
	t.Logf("rule: %s", buffersDoc)
	n := &operationNode{}
	n.start(t, newTopology(t), func() []byte {
		var b graphQLBundle
		b.crowdGateway()
		b.policy("reads", "authz.cel", `{rule: 'size(request.body.variables) >= 0'}`)
		b.upstream("service", "graphql", n.origin.addr(upH1), patientUpstream)
		b.route("operations", "path: {prefix: /graphql/}", toUpstream("service")+patientRoute(), "reads")
		return []byte(b.text.String())
	}, crowdEnv()...)
	const document, normal = "query Store($all: Input) { store(all: $all) }", "query Store($all:Input){store(all:$all)}"
	result := `{"data":{"store":[` + repeated(`{"a":1}`, crowdFilled) + `]}}`
	id, alone := n.origin.newCase(), n.origin.newCase()
	for _, id := range []string{id, alone} {
		n.origin.answers(id, given{status: http.StatusOK, header: http.Header{"Content-Type": {resultType}}, body: result, held: id != alone})
	}
	values := crowdValues()
	crowd{
		gateway: n.gateway, p: h1, kinds: len(values),
		request: func(_ *testing.T, i int, held bool) request {
			of := id
			if !held {
				of = alone
			}
			return request{
				Method: http.MethodPost, Target: "/graphql/" + bGraphQL, Header: withCase(of, [2]string{"Content-Type", jsonType}),
				Body: []byte(operationBody(document, `"variables":{"all":`+values[i%len(values)]+`}`)),
			}
		},
		arrived: func() int { return len(n.origin.requests(id)) },
		release: func() { n.origin.releaseCase(id) },
		answered: func(t *testing.T, _ int, r *response) bool {
			t.Helper()
			if r.Status == http.StatusOK && string(r.Body) == result {
				return true
			}
			wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-004")
			return false
		},
		serves: func(t *testing.T) {
			t.Helper()
			r := n.ask(t, h1, "/graphql/"+bGraphQL, operationBody(document, `"variables":{"all":{"id":7}}`))
			wantResult(t, r, operationSeen{Query: normal, OperationName: "Store", Variables: json.RawMessage(`{"all":{"id":7}}`)})
		},
	}.come(t)
}

// crowdItem is an Item of the shop with a long name, and with empty tags and parts by the
// thousand, which take many times their own length once something reads its JSON form.
type crowdItem struct {
	name        string
	tags, parts int
	// part is each of the parts as a message, and partText as JSON.
	part, partText string
}

// crowdItems returns the Items of a crowd. The name of the last one takes six times its
// length in JSON.
func crowdItems() []crowdItem {
	name := strings.Repeat("n", crowdFilled)
	deep, deepText := "", "{}"
	for range 30 {
		deep, deepText = string(protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), deep)), `{"parts":[`+deepText+`]}`
	}
	return []crowdItem{
		{name: name, tags: crowdDense / len(`"",`)},
		{name: name, parts: crowdDense / len(`{},`), partText: "{}"},
		{name: name, parts: crowdDense / len(`{"count":"1"},`), part: counted(1), partText: `{"count":"1"}`},
		{name: name, parts: crowdDense / len(deepText), part: deep, partText: deepText},
		{tags: crowdFilled / len(`"",`)},
		{name: strings.Repeat("\x01", (crowdDense+crowdFilled)/len(`\u0001`))},
	}
}

// message returns the Item as a message, with the count, and with tags behind its own.
func (c crowdItem) message(count uint64, tags ...string) string {
	b := []byte(named(c.name))
	if c.name == "" {
		b = nil
	}
	b = append(b, counted(count)...)
	field := func(number protowire.Number, v string) {
		b = protowire.AppendString(protowire.AppendTag(b, number, protowire.BytesType), v)
	}
	for range c.parts {
		field(5, c.part)
	}
	for range c.tags {
		field(4, "")
	}
	for _, tag := range tags {
		field(4, tag)
	}
	return string(b)
}

// text returns the same as JSON, whose members stand in the order of the fields.
func (c crowdItem) text(count uint64, tags ...string) string {
	var members []string
	if c.name != "" {
		members = append(members, `"name":`+quoted(c.name))
	}
	members = append(members, fmt.Sprintf(`"count":"%d"`, count))
	if c.parts > 0 {
		members = append(members, `"parts":[`+strings.Join(slices.Repeat([]string{c.partText}, c.parts), ",")+`]`)
	}
	all := slices.Repeat([]string{`""`}, c.tags)
	for _, tag := range tags {
		all = append(all, quoted(tag))
	}
	if len(all) > 0 {
		members = append(members, `"tags":[`+strings.Join(all, ",")+`]`)
	}
	return "{" + strings.Join(members, ",") + "}"
}

// TestCrowdOfCalls checks two crowds on a Node in front of a gRPC service: one of calls
// whose messages are large in their JSON form, which Policies read on both ways and change
// on the way there, and one of requests with JSON bodies that become such calls.
func TestCrowdOfCalls(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, grpcRoutes())
	t.Logf("rule: %s", buffersDoc)
	set := restSet(t, "items", sPlain)
	g := startCallNode(t, pinned{shopFile: set}, func(g *callNode) []byte {
		var b graphQLBundle
		b.crowdGateway()
		b.policy("counts", "transform.request", `{set: [{target: body, name: count, valueExpression: 'size(request.body) > 0 ? "7" : "0"'}]}`)
		b.policy("reads", "transform.response\n  when: 'size(response.body) < 0'", `{set: [{target: header, name: x-read, valueExpression: '"1"'}]}`)
		b.upstream("shop", "grpc", g.shop.addr(shopPlain), patientUpstream+"\n"+strings.TrimSuffix(describedBy(shopFile, set), "\n"))
		b.route("calls", "grpc: {service: "+shopPackage+"."+sPlain+", method: "+mPut+"}", toUpstream("shop")+patientRoute(), "counts", "reads")
		b.route("requests", "path: {prefix: "+apiPath(sPlain)+"/}", toUpstream("shop")+patientRoute(), "counts", "reads")
		return []byte(b.text.String())
	}, crowdEnv()...)
	items := crowdItems()
	// waiting returns the fields of a call that waits, and those of one that does not, and
	// what a crowd needs to know of the first.
	waiting := func() (header func(held bool) [][2]string, arrived func() int, release func()) {
		id, alone := g.shop.newCase(), g.shop.newCase()
		return func(held bool) [][2]string {
				if !held {
					return asCase(alone)
				}
				return asCase(id, doHold)
			}, func() int { return len(g.shop.calls(id)) }, func() {
				for _, v := range g.shop.calls(id) {
					v.end()
				}
			}
	}

	t.Run("gRPC", func(t *testing.T) {
		header, arrived, release := waiting()
		c := rpc{by: inGRPC, service: sPlain, method: mPut}
		crowd{
			gateway: g.gateway, p: h2c, kinds: len(items), arrived: arrived, release: release,
			request: func(t *testing.T, i int, held bool) request {
				t.Helper()
				c := c
				c.header, c.msgs = header(held), []string{items[i%len(items)].message(1)}
				return c.request(t)
			},
			answered: func(t *testing.T, i int, r *response) bool {
				t.Helper()
				o := c.read(t, r)
				if o.code == codes.OK {
					c.wantReplies(t, o, []string{tagged(items[i%len(items)].message(7), mPut)})
					return true
				}
				c.wantRefused(t, o, codes.Unavailable, "RZ-RT-004", "")
				return false
			},
			serves: func(t *testing.T) {
				t.Helper()
				c := rpc{by: inGRPC, service: sPlain, method: mPut, header: asCase(g.shop.newCase()), msgs: []string{item("pen", 1)}}
				c.wantReplies(t, g.invoke(t, h2c, c), []string{tagged(item("pen", 7), mPut)})
			},
		}.come(t)
	})

	t.Run("transcoding", func(t *testing.T) {
		post := func(header [][2]string, body string) request {
			return request{Method: http.MethodPost, Target: apiPath(sPlain) + "/items", Header: append(header, jsonBody()), Body: []byte(body)}
		}
		header, arrived, release := waiting()
		crowd{
			gateway: g.gateway, p: h1, kinds: len(items), arrived: arrived, release: release,
			request: func(_ *testing.T, i int, held bool) request {
				return post(header(held), items[i%len(items)].text(1))
			},
			answered: func(t *testing.T, i int, r *response) bool {
				t.Helper()
				if r.Status == http.StatusOK {
					wantJSON(t, r, http.StatusOK, items[i%len(items)].text(7, mPut))
					return true
				}
				wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-004")
				return false
			},
			serves: func(t *testing.T) {
				t.Helper()
				wantJSON(t, g.do(t, h1, post(asCase(g.shop.newCase()), `{"name":"pen","count":"1"}`)), http.StatusOK, `{"name":"pen","count":"7","tags":["Put"]}`)
			},
		}.come(t)
	})
}

// TestCrowdOfModelCalls checks a crowd of requests to models whose bodies have thousands
// of messages or tools, or one long text. A guardrail changes them and the answers, and
// half of them go to a provider with another API.
func TestCrowdOfModelCalls(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", buffersDoc)
	top := newTopology(t)
	n := &gateway{top: top, tls: top.ClientTLS()}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	secrets := listenerSecrets(t, top)
	var b graphQLBundle
	b.crowdGateway()
	document := func(kind, name, spec string) { b.text.WriteString(document(kind, name, spec)) }
	mocks := map[v1alpha1.AIDialect]*mockai.Server{}
	gate := mockai.NewGate()
	said := strings.Repeat(guardedName+" ", crowdFilled/20)
	var names []string
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
		name, key := string(d), top.Canary()
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}, LogSize: -1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		for model, holds := range map[string][]mockai.Hold{"held": {{Gate: gate}}, "alone": nil} {
			if err := mock.SetModel(model, mockai.Answer{Text: []string{said}, Holds: holds}); err != nil {
				t.Fatal(err)
			}
		}
		mocks[d], secrets["file:"+guardedKey(name)] = mock, []byte(key)
		document("AIProvider", name, "\n  dialect: "+name+"\n  baseUrl: "+mock.URL()+"\n  credentials:\n    apiKey: {secretRef: {provider: file, name: "+guardedKey(name)+"}}")
		for _, of := range []string{"held", "alone", "free"} {
			document("AIModel", name+"-"+of, "\n  strategy: fallback\n  limits: {maxOutputTokens: 100000}\n  candidates: [{name: only, provider: "+name+", model: "+of+"}]")
			names = append(names, "{name: "+name+"-"+of+"}")
		}
	}
	b.policy("hides", "ai.guardrail", "{detectors: [{name: "+guardedDetector+", denyList: [project nightjar]}], action: redact}")
	document("Upstream", "models", "\n  protocol: ai\n  ai:\n    surface: openai\n    models: ["+strings.Join(names, ", ")+"]"+calmUpstream)
	b.route("models", "path: {prefix: /v1/}", toUpstream("models")+patientRoute(), "hides")
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: []byte(b.text.String()), Secrets: secrets, Env: crowdEnv()})
	if err != nil {
		t.Fatal(err)
	}
	n.node = nodes[0]

	message := func(text string) string { return `{"role":"user","content":` + quoted(text) + `}` }
	asks := func(model, messages, more string) request {
		return request{
			Method: http.MethodPost, Target: "/v1/chat/completions", Header: [][2]string{{"Content-Type", "application/json"}},
			Body: []byte(`{"model":"` + model + `","max_completion_tokens":100000,"messages":[` + messages + `]` + more + `}`),
		}
	}
	var tools []string
	for i := range crowdFilled / 64 {
		tools = append(tools, fmt.Sprintf(`{"type":"function","function":{"name":"f%d","parameters":{}}}`, i))
	}
	kinds := []func(model string) request{
		func(model string) request { return asks(model, repeated(message("a"), crowdDense+crowdFilled), "") },
		func(model string) request {
			return asks(model, repeated(message(guardedName), crowdDense+crowdFilled), "")
		},
		func(model string) request {
			return asks(model, message(strings.Repeat(guardedName+"\n", crowdFilled/20)), "")
		},
		func(model string) request {
			return asks(model, message("a"), `,"tools":[`+strings.Join(tools, ",")+`]`)
		},
	}
	hidden := strings.ReplaceAll(said, guardedName, guardedMark)
	crowd{
		gateway: n, p: h1, kinds: 2 * len(kinds),
		request: func(_ *testing.T, i int, held bool) request {
			model := string([]v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic}[i/len(kinds)%2])
			if held {
				return kinds[i%len(kinds)](model + "-held")
			}
			return kinds[i%len(kinds)](model + "-alone")
		},
		arrived: func() (all int) {
			for _, mock := range mocks {
				all += mock.Stats().Received
			}
			return all
		},
		release: gate.Open,
		answered: func(t *testing.T, _ int, r *response) bool {
			t.Helper()
			if r.Status == http.StatusOK {
				if got := readChat(t, r, false).text; got != hidden {
					t.Errorf("the client reads %s, want the text of the provider with the markers of the guardrail", brief([]byte(got)))
				}
				return true
			}
			wantAPIError(t, string(v1alpha1.AIDialectOpenAI), r.Body, http.StatusServiceUnavailable, "RZ-RT-004", "")
			return false
		},
		serves: func(t *testing.T) {
			t.Helper()
			for d := range mocks {
				if got := readChat(t, n.do(t, h1, asks(string(d)+"-free", message("Hi"), "")), false).text; got != "Hello from the mock" {
					t.Errorf("the client reads %q, want the text of the provider", got)
				}
			}
		},
	}.come(t)
}
