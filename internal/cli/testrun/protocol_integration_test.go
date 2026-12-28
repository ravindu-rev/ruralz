// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// servesPreview has the command serve what the ruralzd that the tests build
// serves, the milestone in progress.
func servesPreview(item milestone.Item) bool { return milestone.Preview().Serves(item) }

// protocolGateway is a Gateway with an http and an https listener, whose
// certificate --secret-overrides gives, and with a State Store of its own.
const protocolGateway = `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: http, protocol: http, port: 8080}
    - name: https
      protocol: https
      port: 8443
      tls:
        certificates:
          - name: api
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  stateStore: {driver: memory}
`

// routeTo returns an Upstream of protocol at address, with the members more,
// and the Route name that sends it what match, a flow mapping, takes.
func routeTo(name, protocol, address, more, match, route string) string {
	return fmt.Sprintf(`---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: %[1]s}
spec: {protocol: %[2]s, endpoints: [{address: "%[3]s"}]%[4]s}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: %[1]s}
spec: {match: %[5]s, upstreams: [{name: %[1]s}]%[6]s}
`, name, protocol, address, more, match, route)
}

// TestBundleRunProtocols checks that the cases of every protocol pass against
// the ruralzd that the command launches: each entry is one Bundle and its case
// file.
func TestBundleRunProtocols(t *testing.T) {
	orders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/orders/events" {
			// The stream stays open until the case leaves it.
			stream("event: created\ndata: {\"id\":\"42\"}\n\nevent: shipped\ndata: {\"id\":\"42\"}\n\n", make(chan struct{}, 1))(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"42","total":10.50}`)
	}))
	t.Cleanup(orders.Close)
	chat := serveSessions(t, &websocket.AcceptOptions{Subprotocols: []string{"chat.v1"}}, func(ctx context.Context, s session, _ string) {
		_, _, _ = s.Read(ctx)
		s.send(ctx, `{"type":"welcome","room":"orders"}`)
		_ = s.Close(websocket.StatusGoingAway, "")
	})
	shop := marshal(t, shopSet())

	// The certificate is valid on the clock of the command, which verifies it,
	// and on that of ruralzd, which starts at the real time.
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().AddDate(0, 0, -5), NotAfter: epoch().AddDate(100, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	leaf := issue(t, ca, pki.LeafOptions{DNSNames: []string{"api.shop.example"}, Server: true})
	dir := t.TempDir()
	write(t, dir, "ca.pem", string(ca.CertPEM))
	write(t, dir, "tls.crt", string(leaf.CertPEM))
	write(t, dir, "tls.key", string(leaf.KeyPEM))
	overrides := write(t, dir, "overrides.yaml", "file:/etc/ruralz/tls/tls.crt: tls.crt\nfile:/etc/ruralz/tls/tls.key: tls.key\n")

	address := func(url string) string { return strings.TrimPrefix(url, "http://") }
	_, redirect, _ := strings.Cut(bundleYAML, "---\n")
	read := func(name, more, status string) string {
		return "{name: " + name + ", " + more + "request: {method: GET, path: /orders/42, headers: {host: api.shop.example}}, expect: {status: " + status + "}}"
	}
	const (
		tls  = "tls: {caCertificate: {file: ca.pem}}, "
		few  = "---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: few}\nspec: {type: ratelimit, config: {limits: [{requests: 5, window: 1h}]}}\n"
		cart = "protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart, headers: {host: api.shop.example}, messages: [{cartId: \"42\"}]}, " +
			"expect: {grpcStatus: 0, messages: [{id: \"42\", state: OPEN}], trailers: {x-cost: \"3, 4\"}}"
		hello = "protocol: websocket, request: {path: /chat, headers: {host: api.shop.example}, subprotocols: [chat.v1]}, " +
			"steps: [{send: {json: {type: hello}}}, {expect: {json: {type: welcome}}}], expect: {headers: {sec-websocket-protocol: chat.v1}, closeCode: 1001}"
	)
	for _, tc := range []struct {
		name string
		// skip says why ruralzd passes the cases of an entry not yet, and
		// needs is what a build has to serve for them.
		skip      string
		needs     []milestone.Item
		resources string
		files     map[string]string
		cases     []string
	}{
		{
			name:      "http",
			resources: routeTo("orders", "http", address(orders.URL), "", "{path: {prefix: /orders}}", ""),
			cases: []string{
				"{name: reads an order, request: {method: GET, path: /orders/42, headers: {host: api.shop.example}}, expect: {status: 200, json: {id: \"42\", total: 10.5}}}",
			},
		},
		{
			name:      "sse",
			resources: routeTo("orders", "http", address(orders.URL), "", "{path: {prefix: /orders}}", ""),
			cases: []string{
				"{name: streams order events, protocol: sse, request: {method: GET, path: /orders/events, headers: {host: api.shop.example}}, " +
					"expect: {events: [{event: created, json: {id: \"42\"}}, {event: shipped}]}}",
				"{name: streams them over TLS, protocol: sse, " + tls + "request: {method: GET, path: /orders/events, headers: {host: api.shop.example}}, expect: {events: [{event: created}]}}",
			},
		},
		{
			name:      "tls",
			resources: routeTo("orders", "http", address(orders.URL), "", "{path: {prefix: /orders}}", ", listeners: [https]"),
			cases:     []string{read("reads an order over TLS", tls, "200"), read("the http listener has no such Route", "", "404")},
		},
		{
			name:      "repeat",
			resources: few + routeTo("orders", "http", address(orders.URL), "", "{path: {prefix: /orders}}", ", policies: [{name: few}]"),
			cases:     []string{read("uses up the Rate Limit", "repeat: 5, ", "200"), read("is refused after that", "", "429")},
		},
		{
			name:  "grpc",
			skip:  "ruralzd forwards no gRPC call yet",
			needs: []milestone.Item{{Milestone: 3, Track: milestone.GRPCGraphQL}},
			resources: routeTo("cart", "grpc", address(serveShop(t, nil, answerShop)), ", grpc: {descriptors: {file: pb/shop.pb, digest: \""+revision.Sum([]byte(shop)).String()+"\"}}",
				"{grpc: {service: shop.cart.v1.CartService}}", ""),
			files: map[string]string{"pb/shop.pb": shop},
			cases: []string{"{name: reads a cart, " + cart + "}", "{name: reads it over TLS, " + tls + cart + "}"},
		},
		{
			name:      "websocket",
			skip:      "ruralzd opens no WebSocket session yet",
			needs:     []milestone.Item{{Milestone: 3, Track: milestone.WebSocketSSE}},
			resources: routeTo("chat", "websocket", address(chat), "", "{path: {exact: /chat}}", ""),
			cases:     []string{"{name: answers a chat message, " + hello + "}", "{name: answers it over TLS, " + tls + hello + "}"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			builtRuralzd.NeedServed(t, tc.needs...)
			files := map[string]string{"ruralz.yaml": protocolGateway + "---\n" + redirect + tc.resources}
			for name, content := range tc.files {
				files[name] = content
			}
			file := write(t, dir, tc.name+".yaml", "format: ruralz.test.v1\nname: protocols\ncases:\n  - "+strings.Join(tc.cases, "\n  - ")+"\n")
			code, stdout, stderr := runBundle(t, files, "--secret-overrides", overrides, file)
			// Of bundleCases, which run after them, the last one fails.
			passed := fmt.Sprintf("%d/%d cases passed\n", len(tc.cases)+1, len(tc.cases)+2)
			if code != command.ExitNegative || strings.Contains(stdout, "FAIL "+file) || !strings.Contains(stdout, passed) {
				t.Errorf("exit %d, want 1 with %q\n--- stdout ---\n%s\n--- stderr ---\n%s", code, passed, stdout, stderr)
			}
		})
	}
}
