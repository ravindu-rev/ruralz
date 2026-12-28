// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The credential and the text of these tests, which appear in no output.
const (
	testKey = "sk-canary-4f1c"
	// testPrompt is four tokens of the estimator.
	testPrompt = "hello hello hello hello"
	// ownKey stands for credentials that hold testKey, in a variable of the
	// environment that is the provider's own, as a secret goes to one
	// destination alone.
	ownKey = "its own API key"
)

// lab is a set of AIProviders on loopback, whose certificates come from an
// authority that the commands of the test trust, and a Bundle that names
// them.
type lab struct {
	t   *testing.T
	ca  *pki.CA
	clk *clocktest.Fake
	// tls is the client configuration that trusts ca.
	tls *tls.Config
	// docs are the documents of the Bundle and candidates those of its
	// AIModel, in order.
	docs, candidates []string
	environ          []string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().Add(24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	trust, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &lab{
		t: t, ca: ca, clk: clocktest.New(epoch()), tls: trust,
		docs: []string{gatewayDoc},
	}
}

// serverTLS returns the configuration of a server of ca on 127.0.0.1, whose
// certificate change alters.
func (l *lab) serverTLS(change func(*pki.LeafOptions)) *tls.Config {
	l.t.Helper()
	o := pki.LeafOptions{
		CommonName: "127.0.0.1", IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, Server: true,
		NotBefore: l.ca.Cert.NotBefore, NotAfter: l.ca.Cert.NotAfter,
	}
	if change != nil {
		change(&o)
	}
	leaf, err := l.ca.Issue(o)
	if err != nil {
		l.t.Fatal(err)
	}
	c, err := leaf.ServerTLS(nil)
	if err != nil {
		l.t.Fatal(err)
	}
	return c
}

// mock starts the mock of a provider. Without credentials of its own its
// account takes testKey, and without a counter it counts six tokens in any
// text.
func (l *lab) mock(c mockai.Config) *mockai.Server {
	l.t.Helper()
	if c.TLS == nil {
		c.TLS = l.serverTLS(nil)
	}
	if c.Credentials.APIKey == "" && c.Credentials.Token == nil && c.Dialect != v1alpha1.AIDialectOllama {
		c.Credentials.APIKey = testKey
	}
	if c.Count == nil {
		c.Count = func(string) int64 { return 6 }
	}
	s, err := mockai.Start(l.t.Context(), c)
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = s.Close() })
	return s
}

// serve starts a server of the test's own over TLS and returns its URL.
func (l *lab) serve(h http.HandlerFunc) string {
	l.t.Helper()
	s := httptest.NewUnstartedServer(h)
	s.TLS = l.serverTLS(nil)
	s.StartTLS()
	l.t.Cleanup(s.Close)
	return s.URL
}

// provider adds the AIProvider name of dialect at base to the Bundle, with
// credentials, ownKey or YAML, unless they are "", and a candidate for each
// of models.
func (l *lab) provider(name string, dialect v1alpha1.AIDialect, base, credentials string, models ...string) {
	if credentials == ownKey {
		env := "RURALZ_SECRET_" + strings.ToUpper(name)
		l.environ = append(l.environ, env+"="+testKey)
		credentials = "{apiKey: {secretRef: {provider: env, name: " + env + "}}}"
	}
	spec := fmt.Sprintf("  dialect: %s\n", dialect)
	if base != "" {
		spec += fmt.Sprintf("  baseUrl: %q\n", base)
	}
	if credentials != "" {
		spec += "  credentials: " + credentials + "\n"
	}
	l.docs = append(l.docs, "apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata: {name: "+name+"}\nspec:\n"+spec)
	for _, m := range models {
		l.candidates = append(l.candidates, fmt.Sprintf("    - {name: c%d, provider: %s, model: %q}\n", len(l.candidates), name, m))
	}
}

// bundle writes the Bundle and returns its directory.
func (l *lab) bundle() string {
	l.t.Helper()
	ds := l.docs
	if len(l.candidates) > 0 {
		ds = append(ds[:len(ds):len(ds)], "apiVersion: ruralz/v1alpha1\nkind: AIModel\nmetadata: {name: chat}\nspec:\n  strategy: fallback\n  candidates:\n"+
			strings.Join(l.candidates, ""))
	}
	return writeBundle(l.t, map[string]string{"ruralz.yaml": docs(ds...)})
}

// options are those of a command that trusts the servers of l and reads its
// clock.
func (l *lab) options() Options { return Options{Clock: l.clk, TLS: l.tls} }

// calibrate runs ruralz ai calibrate over the Bundle with testPrompt as the
// text and args, and fails the test when any output holds the credential or
// the text.
func (l *lab) calibrate(args ...string) result {
	l.t.Helper()
	return l.run(append([]string{l.bundle(), "--prompts", writeFile(l.t, "prompts.txt", testPrompt)}, args...)...)
}

// run runs ruralz ai calibrate with args alone.
func (l *lab) run(args ...string) result {
	l.t.Helper()
	r := runWith(l.t, l.options(), l.environ, append([]string{"ai", "calibrate"}, args...)...)
	for _, private := range []string{testKey, testPrompt} {
		if strings.Contains(r.stdout+r.stderr, private) {
			l.t.Errorf("the output holds %q:\n%s%s", private, r.stdout, r.stderr)
		}
	}
	return r
}

// running is a command that runs beside the test.
type running struct {
	t              *testing.T
	stdout, stderr bytes.Buffer
	code           chan int
}

// start runs ruralz ai calibrate under ctx beside the test, as calibrate does.
func (l *lab) start(ctx context.Context, args ...string) *running {
	l.t.Helper()
	p, err := sharedPipeline()
	if err != nil {
		l.t.Fatal(err)
	}
	o := l.options()
	o.Pipeline = p
	args = append([]string{"ai", "calibrate", l.bundle(), "--prompts", writeFile(l.t, "prompts.txt", testPrompt)}, args...)
	r := &running{t: l.t, code: make(chan int, 1)}
	sio := command.NewIO(&r.stdout, &r.stderr, l.environ, epoch, "linux")
	go func() {
		r.code <- command.Execute(ctx, sio, "ruralz", command.Serve(Specs(o), milestone.Preview()), args)
	}()
	return r
}

// wait returns the result of the command once it has ended.
func (r *running) wait() result {
	r.t.Helper()
	select {
	case code := <-r.code:
		return result{code: code, stdout: r.stdout.String(), stderr: r.stderr.String()}
	case <-r.t.Context().Done():
		r.t.Fatal("the command did not end")
		return result{}
	}
}

// ratioDoc is the document that calibrate prints for the ratio of one model
// of an AIProvider.
func ratioDoc(provider, model, ratio string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata:\n  name: " + provider +
		"\nspec:\n  tokenEstimate:\n    models:\n      - model: " + model + "\n        ratio: \"" + ratio + "\"\n"
}
