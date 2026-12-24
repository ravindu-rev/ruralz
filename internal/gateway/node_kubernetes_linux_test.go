// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
)

// ordersSlice returns the EndpointSlice of Service edge/orders at rv: one
// Pod, ready or not, whose port http is that of addr.
func ordersSlice(t *testing.T, addr, rv string, ready bool) string {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return `{"kind":"EndpointSlice","apiVersion":"discovery.k8s.io/v1","metadata":{"name":"orders-a","namespace":"edge","resourceVersion":"` + rv +
		`"},"addressType":"IPv4","ports":[{"name":"http","port":` + port + `}],"endpoints":[{"addresses":["` + host + `"],"conditions":{"ready":` + strconv.FormatBool(ready) + `}}]}`
}

// writeServiceUpstream replaces f's Bundle with one routing / to an
// Upstream with kubernetes discovery of Service orders.
func (f fixture) writeServiceUpstream(t *testing.T) {
	t.Helper()
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  discovery:\n    type: kubernetes\n    service: orders\n    port: http\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  upstreams:\n    - name: orders\n")
}

// source returns the Endpoint source of the Node's only Upstream as
// /debug/upstreams reports it.
func (f fixture) source(ctx context.Context) adminapi.SourceInfo {
	var body adminapi.Upstreams
	_, _, b := get(ctx, "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathUpstreams, true)
	if err := json.Unmarshal([]byte(b), &body); err != nil || len(body.Upstreams) != 1 {
		return adminapi.SourceInfo{}
	}
	return body.Upstreams[0].Source
}

// TestRunDiscoversKubernetesServices checks a Node in a Pod end to end: its
// in-cluster client lists and watches the EndpointSlices of the Service an
// Upstream names, in its own namespace, and the watch empties the Upstream
// at once when its last Endpoint stops serving.
func TestRunDiscoversKubernetesServices(t *testing.T) {
	up := upstreamServer(t)
	addr := up.Listener.Addr().String()
	unready := make(chan struct{})
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/discovery.k8s.io/v1/namespaces/edge/endpointslices" ||
			r.URL.Query().Get("labelSelector") != "kubernetes.io/service-name=orders" || r.Header.Get("Authorization") != "Bearer sa-token" {
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "" {
			_, _ = io.WriteString(w, `{"kind":"EndpointSliceList","apiVersion":"discovery.k8s.io/v1","metadata":{"resourceVersion":"7"},"items":[`+ordersSlice(t, addr, "7", true)+`]}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-unready:
			_, _ = io.WriteString(w, `{"type":"MODIFIED","object":`+ordersSlice(t, addr, "8", false)+"}\n")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(api.Close)
	host, port, err := net.SplitHostPort(api.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	sa := t.TempDir()
	writeFile(t, filepath.Join(sa, "ca.crt"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})))
	writeFile(t, filepath.Join(sa, "token"), "sa-token\n")
	writeFile(t, filepath.Join(sa, "namespace"), "edge\n")

	f := newFixture(t, "")
	f.writeServiceUpstream(t)
	n := &testNode{t: t, clk: clocktest.New(epoch()), logs: &syncBuffer{}, stderr: &syncBuffer{}, exited: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	n.cancel = cancel
	p := testProcess(n.clk, f.env(map[string]string{"KUBERNETES_SERVICE_HOST": host, "KUBERNETES_SERVICE_PORT": port}))
	p.serviceAccountDir = sa
	go func() {
		defer close(n.exited)
		n.code = run(ctx, nil, n.logs, n.stderr, p)
	}()
	t.Cleanup(func() { n.stop() })

	web := "http://127.0.0.1:" + strconv.Itoa(f.webPort)
	n.eventually("the Service's Endpoint", func() bool {
		code, _, body := get(t.Context(), web+"/a", false)
		return code == http.StatusOK && body == "orders:/a"
	})
	n.eventually("a good source", func() bool {
		s := f.source(t.Context())
		return s.Type == adminapi.SourceKubernetes && !s.Stale && s.LastRefresh != nil && s.Error == nil
	})
	close(unready)
	n.eventually("the empty Upstream", func() bool {
		code, _, body := get(t.Context(), web+"/a", false)
		return code == http.StatusServiceUnavailable && strings.Contains(body, "RZ-UP-008")
	})
	if s := f.source(t.Context()); s.Stale || s.Error == nil || !strings.Contains(*s.Error, "no Endpoint of Service edge/orders is serving") {
		t.Errorf("source = %+v, want the reason of the empty Upstream", s)
	}
}

// TestRunKubernetesDiscoveryOutsideAPod checks that a Node outside a Pod
// activates a Revision with kubernetes discovery: the Upstream has no
// Endpoint, and /debug/upstreams says why.
func TestRunKubernetesDiscoveryOutsideAPod(t *testing.T) {
	f := newFixture(t, "")
	f.writeServiceUpstream(t)
	n := startNode(t, f.env(nil))
	web := "http://127.0.0.1:" + strconv.Itoa(f.webPort)
	n.eventually("RZ-UP-008", func() bool {
		code, _, body := get(t.Context(), web+"/a", false)
		return code == http.StatusServiceUnavailable && strings.Contains(body, "RZ-UP-008")
	})
	s := f.source(t.Context())
	if !s.Stale || s.LastRefresh != nil || s.Error == nil || !strings.Contains(*s.Error, "not running in a Kubernetes Pod") {
		t.Errorf("source = %+v, want stale with the reason", s)
	}
}
