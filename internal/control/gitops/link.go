// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode"

	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"

	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// maxErrorText bounds the text of a failed exchange: a server words part of
// it, and it reaches logs and the audit log.
const maxErrorText = 512

// maxErrorBody bounds what is read of an HTTP answer that is an error.
const maxErrorBody = 4 << 10

// errBudget reports a server that sends more than an exchange may take.
var errBudget = errors.New("the server sent more bytes than one fetch may take")

// errHungUp reports a server that ended a session without an answer, or
// before the client had closed its side of it: an SSH server that is done
// sooner than the client gets to that step does so, and go-git then drops
// the answer. Such a session is started again, up to maxSessions times.
var errHungUp = errors.New("the server ended the session early")

// maxSessions is how many sessions one exchange takes at most.
const maxSessions = 5

// exchangeError is a failed exchange with a repository's server, its text
// cleaned: one line of printable characters.
type exchangeError struct {
	text string
	err  error
}

func (e *exchangeError) Error() string { return e.text }
func (e *exchangeError) Unwrap() error { return e.err }

// clean returns err with its text cut to one printable line.
func clean(err error) error {
	text := strings.Join(strings.FieldsFunc(err.Error(), func(r rune) bool { return unicode.IsControl(r) || r == ' ' || r == unicode.ReplacementChar }), " ")
	if len(text) > maxErrorText {
		text = strings.ToValidUTF8(text[:maxErrorText], "") + "..."
	}
	return &exchangeError{text: text, err: err}
}

// link is a connection to a repository's server for one exchange.
type link struct {
	client   transport.Transport
	endpoint *transport.Endpoint
	auth     transport.AuthMethod
	relay    *relay
	base     *http.Transport
}

// dial prepares an exchange with the server of r in which the server sends
// at most budget bytes. Credentials and trust files are read anew each
// time, so a rotated file applies to the next exchange. An https server is
// verified against caFile, or the system roots without one, on TLS 1.2 or
// later, and a redirect is followed only on the URL's own host and port;
// an SSH server proves a key of knownHostsFile. The link ends with ctx.
func dial(ctx context.Context, r config.Repository, proxy func(*http.Request) (*url.URL, error), budget int64) (*link, error) {
	remote, err := config.ParseRemote(r.URL)
	if err != nil {
		return nil, err
	}
	l := &link{endpoint: &transport.Endpoint{Protocol: remote.Scheme, User: remote.User, Host: remote.Host, Port: int(remote.Port), Path: remote.Path}}
	if remote.Scheme == config.SchemeSSH {
		if l.auth, err = sshAuth(r, remote); err != nil {
			return nil, err
		}
		if l.relay, err = startRelay(ctx, remote.Address(), budget); err != nil {
			return nil, err
		}
		l.endpoint.Proxy, l.client = l.relay.proxy(), gitssh.NewClient(nil)
		return l, nil
	}
	if l.auth, err = httpAuth(r.CredentialsFile); err != nil {
		return nil, err
	}
	var roots *x509.CertPool
	if r.CAFile != "" {
		pem, err := readSecret(r.CAFile)
		if err != nil {
			return nil, err
		}
		if roots = x509.NewCertPool(); !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("caFile %s holds no PEM certificate", r.CAFile)
		}
	}
	if strings.Contains(remote.Host, ":") {
		l.endpoint.Host = "[" + remote.Host + "]"
	}
	l.base = &http.Transport{Proxy: proxy, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, ForceAttemptHTTP2: true}
	l.client = githttp.NewClientWithOptions(&http.Client{
		Transport: &budgetTransport{base: l.base, left: budget},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if from := via[0].URL; req.URL.Scheme != from.Scheme || hostPort(req.URL) != hostPort(from) {
				return fmt.Errorf("the server redirects to %s, and a redirect is followed only on the URL's own host", req.URL.Host)
			}
			return nil
		},
	}, &githttp.ClientOptions{RedirectPolicy: githttp.FollowInitialRedirects})
	return l, nil
}

// hostPort returns the host and port an https URL names, in lower case.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

// close ends the link's connections.
func (l *link) close() {
	if l.relay != nil {
		l.relay.close()
	}
	if l.base != nil {
		l.base.CloseIdleConnections()
	}
}

// fail words a failed exchange: what the relay saw explains a broken SSH
// connection better than the client does, and an ended context both.
func (l *link) fail(ctx context.Context, err error) error {
	if l.relay != nil {
		if cause := l.relay.err(); cause != nil {
			err = cause
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return clean(err)
}

// hungUp reports whether err, of a request in an SSH session, is the
// session's early end: io.EOF while the request was sent, which go-git
// mostly words without wrapping it, and io.ErrUnexpectedEOF when a push that
// was sent got no answer.
func (l *link) hungUp(err error) bool {
	if l.relay == nil || l.relay.err() != nil {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.HasSuffix(err.Error(), ": "+io.EOF.Error())
}

// upload opens a git-upload-pack session and returns it with the server's
// references and capabilities.
func (l *link) upload(ctx context.Context) (transport.UploadPackSession, *packp.AdvRefs, error) {
	s, err := l.client.NewUploadPackSession(l.endpoint, l.auth)
	if err != nil {
		return nil, nil, l.fail(ctx, err)
	}
	refs, err := s.AdvertisedReferencesContext(ctx)
	if err != nil {
		_ = s.Close()
		return nil, nil, l.fail(ctx, err)
	}
	return s, refs, nil
}

// receive opens a git-receive-pack session, as upload does.
func (l *link) receive(ctx context.Context) (transport.ReceivePackSession, *packp.AdvRefs, error) {
	s, err := l.client.NewReceivePackSession(l.endpoint, l.auth)
	if err != nil {
		return nil, nil, l.fail(ctx, err)
	}
	refs, err := s.AdvertisedReferencesContext(ctx)
	if err != nil {
		_ = s.Close()
		return nil, nil, l.fail(ctx, err)
	}
	return s, refs, nil
}

// budgetTransport bounds the bytes of every answer of one exchange
// together, and of an error answer alone.
type budgetTransport struct {
	base *http.Transport

	mu   sync.Mutex
	left int64
}

// RoundTrip sends req and wraps the answer's body in the budget.
func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		resp.Body = &limitedBody{Reader: io.LimitReader(resp.Body, maxErrorBody), Closer: resp.Body}
		return resp, nil
	}
	resp.Body = &budgetBody{t: t, body: resp.Body}
	return resp, nil
}

// limitedBody is a body cut short.
type limitedBody struct {
	io.Reader
	io.Closer
}

// budgetBody is a body that takes from its transport's budget.
type budgetBody struct {
	t    *budgetTransport
	body io.ReadCloser
}

func (b *budgetBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.t.mu.Lock()
	b.t.left -= int64(n)
	over := b.t.left < 0
	b.t.mu.Unlock()
	if over {
		return 0, errBudget
	}
	return n, err
}

func (b *budgetBody) Close() error { return b.body.Close() }
