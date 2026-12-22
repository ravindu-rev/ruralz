// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP, as Ruralz Control computes it.
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// person has an account in Ruralz Control: what they know, and what they
// hold on their own machine.
type person struct {
	d              *deployment
	name, password string
	// secret is their authenticator's.
	secret []byte
	// tokenFile holds the API token their ruralz commands use.
	tokenFile string

	mu sync.Mutex
	// used is the last code they used, and typed its 30-second step.
	used  string
	typed int64
	// session are the headers of their session in Ruralz Console.
	session map[string]string
}

// totpStep is how long a code of an authenticator stands.
const totpStep = 30 * time.Second

// code returns a TOTP code of the person's authenticator that they have not
// used. Ruralz Control takes each once and the next one early, so at most
// the third within a step waits for the clock.
func (p *person) code() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := func() int64 { return p.d.r.Now().Unix() / int64(totpStep/time.Second) }
	at := max(now(), p.typed+1)
	defer p.d.r.pace.at(fast)()
	tick := time.NewTicker(clockTick)
	defer tick.Stop()
	for end := time.Now().Add(waitLimit); at > now()+1; <-tick.C {
		if time.Now().After(end) {
			return "", errors.New("the clock stands")
		}
	}
	p.typed = at
	mac := hmac.New(sha1.New, p.secret)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(at))) //nolint:gosec // G115: positive.
	sum := mac.Sum(nil)
	from := sum[len(sum)-1] & 0x0f
	p.used = fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[from:])&0x7fffffff)%1_000_000)
	return p.used, nil
}

// call is a request to the REST API.
type call struct {
	method, path string
	// as is the person whose session it carries, and stepUp adds a code of
	// their authenticator. bearer is a credential in place of a session.
	as     *person
	stepUp bool
	bearer string
	header http.Header
	// in is its JSON body, a []byte as it is.
	in any
	// want is the status it expects, 200 unless it says otherwise.
	want int
	// issues names the members of the answer that hand a secret out, each
	// with what it is.
	issues map[string]string
	// from is the replica asked, else one that runs.
	from *topology.Replica
}

// problem is the problem document of a refused request.
type problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

// ask sends c and decodes its answer into out. A status other than c.want
// is an error.
func (d *deployment) ask(ctx context.Context, c call, out any) (answer, error) {
	body, ok := c.in.([]byte)
	if !ok && c.in != nil {
		var err error
		if body, err = json.Marshal(c.in); err != nil {
			return answer{}, err
		}
	}
	from := c.from
	if from == nil {
		from = d.serving()
	}
	req, err := http.NewRequestWithContext(ctx, c.method, from.API()+c.path, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	for name, values := range c.header {
		req.Header[name] = values
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.as != nil {
		for name, value := range c.as.session {
			req.Header.Set(name, value)
		}
		if c.stepUp {
			code, err := c.as.code()
			if err != nil {
				return answer{}, err
			}
			req.Header.Set(rest.HeaderTOTP, code)
		}
	}
	resp, err := d.browser(from).Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return answer{}, err
	}
	a := answer{status: resp.StatusCode, header: resp.Header, body: b}
	if err := d.captured(c, b); err != nil {
		return a, fmt.Errorf("%s %s: %w in %s", c.method, c.path, err, b)
	}
	if want := max(c.want, http.StatusOK); a.status != want {
		return a, fmt.Errorf("%s %s = %d %s, want %d", c.method, c.path, a.status, b, want)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return a, fmt.Errorf("%s %s: %w in %s", c.method, c.path, err, b)
		}
	}
	return a, nil
}

// captured hands the answer b of c to the leak scan, without the secrets
// that it issues, which the scan searches everything else for.
func (d *deployment) captured(c call, b []byte) error {
	if len(c.issues) > 0 {
		var members map[string]any
		if err := json.Unmarshal(b, &members); err != nil {
			return err
		}
		for name, what := range c.issues {
			if v, _ := members[name].(string); v != "" {
				d.r.Secret(what, v)
				members[name] = "issued"
			}
		}
		var err error
		if b, err = json.Marshal(members); err != nil {
			return err
		}
	}
	d.r.Capture("rest", b)
	return nil
}

// do is ask, failing the test on an error.
func (d *deployment) do(t *testing.T, c call, out any) answer {
	t.Helper()
	a, err := d.ask(t.Context(), c, out)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// refused sends c and checks that it ends with the problem document of
// code.
func (d *deployment) refused(t *testing.T, c call, code string) problem {
	t.Helper()
	a, err := d.ask(t.Context(), c, nil)
	var p problem
	if a.status == 0 {
		t.Fatal(err)
	}
	if json.Unmarshal(a.body, &p) != nil || p.Code != code {
		t.Fatalf("%s %s = %d %s, want %s", c.method, c.path, a.status, a.body, code)
	}
	return p
}

// browser returns an HTTP client that trusts the server CA as a person's
// does who added it, on the topology's clock, and keeps no connection to a
// replica that goes.
func (d *deployment) browser(to *topology.Replica) *http.Client {
	pool := x509.NewCertPool()
	if pem, err := os.ReadFile(to.CAFile()); err == nil {
		pool.AppendCertsFromPEM(pem)
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, Time: d.r.Now}, DisableKeepAlives: true,
	}}
}

// everywhere is a grant of role in the whole deployment.
func everywhere(role string) access.Grant { return access.Grant{Role: role, Scope: access.Global()} }

// in is a grant of role in the Environment env.
func in(env, role string) access.Grant {
	return access.Grant{Role: role, Scope: access.Scope{Kind: access.ScopeEnvironment, Name: env}}
}

// invite creates an account, as the one whose credential c carries, and its
// person redeems the enrollment token they are given: with a password of
// their own, and the code of an authenticator for their first session.
func (d *deployment) invite(t *testing.T, c call, name string, grants ...access.Grant) *person {
	t.Helper()
	p := &person{d: d, name: name, password: d.r.Canary()}
	var made struct {
		Token string `json:"enrollToken"`
	}
	c.method, c.path, c.want = http.MethodPost, "/api/v1/access/users", http.StatusCreated
	c.in = map[string]any{"name": name, "grants": grants}
	c.issues = map[string]string{"enrollToken": name + "'s enrollment token"}
	d.do(t, c, &made)

	var enrolled struct {
		URI string `json:"totpUri"`
	}
	d.do(t, call{
		method: http.MethodPost, path: "/api/v1/access/enroll", in: map[string]string{"token": made.Token, "password": p.password},
		issues: map[string]string{"totpUri": name + "'s authenticator URI"},
	}, &enrolled)
	u, err := url.Parse(enrolled.URI)
	if err != nil {
		t.Fatal(err)
	}
	secret := u.Query().Get("secret")
	if p.secret, err = base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret); err != nil || len(p.secret) == 0 {
		t.Fatalf("the authenticator URI of %s has the secret %q: %v", name, secret, err)
	}
	d.r.Secret(name+"'s authenticator secret", secret)
	d.signIn(t, p)
	return p
}

// revokes has the security-admin revoke an API key in the Clusters.
func (d *deployment) revokes(t *testing.T, key, reason string, clusters ...string) {
	t.Helper()
	for _, c := range clusters {
		d.do(t, call{method: http.MethodPost, path: "/api/v1/revocations", as: d.security, stepUp: true, want: http.StatusCreated, in: map[string]any{
			"cluster": c, "item": map[string]string{"type": "api-key", "hash": keyHash(key)}, "reason": reason,
		}}, nil)
	}
}

// signIn starts a session of p in Ruralz Console.
func (d *deployment) signIn(t *testing.T, p *person) {
	t.Helper()
	code, err := p.code()
	if err != nil {
		t.Fatal(err)
	}
	a := d.do(t, call{method: http.MethodPost, path: "/api/v1/session", in: map[string]string{"user": p.name, "password": p.password, "totp": code}, want: http.StatusCreated}, nil)
	session := map[string]string{}
	for _, c := range (&http.Response{Header: a.header}).Cookies() {
		switch c.Name {
		case rest.CookieSession:
			d.r.Secret(p.name+"'s session", c.Value)
			session["Cookie"] = c.Name + "=" + c.Value
		case rest.CookieCSRF:
			session[rest.HeaderCSRF] = c.Value
		}
	}
	if len(session) != 2 {
		t.Fatalf("a session of %s set the cookies %v", p.name, a.header["Set-Cookie"])
	}
	p.session = session
}

// returns has a person of the deployment that the backup of d was of sign in
// to d: it knows their account, but none of their credentials.
func (d *deployment) returns(t *testing.T, p *person) *person {
	t.Helper()
	q := &person{d: d, name: p.name, password: p.password, secret: p.secret, typed: p.typed}
	d.signIn(t, q)
	return q
}

// token has the admin issue p an API token for their ruralz commands, which
// takes no operation but those named, if any is.
func (d *deployment) token(t *testing.T, admin, p *person, operations ...string) {
	t.Helper()
	var issued struct {
		Token string `json:"token"`
	}
	body := map[string]any{"user": p.name}
	if len(operations) > 0 {
		body["operations"] = operations
	}
	d.do(t, call{
		method: http.MethodPost, path: "/api/v1/access/tokens", as: admin, stepUp: true, in: body,
		want: http.StatusCreated, issues: map[string]string{"token": p.name + "'s API token"},
	}, &issued)
	file, err := d.r.File("people/"+p.name+"/"+d.name+"-token", []byte(issued.Token+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	p.tokenFile = file
}

// command is a ruralz command of a person.
type command struct {
	args []string
	// typed are what they answer at its prompts, on a terminal; codes are
	// prompts for a TOTP code.
	typed []topology.Answer
	// want is its exit code.
	want int
}

// typesCode answers a prompt for a TOTP code.
func (p *person) typesCode() topology.Answer {
	return topology.Answer{Prompt: "TOTP code: ", Type: p.code}
}

// yes answers a prompt that asks for a confirmation.
func yes() topology.Answer {
	return topology.Answer{Prompt: "[y/N] ", Type: func() (string, error) { return "y", nil }}
}

// ruralz runs a command of p that asks the deployment, and fails the test
// unless it exits with c.want.
func (p *person) ruralz(t *testing.T, c command) topology.CommandResult {
	t.Helper()
	from := p.d.serving()
	args := slices.Concat(c.args, []string{"--control", from.API(), "--token-file", p.tokenFile, "--ca-file", from.CAFile()})
	res, err := p.d.r.Ruralz(t.Context(), topology.Command{Args: args, Answers: c.typed})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != c.want {
		t.Fatalf("%v; want exit code %d", res, c.want)
	}
	return res
}

// runs is ruralz for a command that needs no prompt and succeeds.
func (p *person) runs(t *testing.T, args ...string) string {
	t.Helper()
	return p.ruralz(t, command{args: args}).Stdout
}

// contains fails the test unless text holds each of parts.
func contains(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s holds no %q:\n%s", what, part, text)
		}
	}
}
