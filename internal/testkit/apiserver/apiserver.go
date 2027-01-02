// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package apiserver runs the official Kubernetes API server, kube-apiserver
// with an etcd of its own, for tests that ask what a cluster says to an object,
// a right or a request (docs/engineering/03-testing-and-quality-strategy.md
// "API servers of Kubernetes"). internal/testkit/kubeapi, which needs no
// program, keeps only the rules of the API that its tests are about.
//
// scripts/install-tools.sh pins the releases of Kubernetes, and EnvKubernetes
// selects them. Nothing else of a cluster runs: no controller, no scheduler and
// no kubelet, so an object stays as its writer left it. A test that needs what
// one of them does plays its part.
//
// The package is processes and plain net/http and links no Kubernetes module.
package apiserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// What a cluster has whose Options say nothing else: the addresses of its
// Services, and the issuer of its service accounts' tokens.
const (
	serviceRange = "10.97.0.0/16"
	issuer       = "https://kubernetes.default.svc"
)

// advertised is what an API server on a loopback address says its address is,
// since it refuses to name that one: an address of no host (RFC 5737).
const advertised = "192.0.2.1"

// logTail bounds what Log returns of each program.
const logTail = 16 << 10

// Options configure a Server.
type Options struct {
	// Addr is the address that the server listens on; a free port of
	// 127.0.0.1 when it is the zero value.
	Addr netip.AddrPort
	// Services are the addresses of the cluster's Services, the first of which is
	// that of the API server's own; 10.97.0.0/16 when it is the zero value. Clusters
	// that share a network have some of their own each.
	Services netip.Prefix
	// Issuer is the issuer of the tokens of the cluster's service accounts;
	// https://kubernetes.default.svc when it is empty, which names the API server
	// to the pods of the cluster alone.
	Issuer string
}

// Server is a running API server.
type Server struct {
	release  Release
	addr     netip.AddrPort
	services netip.Prefix
	issuer   string
	// dir holds etcd's data, the certificates and the administrator's
	// kubeconfig.
	dir    string
	ca     *pki.CA
	admin  *pki.Leaf
	client *http.Client

	cancel    context.CancelFunc
	etcd, api *proc.Process
	held      []io.Closer
}

// Release returns the release of Kubernetes whose API server s is.
func (s *Server) Release() Release { return s.release }

// Start starts the API server of the release and returns once it is ready. ctx
// bounds the start alone: the server runs until Close.
func (r Release) Start(ctx context.Context, o Options) (*Server, error) {
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s := &Server{release: r, addr: o.Addr, services: o.Services, issuer: cmp.Or(o.Issuer, issuer), cancel: cancel}
	if !s.services.IsValid() {
		s.services = netip.MustParsePrefix(serviceRange)
	}
	if err := s.start(ctx, run); err != nil {
		err = fmt.Errorf("apiserver: Kubernetes %s: %w\n%s", r.Version, err, s.Log())
		s.Close()
		return nil, err
	}
	return s, nil
}

// start starts both programs, which end with run, and waits for them.
func (s *Server) start(ctx, run context.Context) error {
	var err error
	if s.dir, err = os.MkdirTemp("", "ruralz-kubernetes-"); err != nil {
		return err
	}
	store, err := s.port(ctx)
	if err != nil {
		return err
	}
	if !s.addr.IsValid() {
		port, err := s.port(ctx)
		if err != nil {
			return err
		}
		s.addr = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port)
	}
	if err := s.issue(); err != nil {
		return err
	}
	own := s.addr.Addr().String()
	if s.addr.Addr().IsLoopback() {
		own = advertised
	}
	etcd := "http://127.0.0.1:" + strconv.Itoa(int(store))
	if s.etcd, err = s.program(run, "etcd", "--data-dir="+s.file("etcd"), "--listen-client-urls="+etcd, "--advertise-client-urls="+etcd,
		"--listen-peer-urls=http://127.0.0.1:0", "--unsafe-no-fsync"); err != nil {
		return err
	}
	if s.api, err = s.program(run, "kube-apiserver", "--etcd-servers="+etcd,
		"--bind-address="+s.addr.Addr().String(), "--secure-port="+strconv.Itoa(int(s.addr.Port())), "--advertise-address="+own,
		"--cert-dir="+s.file("run"), "--tls-cert-file="+s.file("server.crt"), "--tls-private-key-file="+s.file("server.key"), "--client-ca-file="+s.file("ca.crt"),
		"--service-account-issuer="+s.issuer, "--service-account-key-file="+s.file("tokens.crt"), "--service-account-signing-key-file="+s.file("tokens.key"),
		"--service-cluster-ip-range="+s.services.String(), "--authorization-mode=RBAC", "--allow-privileged=true"); err != nil {
		return err
	}
	return s.ready(ctx)
}

// file returns the path of a file of the server's directory.
func (s *Server) file(name string) string { return filepath.Join(s.dir, name) }

// port returns a port of 127.0.0.1 that is the server's until Close.
func (s *Server) port(ctx context.Context) (uint16, error) {
	port, holder, err := proc.Hold(ctx)
	if errors.Is(err, errors.ErrUnsupported) {
		// Only Linux holds a port that a listener is to take.
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		defer func() { _ = ln.Close() }()
		return ln.Addr().(*net.TCPAddr).AddrPort().Port(), nil
	}
	if err != nil {
		return 0, err
	}
	s.held = append(s.held, holder)
	return uint16(port), nil //nolint:gosec // G115: a port.
}

// issue makes the certificates of the cluster, the key of its service accounts'
// tokens and the administrator's kubeconfig.
func (s *Server) issue() error {
	var err error
	if s.ca, err = pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test Kubernetes CA"}); err != nil {
		return err
	}
	server, err := s.ca.Server(s.addr.Addr().String(), "localhost", "kubernetes", "kubernetes.default", "kubernetes.default.svc", s.services.Masked().Addr().Next().String())
	if err != nil {
		return err
	}
	tokens, err := s.ca.Issue(pki.LeafOptions{CommonName: "service-accounts"})
	if err != nil {
		return err
	}
	// Kubernetes takes the organizations of a client's certificate for its
	// groups, and system:masters may do everything.
	if s.admin, err = s.ca.Issue(pki.LeafOptions{CommonName: "admin", Organizations: []string{"system:masters"}, Client: true}); err != nil {
		return err
	}
	if err := s.ca.WriteFile(s.file("ca.crt")); err != nil {
		return err
	}
	for name, l := range map[string]*pki.Leaf{"server": server, "tokens": tokens} {
		if _, _, err := l.WriteFiles(s.dir, name); err != nil {
			return err
		}
	}
	cfg, err := pki.ClientTLS(s.ca, s.admin)
	if err != nil {
		return err
	}
	s.client = &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	return s.Kubeconfig(s.file("kubeconfig"), "default")
}

// program starts a program of the release.
func (s *Server) program(ctx context.Context, name string, args ...string) (*proc.Process, error) {
	return proc.Start(ctx, proc.Spec{Name: name, Path: filepath.Join(s.release.dir, name), Args: args, Env: []string{"HOME=" + s.dir}, Dir: s.dir, RingBytes: 1 << 20})
}

// ready waits until the API server is up. A program that ends ends the wait, a
// request under way included.
func (s *Server) ready(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	for _, p := range []*proc.Process{s.etcd, s.api} {
		go func() {
			select {
			case <-p.Done():
				cancel(errors.New(p.Name() + " ended"))
			case <-ctx.Done():
			}
		}()
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		err := s.up(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return fmt.Errorf("it is not ready: %w: %w", context.Cause(ctx), err)
		}
	}
}

// up returns nil once the API server says that it is ready, with the roles that
// it creates at its first start, and has created its own Service, which it does a
// moment later: a test that lists what the cluster holds finds the same each time.
func (s *Server) up(ctx context.Context) error {
	for _, path := range []string{"/readyz", "/api/v1/namespaces/default/services/kubernetes"} {
		if _, err := s.Get(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

// Close ends the server and removes its files.
func (s *Server) Close() {
	s.cancel()
	for _, p := range []*proc.Process{s.api, s.etcd} {
		if p != nil {
			<-p.Done()
		}
	}
	for _, h := range s.held {
		_ = h.Close()
	}
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	_ = os.RemoveAll(s.dir)
}

// Log returns the end of what each program wrote but the lines that only inform,
// to go with a failure.
func (s *Server) Log() string {
	// Such a line begins with an I and the date in the log of kube-apiserver,
	// and with its level in the JSON of etcd.
	informs := regexp.MustCompile(`^(I\d{4} |\{"level":"info")`)
	var out strings.Builder
	for _, p := range []*proc.Process{s.etcd, s.api} {
		if p == nil {
			continue
		}
		_, b := p.Output()
		var said []byte
		for line := range bytes.Lines(b) {
			if !informs.Match(line) {
				said = append(said, line...)
			}
		}
		fmt.Fprintf(&out, "%s:\n%s\n", p.Name(), said[max(0, len(said)-logTail):])
	}
	return out.String()
}

// Env returns the variables by which the kubelet names the API server to every
// container.
func (s *Server) Env() map[string]string {
	return map[string]string{"KUBERNETES_SERVICE_HOST": s.addr.Addr().String(), "KUBERNETES_SERVICE_PORT": strconv.Itoa(int(s.addr.Port()))}
}

// URL returns the address of the API.
func (s *Server) URL() string { return "https://" + s.addr.String() }

// CA returns the certificate of the CA that signed the server's own, PEM.
func (s *Server) CA() []byte { return bytes.Clone(s.ca.CertPEM) }

// Admin returns the administrator's client certificate and its key, PEM.
func (s *Server) Admin() (cert, key []byte) {
	return bytes.Clone(s.admin.ChainPEM), bytes.Clone(s.admin.KeyPEM)
}

// Kubeconfig writes a kubeconfig of the administrator to path, whose commands
// are about namespace unless they name another one.
func (s *Server) Kubeconfig(path, namespace string) error {
	encode := base64.StdEncoding.EncodeToString
	b, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "test",
		"clusters": []any{map[string]any{"name": "test", "cluster": map[string]any{
			"server": s.URL(), "certificate-authority-data": encode(s.ca.CertPEM),
		}}},
		"users": []any{map[string]any{"name": "admin", "user": map[string]any{
			"client-certificate-data": encode(s.admin.ChainPEM), "client-key-data": encode(s.admin.KeyPEM),
		}}},
		"contexts": []any{map[string]any{"name": "test", "context": map[string]any{"cluster": "test", "user": "admin", "namespace": namespace}}},
	})
	if err != nil {
		return fmt.Errorf("apiserver: %w", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("apiserver: %w", err)
	}
	return nil
}

// Get returns what the API server answers to the administrator's GET of path,
// such as /metrics.
func (s *Server) Get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL()+path, nil)
	if err != nil {
		return nil, fmt.Errorf("apiserver: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("apiserver: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("apiserver: GET %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apiserver: GET %s: %s: %s", path, resp.Status, body)
	}
	return body, nil
}

// conversionCalls is the API server's count of the calls of a conversion
// webhook, whose labels say how they ended.
var conversionCalls = regexp.MustCompile(`(?m)^apiserver_crd_conversion_webhook_duration_seconds_count(\{.*\}) (\d+)$`)

// Conversions returns how many calls of the conversion webhooks succeeded so
// far, and the labels and the count of those that did not.
func (s *Server) Conversions(ctx context.Context) (succeeded int, failed []string, err error) {
	b, err := s.Get(ctx, "/metrics")
	if err != nil {
		return 0, nil, err
	}
	for _, m := range conversionCalls.FindAllStringSubmatch(string(b), -1) {
		if !strings.Contains(m[1], `succeeded="true"`) {
			failed = append(failed, m[1]+" "+m[2])
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			return 0, nil, fmt.Errorf("apiserver: %w", err)
		}
		succeeded += n
	}
	return succeeded, failed, nil
}

// Kubectl runs the release's kubectl as the administrator with stdin as its
// standard input, and returns its standard output and its standard error, on
// which it prints the warnings of the API server. The error of a command that
// fails holds its standard error too.
func (s *Server) Kubectl(ctx context.Context, stdin string, args ...string) (out, errs string, err error) {
	cmd := exec.CommandContext(ctx, filepath.Join(s.release.dir, "kubectl"), args...) //nolint:gosec // G204: the pinned kubectl with a test's arguments.
	cmd.Env = []string{"HOME=" + s.dir, "KUBECONFIG=" + s.file("kubeconfig")}
	cmd.Stdin = strings.NewReader(stdin)
	var printed, said strings.Builder
	cmd.Stdout, cmd.Stderr = &printed, &said
	if err = cmd.Run(); err != nil {
		err = fmt.Errorf("apiserver: kubectl %s: %w: %s", strings.Join(args, " "), err, said.String())
	}
	return printed.String(), said.String(), err
}
