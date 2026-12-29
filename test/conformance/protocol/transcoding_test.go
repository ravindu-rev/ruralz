// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// Documents of the rules of transcoding.
const (
	httpRulesDoc = "docs/architecture/07-multi-protocol.md#http-rules"
	requestDoc   = "docs/architecture/07-multi-protocol.md#transcoded-requests"
	replyDoc     = "docs/architecture/07-multi-protocol.md#transcoded-responses-and-statuses"
	reverseDoc   = "docs/architecture/07-multi-protocol.md#reverse-transcoding"
)

// Methods that the services of the transcoding Bundle have beside those of the shop.
const (
	// mFile takes and gives a google.api.HttpBody, and mCount has no HTTP rule.
	mFile  = "File"
	mCount = "Count"
)

// Services of the transcoding Bundle beside those that it shares with the calls
// Bundle.
const (
	// sLoop has an HTTP API whose requests become calls of the shop, and the calls of
	// its clients become requests of that API.
	sLoop = "Loop"
	// sSlow goes to the origin and gives a call briefCall.
	sSlow = "Slow"
)

// restServices returns the services of the transcoding Bundle.
func restServices() []string {
	services := []string{sPlain, sGuarded, sEdited, sTwins, sDead, sBroken, sCached, sBrief, sMirrored, sLoop, sSlow}
	for _, u := range upstreams() {
		services = append(services, overUp(u))
	}
	return services
}

// overUp returns the service whose calls go to the origin over u.
func overUp(u upstream) string { return "Over" + strings.ToUpper(u.String()) }

// servedUpstreams returns the transports of Upstreams that the Node under test reaches.
func servedUpstreams() []upstream {
	return slices.DeleteFunc(upstreams(), func(u upstream) bool { return !u.served() })
}

// apiPath returns the path under which the HTTP API of service is.
func apiPath(service string) string { return "/" + strings.ToLower(service) }

// restSet returns the descriptors of the services named, those of the shop with the
// rules of an HTTP API: each has a path of its own, where things is the name of the
// collection of its items.
func restSet(t testing.TB, things string, services ...string) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString(`
		syntax = "proto3";
		package ` + shopPackage + `;
		import "google/api/annotations.proto";
		import "google/api/httpbody.proto";
		import "google/protobuf/wrappers.proto";
	` + itemProto)
	for _, name := range services {
		fmt.Fprintf(&b, `
			service %[1]s {
				rpc `+mGet+`(Item) returns (Item) {
					option idempotency_level = NO_SIDE_EFFECTS;
					option (google.api.http) = {get: "%[2]s/%[3]s/{name}"};
				}
				rpc `+mPut+`(Item) returns (Item) {
					option (google.api.http) = {put: "%[2]s/%[3]s/{name}" body: "*" additional_bindings {post: "%[2]s/%[3]s" body: "*"}};
				}
				rpc `+mUpload+`(stream Item) returns (Item) { option (google.api.http) = {post: "%[2]s/uploads" body: "*"}; }
				rpc `+mWatch+`(Item) returns (stream Item) { option (google.api.http) = {get: "%[2]s/%[3]s/{name}/events"}; }
				rpc `+mFile+`(google.api.HttpBody) returns (google.api.HttpBody) { option (google.api.http) = {post: "%[2]s/files" body: "*"}; }
				rpc `+mCount+`(Item) returns (Item);
			}
		`, name, apiPath(name), things)
	}
	return descriptortest.Compile(t, descriptortest.Source{Name: "rest.proto", Text: b.String()})
}

// restBundle renders the transcoding Bundle, whose Upstreams have the descriptors set
// in the file file: callGateway, Routes by the paths of services that make calls of the
// requests, and Routes that make requests of the calls: those of a service for each
// transport of the origin, of sSlow, and of sLoop, whose API is at the address loop.
func (g *callNode) restBundle(file string, set []byte, loop string) []byte {
	var b strings.Builder
	b.WriteString(callGateway(""))
	document := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: %s\nmetadata: {name: %s}\nspec:\n%s", kind, name, spec)
	}
	described := describedBy(file, set)
	// As in the calls Bundle, the legs that fail are the cases' own.
	const (
		calm = "  circuitBreaker: {failureWhen: 'false'}\n"
		once = calm + "  retries: {attempts: 0}\n"
	)
	upstream := func(name, protocol, more string, addresses ...string) {
		for i, a := range addresses {
			addresses[i] = fmt.Sprintf("{address: %q}", a)
		}
		document("Upstream", name, fmt.Sprintf("  protocol: %s\n  connectTimeout: %s\n  endpoints: [%s]\n", protocol, originConnectTimeout, strings.Join(addresses, ", "))+described+more)
	}
	policy := func(name, typ, config string) {
		document("Policy", name, "  type: "+typ+"\n  config: "+config+"\n")
	}
	route := func(name, match, upstream string, timeout time.Duration, policies ...string) {
		spec := fmt.Sprintf("  match: %s\n  timeout: %s\n  upstreams: [{name: %s}]\n", match, timeout, upstream)
		if len(policies) > 0 {
			spec += "  policies: [{name: " + strings.Join(policies, "}, {name: ") + "}]\n"
		}
		document("Route", name, spec)
	}
	plain := g.shop.addr(shopPlain)
	upstream("plain", "grpc", once, plain)
	upstream("edited", "grpc", once+"  policies: [{name: stock}, {name: count}]\n", plain)
	// Two Endpoints with the retries that an Upstream has by default.
	upstream("twins", "grpc", calm+"  loadBalancing: {algorithm: round-robin}\n", plain, g.shop.addr(shopTwin))
	upstream("dead", "grpc", once, g.dead)
	upstream("broken", "grpc", once, g.broken)
	policy("key", "auth.api-key", "{header: x-api-key}")
	policy("cors", "cors", `{allowOrigins: [`+corsOrigin+`], allowMethods: [PUT]}`)
	policy("keep", "cache", "{}")
	// The Policies of the Route have the messages of the HTTP API, and those of the
	// Upstream the messages of the call.
	policy("order", "transform.request", `{set: [{target: body, name: count, valueExpression: 'request.body.count == 2 ? "7" : "0"'}]}`)
	policy("sign", "transform.response", `{set: [{target: body, name: shop, valueExpression: 'response.body.name + " from the shop"'}]}`)
	policy("stock", "transform.request", `{set: [{target: body, name: tags, valueExpression: '["count of " + request.body.name + " is " + request.body.count]'}]}`)
	policy("count", "transform.response", `{set: [{target: body, name: count, valueExpression: '"9"'}]}`)
	document("Consumer", "alice", fmt.Sprintf("  credentials: {apiKeys: [{name: primary, hash: %q}]}\n", apiKeyHash(g.apiKey)))
	for _, r := range []struct {
		service, upstream string
		timeout           time.Duration
		policies          []string
	}{
		{sPlain, "plain", callTimeout, nil},
		{sGuarded, "plain", callTimeout, []string{"key"}},
		{sEdited, "edited", callTimeout, []string{"cors", "order", "sign"}},
		{sTwins, "twins", callTimeout, nil},
		{sDead, "dead", callTimeout, nil},
		{sBroken, "broken", callTimeout, nil},
		{sCached, "plain", callTimeout, []string{"keep"}},
		{sBrief, "plain", briefCall, nil},
		{sLoop, "plain", callTimeout, nil},
	} {
		route(strings.ToLower(r.service), "{path: {prefix: "+apiPath(r.service)+"/}}", r.upstream, r.timeout, r.policies...)
	}
	// A mirror needs no descriptors.
	document("Upstream", "shadow", fmt.Sprintf("  protocol: grpc\n  connectTimeout: %s\n  endpoints: [{address: %q}]\n", originConnectTimeout, g.shop.addr(shopTwin))+once)
	route(strings.ToLower(sMirrored), "{path: {prefix: "+apiPath(sMirrored)+"/}}", "edited", callTimeout)
	b.WriteString("  mirrors: [{upstream: shadow}]\n")
	calls := func(service, upstream string, timeout time.Duration) {
		route("calls-"+strings.ToLower(service), "{grpc: {service: "+shopPackage+"."+service+"}}", upstream, timeout)
	}
	for _, u := range servedUpstreams() {
		upstream("api-"+u.String(), "http", once+strings.TrimPrefix(u.spec()+"\n", "\n"), g.origin.addr(u))
		calls(overUp(u), "api-"+u.String(), callTimeout)
	}
	calls(sMirrored, "api-"+upH1.String(), callTimeout)
	fmt.Fprintf(&b, "  mirrors: [{upstream: api-%s}]\n", upH2)
	calls(sSlow, "api-"+upH1.String(), briefCall)
	upstream("api-loop", "http", once, loop)
	calls(sLoop, "api-loop", callTimeout)
	return []byte(b.String())
}

// nextFile is the path under which the transcoding Bundle pins the descriptors that a
// Hot Reload changes to.
const nextFile = "pb/next.pb"

// startRest starts one Node on the transcoding Bundle with the shop and the origin
// behind it, or skips the test on a release that does not transcode. The API of sLoop
// is the Node itself, whose address is known once it runs.
func startRest(t *testing.T) *callNode {
	t.Helper()
	node.NeedServed(t, grpcRoutes())
	set := restSet(t, "items", restServices()...)
	g := startCallNode(t, pinned{shopFile: set, nextFile: restSet(t, "goods", restServices()...)}, func(g *callNode) []byte {
		g.origin = startOrigin(t, g.top)
		return g.restBundle(shopFile, set, g.dead)
	})
	g.reload(t, g.restBundle(shopFile, set, g.addr(h1)))
	return g
}

// TestTranscoding checks the rules of transcoding that no timer of the Node takes part
// in, in both directions, against one Node.
func TestTranscoding(t *testing.T) {
	t.Parallel()
	g := startRest(t)
	for _, c := range []struct {
		doc, rule string
		run       func(t *testing.T, g *callNode)
	}{
		{requestDoc, "a request becomes a call", caseRequests},
		{httpRulesDoc, "a HEAD has the rule of a GET", caseHeadOfRule},
		{httpRulesDoc, "requests that no rule takes", caseUnruled},
		{requestDoc, "requests that do not fit their method", caseMisfits},
		{replyDoc, "the status of an Upstream", caseStatusBodies},
		{replyDoc, "a google.api.HttpBody", caseFiles},
		{replyDoc, "the outcomes of the Node", caseRequestRefusals},
		{replyDoc, "Policies on both sides of the transcoder", caseRequestPolicies},
		{replyDoc, "the Response Cache", caseStoredReplies},
		{replyDoc, "retries", caseRequestAttempts},
		{routesDoc + "#mirroring", "mirrors of requests that become calls", caseMirroredRequests},
		{replyDoc, "a client that leaves", caseRequestAborts},
		{reverseDoc, "a call becomes a request", caseCallsOfAPI},
		{reverseDoc, "the status of an API", caseAPIStatuses},
		{reverseDoc, "a google.api.HttpBody", caseAPIFiles},
		{reverseDoc, "calls without a request, and responses that are no reply", caseAPIRefusals},
		{routesDoc + "#mirroring", "mirrors of calls that become requests", caseMirroredCallsOfAPI},
		{reverseDoc, "the end of one side reaches the other", caseAPIAborts},
		{reverseDoc, "a call that becomes a request that becomes a call", caseBothDirections},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", c.doc, c.rule)
			c.run(t, g)
		})
	}
	wantNoPins(t, g.gateway)
}

// TestTranscodingTimeout checks the time of a leg that speaks another protocol than its
// client: that of the Route, which a gRPC Upstream learns. Once it is over, the request
// ends with 504 and the call with DEADLINE_EXCEEDED, and so does what became of each.
// The time runs on the Node clock, which the case moves.
func TestTranscodingTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startRest(t)
	t.Logf("rule: %s", callTimeDoc)
	ctx := guard(t, holdWait)
	answers, visits := map[proto]func() *response{}, []*visit{}
	for _, p := range servedProtos() {
		id := g.shop.newCase()
		answers[p] = g.ask(ctx, t, p, request{Target: apiPath(sBrief) + "/items/pen", Header: asCase(id, doStep)})
		v := g.shop.visit(ctx, t, id, 1)
		// The Upstream counts its time on the real clock.
		if v.Timeout > briefCall || v.Timeout < briefCall-exchangeGuard {
			t.Errorf("%v: the Upstream has %v for the call, want %v", p, v.Timeout, briefCall)
		}
		visits = append(visits, v)
	}
	calls := map[string]*liveCall{}
	eachServedCall(func(p proto, by speaker) {
		id := g.origin.newCase()
		g.origin.answers(id, given{status: http.StatusOK, held: true})
		l := g.openCall(ctx, t, p, rpc{by: by, service: sSlow, method: mPut, header: asCase(id)})
		l.say(item("pen", 2))
		l.finish()
		if err := g.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		calls[id] = l
	})
	if err := g.top.Advance(ctx, briefCall); err != nil {
		t.Fatal(err)
	}
	for _, answer := range answers {
		wantProblem(t, answer(), http.StatusGatewayTimeout, "RZ-UP-003")
	}
	for _, v := range visits {
		v.wantGone(ctx, t)
		v.end()
	}
	for id, l := range calls {
		l.c.wantRefused(t, l.ended(ctx), codes.DeadlineExceeded, "RZ-UP-003", "")
		if err := g.origin.waitHeld(ctx, id, 0); err != nil {
			t.Errorf("%v: the request of the API goes on: %v", l, err)
		}
	}
	wantNoPins(t, g.gateway)
}

// eachServedCall runs f for each client protocol that the Node under test serves with
// each protocol of the clients that it serves over it.
func eachServedCall(f func(p proto, by speaker)) {
	for _, p := range servedProtos() {
		for _, by := range speakers() {
			if by.over(p) {
				f(p, by)
			}
		}
	}
}

// TestTranscodingReload checks a Hot Reload that changes the descriptors of the
// Upstreams (docs/architecture/03-data-plane.md "Why no in-flight request is dropped"):
// what is under way ends by the rules that it began with, in both directions, and what
// comes after has the new ones.
func TestTranscodingReload(t *testing.T) {
	t.Parallel()
	g := startRest(t)
	t.Logf("rule: %s", httpRulesDoc)
	ctx := guard(t, holdWait)
	type heldRequest struct {
		answer func() *response
		v      *visit
	}
	requests := map[proto]heldRequest{}
	for _, p := range servedProtos() {
		id := g.shop.newCase()
		answer := g.ask(ctx, t, p, request{Target: apiPath(sPlain) + "/items/pen", Header: asCase(id, doStep)})
		requests[p] = heldRequest{answer: answer, v: g.shop.visit(ctx, t, id, 1)}
	}
	json := http.Header{"Content-Type": {"application/json"}}
	calls := map[string]*liveCall{}
	eachServedCall(func(p proto, by speaker) {
		id := g.origin.newCase()
		g.origin.answers(id, given{status: http.StatusOK, header: json, body: `{"count":7}`, held: true})
		l := g.openCall(ctx, t, p, rpc{by: by, service: overUp(upH1), method: mPut, header: asCase(id)})
		l.say(item("pen", 2))
		l.finish()
		if err := g.origin.waitHeld(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		calls[id] = l
	})

	g.reload(t, g.restBundle(nextFile, restSet(t, "goods", restServices()...), g.dead))
	for _, p := range servedProtos() {
		r := g.do(t, p, request{Target: apiPath(sPlain) + "/goods/pen", Header: asCase(g.shop.newCase())})
		wantJSON(t, r, http.StatusOK, `{"name":"pen","tags":["Get"]}`)
		wantProblem(t, g.do(t, p, request{Target: apiPath(sPlain) + "/items/pen", Header: asCase(g.shop.newCase())}), http.StatusNotFound, "RZ-RT-001")
	}
	eachServedCall(func(p proto, by speaker) {
		id := g.origin.newCase()
		g.origin.answers(id, given{status: http.StatusOK, header: json, body: `{"count":8}`})
		c := rpc{by: by, service: overUp(upH1), method: mPut, header: asCase(id), msgs: []string{item("pen", 2)}}
		c.wantReplies(t, g.invoke(t, p, c), []string{counted(8)})
		if s := g.origin.only(t, id); s.RequestURI != apiPath(c.service)+"/goods/pen" {
			t.Errorf("%v: the API got %s, want the request of the new rule", c, s.RequestURI)
		}
	})
	for p, r := range requests {
		r.v.want(t, named("pen"))
		r.v.say(t, item("pen", 7))
		r.v.end()
		t.Logf("the request over %v that was under way", p)
		wantJSON(t, r.answer(), http.StatusOK, `{"name":"pen","count":"7"}`)
	}
	for id, l := range calls {
		if s := g.origin.only(t, id); s.RequestURI != apiPath(l.c.service)+"/items/pen" {
			t.Errorf("%v: the API got %s, want the request of the rule that the call began with", l, s.RequestURI)
		}
		g.origin.releaseCase(id)
		l.c.wantReplies(t, l.ended(ctx), []string{counted(7)})
	}
	wantNoPins(t, g.gateway)
}

// named returns an Item with a name alone, and counted one with a count alone.
func named(name string) string {
	return string(protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), name))
}

func counted(count uint64) string {
	return string(protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), count))
}

// wantJSON fails the test unless r has the status and the JSON text body.
func wantJSON(t testing.TB, r *response, status int, body string) {
	t.Helper()
	if r.Status != status || r.Header.Get("Content-Type") != "application/json" || string(r.Body) != body {
		t.Errorf("response %v of type %q, want %d with %s", r, r.Header.Get("Content-Type"), status, body)
	}
}

// wantDetail fails the test unless r is a problem document of status and code whose
// detail is detail.
func wantDetail(t testing.TB, r *response, status int, code, detail string) {
	t.Helper()
	wantProblem(t, r, status, code)
	var doc struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(r.Body, &doc); err != nil || doc.Detail != detail {
		t.Errorf("the problem document %s, %v, want the detail %q", r.Body, err, detail)
	}
}
