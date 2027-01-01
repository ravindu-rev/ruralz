// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccredentials "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Documents of the rules of gRPC calls.
const (
	callsDoc      = "docs/architecture/07-multi-protocol.md#grpc"
	callTypesDoc  = "docs/architecture/07-multi-protocol.md#method-types-retries-and-balancing"
	callStatusDoc = "docs/architecture/07-multi-protocol.md#status-mapping"
	precedenceDoc = "docs/architecture/03-data-plane.md#precedence"
)

// grpcRoutes returns the item whose release serves gRPC calls.
func grpcRoutes() milestone.Item {
	return milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL}
}

const (
	// callLimit is limits.maxRequestBodyBytes, limits.maxResponseBodyBytes and
	// limits.maxChunkBytes of the calls Bundle.
	callLimit = 64 << 10
	// callTimeout is the timeout of its Routes, longer than any case, and
	// briefCall that of the Route of sBrief.
	callTimeout = time.Hour
	briefCall   = 10 * time.Minute
	// shopFile is the path under which it pins the descriptors of the shop.
	shopFile = "pb/shop.pb"
)

// Services of the calls Bundle, each behind a Route of its own.
const (
	// sPlain goes to an Upstream in cleartext, sSecure to one over TLS, and
	// sOpaque to one whose descriptors the Node does not have.
	sPlain  = "Plain"
	sSecure = "Secure"
	sOpaque = "Opaque"
	// sGuarded asks for an API key, sDenied lets nobody pass, and sRated lets one
	// call pass in an hour.
	sGuarded = "Guarded"
	sDenied  = "Denied"
	sRated   = "Rated"
	// sStamped has Policies that change metadata, and sEdited Policies that change
	// the messages of mPut.
	sStamped = "Stamped"
	sEdited  = "Edited"
	// sTwins goes to an Upstream with two Endpoints, which get the calls in turn,
	// sDead to one where nobody listens, and sBroken to one that breaks each call
	// off. sRepeated goes where sTwins goes, with the retries of a default Upstream.
	sTwins    = "Twins"
	sDead     = "Dead"
	sBroken   = "Broken"
	sRepeated = "Repeated"
	// sCached keeps the answers of mGet, and sBrief gives a call briefCall.
	sCached = "Cached"
	sBrief  = "Brief"
	// sBeside has a Route for operations on its paths, one behind that for a GET of the
	// path of mPut and for any request on that of mGet, and one for its calls.
	sBeside = "Beside"
	// sNamed has a Route that lets nobody pass, and one for its calls of mPut alone.
	sNamed = "Named"
	// sMirrored has two mirrors: one is a server of the shop, and at the other nobody
	// listens.
	sMirrored = "Mirrored"
)

// callServices returns the services whose descriptors the Node has.
func callServices() []string {
	return []string{sPlain, sSecure, sGuarded, sDenied, sRated, sStamped, sEdited, sTwins, sDead, sBroken, sRepeated, sCached, sBrief, sBeside, sNamed, sMirrored}
}

// callOptions vary the calls Bundle.
type callOptions struct {
	// percent is limits.maxLongLivedPercent, its default when 0.
	percent int
	// mark is the value of the field generationName that the Route of sPlain adds
	// to its answers, and that a Hot Reload changes.
	mark string
	// health adds active health checks to the Upstream of sTwins, in the words of
	// healthCheck.
	health string
}

// generationName is the field that says which Bundle answered a call of sPlain.
const generationName = "x-generation"

// callNode is a Node on the calls Bundle and the shop behind it.
type callNode struct {
	*gateway
	shop *shop
	// set are the descriptors of the shop, apiKey is the key that sGuarded takes,
	// and broken and dead are the addresses of the Upstreams of sBroken and sDead.
	set          []byte
	apiKey       string
	broken, dead string
}

// startCalls starts one Node on the calls Bundle with the shop behind it, or skips
// the test on a release that serves no gRPC calls.
func startCalls(t *testing.T, o callOptions) *callNode {
	t.Helper()
	node.NeedServed(t, grpcRoutes())
	return startCallNode(t, pinned{shopFile: shopSet(t, callServices()...)}, func(g *callNode) []byte { return g.bundle(o) })
}

// startCallNode starts the shop, whose descriptors are the file shopFile of pins, and
// one Node on the Bundle that bundle renders, which pins the files of pins, with env in the
// environment of the Node.
func startCallNode(t *testing.T, pins pinned, bundle func(g *callNode) []byte, env ...string) *callNode {
	t.Helper()
	top := newTopology(t, pins)
	g := &callNode{gateway: &gateway{top: top, tls: top.ClientTLS()}, set: pins[shopFile], apiKey: top.Canary()}
	g.shop = startShop(t, top, g.set)
	raw, err := mockgrpc.StartRaw(context.WithoutCancel(t.Context()), nil, http.HandlerFunc(breakOff))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(raw.Close)
	g.broken = raw.Addr()
	ln := listenTCP(t)
	g.dead = ln.Addr().String()
	_ = ln.Close()
	cert, key, err := top.ServerCertificate()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle: bundle(g), Pinned: pins, Secrets: map[string][]byte{refMainCert: cert, refMainKey: key}, Env: env,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.node = nodes[0]
	return g
}

// breakOff is the Upstream of sBroken. It takes the messages of a call and answers
// mWatch with one before it resets the stream, and any other method with nothing.
func breakOff(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if strings.HasSuffix(r.URL.Path, "/"+mWatch) {
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(b)
		_ = http.NewResponseController(w).Flush()
	}
	panic(http.ErrAbortHandler)
}

// callGateway returns the Gateway of a Bundle for calls: the listeners web and secure,
// the second with http3, and the limits of callLimit, with the lines limits behind them.
func callGateway(limits string) string {
	return fmt.Sprintf(`apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: calls
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443%s
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
  limits:
    maxRequestBodyBytes: 64Ki
    maxResponseBodyBytes: 64Ki
    maxChunkBytes: 64Ki
%s`, http3Lines(), limits)
}

// describedBy returns the lines of an Upstream's spec that pin the descriptors set as
// the file file.
func describedBy(file string, set []byte) string {
	return fmt.Sprintf("  grpc: {descriptors: {file: %s, digest: %q}}\n", file, revision.Sum(set).String())
}

// bundle renders the calls Bundle: callGateway, an Upstream per kind and a Route per
// service.
func (g *callNode) bundle(o callOptions) []byte {
	limits := ""
	if o.percent > 0 {
		limits = fmt.Sprintf("    maxLongLivedPercent: %d\n", o.percent)
	}
	var b strings.Builder
	b.WriteString(callGateway(limits))
	described := describedBy(shopFile, g.set)
	// The legs that fail are the cases' own, so none counts as a failure of its
	// Endpoint, which would be ejected, or of its Upstream, whose breaker would open.
	const (
		calm = "  circuitBreaker: {failureWhen: 'false'}\n"
		once = calm + "  retries: {attempts: 0}\n"
	)
	upstream := func(name, more string, addresses ...string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: %s}\nspec:\n  protocol: grpc\n  connectTimeout: %s\n  endpoints:\n", name, originConnectTimeout)
		for _, a := range addresses {
			fmt.Fprintf(&b, "    - address: %q\n", a)
		}
		b.WriteString(more)
	}
	plain, twin := g.shop.addr(shopPlain), g.shop.addr(shopTwin)
	upstream("plain", described+once, plain)
	upstream("secure", described+once+"  tls: {}\n", g.shop.addr(shopTLS))
	upstream("opaque", once, plain)
	upstream("stamped", described+once+"  policies: [{name: stamp-leg}]\n", plain)
	upstream("twins", described+calm+o.health+`  loadBalancing: {algorithm: round-robin}
  retries:
    attempts: 1
    retryOn: 'response != null && "grpc-status" in response.headers && response.headers["grpc-status"] == "14"'
`, plain, twin)
	upstream("repeated", described+calm+"  loadBalancing: {algorithm: round-robin}\n", plain, twin)
	upstream("dead", described+once, g.dead)
	upstream("broken", described+once, g.broken)
	// A mirror needs no descriptors.
	upstream("shadow", once, twin)
	policy := func(name, typ, config string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: %s}\nspec:\n  type: %s\n  config: %s\n", name, typ, config)
	}
	policy("key", "auth.api-key", "{header: x-api-key}")
	policy("nobody", "authz.cel", `{rule: 'request.method == "GET"'}`)
	policy("rate", "ratelimit", "{limits: [{requests: 1, window: 1h}]}")
	policy("generation", "headers", fmt.Sprintf("{response: {set: [{name: %s, value: %q}]}}", generationName, o.mark))
	policy("stamp", "headers", `{request: {set: [{name: x-tenant, value: acme}], remove: [x-secret]}, response: {set: [{name: x-shop, value: open}], remove: [`+leadName+`]}}`)
	policy("stamp-leg", "headers", `{request: {add: [{name: x-tenant, value: ruralz}]}, response: {set: [{name: x-leg, value: "1"}]}}`)
	policy("recount", "transform.request", `{set: [{target: body, name: count, valueExpression: '"7"'}]}`)
	policy("rename", "transform.response", `{set: [{target: body, name: name, valueExpression: '"ink"'}]}`)
	policy("keep", "cache", "{}")
	fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Consumer\nmetadata: {name: alice}\nspec:\n  credentials: {apiKeys: [{name: primary, hash: %q}]}\n", apiKeyHash(g.apiKey))
	route := func(service, method, upstream string, timeout time.Duration, policies ...string) {
		match := "service: " + shopPackage + "." + service
		if method != "" {
			match += ", method: " + method
		}
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: %s}\nspec:\n  match: {grpc: {%s}}\n  timeout: %s\n  upstreams: [{name: %s}]\n", strings.ToLower(service), match, timeout, upstream)
		if len(policies) > 0 {
			b.WriteString("  policies: [{name: " + strings.Join(policies, "}, {name: ") + "}]\n")
		}
	}
	route(sPlain, "", "plain", callTimeout, "generation")
	route(sSecure, "", "secure", callTimeout)
	route(sOpaque, "", "opaque", callTimeout)
	route(sGuarded, "", "plain", callTimeout, "key")
	route(sDenied, "", "plain", callTimeout, "nobody")
	route(sRated, "", "plain", callTimeout, "rate")
	route(sStamped, "", "stamped", callTimeout, "stamp")
	route(sEdited, mPut, "plain", callTimeout, "recount", "rename")
	route(sTwins, "", "twins", callTimeout)
	route(sRepeated, "", "repeated", callTimeout)
	route(sDead, "", "dead", callTimeout)
	route(sBroken, "", "broken", callTimeout)
	route(sCached, mGet, "plain", callTimeout, "keep")
	route(sBrief, "", "plain", briefCall)
	route(sBeside, "", "plain", callTimeout)
	fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: pages}\nspec:\n  protocol: http\n  endpoints: [{address: %q}]\n", g.dead)
	for _, r := range [][3]string{
		{"put-operations", mPut, ", graphql: {}"},
		{"put-pages", mPut, ", methods: [GET]"},
		{"get-operations", mGet, ", graphql: {}"},
		{"get-pages", mGet, ""},
	} {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: %s}\nspec:\n  match: {path: {exact: /%s.%s/%s}%s}\n  upstreams: [{name: pages}]\n", r[0], shopPackage, sBeside, r[1], r[2])
	}
	route(sNamed, "", "plain", callTimeout, "nobody")
	fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: named-put}\nspec:\n  match: {grpc: {service: %s.%s, method: %s}}\n  upstreams: [{name: plain}]\n", shopPackage, sNamed, mPut)
	route(sMirrored, "", "stamped", callTimeout)
	b.WriteString("  mirrors: [{upstream: shadow}, {upstream: dead}]\n")
	fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: reflection}\nspec:\n  match: {grpc: {service: %s}}\n  upstreams: [{name: opaque}]\n", grpc_reflection_v1.ServerReflection_ServiceDesc.ServiceName)
	return []byte(b.String())
}

// asCase returns the field that names the case id, and the behavior of the shop
// for it, if any.
func asCase(id string, do ...string) [][2]string {
	h := [][2]string{{caseHeader, id}}
	if len(do) > 0 {
		h = append(h, [2]string{doHeader, do[0]})
	}
	return h
}

// wantReplies fails the test unless the call c ended with OK behind msgs.
func (c rpc) wantReplies(t testing.TB, o *outcome, msgs []string) {
	t.Helper()
	if o.code != codes.OK || o.message != "" || !slices.Equal(o.msgs, msgs) {
		t.Errorf("%v: the call ended with %v, want OK behind %s", c, o, brief([]byte(strings.Join(msgs, "|"))))
	}
}

// wantRefused fails the test unless the call c ended behind msgs with code, whose
// message begins with the RZ code rz and a title and ends with detail.
func (c rpc) wantRefused(t testing.TB, o *outcome, code codes.Code, rz, detail string, msgs ...string) {
	t.Helper()
	title, ok := strings.CutPrefix(o.message, rz+": ")
	if o.code != code || !ok || title == "" || !strings.HasSuffix(title, detail) || !slices.Equal(o.msgs, msgs) {
		t.Errorf("%v: the call ended with %v, want %v with %s and %q behind %s", c, o, code, rz, detail, brief([]byte(strings.Join(msgs, "|"))))
	}
}

// TestCalls checks the rules of gRPC calls that no timer of the Node takes part in,
// against one Node.
func TestCalls(t *testing.T) {
	t.Parallel()
	g := startCalls(t, callOptions{})
	for _, c := range []struct {
		doc, rule string
		run       func(t *testing.T, g *callNode)
	}{
		{callsDoc, "every type of method in every protocol", caseCallTypes},
		{callTypesDoc, "a call with one request message", caseOneMessage},
		{callTypesDoc, "messages cross one at a time", caseCallsInterleave},
		{callsDoc, "the versions of HTTP that native gRPC takes", caseNativeVersions},
		{callsDoc, "metadata", caseCallMetadata},
		{callStatusDoc, "the status of an Upstream", caseUpstreamStatus},
		{callStatusDoc, "the outcomes of the Node", caseCallRefusals},
		{precedenceDoc, "the Route of one method", caseNamedMethod},
		{callsDoc, "the text form of gRPC-Web", caseTextForm},
		{callsDoc, "compression", caseCallCompression},
		{callsDoc, "JSON calls", caseJSONCalls},
		{graphQLSelect, "JSON calls on the paths of operations", caseCallsBesideOperations},
		{callsDoc, "Connect GET and the Response Cache", caseConnectGet},
		{callsDoc, "Policies on messages", caseEditedMessages},
		{callsDoc, "messages over a limit", caseCallLimits},
		{callTypesDoc, "balancing and retries", caseCallAttempts},
		{callTypesDoc, "the retries of a default Upstream", caseCallRepeats},
		{routesDoc + "#mirroring", "mirrors of the unary calls", caseMirroredCalls},
		{callsDoc, "the end of one side reaches the other", caseCallAborts},
		{callsDoc, "the clients of grpc-go and connect-go", caseCallLibraries},
	} {
		t.Run(c.rule, func(t *testing.T) {
			t.Logf("rule: %s, %s", c.doc, c.rule)
			c.run(t, g)
		})
	}
	wantNoPins(t, g.gateway)
}

// caseCallTypes checks a call of every type of method in every client protocol,
// over every version of HTTP, to an Upstream in cleartext, to one over TLS and to
// one whose descriptors the Node lacks. The messages arrive byte for byte on both
// sides, one with a field that no descriptor declares, an empty one and one over
// 16 KiB, the frame of HTTP/2, among them; metadata passes both ways, text and
// binary, in the header section and in the trailers. Over HTTP/1.1 the client sends
// one message.
func caseCallTypes(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, service := range []string{sPlain, sSecure, sOpaque} {
			for _, method := range []string{mGet, mPut, mUpload, mWatch, mChat} {
				id := g.shop.newCase()
				c := rpc{by: by, service: service, method: method, header: asCase(id), msgs: []string{strange(item("pen", 2)), "", item(strings.Repeat("p", 40_000), 1)}}
				c = c.with([2]string{"X-Text", "a, b"}, [2]string{"X-Text", "c"}, [2]string{"X-Raw-Bin", base64.RawStdEncoding.EncodeToString([]byte(binaryOne))})
				if p.isH1() || method != mUpload && method != mChat {
					c.msgs = c.msgs[:1]
				}
				o := g.invoke(t, p, c)
				c.wantReplies(t, o, replies(method, c.msgs))
				server := shopPlain
				if service == sSecure {
					server = shopTLS
				}
				for _, f := range []struct {
					where string
					in    http.Header
					name  string
					texts []string
				}{
					{"header section", o.header, leadName, []string{"one", "two"}},
					{"header section", o.header, serverName, []string{server}},
					{"trailers", o.trailer, tailName, []string{"three", "four"}},
				} {
					if got := f.in.Values(f.name); !slices.Equal(got, f.texts) {
						t.Errorf("%v: %s in the %s is %q, want %q", c, f.name, f.where, got, f.texts)
					}
				}
				for where, v := range map[string]string{"header section": o.header.Get(leadName + binaryTag), "trailers": o.trailer.Get(tailName + binaryTag)} {
					if got := binaryValue(t, v); got != binaryOne {
						t.Errorf("%v: the binary value in the %s is %q, want %q", c, where, got, binaryOne)
					}
				}
				v := g.shop.only(t, id)
				if got, whole := v.got(); !whole || !slices.Equal(got, c.msgs) {
					t.Errorf("%v: the Upstream got %d messages (whole %t), want the %d of the client", c, len(got), whole, len(c.msgs))
				}
				if v.server != server {
					t.Errorf("%v: the call went to the server %s, want %s", c, v.server, server)
				}
				for name, want := range map[string][]string{"x-text": {"a, b", "c"}, "x-raw-bin": {binaryOne}} {
					if got := v.Metadata[name]; !slices.Equal(got, want) {
						t.Errorf("%v: the Upstream got %s: %q, want %q", c, name, got, want)
					}
				}
			}
		}
	})
}

// caseOneMessage checks the calls that have one message of the client: those of a
// method that the descriptors prove unary, and over HTTP/1.1 those of every
// method, which are half-duplex. A second message ends such a call with
// UNIMPLEMENTED, and its messages for the client still go out one at a time.
func caseOneMessage(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mUpload, mWatch, mChat} {
			c := rpc{by: by, service: sPlain, method: method, header: asCase(g.shop.newCase()), msgs: []string{item("pen", 2), item("ink", 1)}}
			if c.bare() || method != mPut && !p.isH1() {
				continue
			}
			c.wantRefused(t, g.invoke(t, p, c), codes.Unimplemented, "RZ-RT-001", "the method takes one message")
		}
		if !p.isH1() {
			return
		}
		ctx, id := guard(t, exchangeGuard), g.shop.newCase()
		c := rpc{by: by, service: sPlain, method: mWatch, header: asCase(id, doStep)}
		l := g.openCall(ctx, t, p, c)
		l.say("a")
		l.finish()
		v := g.shop.visit(ctx, t, id, 1)
		v.want(t, "a")
		v.wantEnd(t)
		for _, m := range []string{"b", "c"} {
			v.say(t, m)
			l.hear(ctx, m)
		}
		v.end()
		c.wantReplies(t, l.ended(ctx), nil)
	})
}

// caseCallsInterleave checks a stream over HTTP/2 and HTTP/3 whose sides wait for
// each other: the call reaches the Upstream before its first message, the header
// section of the response the client before the first of the Upstream, and each
// message its reader before the next is written. The client ends its messages and
// still gets those of the Upstream, which ends the call.
func caseCallsInterleave(t *testing.T, g *callNode) {
	eachCall(t, append(h2Protos(), h3), func(t *testing.T, p proto, by speaker) {
		for _, service := range []string{sPlain, sOpaque} {
			ctx, id := guard(t, exchangeGuard), g.shop.newCase()
			c := rpc{by: by, service: service, method: mChat, header: asCase(id, doStep)}
			l := g.openCall(ctx, t, p, c)
			v := g.shop.visit(ctx, t, id, 1)
			if err := v.SendHeader(); err != nil {
				t.Fatal(err)
			}
			l.began(ctx)
			for _, m := range []string{"a", "b"} {
				l.say(m)
				v.want(t, m)
				v.say(t, m+m)
				l.hear(ctx, m+m)
			}
			v.say(t, "more")
			l.hear(ctx, "more")
			l.finish()
			v.wantEnd(t)
			v.say(t, "last")
			l.hear(ctx, "last")
			v.end()
			c.wantReplies(t, l.ended(ctx), nil)
		}
	})
}

// caseNativeVersions checks the versions of HTTP under which the Node refuses
// native gRPC, with UNIMPLEMENTED: HTTP/3, over which gRPC has no protocol, and
// HTTP/1.0, whose responses have no trailers.
func caseNativeVersions(t *testing.T, g *callNode) {
	c := rpc{by: inGRPC, service: sPlain, method: mPut, header: asCase(g.shop.newCase()), msgs: []string{item("pen", 2)}}
	t.Run("HTTP/3", func(t *testing.T) {
		h3.need(t)
		c.wantRefused(t, g.invoke(t, h3, c), codes.Unimplemented, "RZ-RT-001", "gRPC needs HTTP/2")
	})
	t.Run("HTTP/1.0", func(t *testing.T) {
		req := c.request(t)
		req.HTTP10, req.Chunked = true, false
		c.wantRefused(t, c.read(t, g.do(t, h1, req)), codes.Unimplemented, "RZ-RT-001", "gRPC needs HTTP/2")
	})
}

// caseCallMetadata checks what of a header section is metadata. The Policies of
// the Route and of the Upstream read and change it. The Upstream gets a call of
// gRPC whatever the client speaks: none of the fields in which the client's
// protocol says something of the call itself, nor those of HTTP that end at a hop.
func caseCallMetadata(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mWatch} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sStamped, method: method, header: asCase(id), msgs: []string{item("pen", 2)}}
			c = c.with([2]string{"X-Secret", "1"}, [2]string{"X-Kept", "yes"}, [2]string{"Accept-Encoding", "identity"}).within(time.Hour)
			if p.isH1() {
				c = c.with([2]string{"Keep-Alive", "timeout=5"})
			}
			o := g.invoke(t, p, c)
			c.wantReplies(t, o, replies(method, c.msgs))
			for name, want := range map[string][]string{"x-shop": {"open"}, "x-leg": {"1"}, leadName: nil, leadName + binaryTag: {base64.RawStdEncoding.EncodeToString([]byte(binaryOne))}} {
				if got := o.header.Values(name); !slices.Equal(got, want) {
					t.Errorf("%v: the client got %s: %q, want %q", c, name, got, want)
				}
			}
			v := g.shop.only(t, id)
			for name, want := range map[string][]string{
				"x-tenant": {"acme", "ruralz"}, "x-secret": nil, "x-kept": {"yes"}, "content-type": {"application/grpc+proto"},
				"connect-protocol-version": nil, "connect-timeout-ms": nil, "x-grpc-web": nil, "accept-encoding": nil, "content-length": nil, "keep-alive": nil,
			} {
				if got := v.Metadata[name]; !slices.Equal(got, want) {
					t.Errorf("%v: the Upstream got %s: %q, want %q", c, name, got, want)
				}
			}
			if v.Timeout <= 0 || v.Timeout > callTimeout {
				t.Errorf("%v: the Upstream has %v for the call, want at most the %v of the client", c, v.Timeout, callTimeout)
			}
		}
	})
}

// caseUpstreamStatus checks that the status of an Upstream reaches the client with
// its message, its detail and its metadata as they are, without an RZ code, before
// the first message and behind the last.
func caseUpstreamStatus(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, m := range []struct{ method, do string }{{mPut, doFail}, {mWatch, doFail}, {mWatch, doFailLate}} {
			c := rpc{by: by, service: sPlain, method: m.method, header: asCase(g.shop.newCase(), m.do), msgs: []string{item("pen", 2)}}
			o := g.invoke(t, p, c)
			var msgs []string
			if m.do == doFailLate {
				msgs = replies(m.method, c.msgs)
			}
			want := detail{"google.protobuf.StringValue", "\x0a\x07" + failureDetail}
			if o.code != codes.FailedPrecondition || o.message != failureText || !slices.Equal(o.details, []detail{want}) || !slices.Equal(o.msgs, msgs) {
				t.Errorf("%v, %s: the call ended with %v, want the status of the Upstream behind %d messages", c, m.do, o, len(msgs))
			}
			// Connect puts the trailers of a unary error into the header section.
			tail := o.trailer
			if c.bare() {
				tail = o.header
			}
			if got := tail.Values(tailName); !slices.Equal(got, []string{"three", "four"}) {
				t.Errorf("%v, %s: the metadata of the status is %q, want that of the Upstream", c, m.do, got)
			}
		}
	})
}

// caseCallRefusals checks how the outcomes of the Node reach the client: with the
// status of the table, whose message begins with the RZ code, for a call whose
// method is unary and for a stream.
func caseCallRefusals(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mWatch} {
			call := func(service string, header ...[2]string) (rpc, *outcome) {
				c := rpc{by: by, service: service, method: method, header: append(asCase(g.shop.newCase()), header...), msgs: []string{item("pen", 2)}}
				return c, g.invoke(t, p, c)
			}
			c, o := call(sGuarded)
			c.wantRefused(t, o, codes.Unauthenticated, "RZ-AUTH-001", "")
			c, o = call(sGuarded, [2]string{"X-Api-Key", g.apiKey})
			c.wantReplies(t, o, replies(method, c.msgs))
			c, o = call(sDenied)
			c.wantRefused(t, o, codes.PermissionDenied, "RZ-AUTH-010", "")
			// The first call of the hour may be one of another protocol.
			_, _ = call(sRated)
			c, o = call(sRated)
			c.wantRefused(t, o, codes.ResourceExhausted, "RZ-RL-001", "")
			c, o = call(sDead)
			c.wantRefused(t, o, codes.Unavailable, "RZ-UP-001", "")
			c, o = call("Unknown")
			c.wantRefused(t, o, codes.Unimplemented, "RZ-RT-001", "")
		}
		// Authentication comes before a byte of the message is read: a message that
		// is no gzip is the fault of a client that the Node knows.
		for _, method := range []string{mPut, mWatch} {
			c := rpc{by: by, service: sGuarded, method: method, header: asCase(g.shop.newCase()), msgs: []string{item("pen", 2)}, gzip: true}
			req := c.request(t)
			for i := range req.Body[max(0, len(req.Body)-8):] {
				req.Body[len(req.Body)-1-i] ^= 0xff
			}
			c.wantRefused(t, c.read(t, g.do(t, p, req)), codes.Unauthenticated, "RZ-AUTH-001", "")
			req.Header = append(req.Header, [2]string{"X-Api-Key", g.apiKey})
			c.wantRefused(t, c.read(t, g.do(t, p, req)), codes.InvalidArgument, "RZ-RT-017", "as the call says it is")
		}
	})
}

// caseNamedMethod checks two Routes of one service: a call of the method that one of them
// names is that one's, and a call of any other method is the other's.
func caseNamedMethod(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		c := rpc{by: by, service: sNamed, method: mPut, header: asCase(g.shop.newCase()), msgs: []string{item("pen", 2)}}
		c.wantReplies(t, g.invoke(t, p, c), replies(mPut, c.msgs))
		c.method, c.header = mGet, asCase(g.shop.newCase())
		c.wantRefused(t, g.invoke(t, p, c), codes.PermissionDenied, "RZ-AUTH-010", "")
	})
}

// caseTextForm checks the form of gRPC-Web that a browser can read while it comes:
// base64 around the bytes of the binary form, in pieces that each have the padding
// that they need. The Upstream gets the messages all the same. An answer has the form
// that the client takes, and so has the one of a call that ends without a message.
func caseTextForm(t *testing.T, g *callNode) {
	const text = "application/grpc-web-text"
	for _, p := range protos() {
		t.Run(p.String(), func(t *testing.T) {
			p.need(t)
			for _, m := range []struct{ service, method string }{{sPlain, mPut}, {sPlain, mWatch}, {sPlain, mChat}, {sGuarded, mPut}} {
				id := g.shop.newCase()
				c := rpc{by: inWeb, service: m.service, method: m.method, header: asCase(id), msgs: []string{item("pen", 2), "", item(strings.Repeat("p", 10_000), 1)}}
				if p.isH1() || m.method != mChat {
					c.msgs = c.msgs[:1]
				}
				req := c.request(t)
				req.Header[0][1], req.Body = text+"+"+c.codec(), nil
				req.Header = append(req.Header, [2]string{"Accept", text})
				for _, msg := range c.msgs {
					req.Body = base64.StdEncoding.AppendEncode(req.Body, c.frame(t, msg))
				}
				r := g.do(t, p, req)
				if got := r.Header.Get("Content-Type"); got != req.Header[0][1] {
					t.Fatalf("%v: the response is of type %q, want %q", c, got, req.Header[0][1])
				}
				r.Header.Set("Content-Type", c.media())
				r.Body = textOf(t, r.Body)
				o := c.read(t, r)
				if m.service == sGuarded {
					c.wantRefused(t, o, codes.Unauthenticated, "RZ-AUTH-001", "")
					continue
				}
				c.wantReplies(t, o, replies(m.method, c.msgs))
				if got, whole := g.shop.only(t, id).got(); !whole || !slices.Equal(got, c.msgs) {
					t.Errorf("%v: the Upstream got %d messages (whole %t), want the %d of the client", c, len(got), whole, len(c.msgs))
				}
			}
		})
	}
}

// textOf returns what the text b of gRPC-Web stands for, read four characters at a
// time as a client may.
func textOf(t testing.TB, b []byte) []byte {
	t.Helper()
	var out []byte
	for part := range slices.Chunk(b, 4) {
		some, err := base64.StdEncoding.DecodeString(string(part))
		if err != nil {
			t.Fatalf("%q in the response is no base64: %v", part, err)
		}
		out = append(out, some...)
	}
	return out
}

// caseCallCompression checks gzip on both sides, which are apart from each other: a
// client may compress its messages and take compressed ones, which it gets from 1
// KiB on, while the Upstream has a call without compression and may compress its
// own messages. A compression that the Node does not know is refused with
// UNIMPLEMENTED and the name of the one that it does.
func caseCallCompression(t *testing.T, g *callNode) {
	small, large := item("pen", 2), item(strings.Repeat("p", 4<<10), 1)
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mWatch} {
			for _, m := range []struct {
				msg  string
				gzip bool
				do   string
				want bool
			}{{small, true, doPack, false}, {large, true, "", true}, {large, false, doPack, false}} {
				id := g.shop.newCase()
				c := rpc{by: by, service: sPlain, method: method, header: asCase(id, m.do), msgs: []string{m.msg}, gzip: m.gzip}
				o := g.invoke(t, p, c)
				c.wantReplies(t, o, replies(method, c.msgs))
				if slices.Contains(o.gzip, !m.want) {
					t.Errorf("%v: the replies to a message of %d bytes came compressed %v, want %t", c, len(m.msg), o.gzip, m.want)
				}
				if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, c.msgs) {
					t.Errorf("%v: the Upstream got %s, want the message as it was", c, brief([]byte(strings.Join(got, "|"))))
				}
			}
			c := rpc{by: by, service: sPlain, method: method, header: asCase(g.shop.newCase()), msgs: []string{small}}
			sent, taken := c.encodings()
			o := g.invoke(t, p, c.with([2]string{sent, "br"}))
			c.wantRefused(t, o, codes.Unimplemented, "RZ-RT-001", "only gzip is")
			if got := o.header.Get(taken); got != "gzip" {
				t.Errorf("%v: %s is %q, want gzip", c, taken, got)
			}
		}
	})
}

// caseJSONCalls checks calls whose messages are JSON: the Upstream gets protobuf
// and the client JSON, message by message. They need the descriptors of the method,
// else they are UNIMPLEMENTED, and a message that does not fit it is
// INVALID_ARGUMENT.
func caseJSONCalls(t *testing.T, g *callNode) {
	const pen = `{"name":"pen","count":"2"}`
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mUpload, mWatch, mChat} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sPlain, method: method, header: asCase(id), msgs: []string{` {"name": "\u0070en", "count": 2}`}, json: true}
			var want []string
			switch method {
			case mUpload:
				want = []string{`{"parts":[` + pen + `]}`}
			case mWatch:
				for i := range watched {
					want = append(want, fmt.Sprintf(`{"name":"pen","count":"2","tags":["%d"]}`, i))
				}
			default:
				want = []string{`{"name":"pen","count":"2","tags":["` + method + `"]}`}
			}
			c.wantReplies(t, g.invoke(t, p, c), want)
			if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, []string{item("pen", 2)}) {
				t.Errorf("%v: the Upstream got %q, want the message in protobuf", c, got)
			}
			c.service, c.header = sOpaque, asCase(g.shop.newCase())
			c.wantRefused(t, g.invoke(t, p, c), codes.Unimplemented, "RZ-RT-001", "a JSON call needs descriptors of its method")
			c.service, c.header, c.msgs = sPlain, asCase(g.shop.newCase()), []string{`{"color":"blue"}`}
			c.wantRefused(t, g.invoke(t, p, c), codes.InvalidArgument, "RZ-RT-029", "")
		}
	})
}

// caseCallsBesideOperations checks calls in JSON on paths that a Route with match.graphql
// has: they go past it, and past one that does not match them, to the Route with
// match.grpc. Where the Route between matches them, no Route takes them: neither that one
// nor the one behind it. JSON that does not say that it is a call is a GraphQL request
// there.
func caseCallsBesideOperations(t *testing.T, g *callNode) {
	const pen = `{"name":"pen","count":2}`
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, gzip := range []bool{false, true} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sBeside, method: mPut, header: asCase(id), msgs: []string{pen}, json: true, gzip: gzip}
			c.wantReplies(t, g.invoke(t, p, c), []string{`{"name":"pen","count":"2","tags":["` + mPut + `"]}`})
			if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, []string{item("pen", 2)}) {
				t.Errorf("%v: the Upstream got %q, want the message in protobuf", c, got)
			}
			id = g.shop.newCase()
			c.method, c.header = mGet, asCase(id)
			c.wantRefused(t, g.invoke(t, p, c), codes.Unimplemented, "RZ-RT-001", "")
			if n := len(g.shop.calls(id)); n != 0 {
				t.Errorf("%v: %d calls reached the Upstream, want none", c, n)
			}
		}
	})
	eachProto(t, protos(), func(t *testing.T, p proto) {
		r := g.do(t, p, request{
			Method: http.MethodPost, Target: "/" + shopPackage + "." + sBeside + "/" + mPut, Header: [][2]string{{"Content-Type", jsonType}}, Body: []byte(pen),
		})
		wantOperationError(t, r, http.StatusBadRequest, "RZ-RT-033", jsonType)
	})
}

// caseConnectGet checks a call that arrives as a GET, which Connect has for the
// unary methods without side effects: any other method takes none. The Response
// Cache keeps its answer, in either form of the messages.
func caseConnectGet(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, gzip := range []bool{false, true} {
			id := g.shop.newCase()
			c := rpc{by: inConnect, service: sPlain, method: mGet, header: asCase(id), msgs: []string{item("pen", 2)}, get: true, gzip: gzip}
			c.wantReplies(t, g.invoke(t, p, c), replies(mGet, c.msgs))
			if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, c.msgs) {
				t.Errorf("%v: the Upstream got %q, want the message of the query", c, got)
			}
			c.method, c.header = mPut, asCase(g.shop.newCase())
			c.wantRefused(t, g.invoke(t, p, c), codes.Unimplemented, "RZ-RT-001", "so it takes no GET")
		}
		for _, json := range []bool{false, true} {
			id := g.shop.newCase()
			c := rpc{by: inConnect, service: sCached, method: mGet, header: asCase(id, doFresh), msgs: []string{item(id, 2)}, get: true, json: json}
			want := replies(mGet, c.msgs)
			if json {
				c.msgs, want = []string{`{"name":"` + id + `"}`}, []string{`{"name":"` + id + `","tags":["Get"]}`}
			}
			// The Node may store an answer behind its response.
			ctx, hit := guard(t, exchangeGuard), false
			for calls := 0; !hit; calls = len(g.shop.calls(id)) {
				if ctx.Err() != nil {
					t.Fatalf("%v: %d calls reached the Upstream, and none was kept", c, calls)
				}
				o := g.invoke(t, p, c)
				c.wantReplies(t, o, want)
				if hit = strings.HasPrefix(o.header.Get("Cache-Status"), "ruralz;hit"); hit && len(g.shop.calls(id)) != calls {
					t.Errorf("%v: an answer of the cache asked the Upstream", c)
				}
			}
		}
	})
}

// caseEditedMessages checks a unary method whose messages Policies change in their
// JSON form, one on each way: a changed message is a message again, with the fields
// that the descriptors do not declare behind the others.
func caseEditedMessages(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		id := g.shop.newCase()
		c := rpc{by: by, service: sEdited, method: mPut, header: asCase(id), msgs: []string{strange(item("pen", 2))}}
		c.wantReplies(t, g.invoke(t, p, c), []string{strange(tagged(item("ink", 7), mPut))})
		if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, []string{strange(item("pen", 7))}) {
			t.Errorf("%v: the Upstream got %q, want the count of the Policy", c, got)
		}
		c.json, c.msgs, c.header = true, []string{`{"name":"pen"}`}, asCase(g.shop.newCase())
		c.wantReplies(t, g.invoke(t, p, c), []string{`{"name":"ink","count":"7","tags":["Put"]}`})
	})
}

// caseCallLimits checks messages over a limit, which end a call with
// RESOURCE_EXHAUSTED: a unary one counts against limits.maxRequestBodyBytes and
// limits.maxResponseBodyBytes, and one of a stream against limits.maxChunkBytes,
// behind the messages before it. A compressed message counts by what it holds. One
// at the limit passes.
func caseCallLimits(t *testing.T, g *callNode) {
	at := item(strings.Repeat("m", callLimit-6), 1)
	if len(at) != callLimit {
		t.Fatalf("the message at the limit has %d bytes, want %d", len(at), callLimit)
	}
	over := at + "\x10\x01"
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, m := range []struct{ method, code, late string }{{mPut, "RZ-RT-003", "RZ-UP-010"}, {mUpload, "RZ-RT-013", "RZ-RT-013"}} {
			for _, gzip := range []bool{false, true} {
				id := g.shop.newCase()
				c := rpc{by: by, service: sPlain, method: m.method, header: asCase(id, doFail), msgs: []string{at}, gzip: gzip}
				if o := g.invoke(t, p, c); o.code != codes.FailedPrecondition {
					t.Errorf("%v: a message at the limit ended the call with %v, want the status of the Upstream", c, o)
				}
				c.header, c.msgs = asCase(g.shop.newCase()), []string{over}
				c.wantRefused(t, g.invoke(t, p, c), codes.ResourceExhausted, m.code, "")
			}
			c := rpc{by: by, service: sPlain, method: m.method, header: asCase(g.shop.newCase(), doLarge), msgs: []string{item("pen", 2)}}
			c.wantRefused(t, g.invoke(t, p, c), codes.ResourceExhausted, m.late, "")
		}
		if p.isH1() {
			return
		}
		ctx, id := guard(t, exchangeGuard), g.shop.newCase()
		c := rpc{by: by, service: sPlain, method: mChat, header: asCase(id, doStep)}
		l := g.openCall(ctx, t, p, c)
		v := g.shop.visit(ctx, t, id, 1)
		l.say("a")
		v.want(t, "a")
		v.say(t, "b")
		l.hear(ctx, "b")
		v.say(t, over)
		c.wantRefused(t, l.ended(ctx), codes.ResourceExhausted, "RZ-RT-013", "")
		v.wantGone(ctx, t)
	})
}

// caseCallAttempts checks how calls find an Endpoint: two on one connection go to
// two Endpoints. A call that an Endpoint refuses goes to the other by retryOn, which
// reads the status of gRPC as a header field: a unary one with its message, and a
// stream as long as its client has not sent one.
func caseCallAttempts(t *testing.T, g *callNode) {
	t.Run("two calls on one connection", func(t *testing.T) {
		ctx := guard(t, exchangeGuard)
		for _, by := range speakers() {
			conn := g.dialH2(t, h2c)
			var servers []string
			for range 2 {
				id := g.shop.newCase()
				c := rpc{by: by, service: sTwins, method: mPut, header: asCase(id), msgs: []string{item("pen", 2)}}
				c.wantReplies(t, c.read(t, conn.roundTrip(ctx, h2c, c.request(t))), replies(mPut, c.msgs))
				servers = append(servers, g.shop.only(t, id).server)
			}
			if slices.Sort(servers); !slices.Equal(servers, []string{shopPlain, shopTwin}) {
				t.Errorf("%v: two calls went to %q, want one to each Endpoint", by, servers)
			}
		}
	})
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		ctx, id := guard(t, exchangeGuard), g.shop.newCase()
		// attempts checks that the case had two attempts, one to each Endpoint.
		attempts := func(id string, msgs []string) {
			t.Helper()
			vs := g.shop.calls(id)
			if len(vs) != 2 || vs[0].server == vs[1].server {
				t.Fatalf("%s had %d attempts, want one to each Endpoint", id, len(vs))
			}
			if got, _ := vs[1].got(); !slices.Equal(got, msgs) {
				t.Errorf("%s: the second attempt had the messages %q, want %q", id, got, msgs)
			}
		}
		// A retry waits for its backoff on the Node clock.
		advance := func(f func()) {
			t.Helper()
			if err := advancing(ctx, g.top, func() error { f(); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		c := rpc{by: by, service: sTwins, method: mPut, header: asCase(id, doBusy), msgs: []string{item("pen", 2)}}
		var o *outcome
		advance(func() { o = g.invoke(t, p, c) })
		c.wantReplies(t, o, replies(mPut, c.msgs))
		attempts(id, c.msgs)
		if p.isH1() {
			return
		}
		id = g.shop.newCase()
		c = rpc{by: by, service: sTwins, method: mChat, header: asCase(id, doBusy)}
		l := g.openCall(ctx, t, p, c)
		advance(func() { g.shop.visit(ctx, t, id, 2) })
		l.say(item("pen", 2))
		l.hear(ctx, replies(mChat, []string{item("pen", 2)})[0])
		l.finish()
		c.wantReplies(t, l.ended(ctx), nil)
		attempts(id, []string{item("pen", 2)})
	})
}

// caseCallRepeats checks the retries that an Upstream has by default, which go by the
// idempotency_level that its descriptors give a unary method: a call of mGet that ends with
// UNAVAILABLE, behind response headers or without them, goes to the other Endpoint with its
// message, whatever its client speaks. One of mPut, which has no level, and a stream get the
// status.
func caseCallRepeats(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		ctx := guard(t, exchangeGuard)
		for _, m := range []struct {
			method, do string
			repeated   bool
		}{{mGet, doBusy, true}, {mGet, doBusyLate, true}, {mPut, doBusy, false}, {mPut, doBusyLate, false}, {mWatch, doBusy, false}, {mWatch, doBusyLate, false}} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sRepeated, method: m.method, header: asCase(id, m.do), msgs: []string{item("pen", 2)}}
			var o *outcome
			// A retry waits for its backoff on the Node clock.
			if err := advancing(ctx, g.top, func() error { o = g.invoke(t, p, c); return nil }); err != nil {
				t.Fatal(err)
			}
			if !m.repeated {
				if o.code != codes.Unavailable || o.message != "busy" || len(o.msgs) > 0 {
					t.Errorf("%v: the call ended with %v, want the status of the Upstream", c, o)
				}
				g.shop.only(t, id)
				continue
			}
			c.wantReplies(t, o, replies(m.method, c.msgs))
			vs := g.shop.calls(id)
			if len(vs) != 2 || vs[0].server == vs[1].server {
				t.Fatalf("%v had %d attempts, want one to each Endpoint", c, len(vs))
			}
			if got, _ := vs[1].got(); !slices.Equal(got, c.msgs) {
				t.Errorf("%v: the second attempt had the messages %q, want %q", c, got, c.msgs)
			}
		}
	})
}

// caseMirroredCalls checks the mirrors of a Route to a gRPC Upstream. A server of the
// shop gets a call of its own for each unary call, whatever its client speaks, with the
// message and the metadata that the Policies of the first Upstream left, and none of
// the calls that stream. The client has its answer while that call goes on, and learns
// nothing of a mirror at which nobody listens.
func caseMirroredCalls(t *testing.T, g *callNode) {
	copies := 0
	// legs returns the two calls that came of the unary call id.
	legs := func(ctx context.Context, t *testing.T, id string) (first, mirror *visit) {
		t.Helper()
		copies++
		for n := range 2 {
			switch v := g.shop.visit(ctx, t, id, n+1); v.server {
			case shopPlain:
				first = v
			case shopTwin:
				mirror = v
			}
		}
		if first == nil || mirror == nil {
			t.Fatalf("two calls of %s went to one server, want one to the Upstream and one to the mirror", id)
		}
		return first, mirror
	}
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		ctx := guard(t, exchangeGuard)
		for _, method := range []string{mGet, mPut, mUpload, mWatch, mChat} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sMirrored, method: method, header: asCase(id), msgs: []string{strange(item("pen", 2))}, gzip: true}
			c = c.with([2]string{"X-Raw-Bin", base64.RawStdEncoding.EncodeToString([]byte(binaryOne))}).within(time.Minute)
			o := g.invoke(t, p, c)
			c.wantReplies(t, o, replies(method, c.msgs))
			if got := o.header.Get(serverName); got != shopPlain {
				t.Errorf("%v: the client has the answer of %q, want that of the Upstream", c, got)
			}
			if !c.unary() {
				if v := g.shop.only(t, id); v.server != shopPlain {
					t.Errorf("%v: the call went to %s, want the Upstream", c, v.server)
				}
				continue
			}
			first, mirror := legs(ctx, t, id)
			mirror.wantWhole(ctx, t, c.msgs)
			if mirror.Procedure != first.Procedure || mirror.Timeout <= 0 || mirror.Timeout > time.Minute {
				t.Errorf("%v: the mirror got %s with %v for it, want %s with the time of the client", c, mirror.Procedure, mirror.Timeout, first.Procedure)
			}
			for name, want := range map[string][]string{"x-raw-bin": {binaryOne}, "x-tenant": {"ruralz"}, "content-type": {"application/grpc+proto"}} {
				if got := mirror.Metadata[name]; !slices.Equal(got, want) || !slices.Equal(first.Metadata[name], want) {
					t.Errorf("%v: the mirror got %s: %q and the Upstream %q, want %q", c, name, got, first.Metadata[name], want)
				}
			}
		}
		id := g.shop.newCase()
		c := rpc{by: by, service: sMirrored, method: mPut, header: asCase(id, doStep)}
		l := g.openCall(ctx, t, p, c)
		l.say(item("pen", 2))
		l.finish()
		first, mirror := legs(ctx, t, id)
		first.say(t, item("ink", 1))
		first.end()
		c.wantReplies(t, l.ended(ctx), []string{item("ink", 1)})
		mirror.want(t, item("pen", 2))
		mirror.wantEnd(t)
		mirror.say(t, item("cap", 3))
		mirror.end()
	})
	// Each copy counts once, those of the calls that stream would too.
	ctx := guard(t, exchangeGuard)
	count := func(upstream, result string) promtext.Labels {
		return promtext.L("route", strings.ToLower(sMirrored), "upstream", upstream, "result", result)
	}
	g.waitMetric(ctx, t, catalog.UpstreamMirrorsTotal, count("shadow", "sent"), float64(copies))
	m := g.waitMetric(ctx, t, catalog.UpstreamMirrorsTotal, count("dead", "failed"), float64(copies))
	if all := m.Sum(catalog.UpstreamMirrorsTotal, promtext.L("route", strings.ToLower(sMirrored))); all != float64(2*copies) {
		t.Errorf("%s is %v for the Route, want %d copies to each of the two mirrors", catalog.UpstreamMirrorsTotal, all, copies)
	}
}

// caseCallAborts checks that the end of one side reaches the other: a client that
// leaves ends the call of the Upstream, in the middle of a stream and while it waits
// for a reply, and an Upstream that breaks a call off ends it with UNAVAILABLE, and
// with RZ-UP-009 behind a message.
func caseCallAborts(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, method := range []string{mPut, mWatch} {
			ctx, id := guard(t, exchangeGuard), g.shop.newCase()
			c := rpc{by: by, service: sPlain, method: method, header: asCase(id, doStep)}
			l := g.openCall(ctx, t, p, c)
			l.say(item("pen", 2))
			l.finish()
			v := g.shop.visit(ctx, t, id, 1)
			v.want(t, item("pen", 2))
			if method == mWatch {
				v.say(t, "a")
				l.hear(ctx, "a")
			}
			l.leave()
			v.wantGone(ctx, t)
			v.end()

			c = rpc{by: by, service: sBroken, method: method, msgs: []string{item("pen", 2)}}
			o := g.invoke(t, p, c)
			if method == mWatch {
				c.wantRefused(t, o, codes.Unavailable, "RZ-UP-009", "", c.msgs...)
			} else {
				c.wantRefused(t, o, codes.Unavailable, "RZ-UP-004", "")
			}
		}
	})
}

// caseCallLibraries checks the clients that most callers use, as they come: that of
// grpc-go, and that of connect-go in each protocol, over a listener in cleartext and
// one over TLS. grpc-go lists the services of an Upstream through its reflection
// service, which an ordinary Route serves.
func caseCallLibraries(t *testing.T, g *callNode) {
	// The bytes of a StringValue are those of an Item with that name, whose tags it
	// takes for unknown fields.
	pen := wrapperspb.String("pen")
	ctx := guard(t, exchangeGuard)
	for _, p := range h2Protos() {
		t.Run("grpc-go over "+p.String(), func(t *testing.T) {
			creds := insecure.NewCredentials()
			if p.isTLS() {
				creds = grpccredentials.NewTLS(g.tls.Clone())
			}
			cc, err := grpc.NewClient("passthrough:///"+g.addr(p), grpc.WithTransportCredentials(creds), grpc.WithNoProxy())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cc.Close() }()
			path := func(method string) string { return "/" + shopPackage + "." + sPlain + "/" + method }
			var got wrapperspb.StringValue
			var head, tail metadata.MD
			ctx := metadata.AppendToOutgoingContext(ctx, strings.ToLower(caseHeader), g.shop.newCase())
			if err := cc.Invoke(ctx, path(mPut), pen, &got, grpc.Header(&head), grpc.Trailer(&tail), grpc.UseCompressor(gzip.Name)); err != nil || got.GetValue() != "pen" {
				t.Errorf("Put = %v, %v, want a pen", &got, err)
			}
			if !slices.Equal(head.Get(leadName), []string{"one", "two"}) || !slices.Equal(tail.Get(tailName+binaryTag), []string{binaryOne}) {
				t.Errorf("Put has the header %v and the trailer %v, want the metadata of the Upstream", head, tail)
			}
			err = cc.Invoke(metadata.AppendToOutgoingContext(ctx, doHeader, doFail), path(mPut), pen, &got)
			if st := status.Convert(err); st.Code() != codes.FailedPrecondition || st.Message() != failureText || len(st.Details()) != 1 {
				t.Errorf("Put ended with %v, want the status of the Upstream", err)
			} else if d, ok := st.Details()[0].(*wrapperspb.StringValue); !ok || d.GetValue() != failureDetail {
				t.Errorf("the detail of the status is %v, want %q", st.Details()[0], failureDetail)
			}
			st, err := cc.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, path(mChat))
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := st.SendMsg(pen); err != nil {
					t.Fatal(err)
				}
				if err := st.RecvMsg(&got); err != nil || got.GetValue() != "pen" {
					t.Fatalf("a message of Chat came back as %v, %v", &got, err)
				}
			}
			if err := st.CloseSend(); err != nil {
				t.Fatal(err)
			}
			if err := st.RecvMsg(&got); !errors.Is(err, io.EOF) {
				t.Errorf("Chat ends with %v, want OK", err)
			}

			rs, err := grpc_reflection_v1.NewServerReflectionClient(cc).ServerReflectionInfo(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := rs.Send(&grpc_reflection_v1.ServerReflectionRequest{MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{}}); err != nil {
				t.Fatal(err)
			}
			res, err := rs.Recv()
			if err != nil {
				t.Fatalf("reflection: %v", err)
			}
			var names []string
			for _, s := range res.GetListServicesResponse().GetService() {
				names = append(names, s.GetName())
			}
			if !slices.Contains(names, shopPackage+"."+sPlain) {
				t.Errorf("the reflection service lists %q, want the services of the Upstream", names)
			}
			_ = rs.CloseSend()
		})
		for _, by := range speakers() {
			t.Run("connect-go in "+by.String()+" over "+p.String(), func(t *testing.T) {
				var protocols http.Protocols
				protocols.SetHTTP2(p.isTLS())
				protocols.SetUnencryptedHTTP2(!p.isTLS())
				tr := &http.Transport{Protocols: &protocols, TLSClientConfig: g.tls.Clone()}
				defer tr.CloseIdleConnections()
				opts := map[speaker][]connect.ClientOption{inGRPC: {connect.WithGRPC()}, inWeb: {connect.WithGRPCWeb()}}[by]
				client := func(method string) *connect.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
					return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](&http.Client{Transport: tr}, p.scheme()+"://"+g.addr(p)+"/"+shopPackage+"."+sPlain+"/"+method, append(opts, connect.WithSendGzip())...)
				}
				req := connect.NewRequest(pen)
				req.Header().Set(caseHeader, g.shop.newCase())
				if res, err := client(mPut).CallUnary(ctx, req); err != nil || res.Msg.GetValue() != "pen" || !slices.Equal(res.Trailer().Values(tailName), []string{"three", "four"}) {
					t.Errorf("Put = %v, %v, want a pen and the trailers of the Upstream", res, err)
				}
				req.Header().Set(doHeader, doFail)
				_, err := client(mPut).CallUnary(ctx, req)
				if ce, ok := errors.AsType[*connect.Error](err); !ok || ce.Code() != connect.CodeFailedPrecondition || ce.Message() != failureText || len(ce.Details()) != 1 {
					t.Errorf("Put ended with %v, want the status of the Upstream", err)
				}
				st := client(mChat).CallBidiStream(ctx)
				st.RequestHeader().Set(caseHeader, g.shop.newCase())
				for range 3 {
					if err := st.Send(pen); err != nil {
						t.Fatal(err)
					}
					if m, err := st.Receive(); err != nil || m.GetValue() != "pen" {
						t.Fatalf("a message of Chat came back as %v, %v", m, err)
					}
				}
				if err := st.CloseRequest(); err != nil {
					t.Fatal(err)
				}
				if m, err := st.Receive(); !errors.Is(err, io.EOF) {
					t.Errorf("Chat ends with %v, %v, want OK", m, err)
				}
				_ = st.CloseResponse()
			})
		}
	}
}
