// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mcpclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Documents of the rules of agent traffic.
const (
	stanceDoc    = "docs/architecture/06-ai-llm-gateway.md#mcp-and-a2a-stance"
	mcpServerDoc = "docs/architecture/06-ai-llm-gateway.md#mcp-server"
)

// agentTraffic returns the item whose release serves agent traffic: event
// streams, and the MCP Server.
func agentTraffic() milestone.Item { return milestone.Item{Milestone: 3, Track: milestone.AI} }

// examplesDir is the repository's examples/ directory, read in place.
const examplesDir = "../../../examples"

// Secret references of the listener of the example Bundles.
const (
	refExampleCert = "file:/etc/ruralz/tls/tls.crt"
	refExampleKey  = "file:/etc/ruralz/tls/tls.key"
)

// exampleBundle returns the example Bundle name as one file. Its listeners take
// the names that gateway.addr knows, one for https with http3, and replace holds
// the values that belong to the place a Bundle runs in, each the text of the
// example and the one of the test: the addresses of Upstreams, the hash of a key,
// the identity provider.
func exampleBundle(t testing.TB, name string, replace ...string) []byte {
	t.Helper()
	fsys := os.DirFS(filepath.Join(examplesDir, name))
	var docs []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".yaml" {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		docs = append(docs, string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(docs, "---\n")
	const plain, secure = "- name: http\n      protocol: http", "- name: https\n      protocol: https"
	if strings.Contains(text, plain) {
		replace = append(replace, plain, "- name: "+plainListener+"\n      protocol: http")
	} else {
		replace = append(replace, secure, "- name: "+secureListener+"\n      protocol: https"+http3Lines())
	}
	for i := 0; i < len(replace); i += 2 {
		if !strings.Contains(text, replace[i]) {
			t.Fatalf("the example Bundle %s has no %q", name, replace[i])
		}
		text = strings.ReplaceAll(text, replace[i], replace[i+1])
	}
	return []byte(text)
}

// startExample starts one Node on an example Bundle.
func startExample(t testing.TB, top *topology.Topology, bundle []byte) *gateway {
	t.Helper()
	return startPinned(t, top, bundle, nil)
}

// startPinned starts one Node on an example Bundle with the files that it pins.
func startPinned(t testing.TB, top *topology.Topology, bundle []byte, pins pinned) *gateway {
	t.Helper()
	cert, key, err := top.ServerCertificate()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle: bundle, Pinned: pins, Secrets: map[string][]byte{refExampleCert: cert, refExampleKey: key},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &gateway{top: top, node: nodes[0], tls: top.ClientTLS()}
}

// tlsProtos are the client protocols of a Bundle whose one listener is https,
// those the Node under test serves.
func tlsProtos() []proto {
	return slices.DeleteFunc(servedProtos(), func(p proto) bool { return !p.isTLS() })
}

// token returns a token of idp with claims, which the teardown's leak scan
// knows.
func token(t testing.TB, top *topology.Topology, idp *mockidp.Server, claims map[string]any) string {
	t.Helper()
	tok, err := idp.Mint(mockidp.RS256, claims)
	if err != nil {
		t.Fatal(err)
	}
	top.Secret("a caller's token", tok)
	return tok
}

// httpClient returns a client that speaks p to the Node. Each response goes to
// the teardown's leak scan (gateway.capture) as the test read it.
func (g *gateway) httpClient(t testing.TB, p proto) *http.Client {
	t.Helper()
	return &http.Client{
		Transport:     &capturedTransport{base: g.transport(t, p), top: g.top},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// transport returns the connections of an HTTP client that speaks p. They end
// with the test.
func (g *gateway) transport(t testing.TB, p proto) http.RoundTripper {
	t.Helper()
	p.need(t)
	var protocols http.Protocols
	switch p {
	case h1, h1TLS:
		protocols.SetHTTP1(true)
	case h2c:
		protocols.SetUnencryptedHTTP2(true)
	case h2TLS:
		protocols.SetHTTP2(true)
	case h3:
		sock := clientSocket(t.Context(), t)
		qt := &quic.Transport{Conn: sock}
		tr := &http3.Transport{TLSClientConfig: g.tls.Clone(), Dial: func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			to, err := net.ResolveUDPAddr("udp", addr)
			if err != nil {
				return nil, err
			}
			return qt.Dial(ctx, to, tlsCfg, cfg)
		}}
		t.Cleanup(func() {
			_ = tr.Close()
			_ = qt.Close()
			_ = sock.Close()
		})
		return tr
	}
	tr := &http.Transport{TLSClientConfig: g.tls.Clone(), Protocols: &protocols}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

// capturedTransport hands what the test reads of each response to the topology.
type capturedTransport struct {
	base http.RoundTripper
	top  *topology.Topology
}

// RoundTrip implements http.RoundTripper.
func (c *capturedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	b := &capturedBody{rc: resp.Body, top: c.top}
	_ = resp.Header.Write(&b.buf)
	resp.Body = b
	return resp, nil
}

// capturedBody is the body of a response, whose bytes it hands on when it is
// closed.
type capturedBody struct {
	rc   io.ReadCloser
	top  *topology.Topology
	buf  bytes.Buffer
	once sync.Once
}

// Read implements io.Reader.
func (b *capturedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	b.buf.Write(p[:n])
	return n, err
}

// Close implements io.Closer.
func (b *capturedBody) Close() error {
	err := b.rc.Close()
	b.once.Do(func() { b.top.Capture("client", b.buf.Bytes()) })
	return err
}

// mcp returns an MCP client of the server at path on host behind the Node,
// which speaks p and version and sends header with every request.
func (g *gateway) mcp(t testing.TB, p proto, host, path, version string, header http.Header) *mcpclient.Client {
	t.Helper()
	return mcpclient.New(mcpclient.Options{
		HTTP: g.httpClient(t, p), URL: p.scheme() + "://" + g.addr(p) + path, Host: host, Version: version, Header: header,
	})
}

// agentPeer is a server behind the Node, which keeps the requests it got.
type agentPeer struct {
	// addr is its address.
	addr string

	mu  sync.Mutex
	got []seen
}

// startPeer starts a server whose answers answer writes, given the request with
// its body. It ends with the test.
func startPeer(t testing.TB, answer func(w http.ResponseWriter, r *http.Request, body []byte)) *agentPeer {
	t.Helper()
	p := &agentPeer{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		p.mu.Lock()
		p.got = append(p.got, seen{
			Proto: r.Proto, Method: r.Method, RequestURI: r.RequestURI, Host: r.Host, Header: r.Header.Clone(), Body: body, Truncated: err != nil,
		})
		p.mu.Unlock()
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		answer(w, r, body)
	}))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.Start()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	p.addr = srv.Listener.Addr().String()
	return p
}

// take returns the requests the server got since the last call.
func (p *agentPeer) take() []seen {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.got
	p.got = nil
	return out
}

// last returns the newest request the server got since the last call of take,
// and forgets them all.
func (p *agentPeer) last(t testing.TB) seen {
	t.Helper()
	got := p.take()
	if len(got) == 0 {
		t.Fatal("the server got no request")
	}
	return got[len(got)-1]
}

// writeEvent writes one event with data, and an ID unless id is "", and sends it
// at once.
func writeEvent(w http.ResponseWriter, id, data string) {
	if id != "" {
		_, _ = io.WriteString(w, "id: "+id+"\n")
	}
	_, _ = io.WriteString(w, "data: "+data+"\n\n")
	_ = http.NewResponseController(w).Flush()
}
