// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP, as Ruralz Control computes it.
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

const (
	// deploymentAPI is where the deployment serves its REST API: the port is
	// ruralz-control's own, which no setting moves.
	deploymentAPI = "https://127.0.0.1:8090"
	// deploymentPassword is that of both administrators.
	deploymentPassword = "correct horse battery"
	// committedEnvironment is the Environment whose Bundle is
	// committedDirectory of the repository. Every other one has bundle/,
	// which holds nothing but deploymentBundle.
	committedEnvironment = "committed"
	committedDirectory   = "committed"
	// deploymentBundle is the ruralz.yaml of bundle/.
	deploymentBundle = "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n" +
		"    - name: http\n      protocol: http\n      port: 8080\n"
)

// lateDeployment is the deployment that the first case to ask for it starts,
// and every later one shares.
type lateDeployment struct {
	// dir holds the deployment's files.
	dir string
	// start starts a process that lives until the tests end.
	start func(proc.Spec) (*proc.Process, error)

	once sync.Once
	d    *deployment
	err  error
}

// get returns the deployment, starting it at the first call.
func (l *lateDeployment) get(t testing.TB, s *suite) (*deployment, error) {
	t.Helper()
	skipUnstartable(t)
	l.once.Do(func() {
		// What stands when the start ends the test of its caller.
		l.d, l.err = &deployment{}, errors.New("the deployment of ruralz-control did not start")
		l.err = l.d.run(t, s, l.dir, l.start)
	})
	return l.d, l.err
}

// close stops what runs of the deployment.
func (l *lateDeployment) close() {
	if l.d == nil {
		return
	}
	if l.d.p != nil {
		_ = l.d.p.Kill()
		<-l.d.p.Done()
	}
	if l.d.clock != nil {
		l.d.clock.close()
	}
	if l.d.git != nil {
		l.d.git.Close()
	}
}

// deployment is the built ruralz-control in use: one replica, over an
// environment of its settings alone, with a data directory, key-encryption
// key, trust root, server CA, anchor set and administrators of its own, on
// ruralz-control's fixed ports of loopback, and the Git repository it
// follows. It has no Cluster, so nothing rolls out, and no registry, so it
// reaches no network.
type deployment struct {
	p *proc.Process
	// clock is that of ruralz-control, which starts at the CLI's epoch and
	// moves only while the suite waits (until), nil for a release build, which
	// keeps real time.
	clock *commandClock
	git   *gitserver.Server
	repo  *gitserver.Repo
	// source is the repository's URL, and secret signs its webhook.
	source, secret string
	http           *http.Client
	// token is an API token of the administrator that admits the requests of
	// the suite and no other.
	token string
	// files are the environments files the repository has held, by their
	// marks, and rejected is the path of one with errors, which the next
	// commit takes out.
	files    map[string]*definitionFile
	rejected string
}

// run starts the deployment, its process with launch, and brings it to where
// a client can use it.
func (d *deployment) run(t testing.TB, s *suite, dir string, launch func(proc.Spec) (*proc.Process, error)) error {
	t.Helper()
	d.files, d.secret = map[string]*definitionFile{}, rand.Text()
	data, repos := filepath.Join(dir, "data"), filepath.Join(dir, "git")
	for _, sub := range []string{data, repos} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return err
		}
	}
	var err error
	if d.git, err = gitserver.New(t.Context(), repos, gitserver.Options{}); err != nil {
		return err
	}
	d.repo, d.source = d.git.Create("conformance"), d.git.URL("conformance")
	d.repo.Commit(t, "main", gitserver.Commit{Files: map[string][]byte{"bundle/" + bundleRoot: []byte(deploymentBundle)}, Message: "Add the Bundle"})

	file := func(name string, content []byte) (string, error) {
		p := filepath.Join(dir, name)
		return p, os.WriteFile(p, content, 0o600)
	}
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		return err
	}
	credential, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		return err
	}
	rootKey, rootPublic, err := newRootKey()
	if err != nil {
		return err
	}
	start := time.Now()
	if builtBinaries.TestClock {
		start = cliEpoch()
	}
	serverCA, err := pki.NewCA(pki.CAOptions{CommonName: "Conformance server CA", NotBefore: start.Add(-pki.DefaultBackdate)})
	if err != nil {
		return err
	}
	paths := map[string]string{}
	for name, content := range map[string][]byte{
		"kek": kek, "bootstrap": []byte(credential), "root.key": rootKey, "root.pem": rootPublic,
		"server-ca.pem": serverCA.CertPEM, "server-ca.key": serverCA.KeyPEM, "webhook": []byte(d.secret),
	} {
		if paths[name], err = file(name, content); err != nil {
			return err
		}
	}
	gated, err := s.gatedEnvironments(t)
	if err != nil {
		return err
	}
	gitCA := d.git.CAFile(t)
	settings, err := json.Marshal(map[string]any{
		"keyEncryptionKeyFile": paths["kek"],
		"bootstrap":            map[string]any{"adminCredentialFile": paths["bootstrap"]},
		"trust":                map[string]any{"rootKeyFile": paths["root.pem"]},
		"ca":                   map[string]any{"server": map[string]any{"certFile": paths["server-ca.pem"], "keyFile": paths["server-ca.key"]}},
		"git": map[string]any{
			"url": d.source, "caFile": gitCA,
			"bundles": []any{map[string]any{
				"url": d.source, "caFile": gitCA, "directory": committedDirectory,
				"environments": []string{committedEnvironment + markOf([]byte(environmentText(committedEnvironment)))},
			}},
		},
		"webhooks": []any{map[string]any{"source": d.source, "secretFile": paths["webhook"]}},
		"sources":  map[string]any{"allowUngated": gated},
	})
	if err != nil {
		return err
	}
	config, err := file("ruralz-control.json", settings)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), controlLimit)
	defer cancel()
	if d.p, d.clock, err = startServer(ctx, launch, proc.Spec{
		Name: binaryControl, Path: builtBinaries.RuralzControl,
		Env: []string{
			"RURALZ_CONFIG=" + config,
			"RURALZ_DATA_DIR=" + data,
			"RURALZ_ADVERTISE=127.0.0.1:8092",
			"RURALZ_BIND_LOOPBACK=true",
		},
	}, start); err != nil {
		return d.explain(err)
	}
	pins := []string{capin.Fingerprint(serverCA.Cert.Raw)}
	d.http = &http.Client{Transport: &http.Transport{TLSClientConfig: capin.Client(func() []string { return pins }, d.now)}}
	// A replica that ends takes the requests to it along: where its port was
	// taken, a stranger may keep them.
	var ended sync.WaitGroup
	defer ended.Wait()
	defer cancel()
	ended.Go(func() {
		select {
		case <-d.p.Done():
			cancel()
		case <-ctx.Done():
		}
	})
	if err := d.administer(ctx, dir, credential, paths["root.key"]); err != nil {
		return d.explain(err)
	}
	return nil
}

// now returns the time ruralz-control reads.
func (d *deployment) now() time.Time {
	if d.clock == nil {
		return time.Now()
	}
	return d.clock.Now()
}

// newRootKey returns a trust root in PEM: the private key its operator keeps
// offline, and the public one ruralz-control pins.
func newRootKey() (private, public []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}), nil
}

// explain returns err with the end of what ruralz-control wrote.
func (d *deployment) explain(err error) error {
	if d.p == nil {
		return err
	}
	return fmt.Errorf("%w%s", err, outputTail(d.p))
}

// administrator is an account that signs in with a password and a TOTP code.
type administrator struct {
	name, role, totp string
	// headers carry its session.
	headers http.Header
}

// administer does what an operator does with a new deployment: it makes the
// first two administrators with the bootstrap credential, which ends that,
// signs the first anchor set with the trust root's key and the built ruralz,
// and issues the token of the suite.
func (d *deployment) administer(ctx context.Context, dir, credential, rootKey string) error {
	admin := &administrator{name: "root", role: access.RoleAdmin}
	security := &administrator{name: "custodian", role: access.RoleSecurityAdmin}
	for _, a := range []*administrator{admin, security} {
		if err := d.enroll(ctx, a, credential); err != nil {
			return err
		}
	}
	for _, a := range []*administrator{admin, security} {
		if err := d.signIn(ctx, a); err != nil {
			return err
		}
	}
	var trust struct {
		Next json.RawMessage `json:"nextAnchorSet"`
	}
	if err := d.until(ctx, "an online key to list in an anchor set", func() (bool, error) {
		err := d.call(ctx, http.MethodGet, "/api/v1/trust", security.headers, nil, &trust)
		return err == nil && trust.Next != nil, err
	}); err != nil {
		return err
	}
	unsigned, signed := filepath.Join(dir, "anchor-set.json"), filepath.Join(dir, "anchor-set.signed.json")
	if err := os.WriteFile(unsigned, trust.Next, 0o600); err != nil {
		return err
	}
	if _, _, err := (ruralzBinary{path: builtBinaries.Ruralz}).execute(ctx, dir, []string{"trust", "sign", unsigned, "--root-key-file", rootKey, "--output-file", signed}); err != nil {
		return err
	}
	set, err := os.ReadFile(signed) //nolint:gosec // G304: written above.
	if err != nil {
		return err
	}
	if err := d.stepUp(ctx, security, "/api/v1/trust/anchor-sets", json.RawMessage(set), nil); err != nil {
		return err
	}
	var issued struct {
		Token string `json:"token"`
	}
	err = d.stepUp(ctx, admin, "/api/v1/access/tokens", map[string]any{
		"user": admin.name, "operations": []string{"sources.list", "changes.validate", "revisions.push", "environments.get"},
	}, &issued)
	d.token = issued.Token
	return err
}

// enroll makes a's account with the bootstrap credential and sets its
// password. The first request waits until the replica leads: it serves TLS
// once it holds the CAs, which come after the credential.
func (d *deployment) enroll(ctx context.Context, a *administrator, credential string) error {
	var made struct {
		Token string `json:"enrollToken"`
	}
	grants := []access.Grant{{Role: a.role, Scope: access.Global()}}
	if err := d.until(ctx, "ruralz-control to lead", func() (bool, error) {
		err := d.call(ctx, http.MethodPost, "/api/v1/access/users", bearer(credential), map[string]any{"name": a.name, "grants": grants}, &made)
		if refused := (*problem)(nil); errors.As(err, &refused) && refused.Status != http.StatusServiceUnavailable {
			return true, err
		}
		return err == nil, err
	}); err != nil {
		return err
	}
	var enrolled struct {
		URI string `json:"totpUri"`
	}
	err := d.call(ctx, http.MethodPost, "/api/v1/access/enroll", nil, map[string]string{"token": made.Token, "password": deploymentPassword}, &enrolled)
	a.totp = enrolled.URI
	return err
}

// signIn opens a's session.
func (d *deployment) signIn(ctx context.Context, a *administrator) error {
	code, err := totpCode(a.totp, d.now(), 0)
	if err != nil {
		return err
	}
	cookies, err := d.exchange(ctx, http.MethodPost, "/api/v1/session", nil, map[string]string{"user": a.name, "password": deploymentPassword, "totp": code}, nil)
	a.headers = http.Header{}
	for _, c := range cookies {
		switch c.Name {
		case rest.CookieSession:
			a.headers.Set("Cookie", c.Name+"="+c.Value)
		case rest.CookieCSRF:
			a.headers.Set(rest.HeaderCSRF, c.Value)
		}
	}
	return err
}

// stepUp sends a request that needs a fresh TOTP code beside the session. A
// code serves once, and that of the next step is accepted already.
func (d *deployment) stepUp(ctx context.Context, a *administrator, path string, in, out any) error {
	code, err := totpCode(a.totp, d.now(), 1)
	if err != nil {
		return err
	}
	headers := a.headers.Clone()
	headers.Set(rest.HeaderTOTP, code)
	return d.call(ctx, http.MethodPost, path, headers, in, out)
}

// totpCode returns the code of an otpauth URI's secret, step 30-second steps
// after at.
func totpCode(uri string, at time.Time, step int64) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(binary.BigEndian.AppendUint64(nil, uint64(at.Unix()/30+step))) //nolint:gosec // G115: positive.
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[offset:])&0x7fffffff)%1_000_000), nil
}

// bearer is the header of a credential.
func bearer(credential string) http.Header {
	return http.Header{"Authorization": {"Bearer " + credential}}
}

// problem is the answer of the REST API to a request it refuses.
type problem struct {
	Status      int             `json:"status"`
	Code        string          `json:"code"`
	Detail      string          `json:"detail"`
	Diagnostics json.RawMessage `json:"diagnostics"`
}

func (p *problem) Error() string {
	return fmt.Sprintf("ruralz-control answers %d %s: %s %s", p.Status, p.Code, p.Detail, p.Diagnostics)
}

// request sends a request with the token of the suite.
func (d *deployment) request(ctx context.Context, method, path string, in, out any) error {
	return d.call(ctx, method, path, bearer(d.token), in, out)
}

// call sends in, unless it is nil, as JSON and decodes the answer into out. A
// refusal is a *problem.
func (d *deployment) call(ctx context.Context, method, path string, headers http.Header, in, out any) error {
	_, err := d.exchange(ctx, method, path, headers, in, out)
	return err
}

// exchange is call that returns the cookies the answer sets.
func (d *deployment) exchange(ctx context.Context, method, path string, headers http.Header, in, out any) ([]*http.Cookie, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, deploymentAPI+path, body)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		req.Header[name] = values
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		refused := &problem{}
		if err := json.Unmarshal(content, refused); err != nil {
			return nil, fmt.Errorf("%s %s = %d %q: %w", method, path, resp.StatusCode, content, err)
		}
		return nil, refused
	}
	if out != nil {
		if err := json.Unmarshal(content, out); err != nil {
			return nil, fmt.Errorf("%s %s = %q: %w", method, path, content, err)
		}
	}
	return resp.Cookies(), nil
}

// poll is the time between two questions of until, and what each moves the
// clock by.
const poll = 10 * time.Millisecond

// until asks done again until it holds, while the clock of ruralz-control
// walks with real time. An error is why it does not hold yet, or, beside
// true, why it never will.
func (d *deployment) until(ctx context.Context, what string, done func() (bool, error)) error {
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		ok, err := done()
		if ok {
			return err
		}
		select {
		case <-tick.C:
			if d.clock == nil {
				continue
			}
			stopped := d.clock.advance(ctx, poll)
			if stopped == nil {
				continue
			}
			// It stops where the process ends.
			err = errors.Join(err, stopped)
			select {
			case <-d.p.Done():
			case <-ctx.Done():
			}
		case <-d.p.Done():
		case <-ctx.Done():
		}
		select {
		case <-d.p.Done():
			return fmt.Errorf("ruralz-control ended before there was %s: %w", what, errors.Join(err, errors.New(d.p.State().String())))
		default:
			return fmt.Errorf("there is not yet %s: %w", what, errors.Join(context.Cause(ctx), err))
		}
	}
}

// markOf returns the mark of an environments file (definitionFile).
func markOf(file []byte) string {
	sum := sha256.Sum256(file)
	return "-" + hex.EncodeToString(sum[:4])
}

// define has the deployment apply an environments file beside those it
// applied before, and returns how it stands.
func (d *deployment) define(ctx context.Context, t testing.TB, file []byte) (*definitionFile, error) {
	t.Helper()
	if f := d.files[markOf(file)]; f != nil {
		return f, nil
	}
	f, err := newDefinitionFile(ctx, file)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{f.path(): f.text}
	if d.rejected != "" {
		files[d.rejected], d.rejected = nil, ""
	}
	commit, err := d.commit(ctx, t, "Define the Environments of a case", files)
	if err != nil {
		return nil, err
	}
	stand, err := d.definitions(ctx, commit)
	if err != nil {
		return nil, err
	}
	switch {
	case stand.Code != "":
		f.findings, d.rejected = stand.Diagnostics, f.path()
	case stand.InForce != commit || stand.Promotion != "":
		return nil, fmt.Errorf("the definitions of commit %s do not all apply: %s is in force, and promotion %q waits", commit, stand.InForce, stand.Promotion)
	}
	d.files[f.mark] = f
	return f, nil
}

// definitionState is how the definitions of a source stand, as the REST API
// shows it.
type definitionState struct {
	Kind        fleet.SourceKind `json:"kind"`
	Source      fleet.Source     `json:"source"`
	InForce     string           `json:"inForce"`
	Promotion   string           `json:"promotion"`
	Code        string           `json:"code"`
	Diagnostics json.RawMessage  `json:"diagnostics"`
}

// definitions returns how those of the Git source stand once they are of
// commit.
func (d *deployment) definitions(ctx context.Context, commit string) (definitionState, error) {
	var found definitionState
	err := d.until(ctx, "an outcome of the definitions of commit "+commit, func() (bool, error) {
		var out struct {
			Git         json.RawMessage   `json:"git"`
			Definitions []definitionState `json:"definitions"`
		}
		if err := d.request(ctx, http.MethodGet, "/api/v1/sources", nil, &out); err != nil {
			return true, err
		}
		for _, s := range out.Definitions {
			if s.Kind == fleet.SourceGit && s.Source.Ref == commit {
				found = s
				return true, nil
			}
		}
		return false, fmt.Errorf("the source stands at %s", out.Git)
	})
	return found, err
}

// commit commits files and tells ruralz-control by the webhook of the
// repository's forge, which has it fetch at once.
func (d *deployment) commit(ctx context.Context, t testing.TB, message string, files map[string][]byte) (string, error) {
	t.Helper()
	commit := d.repo.Commit(t, "main", gitserver.Commit{Files: files, Message: message})
	body := json.RawMessage(`{"ref":"refs/heads/main","after":"` + commit + `"}`)
	mac := hmac.New(sha256.New, []byte(d.secret))
	_, _ = mac.Write(body)
	return commit, d.call(ctx, http.MethodPost, "/api/v1/hooks/git", http.Header{"X-Hub-Signature-256": {"sha256=" + hex.EncodeToString(mac.Sum(nil))}}, body, nil)
}

// recordedBuild is a build of an Environment as the REST API shows it.
type recordedBuild struct {
	Source       fleet.Source    `json:"source"`
	SchemaLevels map[string]int  `json:"schemaLevels"`
	Digest       string          `json:"digest"`
	Diagnostics  json.RawMessage `json:"diagnostics"`
}

// committed commits files and returns the build of the commit for an
// Environment.
func (d *deployment) committed(ctx context.Context, t testing.TB, environment string, files map[string][]byte) (recordedBuild, error) {
	t.Helper()
	commit, err := d.commit(ctx, t, "Change the Bundle of "+strings.TrimSpace(environment), files)
	if err != nil {
		return recordedBuild{}, err
	}
	var out recordedBuild
	err = d.until(ctx, "a build of commit "+commit, func() (bool, error) {
		var view struct {
			Builds []recordedBuild `json:"builds"`
		}
		if err := d.request(ctx, http.MethodGet, "/api/v1/environments/"+environment, nil, &view); err != nil {
			return true, err
		}
		if len(view.Builds) == 0 || view.Builds[0].Source.Ref != commit {
			return false, fmt.Errorf("Environment %s has %d builds", environment, len(view.Builds))
		}
		out = view.Builds[0]
		return true, nil
	})
	return out, err
}
