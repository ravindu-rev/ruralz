// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// reserveCase is what the case file of the example leaves out, since it changes the
// stock: a call that becomes a POST with a body, on either listener.
const reserveCase = `format: ruralz.test.v1
name: reserve
cases:
  - name: reserves an article over gRPC
    protocol: grpc
    request:
      path: /shop.inventory.v1.InventoryService/Reserve
      headers: {host: api.shop.example}
      messages: [{sku: a-1, orderId: o-7, quantity: 2}]
    expect:
      messages: [{sku: a-1, available: 1}]
  - name: reserves it over TLS
    protocol: grpc
    tls: {caCertificate: {file: ca.pem}}
    request:
      path: /shop.inventory.v1.InventoryService/Reserve
      headers: {host: api.shop.example}
      messages: [{sku: a-1, orderId: o-8, quantity: 1}]
    expect:
      messages: [{sku: a-1, available: 1}]
`

// TestBundleRunTranscoding runs the cases of examples/tests/transcoding.yaml against
// the Bundle examples/transcoding-bundle, as both are but for the addresses of the
// Upstreams, so that a REST client gets what a gRPC service answers and a gRPC client
// what a REST API does (docs/architecture/07-multi-protocol.md "Example Bundle").
func TestBundleRunTranscoding(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL})
	examples := filepath.Join("..", "..", "..", "examples")
	files := map[string]string{}
	bundle := os.DirFS(filepath.Join(examples, "transcoding-bundle"))
	if err := fs.WalkDir(bundle, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(bundle, name)
		files[name] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Valid on the clock of the command, and on that of ruralzd, which starts at the
	// real time.
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().AddDate(0, 0, -5), NotAfter: epoch().AddDate(100, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	leaf := issue(t, ca, pki.LeafOptions{DNSNames: []string{"api.shop.example"}, Server: true})
	write(t, dir, "ca.pem", string(ca.CertPEM))
	write(t, dir, "tls.crt", string(leaf.CertPEM))
	write(t, dir, "tls.key", string(leaf.KeyPEM))
	overrides := write(t, dir, "overrides.yaml",
		"file:/etc/ruralz/tls/tls.crt: tls.crt\nfile:/etc/ruralz/tls/tls.key: tls.key\nfile:/etc/ruralz/ca/ca.crt: ca.pem\n")

	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal([]byte(files["protos/cart.binpb"]), &set); err != nil {
		t.Fatal(err)
	}
	cfg, err := issue(t, ca, pki.LeafOptions{DNSNames: []string{"cart.shop.svc"}, Server: true}).ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	carts := serveSet(t, &set, cfg, func(c *call) error {
		if c.name != "GetCart" || c.in[0] != `{"cartId":"c-42"}` {
			return status.Error(codes.NotFound, "no such cart")
		}
		return c.reply(`{"cartId": "c-42", "items": [{"sku": "a-1", "quantity": 2}]}`)
	})

	var mu sync.Mutex
	var asked []string
	inventory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked = append(asked, strings.TrimSpace(r.Method+" "+r.URL.String()+" "+string(body)))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/stock/a-1":
			_, _ = io.WriteString(w, `{"sku":"a-1","available":3}`)
		case "/stock/a-1:reserve":
			_, _ = io.WriteString(w, `{"sku":"a-1","available":1}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(inventory.Close)
	for _, to := range []struct{ file, from, address string }{
		{"cart.yaml", "cart.shop.svc:9000", carts},
		{"inventory.yaml", "inventory.shop.svc:8080", strings.TrimPrefix(inventory.URL, "http://")},
	} {
		if strings.Count(files[to.file], to.from) != 1 {
			t.Fatalf("%s names %s not once", to.file, to.from)
		}
		files[to.file] = strings.Replace(files[to.file], to.from, to.address, 1)
	}
	_, files["moved.yaml"], _ = strings.Cut(bundleYAML, "---\n") // for bundleCases

	code, stdout, stderr := runBundle(t, files, "--secret-overrides", overrides,
		filepath.Join(examples, "tests", "transcoding.yaml"), write(t, dir, "reserve.yaml", reserveCase))
	// Of bundleCases, which run after the others, the last one fails.
	if code != command.ExitNegative || strings.Count(stdout, "FAIL ") != 1 || !strings.Contains(stdout, "7/8 cases passed\n") {
		t.Errorf("exit %d, want 1 with every case but the last passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	want := []string{
		"GET /stock/a-1?warehouse=eu", "GET /stock/none",
		`POST /stock/a-1:reserve {"orderId":"o-7","quantity":2}`, `POST /stock/a-1:reserve {"orderId":"o-8","quantity":1}`,
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked, want) {
		t.Errorf("the API was asked\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
}
