// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package gitserver serves Git repositories to tests over HTTPS and SSH, on
// the loopback interface unless Options.Address says otherwise, as a forge
// does: shallow fetches, credentials, host keys and pushes that create a
// branch. A repository lives in memory, and tests write its commits, signed
// or not.
package gitserver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Options configure a Server.
type Options struct {
	// User and Token are what HTTP Basic authentication needs, and Bearer a
	// bearer token it takes as well; all empty serves anyone.
	User, Token, Bearer string
	// NoShallow serves no shallow fetches.
	NoShallow bool
	// Address is the IP address both servers listen on, such as one that
	// the hosts of a test's network reach; empty is 127.0.0.1.
	Address string
}

// Server serves the repositories tests create on it.
type Server struct {
	o     Options
	https *httptest.Server
	ca    *pki.CA
	ssh   net.Listener
	host  ssh.Signer
	key   ssh.Signer
	files string

	wg    sync.WaitGroup
	mu    sync.Mutex
	repos map[string]*Repo
	// intercept answers a request in place of the server when it returns
	// true.
	intercept func(http.ResponseWriter, *http.Request) bool
	conns     map[net.Conn]bool
	early     []Early
}

// Start starts a server that the end of the test stops.
func Start(t testing.TB, o Options) *Server {
	t.Helper()
	s, err := New(t.Context(), t.TempDir(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// New starts a server for more than one test, which Close stops. dir holds
// the files its clients need.
func New(ctx context.Context, dir string, o Options) (*Server, error) {
	o.Address = cmp.Or(o.Address, "127.0.0.1")
	s := &Server{o: o, files: dir, repos: map[string]*Repo{}, conns: map[net.Conn]bool{}}
	var err error
	if s.host, err = newSigner(filepath.Join(dir, "host")); err != nil {
		return nil, err
	}
	if s.key, err = newSigner(filepath.Join(dir, "key")); err != nil {
		return nil, err
	}
	// Valid whatever date a test's fake clock starts at.
	always := pki.CAOptions{CommonName: "gitserver test CA", NotBefore: time.Unix(0, 0), NotAfter: time.Date(2084, 1, 1, 0, 0, 0, 0, time.UTC)}
	if s.ca, err = pki.NewCA(always); err != nil {
		return nil, err
	}
	if s.https, err = s.ca.NewServer(ctx, o.Address, http.HandlerFunc(s.serveHTTP)); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	if s.ssh, err = lc.Listen(ctx, "tcp", net.JoinHostPort(o.Address, "0")); err != nil {
		s.https.Close()
		return nil, err
	}
	s.wg.Go(s.serveSSH)
	return s, nil
}

// Close ends the connections and stops the server.
func (s *Server) Close() {
	s.https.Close()
	_ = s.ssh.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// newSigner makes an Ed25519 key and writes it to path in the OpenSSH form.
func newSigner(path string) (ssh.Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}

// Create creates the empty repository name.
func (s *Server) Create(name string) *Repo {
	r := newRepo(!s.o.NoShallow)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos[name] = r
	return r
}

// URL returns the https URL of the repository name.
func (s *Server) URL(name string) string { return s.https.URL + "/" + name }

// SSHURL returns the ssh URL of the repository name.
func (s *Server) SSHURL(name string) string { return "ssh://git@" + s.ssh.Addr().String() + "/" + name }

// SSHAddress returns the host:port of the SSH server.
func (s *Server) SSHAddress() string { return s.ssh.Addr().String() }

// CAFile returns a file with the CA certificate that verifies the HTTPS
// server.
func (s *Server) CAFile(t testing.TB) string {
	t.Helper()
	return s.write(t, "ca.pem", string(s.ca.CertPEM))
}

// CredentialsFile returns a file with the HTTPS credentials.
func (s *Server) CredentialsFile(t testing.TB) string {
	t.Helper()
	return s.write(t, "credentials", s.o.User+":"+s.o.Token+"\n")
}

// KeyFile returns the file of the private key the SSH server accepts.
func (s *Server) KeyFile() string { return filepath.Join(s.files, "key") }

// KnownHostsFile returns a file with the SSH server's host key.
func (s *Server) KnownHostsFile(t testing.TB) string {
	t.Helper()
	host, port, err := net.SplitHostPort(s.ssh.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return s.write(t, "known_hosts", fmt.Sprintf("[%s]:%s %s", host, port, ssh.MarshalAuthorizedKey(s.host.PublicKey())))
}

// write writes a file of the server's and returns its path.
func (s *Server) write(t testing.TB, name, content string) string {
	t.Helper()
	p := filepath.Join(s.files, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Intercept makes f answer the HTTP requests it returns true for; nil ends
// it.
func (s *Server) Intercept(f func(http.ResponseWriter, *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intercept = f
}

// repo returns the repository name.
func (s *Server) repo(name string) (*Repo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.repos[strings.Trim(name, "/")]
	return r, ok
}

// allowed checks a request's credentials.
func (s *Server) allowed(r *http.Request) bool {
	if s.o.User == "" && s.o.Token == "" && s.o.Bearer == "" {
		return true
	}
	if s.o.Bearer != "" && r.Header.Get("Authorization") == "Bearer "+s.o.Bearer {
		return true
	}
	user, token, ok := r.BasicAuth()
	return ok && s.o.Token != "" && user == s.o.User && token == s.o.Token
}

// serveHTTP serves Git's smart HTTP protocol.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	intercept := s.intercept
	s.mu.Unlock()
	if intercept == nil || !intercept(w, r) {
		s.Answer(w, r)
	}
}

// Answer answers an HTTPS request as the server does without an
// interceptor, which may have it do so and keep the answer.
func (s *Server) Answer(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	dir, command := cutLast(r.URL.Path)
	advertise := false
	if command == "refs" {
		dir, _ = cutLast(dir)
		command, advertise = r.URL.Query().Get("service"), true
	}
	repo, ok := s.repo(dir)
	if !ok {
		http.NotFound(w, r)
		return
	}
	kind := "result"
	if advertise {
		kind = "advertisement"
	}
	w.Header().Set("Content-Type", "application/x-"+command+"-"+kind)
	var out bytes.Buffer
	var err error
	if advertise {
		err = repo.advertise(&out, command, true)
	} else {
		err = repo.serve(r.Body, &out, command)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(out.Bytes())
}

// cutLast cuts p before its last slash; without one, nothing comes after.
func cutLast(p string) (before, after string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return p, ""
	}
	return p[:i], p[i+1:]
}

// serveSSH accepts SSH connections.
func (s *Server) serveSSH() {
	config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(key.Marshal(), s.key.PublicKey().Marshal()) {
			return nil, errors.New("unknown key")
		}
		return &ssh.Permissions{}, nil
	}}
	config.AddHostKey(s.host)
	for {
		conn, err := s.ssh.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = true
		s.mu.Unlock()
		s.wg.Go(func() {
			s.serveConn(conn, config)
			_ = conn.Close()
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()
		})
	}
}

// serveConn serves the sessions of one SSH connection.
func (s *Server) serveConn(conn net.Conn, config *ssh.ServerConfig) {
	c, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	s.wg.Go(func() { ssh.DiscardRequests(requests) })
	for ch := range channels {
		if ch.ChannelType() != "session" {
			_ = ch.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		channel, requests, err := ch.Accept()
		if err != nil {
			return
		}
		for req := range requests {
			if req.Type != "exec" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			var exec struct{ Command string }
			status := struct{ Code uint32 }{}
			if err := errors.Join(ssh.Unmarshal(req.Payload, &exec), s.run(exec.Command, channel)); err != nil {
				_, _ = io.WriteString(channel.Stderr(), err.Error()+"\n")
				status.Code = 1
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(status))
			_ = channel.Close()
			break
		}
		s.wg.Go(func() { ssh.DiscardRequests(requests) })
	}
}

// run runs git-upload-pack or git-receive-pack with a quoted path.
func (s *Server) run(command string, stream io.ReadWriter) error {
	name, path, _ := strings.Cut(command, " ")
	repo, ok := s.repo(strings.Trim(path, "'"))
	if !ok {
		return fmt.Errorf("%s does not appear to be a git repository", path)
	}
	if !slices.Contains([]string{uploadPack, receivePack}, name) {
		return fmt.Errorf("command %q", command)
	}
	if err := repo.advertise(stream, name, false); err != nil {
		return err
	}
	switch s.hangUp() {
	case HangUpUnread:
		return nil
	case HangUpUnanswered:
		_, err := io.Copy(io.Discard, stream)
		return err
	case HangUpDone:
		return repo.serve(stream, io.Discard, name)
	}
	if err := repo.serve(stream, stream, name); err != nil {
		return err
	}
	// The session ends once the client ended its side. A server need not
	// wait for that, which HangUp shows.
	_, err := io.Copy(io.Discard, stream)
	return err
}

// Early is how a server ends a session early.
type Early int

// Early ends.
const (
	// HangUpUnread: right after the references, with the request unread.
	HangUpUnread Early = iota + 1
	// HangUpUnanswered: without an answer, once the request was read, which
	// takes no effect.
	HangUpUnanswered
	// HangUpDone: without an answer, once the request took effect.
	HangUpDone
)

// HangUp makes the server end the next n SSH sessions early.
func (s *Server) HangUp(n int, how Early) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.early = slices.Repeat([]Early{how}, n)
}

// hangUp returns how the session that begins ends early, 0 for not.
func (s *Server) hangUp() Early {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.early) == 0 {
		return 0
	}
	how := s.early[0]
	s.early = s.early[1:]
	return how
}
