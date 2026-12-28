// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP is HMAC-SHA-1.
	"crypto/tls"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	clicontrol "github.com/ravindu-rev/ruralz/internal/cli/control"
	clinode "github.com/ravindu-rev/ruralz/internal/cli/node"
	clitrust "github.com/ravindu-rev/ruralz/internal/cli/trust"
	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
)

// password is the password of every account.
const password = "correct horse battery staple"

// totpStep is how long a TOTP code lasts, and tokenDays an API token.
const (
	totpStep  = 30 * time.Second
	tokenDays = 90
)

// person is an account of a deployment: someone with a password, a TOTP
// enrollment and an API token.
type person struct {
	d    *deployment
	name string
	// secret is the TOTP secret, and used the step whose code was the last.
	secret []byte
	used   int64
	// tokenFile holds the person's API token.
	tokenFile string
}

// problem is a problem document of the REST API, with the HTTP status 0 for
// a request that got no answer.
type problem struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Detail  string `json:"detail"`
	StepUp  bool   `json:"stepUp"`
	Rollout string `json:"rollout"`
}

// String describes the refusal.
func (p *problem) String() string { return fmt.Sprintf("%d %s: %s", p.Status, p.Code, p.Detail) }

// answer is what the REST API answered.
type answer struct {
	status  int
	body    []byte
	cookies []*http.Cookie
}

// send sends one request to the REST API of a replica that is ready, each
// time the next one's: every replica answers for the deployment.
func (d *deployment) send(t *testing.T, method, path string, header map[string]string, in any) (answer, *problem) {
	t.Helper()
	var body []byte
	switch v := in.(type) {
	case nil:
	case []byte:
		body = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		body = b
	}
	var out answer
	var err error
	d.clk.run(t, method+" "+path, func() { out, err = d.sendOnce(method, path, header, body) })
	if err != nil {
		return out, &problem{Detail: err.Error()}
	}
	if out.status >= 200 && out.status <= 299 {
		return out, nil
	}
	p := &problem{}
	if json.Unmarshal(out.body, p) != nil {
		p.Detail = string(out.body)
	}
	p.Status = out.status
	return out, p
}

// sendOnce sends one request on a connection of its own.
func (d *deployment) sendOnce(method, path string, header map[string]string, body []byte) (answer, error) {
	base, err := d.api()
	if err != nil {
		return answer{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), realBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: d.apiCA.Pool(), MinVersion: tls.VersionTLS13, Time: d.clk.Now}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, body: b, cookies: resp.Cookies()}, err
}

// api returns the base URL of the REST API of the next ready replica.
func (d *deployment) api() (string, error) {
	for range d.replicas {
		r := d.replicas[d.turn%len(d.replicas)]
		d.turn++
		if r.running.Load() && r.ready() {
			return "https://" + r.address(control.PortAPI), nil
		}
	}
	return "", fmt.Errorf("no replica of %s is ready", d.name)
}

// redeem redeems an account's enrollment token: its person sets the
// password and scans the TOTP enrollment.
func (d *deployment) redeem(t *testing.T, name, enrollToken string) *person {
	t.Helper()
	out, p := d.send(t, http.MethodPost, "/api/v1/access/enroll", nil, map[string]string{"token": enrollToken, "password": password})
	if p != nil {
		t.Fatalf("%s redeems the enrollment token: %s", name, p)
	}
	var v struct {
		TOTPURI string `json:"totpUri"`
	}
	if err := json.Unmarshal(out.body, &v); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(v.TOTPURI)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal(err)
	}
	return &person{d: d, name: name, secret: secret}
}

// code returns a TOTP code the person has not used, once there is one.
func (p *person) code() string {
	step := p.d.clk.Now().Unix() / int64(totpStep/time.Second)
	if step <= p.used {
		p.d.clk.walk(time.Unix((p.used+1)*int64(totpStep/time.Second), 0).Sub(p.d.clk.Now()))
		step = p.used + 1
	}
	p.used = step
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) //nolint:gosec // G115: positive.
	mac := hmac.New(sha1.New, p.secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}

// session signs the person in at Ruralz Console and returns the headers of
// a write in the session.
func (p *person) session(t *testing.T) map[string]string {
	t.Helper()
	out, refused := p.d.send(t, http.MethodPost, "/api/v1/session", nil, map[string]string{"user": p.name, "password": password, "totp": p.code()})
	if refused != nil {
		t.Fatalf("%s signs in: %s", p.name, refused)
	}
	header := map[string]string{}
	for _, c := range out.cookies {
		switch c.Name {
		case rest.CookieSession:
			header["Cookie"] = rest.CookieSession + "=" + c.Value
		case rest.CookieCSRF:
			header[rest.HeaderCSRF] = c.Value
		}
	}
	return header
}

// with returns header with one more.
func with(header map[string]string, name, value string) map[string]string {
	out := map[string]string{name: value}
	for k, v := range header {
		out[k] = v
	}
	return out
}

// grant is a role everywhere in the deployment.
func grant(role string) map[string]any {
	return map[string]any{"role": role, "scope": map[string]string{"kind": "global"}}
}

// account has creator's session create an account with roles, and redeems
// its enrollment token.
func (d *deployment) account(t *testing.T, header func() map[string]string, name string, roles ...string) *person {
	t.Helper()
	grants := []map[string]any{}
	for _, r := range roles {
		grants = append(grants, grant(r))
	}
	out, p := d.send(t, http.MethodPost, "/api/v1/access/users", header(), map[string]any{"name": name, "grants": grants})
	if p != nil {
		t.Fatalf("create the account %s: %s", name, p)
	}
	var v struct {
		EnrollToken string `json:"enrollToken"`
	}
	if err := json.Unmarshal(out.body, &v); err != nil {
		t.Fatal(err)
	}
	return d.redeem(t, name, v.EnrollToken)
}

// staff are the accounts of a deployment: root and sec, whom the bootstrap
// credential creates; lead, who holds every role, mints the API tokens and
// is the second approver; ops, who operates Rollouts, and appr, who approves.
type staff struct{ root, sec, lead, ops, appr *person }

// all returns every person with the role their API token carries.
func (s *staff) all() map[*person]string {
	return map[*person]string{
		s.root: access.RoleAdmin, s.sec: access.RoleSecurityAdmin, s.lead: access.RoleApprover, s.ops: access.RoleOperator, s.appr: access.RoleApprover,
	}
}

// hire creates the accounts: the first two with the bootstrap credential
// that the first replica wrote, the others in the first admin's session.
func (d *deployment) hire(t *testing.T) {
	t.Helper()
	file := filepath.Join(d.replicas[0].dir, "bootstrap-credential")
	d.clk.until(t, "the bootstrap credential", 0, func() bool { return exists(file) && d.replicas[0].ready() })
	credential := map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(readFile(t, file)))}
	first := func() map[string]string { return credential }
	d.staff.root = d.account(t, first, "root", access.RoleAdmin)
	d.staff.sec = d.account(t, first, "sec", access.RoleSecurityAdmin)
	s := d.staff.root.session(t)
	stepUp := func() map[string]string { return with(s, rest.HeaderTOTP, d.staff.root.code()) }
	d.staff.lead = d.account(t, stepUp, "lead", access.RoleAdmin, access.RoleSecurityAdmin, access.RoleOperator, access.RoleApprover)
	d.staff.ops = d.account(t, stepUp, "ops", access.RoleOperator)
	d.staff.appr = d.account(t, stepUp, "appr", access.RoleApprover)
	d.equip(t)
}

// equip mints an API token for each person, as after the bootstrap and
// again after a restore, which keeps accounts and no token.
func (d *deployment) equip(t *testing.T) {
	t.Helper()
	s := d.staff.lead.session(t)
	for p, role := range d.staff.all() {
		d.token(t, s, p, role)
	}
}

// token has lead mint an API token for a person in lead's session.
func (d *deployment) token(t *testing.T, session map[string]string, p *person, role string) {
	t.Helper()
	in := map[string]any{"user": p.name, "grants": []any{grant(role)}, "days": tokenDays}
	out, refused := d.send(t, http.MethodPost, "/api/v1/access/tokens", with(session, rest.HeaderTOTP, d.staff.lead.code()), in)
	if refused != nil {
		t.Fatalf("mint an API token for %s: %s", p.name, refused)
	}
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(out.body, &v); err != nil {
		t.Fatal(err)
	}
	p.tokenFile = filepath.Join(d.owner.TempDir(), p.name+".token")
	writeFile(t, p.tokenFile, v.Token+"\n")
}

// editor hires someone who edits Bundles, and may push them.
func (d *deployment) editor(t *testing.T) *person {
	t.Helper()
	s := d.staff.root.session(t)
	stepUp := func() map[string]string { return with(s, rest.HeaderTOTP, d.staff.root.code()) }
	p := d.account(t, stepUp, "dev", access.RoleEditor)
	d.token(t, d.staff.lead.session(t), p, access.RoleEditor)
	return p
}

// bearer returns the header of the person's API token.
func (p *person) bearer(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(readFile(t, p.tokenFile)))}
}

// once calls the REST API with the person's token, with a TOTP code when it
// asks for one, and decodes a success into out. It returns the refusal.
func (p *person) once(t *testing.T, method, path string, in, out any) *problem {
	t.Helper()
	got, refused := p.d.send(t, method, path, p.bearer(t), in)
	if refused != nil && refused.StepUp {
		got, refused = p.d.send(t, method, path, with(p.bearer(t), rest.HeaderTOTP, p.code()), in)
	}
	if refused == nil && out != nil {
		if err := json.Unmarshal(got.body, out); err != nil {
			t.Fatalf("%s %s: %s: %v", method, path, got.body, err)
		}
	}
	return refused
}

// codeNoLeader refuses what only a leader does while no replica leads.
const codeNoLeader = "RZ-CP-004"

// pending reports whether a request found no leader, or no replica that
// answers, and is to be sent again.
func (p *problem) pending() bool { return p != nil && (p.Status == 0 || p.Code == codeNoLeader) }

// try is once for a call that is sent again until a leader answers it.
func (p *person) try(t *testing.T, method, path string, in, out any) *problem {
	t.Helper()
	var refused *problem
	p.d.clk.until(t, method+" "+path, 0, func() bool {
		refused = p.once(t, method, path, in, out)
		return !refused.pending()
	})
	return refused
}

// call is try for a call that must succeed.
func (p *person) call(t *testing.T, method, path string, in, out any) {
	t.Helper()
	if refused := p.try(t, method, path, in, out); refused != nil {
		t.Fatalf("%s %s as %s: %s", method, path, p.name, refused)
	}
}

// ruralz runs a command of the ruralz CLI in this process for a person, who
// may be nil, on the deployment's clock: its exit code, standard output and
// standard error.
func (d *deployment) ruralz(t *testing.T, p *person, environment []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	totp := ""
	if p != nil {
		totp = p.code()
	}
	var out, errs bytes.Buffer
	sio := command.NewIO(&out, &errs, environment, d.clk.Now, "linux")
	specs := slices.Concat(
		clicontrol.Specs(clicontrol.Options{Clock: d.clk, Prompt: func(context.Context, string) (string, error) { return totp, nil }}),
		clitrust.Specs(clitrust.Options{Clock: d.clk}),
		clinode.Specs(clinode.Options{Clock: d.clk}),
		bundle.Specs(bundle.Options{Clock: d.clk, RegistryCAs: d.registryCAs}),
	)
	d.clk.run(t, "ruralz "+strings.Join(args, " "), func() { code = command.Execute(t.Context(), sio, "ruralz", specs, args) })
	return code, out.String(), errs.String()
}

// must is ruralz for a command that must succeed: its standard output. One
// that finds no leader is run again until there is one.
func (d *deployment) must(t *testing.T, p *person, environment []string, args ...string) string {
	t.Helper()
	var stdout string
	line := "ruralz " + strings.Join(args, " ")
	d.clk.until(t, line, 0, func() bool {
		code, out, stderr := d.ruralz(t, p, environment, args...)
		if code != command.ExitOK && !strings.Contains(stderr, codeNoLeader) {
			t.Fatalf("%s = %d: %s", line, code, stderr)
		}
		stdout = out
		return code == command.ExitOK
	})
	return stdout
}

// as returns the flags by which a command of the CLI reaches the REST API
// as the person.
func (p *person) as(t *testing.T) []string {
	t.Helper()
	base, err := p.d.api()
	if err != nil {
		t.Fatal(err)
	}
	return []string{"--control", base, "--token-file", p.tokenFile, "--ca-file", p.d.apiCAFile}
}
