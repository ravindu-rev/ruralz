// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// tokenBundle renders a Bundle with one Route to the origin. Its Upstream gets
// the token of an auth.upstream-oauth2 Policy, which the Node fetches from
// tokenURL.
func tokenBundle(o *origin, tokenURL string) []byte {
	return fmt.Appendf(nil, `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: credential}
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: token}
spec:
  type: auth.upstream-oauth2
  config:
    tokenUrl: %s
    clientId: conformance
    clientSecret: {secretRef: {provider: file, name: /etc/ruralz/token/client}}
    scopes: [orders.read]
    timeout: 30s
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: orders}
spec:
  protocol: http
  connectTimeout: %s
  endpoints:
    - address: "%s"
  retries:
    attempts: 0
  policies: [{name: token}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: orders}
spec:
  match:
    path: {prefix: /}
  upstreams:
    - name: orders
`, tokenURL, originConnectTimeout, o.addr(upH1))
}

// TestCredentialWaitGatewayTime checks that the wait for the fetch of an
// Upstream's credential is no part of the time that a Node adds to a request.
// The clock of the Node stands still but for one move, while the token endpoint
// holds its answer back: the Node measures 0 for the request that waits, and for
// one after it that finds the token held.
func TestCredentialWaitGatewayTime(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	t.Logf("rule: %s", gatewayTimeDoc)
	ctx := guard(t, holdWait)
	top := newTopology(t)
	o := startOrigin(t, top)

	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	token, asked, answer := top.Canary(), make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	tokens := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case asked <- struct{}{}:
		default:
		}
		<-answer
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":300}`, token)
	}))
	tokens.TLS = trusted
	tokens.StartTLS()
	t.Cleanup(func() {
		release()
		tokens.Close()
	})

	g := startNode(t, top, o, tokenBundle(o, tokens.URL+"/token"))
	before := g.metrics(ctx, t)
	waits, finds := o.newCase(), o.newCase()
	response := g.ask(ctx, t, h1, request{Target: "/" + bOK, Header: withCase(waits)})
	select {
	case <-asked:
	case <-ctx.Done():
		t.Fatal("the Node asks for no token")
	}
	if err := g.top.Advance(ctx, 700*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	release()
	wantOK(t, response())
	wantOK(t, g.do(t, h1, request{Target: "/" + bOK, Header: withCase(finds)}))
	for name, id := range map[string]string{"that waits for the token": waits, "that finds it held": finds} {
		if o.only(t, id).Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("the request %s reaches the Upstream without it", name)
		}
	}

	wantNoPins(t, g)
	after := g.metrics(ctx, t)
	if n := promtext.Delta(before, after, catalog.HTTPGatewayDurationSeconds+"_count", nil); n != 2 {
		t.Errorf("%s has %v of 2 requests", catalog.HTTPGatewayDurationSeconds, n)
	}
	if sum := promtext.Delta(before, after, catalog.HTTPGatewayDurationSeconds+"_sum", nil); sum != 0 {
		t.Errorf("%s rose by %v s, want 0: no time passed but for the token", catalog.HTTPGatewayDurationSeconds, sum)
	}
}
