// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The answers of GraphQL to a client that takes nothing but an event stream
// (docs/architecture/07-multi-protocol.md "Clients of events alone"): what
// any other client gets as a response of its own comes as one event, with status 200.

// inEvents is what a client gets of the one result of an operation in an event stream.
func inEvents(result string) string { return eventOf(result) + lastEvent }

// forEvents returns the POST or the GET of the operation document on path, by a client
// that accepts accept.
func (n *served) forEvents(method, path, document, accept string) *http.Request {
	n.t.Helper()
	if method == http.MethodGet {
		return n.request(method, path+"?query="+url.QueryEscape(document), "", "Accept", accept)
	}
	return n.request(method, path, operation(document, ""), "Accept", accept, "Content-Type", "application/json")
}

// TestAnswerInEvents covers each answer that GraphQL itself gives, for each way to serve an
// operation and each form of the request: the result of a query and of a mutation, a refused
// document, and a bound of validation.graphql. A client that accepts an event stream alone
// gets the result that another one gets as a response, as one event with status 200. What
// the records of the Node say of the answer stays, but for its protocol and its status.
func TestAnswerInEvents(t *testing.T) {
	mutations := map[string]string{"pass-through": "mutation{pay}", "federation": `mutation{lend(isbn:"2",to:"p1"){id}}`}
	for way, of := range ways() {
		for _, tt := range []struct {
			name, document string
			status         int
			code           string
		}{
			{"a query", overdue, http.StatusOK, ""},
			{"a mutation", mutations[way], http.StatusOK, ""},
			{"a document that does not parse", "{me{", http.StatusBadRequest, "RZ-RT-033"},
			{"a bound of the Policy", "query{a:overdue{id}}", http.StatusBadRequest, "RZ-RT-033"},
		} {
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				if method == http.MethodGet && strings.HasPrefix(tt.document, "mutation") {
					continue
				}
				t.Run(way+" of "+tt.name+" in a "+method, func(t *testing.T) {
					n := of.open(t, attachedTo("Route", "rules"), operationRules("rules", `{maxAliases: 0}`, ""))
					defer n.resting()()
					m := handlertest.NewListener()
					n.active.Listeners[0].Metrics = m.M

					plain := n.do(n.forEvents(method, of.path, tt.document, eventsToo))
					want := plain.Body.String()
					wantForm(t, plain, tt.status, "application/json", want)
					if !strings.Contains(want, `"data"`) && !strings.Contains(want, `"errors"`) {
						t.Fatalf("the client of a result gets %s", want)
					}
					if rec := n.last(); rec.Protocol != protoLabel(emit.ProtoGraphQL) || rec.Status != tt.status || rec.Code != tt.code || rec.Messages {
						t.Errorf("record = %+v, want an operation that ended with %d %q", rec, tt.status, tt.code)
					}
					before := n.ups.take()

					res := n.do(n.forEvents(method, of.path, tt.document, eventsOnly))
					wantForm(t, res, http.StatusOK, eventsOnly, inEvents(want))
					h, results := res.Header(), int64(0)
					if h.Get("Vary") != "Accept" || h.Get("Cache-Control") != plain.Header().Get("Cache-Control") {
						t.Errorf("the events have the header section %v, want Vary: Accept and the Cache-Control of %v", h, plain.Header())
					}
					if tt.code == "" {
						results = 1
						if l := h["Content-Length"]; l != nil {
							t.Errorf("an event stream has the Content-Length %q", l)
						}
					}
					rec := n.last()
					if rec.Protocol != protoLabel(emit.ProtoSSE) || rec.Status != http.StatusOK || rec.Code != tt.code || rec.MessagesOut != results || rec.ResponseBytes != int64(res.Body.Len()) {
						t.Errorf("record = %+v, want an event stream of %d results that ended with %q", rec, results, tt.code)
					}
					origin := emit.OriginUpstream
					if tt.code != "" {
						origin = emit.OriginNode
					}
					if got, want := m.Requests.Events(), (handlertest.ListenerRequest{Protocol: emit.ProtoSSE, Status: http.StatusOK, Origin: origin}); len(got) != 2 || got[1] != want {
						t.Errorf("counted %+v, want %+v at the end", got, want)
					}
					got := n.ups.take()
					if len(got) != len(before) || (len(got) == 0) != (tt.code != "") {
						t.Fatalf("the services got %d requests of the one client and %d of the other", len(before), len(got))
					}
					for i := range got {
						if accept := got[i].header.Get("Accept"); !strings.Contains(accept, gql.MediaTypeJSON) || strings.Contains(accept, eventsOnly) {
							t.Errorf("a service is asked for %q, want a result in JSON", accept)
						}
						if got[i].uri != before[i].uri || got[i].body != before[i].body {
							t.Errorf("a service got %s %s, want %s %s", got[i].uri, got[i].body, before[i].uri, before[i].body)
						}
					}
				})
			}
		}
	}
}

// TestUnknownHashInEvents covers the two answers of the persisted queries protocol, whose
// status is 200 for any client: that nobody knows the hash comes as an event, and the
// document that the client sends next is registered and has its result as an event too.
func TestUnknownHashInEvents(t *testing.T) {
	const unknown = `{"errors":[{"message":"PersistedQueryNotFound","extensions":{"code":"PERSISTED_QUERY_NOT_FOUND"}}]}`
	n := talks{}.open(t)
	defer n.resting()()
	hash := strings.TrimPrefix(persisted(me), `"extensions":`)
	for _, tt := range []struct {
		name string
		with []string
		want string
	}{
		{"the hash alone", []string{"extensions", hash}, unknown},
		{"the document with its hash", []string{"query", me, "extensions", hash}, mine},
		{"the hash alone once more", []string{"extensions", hash}, mine},
	} {
		res := n.do(n.request(http.MethodGet, inQuery(tt.with...), "", "Accept", eventsOnly))
		wantForm(t, res, http.StatusOK, eventsOnly, inEvents(tt.want))
		if rec := n.last(); rec.Code != "" || rec.Protocol != protoLabel(emit.ProtoSSE) {
			t.Errorf("%s: record = %+v, want an event stream without a code", tt.name, rec)
		}
	}
}

// TestRefusedInEventsForItsRoute covers the operations that are refused where the Node reads
// them to choose a Route by match.graphql, before there is one and once the whole body is
// there: the words are GraphQL's, so they come as an event, whatever the Upstreams speak. A
// request that no Route is for gets the problem document of any other.
func TestRefusedInEventsForItsRoute(t *testing.T) {
	n := newServed(t, nil, answered)
	n.apply(nil, edge(""), webUpstream(), selecting("queries", "{operationType: query}", "web", ""))
	defer n.resting()()
	fill := `,"variables":{"x":"` + strings.Repeat("x", gql.PrefixBytes) + `"}`
	for _, tt := range []struct {
		name, body, route, code string
	}{
		{"before its Route", operation("{me{", ""), unmatchedRoute, "RZ-RT-033"},
		{"by the rest of its body", operation("query A{a}mutation B{b}", `,"operationName":"A"`+fill+`,"operationName":"B"`), "queries", "RZ-RT-028"},
	} {
		plain, res := n.ask("/graphql", tt.body, "Accept", eventsToo), n.ask("/graphql", tt.body, "Accept", eventsOnly)
		wantForm(t, plain, http.StatusBadRequest, "application/json", plain.Body.String())
		wantForm(t, res, http.StatusOK, eventsOnly, inEvents(plain.Body.String()))
		if rec := n.last(); rec.Route != tt.route || rec.Code != tt.code || rec.Status != http.StatusOK || rec.Protocol != protoLabel(emit.ProtoSSE) {
			t.Errorf("%s: record = %+v, want an event stream of Route %s with %s", tt.name, rec, tt.route, tt.code)
		}
	}
	wantProblem(t, n.ask("/graphql", operation("mutation{pay}", ""), "Accept", eventsOnly), http.StatusNotFound, "RZ-RT-001")
	// The answers of a Route to http Upstreams are the business of these.
	if res := n.ask("/graphql", operation(me, ""), "Accept", eventsOnly); res.Code != http.StatusOK || res.Body.String() != mine {
		t.Errorf("answered %d %s, want the answer of the Upstream as it is", res.Code, res.Body)
	}
	if got := n.one(); got.header.Get("Accept") != eventsOnly {
		t.Errorf("the Upstream is asked for %q, want what the client accepts", got.header.Get("Accept"))
	}
}

// TestAnswerOfAPolicyKeepsItsStatus covers what a client that takes nothing but events gets
// from the Policies and from the Node where that is no answer of GraphQL: the response that
// any client gets, whatever shape its body has.
func TestAnswerOfAPolicyKeepsItsStatus(t *testing.T) {
	const own = `{"errors":[{"message":"not for you"}]}`
	says := func(at phase.Phase, status int) talks {
		res := &filter.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(own)}
		return talks{
			route: attached("own"), docs: []string{pluginPolicy("own", at.String(), "")},
			replace: plugins{"own": func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
				if p == phase.OnResponse {
					x.ReplaceResponse(res)
					return filter.Next()
				}
				return filter.Reply(res)
			}}.as(),
		}
	}
	page := reply{status: http.StatusServiceUnavailable, header: http.Header{"Content-Type": {"text/html"}}, body: "<html>later</html>"}
	for _, tt := range []struct {
		name string
		talks
		status int
		// code is that of a problem document, and body any other answer.
		code, body, contentType string
	}{
		{name: "a rate limit", talks: talks{route: attached("rare"), docs: []string{policy("rare", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 1, window: 1h, burst: 1}], localOnly: true}`, "")}}, status: http.StatusTooManyRequests, code: "RZ-RL-001"},
		{name: "an expression that denies", talks: talks{route: attached("nobody"), docs: []string{policy("nobody", v1alpha1.PolicyTypeAuthzCEL, `{rule: "false"}`, "")}}, status: http.StatusForbidden, code: "RZ-AUTH-010"},
		{name: "words of its own before the service", talks: says(phase.OnRequestBody, http.StatusForbidden), status: http.StatusForbidden, body: own, contentType: "application/json"},
		{name: "words of its own with status 200", talks: says(phase.OnRequestBody, http.StatusOK), status: http.StatusOK, body: own, contentType: "application/json"},
		{name: "words of its own in the place of a result", talks: says(phase.OnResponse, http.StatusForbidden), status: http.StatusForbidden, body: own, contentType: "application/json"},
		{name: "a service that nobody reaches", talks: talks{answer: func(sent) reply { return reply{err: errors.New("reset")} }}, status: http.StatusBadGateway, code: "RZ-UP-004"},
		{name: "a page of the service", talks: talks{answer: func(sent) reply { return page }}, status: page.status, body: page.body, contentType: "text/html"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			if tt.code == "RZ-RL-001" {
				n.ask("/graphql", operation(me, ""))
			}
			res := n.ask("/graphql", operation(me, ""), "Accept", eventsOnly)
			if tt.code != "" {
				wantProblem(t, res, tt.status, tt.code)
			} else {
				wantForm(t, res, tt.status, tt.contentType, tt.body)
			}
			if rec := n.last(); rec.Status != tt.status || rec.Code != tt.code || rec.Protocol != protoLabel(emit.ProtoGraphQL) || rec.Messages {
				t.Errorf("record = %+v, want an operation that ended with %d %q", rec, tt.status, tt.code)
			}
		})
	}
}

// TestPoliciesOfAnAnswerInEvents covers the Policies of an answer that goes out as an event:
// the response Phases see the response that any client gets, with its status, and onChunk
// the one result, which a refusal is not. The Policy that refuses has rejected the request,
// though its client gets a 200, which onLog reads.
func TestPoliciesOfAnAnswerInEvents(t *testing.T) {
	const key = "the key of a partner"
	seen, quota := &notes{}, &charger{}
	n := talks{
		edge:  "  telemetry:\n    accessLog:\n      when: 'response.status == 200'\n",
		route: attached("keys", "client", "calls", "rules"),
		docs: append(partner(key, 5), pluginPolicy("client", "onRequestBody, onResponse, onChunk, onLog", ""),
			operationRules("rules", `{maxAliases: 0}`, "")),
		replace: map[v1alpha1.PolicyType]filter.Factory{
			v1alpha1.PolicyTypePlugin: plugins{"client": seen.noting("client")}, v1alpha1.PolicyTypeQuota: chargers{quota},
		},
	}.open(t)
	defer n.resting()()
	wantForm(t, n.ask("/graphql", operation(me, ""), "Accept", eventsOnly, "X-Api-Key", key), http.StatusOK, eventsOnly, inEvents(mine))
	seen.want(t, "of a result", "client onRequestBody POST application/json "+operation(me, ""), "client onResponse 200", "client onChunk "+mine, "client onLog 200")
	if got, want := quota.settle(), (filter.Final{Status: http.StatusOK, LegStatus: http.StatusOK, Committed: true, UpstreamReached: true}); len(got) != 1 || got[0] != want {
		t.Errorf("the quota of a result settles with %+v, want %+v", got, want)
	}

	const aliased = "query{a:me{id}}"
	records := len(n.alog.Records())
	refused := n.ask("/graphql", operation(aliased, ""), "Accept", eventsOnly, "X-Api-Key", key)
	wantForm(t, refused, http.StatusOK, eventsOnly, inEvents(`{"errors":[`+errorAt("the operation has 1 alias, over the limit of 0", 1)+`]}`))
	seen.want(t, "of a refusal", "client onResponse 400", "client onLog 200 RZ-RT-033")
	if got, want := quota.settle(), (filter.Final{Status: http.StatusOK, Code: "RZ-RT-033", Committed: true, RejectedAfter: true}); len(got) != 1 || got[0] != want {
		t.Errorf("the quota of a refusal settles with %+v, want %+v", got, want)
	}
	if got := len(n.alog.Records()); got != records+1 {
		t.Errorf("accessLog.when has not taken the refusal, whose client got a 200")
	}
	n.ask("/graphql", operation(aliased, ""), "Accept", eventsToo, "X-Api-Key", key)
	if got := len(n.alog.Records()); got != records+1 {
		t.Errorf("accessLog.when has taken the refusal of a client that got a 400")
	}
}

// TestChunkPolicyOfAnAnswerInEvents covers what a Policy may do in onChunk to the one
// result of a query in an event stream: the same as on a session.
func TestChunkPolicyOfAnAnswerInEvents(t *testing.T) {
	replaces := func(text string) func(filter.Chunk) filter.Result {
		return func(c filter.Chunk) filter.Result {
			if err := c.Replace([]byte(text)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		}
	}
	for _, tt := range []struct {
		name string
		talks
		// want is what the client gets, behind which there is an error event with code.
		want, code string
	}{
		{"that changes it", chunked("", replaces("{\"data\":\n{\"masked\":true}}")), inEvents(`{"data": {"masked":true}}`), ""},
		{"that drops it", chunked("", replaces("")), lastEvent, ""},
		{"that ends the stream", chunked("", func(c filter.Chunk) filter.Result { c.End("RZ-RL-003"); return filter.Next() }), eventOf(mine), "RZ-RL-003"},
		{"that makes something else of it", chunked("", replaces("event: complete")), "", "RZ-PLG-007"},
		{"that cannot decide", chunked("", func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("no decision")) }), "", "RZ-PLG-001"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			res := n.ask("/graphql", operation(me, ""), "Accept", eventsOnly)
			got := res.Body.String()
			if tt.code != "" {
				before, d := errorEvent(t, got)
				if got = before; d.Code != tt.code {
					t.Errorf("the error event has %+v, want %s", d, tt.code)
				}
			}
			if res.Code != http.StatusOK || got != tt.want {
				t.Errorf("answered %d\n%q, want 200\n%q", res.Code, res.Body, tt.want)
			}
			n.wantStream(tt.code, 1, int64(res.Body.Len()))
		})
	}
}

// TestBodyPolicyOfAnAnswerInEvents covers a Policy that reads the body of a response, on the
// Gateway, on the Route and on the Upstream: the event has the result as it leaves it, on
// one line.
func TestBodyPolicyOfAnAnswerInEvents(t *testing.T) {
	for way, of := range ways() {
		for _, scope := range []string{"Gateway", "Route", "Upstream"} {
			t.Run(way+" on the "+scope, func(t *testing.T) {
				n := of.open(t, attachedTo(scope, "hidden"), policy("hidden", v1alpha1.PolicyTypeTransformResponse, hides, ""))
				defer n.resting()()
				wantForm(t, n.ask(of.path, operation(overdue, ""), "Accept", eventsOnly), http.StatusOK, eventsOnly, inEvents(without()))
			})
		}
	}
}

// TestCachedAnswerInEvents covers the Response Cache between clients that take events alone
// and those that take a result: both have one entry, with the result as the service gave it,
// and each gets it in its own form. The Node asks for JSON when it refreshes the entry of a
// client over events.
func TestCachedAnswerInEvents(t *testing.T) {
	const document, spaced = "query{me{id}}", "{\"data\":\n{\"me\":{\"id\":\"%\"}}}"
	numberedText := func(i int) string { return strings.ReplaceAll(spaced, "%", strconv.Itoa(i)) }
	target := inQuery("query", document, "extensions", strings.TrimPrefix(persisted(document), `"extensions":`))
	for _, first := range []string{eventsOnly, eventsToo} {
		t.Run("stored for "+first, func(t *testing.T) {
			tagged := numbered(numberedText)
			n := newServed(t, nil, func(s sent) reply {
				r := tagged(s)
				r.header.Set("Etag", `"v1"`)
				return r
			})
			jobs := revalidationsOf(n.apply(nil, edge(""), graphUpstream("shop", ""), policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""), graphRoute("graphql", attached("keep"))).Routes[0])
			gets := func(accept string) result { return n.do(n.request(http.MethodGet, target, "", "Accept", accept)) }
			wants := func(i int, accept, status string) {
				t.Helper()
				res := gets(accept)
				if accept == eventsOnly {
					wantForm(t, res, http.StatusOK, eventsOnly, inEvents(strings.ReplaceAll(numberedText(i), "\n", " ")))
				} else {
					wantForm(t, res, http.StatusOK, "application/json", numberedText(i))
				}
				h, tag := res.Header(), map[bool]string{true: `W/"v1"`, false: `"v1"`}[accept == eventsOnly]
				if h.Get("Etag") != tag || h.Get("Vary") != "Accept" || !strings.HasPrefix(h.Get("Cache-Status"), status) {
					t.Errorf("the header section is %v, want the ETag %s, Vary: Accept and %s", h, tag, status)
				}
			}
			wants(1, first, "ruralz;fwd=uri-miss;stored")
			asked := n.one().header.Get("Accept")
			n.stored(target)
			for range 2 {
				wants(1, eventsOnly, "ruralz;hit")
				wants(1, eventsToo, "ruralz;hit")
			}
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("the service got %+v for an answer that is stored", got)
			}
			n.clk.Advance(61 * time.Second)
			wants(1, eventsOnly, "ruralz;hit;ttl=-")
			jobs.one(t, emit.RevalidationRefreshed)
			if got := n.one(); got.header.Get("Accept") != asked || strings.Contains(asked, eventsOnly) != (first == eventsToo) {
				t.Errorf("the Node asks for %q again, want %q", got.header.Get("Accept"), asked)
			}
			n.clk.Advance(2 * time.Second)
			wants(2, eventsToo, "ruralz;hit")
			wants(2, eventsOnly, "ruralz;hit")
		})
	}
}

// TestAnswerTooLongForAnEvent covers a result that is longer than limits.maxChunkBytes: as
// on a session, a client gets that in its place, in an event. The client of a response gets
// the result.
func TestAnswerTooLongForAnEvent(t *testing.T) {
	long := resultOf(smallChunk + 1)
	n := talks{edge: smallChunks, answer: func(sent) reply { return jsonReply(long) }}.open(t)
	defer n.resting()()
	wantForm(t, n.ask("/graphql", operation(me, ""), "Accept", eventsToo), http.StatusOK, "application/json", long)
	res := n.ask("/graphql", operation(me, ""), "Accept", eventsOnly)
	wantForm(t, res, http.StatusOK, eventsOnly, inEvents(`{"errors":[`+errorOf("RZ-RT-013", "the result of the operation is larger than one message to a client may be")+`]}`))
	if rec := n.last(); rec.Code != "RZ-RT-013" || rec.Status != http.StatusOK || rec.Upstream != "shop" {
		t.Errorf("record = %+v, want the leg and RZ-RT-013", rec)
	}
	long = resultOf(smallChunk)
	wantForm(t, n.ask("/graphql", operation(me, ""), "Accept", eventsOnly), http.StatusOK, eventsOnly, inEvents(long))
}

// TestAnswerInEventsWithoutMemory covers a Node that has no memory for the events: the
// client gets 503 RZ-RT-004, as anyone does, and no result.
func TestAnswerInEventsWithoutMemory(t *testing.T) {
	var back func()
	n := talks{
		route: attached("last"), docs: []string{pluginPolicy("last", "onResponse", "")},
		replace: plugins{"last": func(context.Context, phase.Phase, filter.Exchange) filter.Result { return filter.Next() }}.as(),
	}.open(t)
	defer n.resting()()
	answer := n.ups.answer
	n.ups.answer = func(s sent) reply { back = n.spend(); return answer(s) }
	res := n.ask("/graphql", operation(me, ""), "Accept", eventsOnly)
	back()
	wantProblem(t, res, http.StatusServiceUnavailable, "RZ-RT-004")
}

// TestVaryOfAPassThroughAnswer covers the Vary field of the answer to a GET that a cache in
// front of the Node may keep: the form of the answer goes by Accept, so a client that takes
// events alone never gets the entry of another one. A POST has no entry there.
func TestVaryOfAPassThroughAnswer(t *testing.T) {
	n := talks{answer: func(sent) reply {
		r := jsonReply(mine)
		r.header["Vary"] = []string{"Accept-Language"}
		return r
	}}.open(t)
	defer n.resting()()
	for method, want := range map[string][]string{http.MethodGet: {"Accept-Language", "Accept"}, http.MethodPost: {"Accept-Language"}} {
		res := n.do(n.forEvents(method, "/graphql", me, "application/json"))
		if got := res.Header()["Vary"]; !slices.Equal(got, want) {
			t.Errorf("the answer to a %s has the Vary fields %q, want %q", method, got, want)
		}
	}
}
