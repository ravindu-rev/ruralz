// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

// signing is the Policy sign, which signs the requests of an Upstream with a key of the
// Node, and their payload as payload says.
func signing(payload string) string {
	return policyDoc("sign", "auth.upstream-sigv4", "{region: us-east-1, service: lambda, payload: "+payload+
		", credentials: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: {secretRef: {provider: env, name: "+envSigning+"}}}", "")
}

// digest returns the SHA-256 of text in hexadecimal digits.
func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// checked says what a service finds that checks the signature of r, a request as it came:
// which payload it covers, or that it is not that of r
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html).
func checked(r *http.Request, body string) string {
	parts := map[string]string{}
	for part := range strings.SplitSeq(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "), ", ") {
		name, value, _ := strings.Cut(part, "=")
		parts[name] = value
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	var canonical strings.Builder
	fmt.Fprintf(&canonical, "%s\n%s\n%s\n", r.Method, strings.ReplaceAll(r.URL.EscapedPath(), "%", "%25"), r.URL.RawQuery)
	for name := range strings.SplitSeq(parts["SignedHeaders"], ";") {
		value := strings.Join(r.Header.Values(name), ",")
		if name == "host" {
			value = r.Host
		}
		fmt.Fprintf(&canonical, "%s:%s\n", name, value)
	}
	fmt.Fprintf(&canonical, "\n%s\n%s", parts["SignedHeaders"], payload)

	key := []byte("AWS4a key of the tests")
	for _, text := range []string{
		"20260601", "us-east-1", "lambda", "aws4_request",
		"AWS4-HMAC-SHA256\n" + r.Header.Get("X-Amz-Date") + "\n20260601/us-east-1/lambda/aws4_request\n" + digest(canonical.String()),
	} {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(text))
		key = mac.Sum(nil)
	}
	switch {
	case hex.EncodeToString(key) != parts["Signature"]:
		return "the signature is not that of " + canonical.String()
	case payload == digest(body):
		return "signed"
	default:
		return payload
	}
}

// TestSignedRequests: the signature of an attempt covers what its Upstream gets, however
// the client asked for it: the metadata that go out, the content type of a call and the
// message behind its prefix, or the request that a call was transcoded to
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
func TestSignedRequests(t *testing.T) {
	var got notes
	check := func(r *http.Request) string {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("the body breaks off: %v", err)
		}
		got.add(r.Method+" "+r.URL.RequestURI(), checked(r, string(body)))
		return string(body)
	}
	calls := raws(t, func(w http.ResponseWriter, r *http.Request) {
		body := check(r)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write([]byte(body))
		w.Header().Set("Grpc-Status", "0")
	})
	items := api(t, func(w http.ResponseWriter, r *http.Request) {
		_ = check(r)
		w.Header().Set("Content-Type", mediaJSON)
		_, _ = w.Write([]byte(`{"name":"pen"}`))
	})
	// What the client says to the Node alone is not signed, since it goes nowhere.
	md := http.Header{"X-Tenant": {"acme", "ruralz"}, "Ticket-Bin": {"AP8="}, "X-Odd": {"\u00fc"}}
	set := storeOf(t, storeProto)
	shop := routeDoc("cart", "Put", "shop", "")
	for _, tc := range []struct {
		name, payload string
		docs          []string
		file          []byte
		// call and send are the two ways to ask for it.
		call func(t *testing.T, w wire, p speaks) error
		send func(t *testing.T, w wire) int
		want []string
	}{
		{
			name: "a unary call", payload: "signed", docs: []string{upstreamDoc("shop", described(shopSet(t))+attached("sign"), calls), shop}, file: shopSet(t),
			call: func(t *testing.T, w wire, p speaks) error {
				return w.client(p).call(within(t), cartPut, unaryKind, md, item("pen", 2)).err
			},
			want: []string{"POST " + cartPut, "signed"},
		},
		{
			name: "a stream", payload: "unsigned", docs: []string{upstreamDoc("shop", described(shopSet(t))+attached("sign"), calls), routeDoc("cart", "Watch", "shop", "")}, file: shopSet(t),
			call: func(t *testing.T, w wire, p speaks) error {
				return w.client(p).call(within(t), cartWatch, connect.StreamTypeServer, md, item("pen", 2)).err
			},
			want: []string{"POST " + cartWatch, "UNSIGNED-PAYLOAD"},
		},
		{
			name: "a request that becomes a call", payload: "signed", docs: []string{upstreamDoc("shop", described(set)+attached("sign"), calls), restRoute("rest", "{path: {prefix: /v1}}", "shop", "")}, file: set,
			send: func(t *testing.T, w wire) int {
				h := md.Clone()
				h.Set("Content-Type", mediaJSON)
				h.Set("Accept-Encoding", "gzip")
				return w.send(t, http.MethodPost, "/v1/items", strings.NewReader(`{"name": "pen"}`), h).status
			},
			want: []string{"POST " + storeAdd, "signed"},
		},
		{
			name: "a call that becomes a request without a body", payload: "signed", docs: []string{apiDoc("api", described(set)+attached("sign"), items), restRoute("calls", "{grpc: {service: shop.v1.Store}}", "api", "")}, file: set,
			call: func(t *testing.T, w wire, p speaks) error {
				return w.client(p).call(within(t), storeGet, unaryKind, md, item("red pen/1", 2)+"\x22\x03b c").err
			},
			want: []string{"GET /v1/items/red%20pen%2F1?count=2&tags=b%20c", "signed"},
		},
		{
			name: "a call that becomes a request with a body", payload: "signed", docs: []string{apiDoc("api", described(set)+attached("sign"), items), restRoute("calls", "{grpc: {service: shop.v1.Store}}", "api", "")}, file: set,
			call: func(t *testing.T, w wire, p speaks) error {
				return w.client(p).call(within(t), storeSet, unaryKind, md, item("pen", 2)).err
			},
			want: []string{"PUT /v1/items/pen", "signed"},
		},
	} {
		n := newNode(t, bundle{docs: append(tc.docs, signing(tc.payload)), files: map[string][]byte{shopFile: tc.file}})
		if tc.send != nil {
			for _, w := range n.wires() {
				t.Run(tc.name+" over "+w.name, func(t *testing.T) {
					if status := tc.send(t, w); status != http.StatusOK {
						t.Errorf("the answer is a %d", status)
					}
					if g := got.take(); !slices.Equal(g, tc.want) {
						t.Errorf("the Upstream got %q, want %q", g, tc.want)
					}
				})
			}
			continue
		}
		for _, p := range every() {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				if err := tc.call(t, n.plain(2), p); err != nil {
					t.Error(err)
				}
				if g := got.take(); !slices.Equal(g, tc.want) {
					t.Errorf("the Upstream got %q, want %q", g, tc.want)
				}
			})
		}
	}
}
