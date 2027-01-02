// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents under docs/ that show case files: the reference, and the one with the events example.
const (
	reference      = "reference/01-cli-and-api-surface.md"
	eventsDocument = "architecture/07-multi-protocol.md"
)

// documented returns the case file called name that document, one under docs/, shows.
func documented(t *testing.T, document, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", filepath.FromSlash(document)))
	if err != nil {
		t.Fatal(err)
	}
	head := "format: " + Format + "\nname: " + name + "\n"
	_, text, ok := strings.Cut(string(b), "\n```yaml\n"+head)
	text, _, closed := strings.Cut(text, "\n```\n")
	if !ok || !closed {
		t.Fatalf("%s shows no case file %s", document, name)
	}
	return head + text + "\n"
}

// TestDocumentedCases checks that the case files of the reference with requests
// are valid and pass, as they are, against a gateway that serves what they describe.
func TestDocumentedCases(t *testing.T) {
	ca := newCA(t)
	dir, bundle := t.TempDir(), t.TempDir()
	write(t, dir, "tls/ca.pem", string(ca.CertPEM))
	write(t, dir, "secrets/partner-jwt", "Bearer a.b.c\n")

	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{
		Name: new("shop/cart/v1/cart.proto"), Package: new("shop.cart.v1"), Syntax: new("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{messageOf("GetCartRequest", "string cart_id"), messageOf("Cart", "string cart_id", "int64 total_cents")},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: new("CartService"), Method: []*descriptorpb.MethodDescriptorProto{methodOf("GetCart", "GetCartRequest", "Cart", "")},
		}},
	}}}
	pinned := marshal(t, set)
	write(t, bundle, "cart.pb", pinned)
	carts := serveSet(t, set, serverTLS(t, ca, nil), func(c *call) error {
		if got := c.header.Get(":authority"); !slices.Equal(got, []string{"api.shop.example"}) {
			t.Errorf("the call is for %q, want the host header of the case", got)
		}
		return c.reply(strings.TrimSuffix(c.in[0], "}") + `,"totalCents":"1050"}`)
	})

	var orders atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET api.shop.example/v1/orders/42/summary", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a.b.c" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"order":{"id":"42","total":10.50},"customer":{"id":"7"}}`)
	})
	mux.HandleFunc("GET api.shop.example/v1/orders/42", func(w http.ResponseWriter, _ *http.Request) {
		if orders.Add(1) > 100 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	left := make(chan struct{}, 1)
	mux.HandleFunc("GET api.shop.example/v1/orders/events",
		stream("event: created\ndata: {\"id\":\"42\",\"total\":10.50}\n\nevent: shipped\ndata: {\"id\":\"42\"}\n\n", left))
	chats := make(chan websocket.StatusCode, 1)
	mux.HandleFunc("GET api.shop.example/v1/chat", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"chat.v1"}})
		if err != nil {
			t.Error(err)
			return
		}
		s, ctx := session{c}, t.Context()
		if _, hello, err := s.Read(ctx); err != nil || c.Subprotocol() != "chat.v1" || string(hello) != `{"type":"hello"}` { //nolint:contextcheck // the context of a request says nothing of the session it became.
			t.Errorf("the chat over %q started with %s, %v", c.Subprotocol(), hello, err)
		}
		s.send(ctx, `{"type":"welcome","room":"orders"}`) //nolint:contextcheck // the context of a request says nothing of the session it became.
		chats <- s.echo(ctx)                              //nolint:contextcheck // the context of a request says nothing of the session it became.
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name string
		want []string
	}{
		{"orders-summary", []string{"rejects a request without credentials", "serves a token with orders:read"}},
		{"protocols", []string{
			"reads a cart over gRPC and TLS", "streams the first two order events", "answers a chat message", "uses up the Rate Limit", "is refused after that",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := targetAt(t, srv.URL, clocktest.New(epoch()))
			tg.secure = &url.URL{Scheme: "https", Host: carts}
			tg.pinned = pinnedContent{bundle: bundle}.sets(t.Context(), []descriptorPin{{upstream: "cart-grpc", content: pinOf("cart.pb", pinned)}})
			var passed []string
			failed, err := tg.run(t.Context(), load(t, dir, documented(t, reference, tc.name)), func(r result) error {
				if r.Passed {
					passed = append(passed, r.Case)
					return nil
				}
				t.Errorf("%s: %q", r.Case, r.Failures)
				return nil
			})
			if err != nil || failed != 0 || !slices.Equal(passed, tc.want) {
				t.Errorf("run = %d failed, %v, passed %q, want %q", failed, err, passed, tc.want)
			}
		})
	}
	if t.Failed() {
		return
	}
	// The case that passed ended the chat and left the stream.
	if code := <-chats; code != websocket.StatusNormalClosure {
		t.Errorf("the case ended the chat with %d, want 1000", code)
	}
	<-left
	if n := orders.Load(); n != 101 {
		t.Errorf("the order was read %d times, want 101", n)
	}
}

// TestDocumentedMessages checks that the cases that the documents show for devices and for event
// sources are valid for a Bundle that has what they name. TestBundleRunDocumentedMessages runs them.
func TestDocumentedMessages(t *testing.T) {
	kafka := func(name, topic string) eventSource {
		return eventSource{name: name, protocol: v1alpha1.UpstreamProtocolKafka, topics: []string{topic}}
	}
	sources := []eventSource{kafka("orders", "shop.orders"), kafka("order-events", "shop.order-events")}
	for _, tc := range []struct {
		document, name string
		want           []string
	}{
		{reference, "sensors", []string{"takes the reading of a sensor", "refuses a sensor with a wrong key"}},
		{reference, "orders", []string{"hands an order to the warehouse", "puts an order without an ID aside"}},
		{eventsDocument, "order-events", []string{"tells the customer that the order is on its way"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := load(t, t.TempDir(), documented(t, tc.document, tc.name))
			if probs := address(files, sources); len(probs) > 0 {
				t.Errorf("problems: %q", probs)
			}
			var got []string
			for _, c := range files[0].cases {
				got = append(got, c.name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the cases are %q, want %q", got, tc.want)
			}
		})
	}
}
