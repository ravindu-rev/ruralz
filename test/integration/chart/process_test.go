// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/testkit/authenticator"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// controlReplicas are the replicas of Ruralz Control the chart's own values
// install.
const controlReplicas = 3

// inNetworks runs f as a subtest on each variant of vs, in a network namespace of
// its own, where newKubelet can give it a network of pods, with the binaries
// built as o says: the subtest runs again there, in a process of its own, beside
// those of the other variants.
func inNetworks(t *testing.T, vs []variant, o binaries.BuildOptions, f func(t *testing.T, v variant, bins binaries.Set)) {
	t.Helper()
	inNetworksBeside(t, vs, o, nil, f)
}

// inNetworksBeside does that beside what outside starts for each variant in
// the machine's own network, before the namespace of the variant exists:
// outside returns the environment variables that tell the subtest of it.
func inNetworksBeside(t *testing.T, vs []variant, o binaries.BuildOptions, outside func(t *testing.T) []string, f func(t *testing.T, v variant, bins binaries.Set)) {
	t.Helper()
	if len(vs) == 0 {
		t.Skip(unselected)
	}
	dir := os.Getenv(binaries.EnvBinDir)
	if os.Getenv(proc.EnvInNetNS) != "1" {
		if _, err := exec.LookPath("helm"); err != nil {
			t.Skip("helm is not installed (make tools installs the pinned release into bin/)")
		}
		root, err := binaries.RepoRoot(".")
		if err != nil {
			t.Fatal(err)
		}
		if dir == "" || o.Version != "" {
			dir = t.TempDir()
		}
		if _, err := binaries.Build(t.Context(), root, dir, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range vs {
		t.Run(v.name, func(t *testing.T) {
			if proc.NetNSChild(t) {
				bins, err := binaries.FromDir(dir, o.Commands...)
				if err != nil {
					t.Fatal(err)
				}
				f(t, v, bins)
				return
			}
			t.Parallel()
			env := []string{binaries.EnvBinDir + "=" + dir}
			if outside != nil {
				env = append(env, outside(t)...)
			}
			// Root creates the namespace alone; anyone else needs a user namespace
			// that maps them to root inside it.
			_, err := proc.RunInNetNS(t.Context(), proc.NetNSOptions{
				TestName: t.Name(), User: os.Geteuid() != 0, Env: env, Args: []string{"-test.timeout=10m"}, Output: t.Output(),
			})
			switch {
			case errors.Is(err, proc.ErrChildSkipped):
				t.Skip(err)
			case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EINVAL):
				t.Skipf("the pods' network needs CAP_SYS_ADMIN or unprivileged user namespaces, which the PR pipeline's integration job grants: %v", err)
			case err != nil:
				t.Fatal(err)
			}
		})
	}
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for end := time.Now().Add(limit); !cond(); {
		if time.Now().After(end) {
			t.Fatalf("not after %s: %s", limit, what)
		}
		<-tick.C
	}
}

// ready waits until every pod is ready.
func ready(t *testing.T, what string, pods []*podRun) {
	t.Helper()
	eventually(t, what, func() bool {
		return !slices.ContainsFunc(pods, func(p *podRun) bool {
			select {
			case <-p.done:
				t.Fatalf("pod %s ended", p.name)
			default:
			}
			_, ok := p.state()
			return !ok
		})
	})
}

// outcome returns what a pod's volume container decided.
func outcome(t *testing.T, p *podRun) string {
	t.Helper()
	states, _ := p.state()
	var report struct {
		Outcome string `json:"outcome"`
	}
	if states[0].Ended != nil {
		if err := json.Unmarshal([]byte(states[0].Ended.Message), &report); err != nil {
			t.Fatalf("the message of pod %s's volume container: %v in %q", p.name, err, states[0].Ended.Message)
		}
	}
	return report.Outcome
}

// operator calls Ruralz Control's REST API as its operator does.
type operator struct {
	t    *testing.T
	addr func() netip.Addr
	http *http.Client
}

// newOperator returns the operator of the deployment whose replica at addr
// answers, who trusts the server CA whose fingerprint the install published.
func newOperator(t *testing.T, serverCA string, addr func() netip.Addr) *operator {
	t.Helper()
	return operatorOver(t, capin.Client(func() []string { return []string{serverCA} }, time.Now), addr)
}

// operatorOver is newOperator for one who trusts what trust says.
func operatorOver(t *testing.T, trust *tls.Config, addr func() netip.Addr) *operator {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: trust, DisableKeepAlives: true}
	return &operator{t: t, addr: addr, http: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

// serverCA returns the CA certificate that the replica at addr shows on 8090,
// once it is the pinned one: the file that ruralz takes as --ca-file.
func serverCA(t *testing.T, pin string, addr netip.Addr) *x509.CertPool {
	t.Helper()
	d := &tls.Dialer{Config: capin.Client(func() []string { return []string{pin} }, time.Now)}
	conn, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort(addr.String(), "8090"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	chain := conn.(*tls.Conn).ConnectionState().PeerCertificates
	pool := x509.NewCertPool()
	pool.AddCert(chain[len(chain)-1])
	return pool
}

// do sends in as JSON and decodes the answer into out, failing on another
// status than want. It returns the cookies set.
func (o *operator) do(method, path string, headers map[string]string, in any, want int, out any) ([]*http.Cookie, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(o.t.Context(), method, "https://"+net.JoinHostPort(o.addr().String(), "8090")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := o.http.Do(req) //nolint:gosec // G704: the Ruralz Control of the test.
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("%s %s = %d %s, want %d", method, path, resp.StatusCode, answer, want)
	}
	if out != nil {
		if err := json.Unmarshal(answer, out); err != nil {
			return nil, fmt.Errorf("%s %s: %w in %s", method, path, err, answer)
		}
	}
	return resp.Cookies(), nil
}

// post is do for a POST, failing the test on an error.
func (o *operator) post(path string, headers map[string]string, in any, want int, out any) []*http.Cookie {
	o.t.Helper()
	cookies, err := o.do(http.MethodPost, path, headers, in, want, out)
	if err != nil {
		o.t.Fatal(err)
	}
	return cookies
}

// bearer is the header of a credential.
func bearer(credential string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + credential}
}

// person is an administrator of the deployment.
type person struct {
	o    *operator
	name string
	app  *authenticator.App
	// step is that of the last one-time code, which serves once.
	step int64
	// session are the headers of a request once the person signed in.
	session map[string]string
}

// password is that of every person.
const password = "correct horse battery"

// administrators creates the first two administrators with the bootstrap
// credential, which ends it.
func (o *operator) administrators(credential string) (admin, security *person) {
	o.t.Helper()
	return o.invite(bearer(credential), "root", access.RoleAdmin), o.invite(bearer(credential), "sec", access.RoleSecurityAdmin)
}

// invite creates a person with a role everywhere by the right that the headers show,
// and has them enroll.
func (o *operator) invite(headers map[string]string, name, role string) *person {
	o.t.Helper()
	var made struct {
		Invitation string `json:"enrollToken"`
	}
	grants := []any{map[string]any{"role": role, "scope": map[string]string{"kind": "global"}}}
	o.post("/api/v1/access/users", headers, map[string]any{"name": name, "grants": grants}, http.StatusCreated, &made)
	var enrolled struct {
		URI string `json:"totpUri"`
	}
	o.post("/api/v1/access/enroll", nil, map[string]string{"token": made.Invitation, "password": password}, http.StatusOK, &enrolled)
	app, err := authenticator.New(enrolled.URI)
	if err != nil {
		o.t.Fatal(err)
	}
	return &person{o: o, name: name, app: app}
}

// code returns a one-time code of the person that was not used yet. Ruralz Control
// takes that of the step before too, until this step ends, and already that of the next
// one.
func (p *person) code() string {
	p.o.t.Helper()
	p.step = p.app.Fresh(max(p.step+1, authenticator.StepOf(time.Now().Add(-authenticator.StepLength/2))))
	eventually(p.o.t, "a fresh code has its time", func() bool { return p.step <= authenticator.StepOf(time.Now())+1 })
	return p.app.Code(p.step)
}

// signIn starts the person's session.
func (p *person) signIn() {
	p.o.t.Helper()
	cookies := p.o.post("/api/v1/session", nil, map[string]string{"user": p.name, "password": password, "totp": p.code()}, http.StatusCreated, nil)
	p.session = map[string]string{}
	for _, c := range cookies {
		switch c.Name {
		case rest.CookieSession:
			p.session["Cookie"] = c.Name + "=" + c.Value
		case rest.CookieCSRF:
			p.session[rest.HeaderCSRF] = c.Value
		}
	}
}

// stepUp returns the headers of a request that takes a one-time code of its own.
func (p *person) stepUp() map[string]string {
	p.o.t.Helper()
	headers := maps.Clone(p.session)
	headers[rest.HeaderTOTP] = p.code()
	return headers
}

// standingToken returns the API token of the replacement Job, which admin
// issues: it never expires and may do nothing else.
func (o *operator) standingToken(admin *person) string {
	o.t.Helper()
	var issued struct {
		Token string `json:"token"`
	}
	o.post("/api/v1/access/tokens", admin.stepUp(), map[string]any{"user": admin.name, "never": true, "operations": access.AutomationOperations()}, http.StatusCreated, &issued)
	return issued.Token
}

// anchor has the holder of the trust root sign the deployment's next anchor set,
// offline with the ruralz at path, and security upload it: before that, Ruralz
// Control signs no Revision.
func (o *operator) anchor(security *person, root trustRoot, path string) {
	o.t.Helper()
	var trust struct {
		Next json.RawMessage `json:"nextAnchorSet"`
	}
	if _, err := o.do(http.MethodGet, "/api/v1/trust", security.session, nil, http.StatusOK, &trust); err != nil {
		o.t.Fatal(err)
	}
	o.post("/api/v1/trust/anchor-sets", security.stepUp(), json.RawMessage(root.sign(o.t, path, trust.Next)), http.StatusCreated, nil)
}

// sign has the holder of the trust root sign a document offline, with the ruralz at
// path.
func (r trustRoot) sign(t *testing.T, path string, document []byte) []byte {
	t.Helper()
	dir := t.TempDir()
	key, unsigned, signed := filepath.Join(dir, "root-key.pem"), filepath.Join(dir, "document.json"), filepath.Join(dir, "document.signed")
	if err := errors.Join(os.WriteFile(key, []byte(r.private), 0o600), os.WriteFile(unsigned, document, 0o600)); err != nil { //nolint:gosec // G703: files under t.TempDir.
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), path, "trust", "sign", unsigned, "--root-key-file", key, "--output-file", signed) //nolint:gosec // G204: the ruralz under test.
	cmd.Env = []string{"HOME=" + dir}
	if out, errs, err := output(cmd); err != nil {
		t.Fatalf("ruralz trust sign: %v\n%s%s", err, out, errs)
	}
	b, err := os.ReadFile(signed) //nolint:gosec // G304: what the command just wrote.
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// member is a replica of GET /api/v1/replicas.
type member struct {
	ServerID   string     `json:"serverId"`
	Address    string     `json:"address"`
	Membership string     `json:"membership"`
	Clusters   []string   `json:"clusters,omitempty"`
	Leader     bool       `json:"leader"`
	LastReport *time.Time `json:"lastReport"`
}

// list returns the members of the deployment.
func (o *operator) list(token string) ([]member, error) {
	var list struct {
		Replicas []member `json:"replicas"`
	}
	_, err := o.do(http.MethodGet, "/api/v1/replicas", bearer(token), nil, http.StatusOK, &list)
	return list.Replicas, err
}

// members waits until the deployment has a leader and controlReplicas
// members, each a voter, and returns their server IDs by address.
func (o *operator) members(token string) map[string]string {
	o.t.Helper()
	var last string
	defer func() {
		if o.t.Failed() {
			o.t.Logf("the members: %s", last)
		}
	}()
	out := map[string]string{}
	eventually(o.t, "every replica is a voter", func() bool {
		list, err := o.list(token)
		last = fmt.Sprintf("%+v, %v", list, err)
		clear(out)
		voters := 0
		for _, r := range list {
			out[r.Address] = r.ServerID
			if r.Membership == "voter" {
				voters++
			}
		}
		return err == nil && len(list) == controlReplicas && voters == controlReplicas
	})
	return out
}

// trustRoot is a key pair of the trust root: the file that its holder keeps, the
// one that the operator gives Ruralz Control, and the fingerprint of that key.
type trustRoot struct{ private, public, fingerprint string }

// newTrustRoot returns a trust root of its own.
func newTrustRoot(t *testing.T) trustRoot {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private, privateErr := x509.MarshalPKCS8PrivateKey(key)
	public, publicErr := x509.MarshalPKIXPublicKey(key.Public())
	if err := errors.Join(privateErr, publicErr); err != nil {
		t.Fatal(err)
	}
	file := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	return trustRoot{private: file("PRIVATE KEY", private), public: file("PUBLIC KEY", public), fingerprint: capin.Fingerprint(public)}
}

// randomKey returns a key file of 32 bytes. Its last byte is a letter, since a
// Node takes a newline at the end of the file for the end of a line, not for a
// byte of the key.
func randomKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 31)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return string(b) + "k"
}

// TestControlPods installs the chart's own values and runs its pods with the
// real ruralz-control and ruralz-control-kube. Three replicas come up and
// join by themselves; one that loses its volume is replaced without an
// operator, once the standing API token exists; and a restart of every pod
// at once, each on its volume, needs nothing.
func TestControlPods(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.RuralzControl, binaries.RuralzControlKube}}, controlPods)
}

func controlPods(t *testing.T, v variant, bins binaries.Set) {
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube}})
	const (
		set   = release + "-control"
		peers = set + "-peers." + namespace + ".svc:8092"
	)
	root := newTrustRoot(t)
	k.SetData(kubeapi.Secrets, set+"-files", map[string]string{"key-encryption-key": randomKey(t), "trust-root.pem": root.public})
	m := k.install(chartDir, "defaults")
	control, bootstrap := get[*appsv1.StatefulSet](t, m, set), job(t, m)
	replace := get[*batchv1.CronJob](t, m, set+"-replacement").Spec.JobTemplate.Spec.Template

	// The install: the Job and the pods start together.
	pods := k.replicas(control)
	first := k.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil)
	if code, message := first.wait(); code != 0 {
		t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	ready(t, "every replica is ready", pods)
	for i, p := range pods {
		want := "join"
		if i == 0 {
			want = "serve"
		}
		equal(t, p.name+" decided to", outcome(t, p), want)
	}
	pins, _ := k.Data(kubeapi.ConfigMaps, release+"-enrollment-pins")
	equal(t, "trustRootSha256", pins["trustRootSha256"], root.fingerprint)
	if marker, ok := k.Data(kubeapi.ConfigMaps, set+"-installed"); !ok {
		t.Error("the bootstrap Job left no install marker")
	} else {
		equal(t, "keys of the install marker", keys(marker), []string{"installedAt", "joined"})
	}

	// Every replica answers for the Service of 8090, which a client inside the
	// cluster calls, and for localhost, where kubectl port-forward serves it.
	roots := serverCA(t, pins["serverCaSha256"], pods[0].addr)
	for _, p := range pods {
		for _, name := range []string{get[*corev1.Service](t, m, set+"-api").Name + "." + namespace + ".svc", "localhost"} {
			d := &tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS13}}
			conn, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort(p.addr.String(), "8090"))
			if err != nil {
				t.Errorf("a client that calls %s by %s: %v", p.name, name, err)
				continue
			}
			_ = conn.Close()
		}
	}

	// The operator's one step: a standing token for the replacement Job.
	op := newOperator(t, pins["serverCaSha256"], func() netip.Addr { return pods[1].addr })
	secret, _ := k.Data(kubeapi.Secrets, set+"-bootstrap")
	admin, _ := op.administrators(secret["credential"])
	admin.signIn()
	token := op.standingToken(admin)
	before := op.members(token)
	equal(t, "addresses of the members", keys(before), []string{set + "-0." + peers, set + "-1." + peers, set + "-2." + peers})

	// The first replica's Kubernetes node goes, and its volume with it. The
	// pod created again cannot tell its emptied volume from a new install
	// but by the marker, and waits for a token.
	pods[0].kill()
	k.lose(pods[0].name)
	pods[0] = k.replica(control, 0)
	eventually(t, "the pod without its volume waits for a join token", func() bool {
		states, _ := pods[0].state()
		return states[1].Running
	})
	equal(t, pods[0].name+" decided to", outcome(t, pods[0]), "join")
	runs := 0
	run := func() (int, string) {
		runs++
		return k.start(fmt.Sprintf("%s-replacement-%d", set, runs), "", replace, nil).wait()
	}
	code, message := run()
	if code != 1 || !strings.Contains(message, set+"-replacement") || !strings.Contains(message, pods[0].name) {
		t.Errorf("the replacement Job without its token = %d: %s; want 1, naming the Secret and the pod", code, message)
	}
	k.SetData(kubeapi.Secrets, set+"-replacement", map[string]string{"token": token})
	// The CronJob runs on until the pod does: a run fails while there is no
	// leader, which the lost replica may have been.
	eventually(t, "the replaced replica is ready", func() bool {
		code, _ = run()
		_, ok := pods[0].state()
		return code == 0 && ok
	})
	after := op.members(token)
	equal(t, "addresses of the members", keys(after), keys(before))
	for addr, id := range before {
		if lost := strings.HasPrefix(addr, set+"-0."); (after[addr] != id) != lost {
			t.Errorf("the member at %s was %s and is %s", addr, id, after[addr])
		}
	}

	// Every pod restarts on its volume at once, as after an outage of the
	// cluster: nobody mints a token, and the bootstrap Job of an upgrade
	// finds nothing to do.
	for _, p := range pods {
		p.stop()
	}
	pods = k.replicas(control)
	ready(t, "every replica is ready after a restart", pods)
	for _, p := range pods {
		equal(t, p.name+" decided to", outcome(t, p), "serve")
	}
	equal(t, "members after a restart", op.members(token), after)
	if code, message := k.start(bootstrap.Name+"-2", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Errorf("the bootstrap Job of an installed release = %d: %s", code, message)
	}
}

// TestConversionWebhookPods installs the chart of a release with the conversion
// webhook, with the real ruralz-control, in a cluster with its definitions,
// which serve two versions of ruralz.io. With the rights that the chart grants
// it the leader names the chart's Service in all ten, and the API server
// converts through it: an object can be read and changed in either version,
// whichever replica answers, and while the replicas restart one by one. The
// clean-up Job of an uninstall then takes the webhook out of the ten, and an
// object can still be read in either version.
func TestConversionWebhookPods(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.RuralzControl, binaries.RuralzControlKube}, Preview: true}, conversionWebhookPods)
}

func conversionWebhookPods(t *testing.T, v variant, bins binaries.Set) {
	bins.NeedServed(t, convert.Planned("ruralz/v1beta1"))
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube}})
	const set, bound = release + "-control", "shop-prod"
	if err := k.define(documents(t, crdsFile)...); err != nil {
		t.Fatal(err)
	}
	k.SetData(kubeapi.Secrets, set+"-files", map[string]string{"key-encryption-key": randomKey(t), "trust-root.pem": newTrustRoot(t).public})
	m := k.install(webhookChart(t, true), "", "--set-json", bindings)
	control, bootstrap := get[*appsv1.StatefulSet](t, m, set), job(t, m)
	pods := k.replicas(control)
	if code, message := k.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	ready(t, "every replica is ready", pods)

	names := definitionNames(t)
	// named returns how many definitions name a webhook, and that of the
	// release.
	named := func() (webhooks, ours int) {
		for _, name := range names {
			o, _ := k.Definition(name)
			b, err := json.Marshal(o["spec"])
			var spec struct {
				Conversion struct {
					Strategy string
					Webhook  struct {
						ClientConfig struct{ Service corev1.ObjectReference }
					}
				}
			}
			if err != nil || json.Unmarshal(b, &spec) != nil {
				t.Fatalf("the definition %s: %v", name, o)
			}
			if spec.Conversion.Strategy == "Webhook" {
				webhooks++
			}
			if spec.Conversion.Webhook.ClientConfig.Service.Name == webhookName {
				ours++
			}
		}
		return webhooks, ours
	}
	eventually(t, "every definition names the webhook of the release", func() bool {
		_, ours := named()
		return ours == len(names)
	})
	versions := []string{"v1alpha1", "v1beta1"}
	readable := func(when, timeout string) {
		t.Helper()
		for range pods {
			for _, v := range versions {
				o, err := k.Get(t.Context(), "ruralz.io/"+v, "routes", bound, "orders")
				if spec, _ := o["spec"].(map[string]any); err != nil || o["apiVersion"] != "ruralz.io/"+v || spec["timeout"] != timeout {
					t.Errorf("%s: the Route in %s = %v, %v; want the timeout %s", when, v, o, err, timeout)
				}
			}
		}
	}
	route := func(version, timeout string) string {
		return fmt.Sprintf(`{"apiVersion":"ruralz.io/%s","kind":"Route","metadata":{"name":"orders"},"spec":{"match":{"path":{"prefix":"/"}},"upstreams":[{"name":"orders"}],"timeout":%q}}`, version, timeout)
	}
	for i, v := range versions {
		timeout := fmt.Sprintf("%ds", i+1)
		if err := k.apply(bound, route(v, timeout)); err != nil {
			t.Fatalf("a Route in %s is refused: %v", v, err)
		}
		readable("applied in "+v, timeout)
	}
	for i, p := range pods {
		p.stop()
		readable(p.name+" is away", "2s")
		pods[i] = k.replica(control, i)
		ready(t, "the replica is back", pods)
	}
	readable("after the restarts", "2s")
	if succeeded, wrong := k.conversions(); succeeded == 0 || len(wrong) > 0 {
		t.Errorf("the webhook converted %d times, and not %s", succeeded, strings.Join(wrong, "\n"))
	}

	// helm uninstall deletes the release, and with it who serves the webhook,
	// and then runs the hook.
	for _, p := range pods {
		p.stop()
	}
	if err := k.apply(bound, route("v1alpha1", "9s")); err == nil {
		t.Error("the Route is changed in the version that is not stored, and nobody serves the webhook")
	}
	ran := 0
	k.uninstall(m, func(j *batchv1.Job) (int, string) {
		ran++
		equal(t, "the Job of an uninstall", j.Name, release+"-control-cleanup")
		return k.start(j.Name+"-1", "", j.Spec.Template, nil).wait()
	})
	equal(t, "Jobs of an uninstall", ran, 1)
	webhooks, _ := named()
	equal(t, "definitions that name a webhook after an uninstall", webhooks, 0)
	readable("after an uninstall", "2s")
}

// TestNodePod runs a Node of the chart with the real ruralzd: it reads the
// Bundle and every file of the operator's Secrets as the kubelet mounts
// them, its probes speak TLS, and it proxies a request.
func TestNodePod(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.Ruralzd}}, nodePod)
}

func nodePod(t *testing.T, v variant, bins binaries.Set) {
	node, _, _ := startNode(t, v, bins, "", "")
	proxied(t, &http.Transport{DisableKeepAlives: true}, "http://"+net.JoinHostPort(node.addr.String(), "8080"))
	node.stop()
}

// TestNodePodHTTP3 runs a Node of the chart with nodes.http3 and a listener
// with http3: true: the Service's UDP port leads to the socket on which the
// Node serves HTTP/3, and has the number that Alt-Svc gives the clients that
// come over TCP.
func TestNodePodHTTP3(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.Ruralzd}, Preview: true}, nodePodHTTP3)
}

func nodePodHTTP3(t *testing.T, v variant, bins binaries.Set) {
	bins.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.HTTP3})
	node, m, trust := startNode(t, v, bins, `
    - name: secure
      protocol: https
      port: 8443
      http3: true
      tls:
        certificates:
          - name: edge
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls.key}}`, "", "--set", "nodes.http3=true")
	c := container(t, node.spec, "ruralzd")
	ports := map[corev1.Protocol]corev1.ServicePort{}
	for _, p := range get[*corev1.Service](t, m, release+"-nodes").Spec.Ports {
		if p.Name != "http" {
			ports[p.Protocol] = p
		}
	}
	base := func(p corev1.Protocol) string {
		return fmt.Sprintf("https://%s:%d", node.addr, targetPort(t, c, ports[p].TargetPort))
	}

	version, header := proxied(t, &http.Transport{TLSClientConfig: trust.Clone(), ForceAttemptHTTP2: true, DisableKeepAlives: true}, base(corev1.ProtocolTCP))
	equal(t, "protocol over TCP", version, "HTTP/2.0")
	if got, want := header.Get("Alt-Svc"), fmt.Sprintf(`h3=":%d"`, ports[corev1.ProtocolUDP].Port); !strings.HasPrefix(got, want) {
		t.Errorf("Alt-Svc = %q, want the Service's port, %s", got, want)
	}
	udp := &http3.Transport{TLSClientConfig: trust.Clone()}
	defer func() { _ = udp.Close() }()
	version, _ = proxied(t, udp, base(corev1.ProtocolUDP))
	equal(t, "protocol over UDP", version, "HTTP/3.0")
	node.stop()
}

// TestNodePodMQTT runs a Node of the chart with nodes.mqtt and nodes.mqtts and a
// listener for each: a device publishes over either port of the Service, and the
// Upstream takes the message.
func TestNodePodMQTT(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.Ruralzd}, Preview: true}, nodePodMQTT)
}

func nodePodMQTT(t *testing.T, v variant, bins binaries.Set) {
	bins.NeedServed(t, milestone.Item{Milestone: 4, Track: milestone.EventIngress})
	const key = "device-0123456789abcdef"
	node, m, trust := startNode(t, v, bins, `
    - name: devices
      protocol: mqtt
      port: 1883
      mqtt: {authentication: device}
    - name: secure-devices
      protocol: mqtts
      port: 8883
      mqtt: {authentication: device}
      tls:
        certificates:
          - name: edge
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls.key}}`, fmt.Sprintf(`---
apiVersion: ruralz/v1beta1
kind: Policy
metadata:
  name: device
spec:
  type: auth.api-key
  config: {header: x-device-key}
---
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: meter
spec:
  credentials:
    apiKeys:
      - name: first
        hash: "sha256:%x"
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: telemetry
spec:
  match: {topic: "meters/{meter}"}
  upstreams:
    - name: shop
`, sha256.Sum256([]byte(key))), "--set", "nodes.mqtt=true", "--set", "nodes.mqtts=true")
	c := container(t, node.spec, "ruralzd")
	ports := map[string]string{}
	for _, p := range get[*corev1.Service](t, m, release+"-nodes").Spec.Ports {
		ports[p.Name] = net.JoinHostPort(node.addr.String(), strconv.Itoa(int(targetPort(t, c, p.TargetPort))))
	}
	tcp := &net.Dialer{Timeout: limit}
	for name, dial := range map[string]func(ctx context.Context, network, addr string) (net.Conn, error){
		"mqtt": tcp.DialContext, "mqtts": (&tls.Dialer{NetDialer: tcp, Config: trust}).DialContext,
	} {
		conn, err := dial(t.Context(), "tcp", ports[name])
		if err != nil {
			t.Errorf("no connection to the port %s of the Service: %v", name, err)
			continue
		}
		d := devicetest.New(t, conn, packet.V5)
		equal(t, "the answer to a device on the port "+name, d.SignIn(devicetest.Secret(key)), "CONNACK 0x00")
		d.Publish(1, "meters/7", "21.5")
		equal(t, "the answer to its message", d.Hears(), "PUBACK 1 0x00")
		d.Leave()
	}
	node.stop()
}

// startNode runs a Node of the chart in file mode, with the chart's values
// args beside those of file-path, until it is ready. Its Bundle proxies every
// request to an Upstream of the test, and has the YAML of listeners beside the
// http listener and the YAML of more documents behind its own. startNode returns
// the pod, the rendered chart and what a client needs to trust the certificate
// of the Secret <release>-nodes-secrets.
func startNode(t *testing.T, v variant, bins binaries.Set, listeners, documents string, args ...string) (*podRun, manifest, *tls.Config) {
	t.Helper()
	k := newKubelet(t, v, map[string][]string{binaries.Ruralzd: {bins.Ruralzd}})
	upstream := k.upstream()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("localhost")
	if err != nil {
		t.Fatal(err)
	}
	const set = release + "-nodes"
	files := map[string]string{"tls.crt": string(leaf.ChainPEM), "tls.key": string(leaf.KeyPEM)}
	k.SetData(kubeapi.Secrets, set+"-secrets", files)
	k.SetData(kubeapi.Secrets, set+"-files", map[string]string{"bundle.yaml": nodeBundle(upstream.String(), listeners) + documents, "state-store-mac-key": randomKey(t)})
	admin := maps.Clone(files)
	admin["token"], admin["metrics-token"] = "operator-0123456789abcdef", "metrics-0123456789abcdef"
	k.SetData(kubeapi.Secrets, set+"-admin", admin)
	k.SetData(kubeapi.Secrets, set+"-env", map[string]string{"RURALZ_LOG_LEVEL": "debug"})
	m := k.install(chartDir, "file-path", args...)
	node := k.replica(get[*appsv1.StatefulSet](t, m, set), 0)
	ready(t, "the Node is ready", []*podRun{node})
	trust, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	trust.ServerName = "localhost"
	return node, m, trust
}

// upstream starts an Upstream beside the pods, which says what it was asked for,
// and returns its address.
func (k *kubelet) upstream() netip.AddrPort {
	k.t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(k.t.Context(), "tcp", netip.AddrPortFrom(k.at.pods.Addr(), 0).String())
	if err != nil {
		k.t.Fatal(err)
	}
	upstream := &http.Server{ReadHeaderTimeout: limit, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from "+r.URL.Path) //nolint:gosec // G705: no browser reads it.
	})}
	go func() { _ = upstream.Serve(ln) }()
	k.t.Cleanup(func() { _ = upstream.Close() })
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

// proxied sends a request through the Node at base, checks that the Upstream
// of kubelet.upstream answers it, and returns the response's version and header.
func proxied(t *testing.T, over http.RoundTripper, base string) (string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/shop", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: over, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "hello from /shop" {
		t.Errorf("a request through the Node at %s = %d %q, %v", base, resp.StatusCode, body, err)
	}
	return resp.Proto, resp.Header
}

// nodeBundle is a rendered Bundle that proxies every request to upstream on
// the port of the chart's Service, and has the YAML of listeners beside its
// http listener.
func nodeBundle(upstream, listeners string) string {
	return `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: web
      protocol: http
      port: 8080` + listeners + `
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: shop
spec:
  protocol: http
  endpoints:
    - address: "` + upstream + `"
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: shop
spec:
  match:
    path:
      prefix: /
  upstreams:
    - name: shop
`
}
