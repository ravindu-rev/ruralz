// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package artifact

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// The registry and repository every artifact of relayRig names. Nothing
// listens there: a Control-mode Node never dials a registry.
const (
	origin     = "registry.example.com:5000"
	originRepo = "acme/plugins"
)

// relayRig is a Ruralz Control whose relay serves the artifacts pushed to
// its content, and one Node's way to it.
type relayRig struct {
	control  *mockcontrol.Server
	relay    *mockcontrol.Relay
	registry *ociregistry.Server
	content  *signing.Repository
	node     string
	clk      *clocktest.Fake
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	r := &relayRig{clk: clocktest.New(created), node: ulid.ULID{5: 7}.String(), registry: ociregistry.Start(t, ociregistry.Options{})}
	name, err := relayref.Repository(origin, originRepo)
	if err != nil {
		t.Fatal(err)
	}
	at := signing.Reference{Registry: r.registry.Host(), Repository: name}
	if r.content, err = signing.NewRepository(at, signing.RegistryOptions{RootCAs: r.registry.RootCAs()}); err != nil {
		t.Fatal(err)
	}
	r.control = mockcontrol.Serve(t, mockcontrol.NewAuthority(t, r.clk, "prod-eu", "prod"))
	r.relay = r.control.Relay(r.registry)
	return r
}

// client returns a Node's client with cert, nil for a Node without one.
func (r *relayRig) client(t *testing.T, cert *tls.Certificate) *controlstream.Client {
	t.Helper()
	o := controlstream.ClientOptions{
		Address: r.control.Address, Clock: r.clk,
		ServerCAs: func() []string { return []string{r.control.ServerCA().Fingerprint()} },
	}
	if cert != nil {
		o.Certificate = func() (*tls.Certificate, error) { return cert, nil }
	}
	c, err := controlstream.NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// store returns a store over dir that pulls through the relay.
func (r *relayRig) store(t *testing.T, dir string, v *signing.SigstoreVerifier, edit ...func(*Config)) *Store {
	t.Helper()
	cfg := Config{
		DataDir: dir, Verifier: v, Registry: signing.RegistryOptions{UserAgent: "ruralzd/test", Clock: r.clk},
		Relay: &Relay{Address: func() string { return r.control.Address }, Transport: r.client(t, r.control.Certificate(t, r.node)).Transport},
	}
	for _, e := range edit {
		e(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// plugin pushes bin as a Plugin artifact signed by k, unsigned when nil,
// and returns its reference at its own registry and its digest.
func (r *relayRig) plugin(t *testing.T, bin string, k *signingtest.Key) (string, revision.Digest) {
	t.Helper()
	md := pluginartifact.Push(t.Context(), t, r.content, []byte(bin), pluginartifact.Options{Sign: k})
	return origin + "/" + originRepo + ":1.0.0@" + md.Digest.String(), md.Digest
}

// TestRelayFetch covers a Control-mode pull: the manifest, the signature's
// referrers and the layers all come through Ruralz Control's relay, by
// digest, under the artifact's own registry and repository, over the Node's
// client certificate; the artifact is verified and cached as a registry
// pull is, and read from the cache while the relay is down.
func TestRelayFetch(t *testing.T) {
	r := newRelayRig(t)
	k := signingtest.NewKey(t)
	ref, d := r.plugin(t, "guest", k)
	dir := t.TempDir()
	s := r.store(t, dir, verifier(t, k))
	got, err := s.Plugins().Fetch(t.Context(), ref, d)
	if err != nil || string(got) != "guest" {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	kinds := map[string]bool{}
	for _, p := range r.relay.Pulls() {
		kinds[p.Kind] = true
		if p.Node != r.node || p.Registry != origin || p.Repository != originRepo || p.UserAgent != "ruralzd/test" {
			t.Errorf("pull %+v, want the Node's own for %s/%s", p, origin, originRepo)
		}
	}
	if !kinds["manifests"] || !kinds["referrers"] || !kinds["blobs"] {
		t.Errorf("pulled %v, want manifests, referrers and blobs", kinds)
	}
	r.control.Down()
	if got, err := r.store(t, dir, verifier(t, k)).Plugins().Fetch(t.Context(), ref, d); err != nil || string(got) != "guest" {
		t.Errorf("a restarted Node's Fetch while Ruralz Control is down = %q, %v, want the cached artifact", got, err)
	}
	r.control.Up()

	// The next pull dials anew.
	n := len(r.relay.Pulls())
	other, od := r.plugin(t, "other", k)
	if _, err := s.Plugins().Fetch(t.Context(), other, od); err != nil {
		t.Fatalf("Fetch after the outage = %v", err)
	}
	if len(r.relay.Pulls()) == n {
		t.Error("another artifact was not pulled")
	}
}

// TestRelayRefusals covers what a relay cannot make a Node trust: content
// of another digest, an unsigned artifact and one signed by a key the
// policy does not hold are deterministic, with the codes of a registry
// pull; a relay that does not answer, does not hold the artifact or does
// not know the Node carries no code, so the activation is transient.
func TestRelayRefusals(t *testing.T) {
	r := newRelayRig(t)
	k := signingtest.NewKey(t)
	good, gd := r.plugin(t, "guest", k)
	unsigned, ud := r.plugin(t, "unsigned", nil)
	foreign, fd := r.plugin(t, "foreign", signingtest.NewKey(t))
	stranger, err := controlstream.NewClient(controlstream.ClientOptions{
		Address: r.control.Address, Clock: r.clk, ServerCAs: func() []string { return []string{"sha256:" + strings.Repeat("0", 64)} },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		transport func() *http.Transport // nil is the Node's own
		ref       string
		d         revision.Digest
		code      string // "" is a transient failure
	}{
		{name: "unsigned", ref: unsigned, d: ud, code: hub.CodePluginSignature},
		{name: "signed by another key", ref: foreign, d: fd, code: hub.CodePluginSignature},
		{name: "a registry the mapping does not cover", ref: "registry_x/acme/plugins@" + gd.String(), d: gd, code: hub.CodePluginArtifact},
		{name: "an artifact the relay does not hold", ref: origin + "/acme/other@" + gd.String(), d: gd},
		{name: "a Node without a certificate", ref: good, d: gd, transport: r.client(t, nil).Transport},
		{name: "a server of another CA", ref: good, d: gd, transport: stranger.Transport},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := r.store(t, t.TempDir(), verifier(t, k), func(c *Config) {
				if tt.transport != nil {
					c.Relay.Transport = tt.transport
				}
			})
			_, err := s.Plugins().Fetch(t.Context(), tt.ref, tt.d)
			if err == nil {
				t.Fatal("Fetch passed")
			}
			if code, _ := errcode.CodeOf(err); code != tt.code {
				t.Errorf("Fetch = %v, want code %q", err, tt.code)
			}
			if tt.code == "" && !strings.Contains(err.Error(), "relay") {
				t.Errorf("Fetch = %v, want the relay named", err)
			}
		})
	}
	r.relay.SetDown(true)
	if _, err := r.store(t, t.TempDir(), verifier(t, k)).Plugins().Fetch(t.Context(), good, gd); err == nil || !errors.Is(err, signing.ErrUnavailable) {
		t.Errorf("Fetch with the relay down = %v, want ErrUnavailable", err)
	}
}

// TestRelayTamper: content the relay changed fails its digest check.
func TestRelayTamper(t *testing.T) {
	r := newRelayRig(t)
	k := signingtest.NewKey(t)
	ref, d := r.plugin(t, "guest", k)
	r.registry.Tamper(revision.Sum([]byte("guest")).String(), []byte("evil!"))
	_, err := r.store(t, t.TempDir(), verifier(t, k)).Plugins().Fetch(t.Context(), ref, d)
	if code, _ := errcode.CodeOf(err); code != hub.CodePluginArtifact {
		t.Errorf("Fetch of a changed layer = %v, want RZ-CFG-028", err)
	}
	r.registry.Tamper(d.String(), []byte(`{"schemaVersion":2}`))
	_, err = r.store(t, t.TempDir(), verifier(t, k)).Plugins().Fetch(t.Context(), ref, d)
	if code, _ := errcode.CodeOf(err); code != hub.CodePluginArtifact {
		t.Errorf("Fetch of a changed manifest = %v, want RZ-CFG-028", err)
	}
}

// TestTrustChanges covers a Plugin trust policy that changes while the
// Node runs: a Plugin already loaded is verified once per policy; one the
// new policy does not trust is refused with RZ-CFG-033, cached or not; one
// of mode off trusts what enforce refused, and enforce again pulls it anew
// instead of trusting what off cached; and a policy the Node cannot use
// refuses every artifact with its cause.
func TestTrustChanges(t *testing.T) {
	r := newRelayRig(t)
	k, successor := signingtest.NewKey(t), signingtest.NewKey(t)
	ref, d := r.plugin(t, "guest", k)
	unsigned, ud := r.plugin(t, "unsigned", nil)
	s := r.store(t, t.TempDir(), verifier(t, k))
	src := s.Plugins()
	if _, err := src.Fetch(t.Context(), ref, d); err != nil {
		t.Fatal(err)
	}
	n := len(r.relay.Pulls())
	if err := src.Trusted(t.Context(), ref, d); err != nil || len(r.relay.Pulls()) != n {
		t.Errorf("Trusted under the policy it passed = %v after %d pulls, want none", err, len(r.relay.Pulls())-n)
	}

	s.SetVerifier(verifier(t, successor))
	err := src.Trusted(t.Context(), ref, d)
	if code, _ := errcode.CodeOf(err); code != hub.CodePluginSignature {
		t.Errorf("Trusted under a policy that dropped the publisher = %v, want RZ-CFG-033", err)
	}
	s.SetVerifier(verifier(t, k))
	r.relay.SetDown(true)
	if err := src.Trusted(t.Context(), ref, d); err != nil {
		t.Errorf("Trusted under a policy that trusts the publisher again = %v, want the cached signature to pass", err)
	}
	r.relay.SetDown(false)

	s.SetVerifier(nil)
	if _, err := src.Fetch(t.Context(), unsigned, ud); err != nil {
		t.Errorf("Fetch under mode off = %v", err)
	}
	s.SetVerifier(verifier(t, k))
	err = src.Trusted(t.Context(), unsigned, ud)
	if code, _ := errcode.CodeOf(err); code != hub.CodePluginSignature {
		t.Errorf("Trusted of an artifact mode off let in = %v, want RZ-CFG-033", err)
	}

	cause := errors.New("pluginTrustPolicy holds an unknown member")
	s.Distrust(cause)
	if err := src.Trusted(t.Context(), ref, d); !errors.Is(err, cause) {
		t.Errorf("Trusted without a usable policy = %v, want its cause", err)
	} else if code, _ := errcode.CodeOf(err); code != hub.CodePluginSignature {
		t.Errorf("Trusted without a usable policy = %v, want RZ-CFG-033", err)
	}
	if _, err := s.Fetch(t.Context(), ref); !errors.Is(err, cause) {
		t.Errorf("a policy artifact's Fetch without a usable policy = %v, want its cause", err)
	} else if code, _ := errcode.CodeOf(err); code != hub.CodeEngineArtifact || !hub.SignatureFailed(err) {
		t.Errorf("a policy artifact's Fetch without a usable policy = %v, want RZ-CFG-054, as a failed signature", err)
	}
	s.SetVerifier(verifier(t, k))
	if err := src.Trusted(t.Context(), ref, d); err != nil {
		t.Errorf("Trusted once a usable policy is back = %v", err)
	}
}

// TestRetainKept: the artifacts of the Revisions a restart boots stay
// beside the active Revision's, so a Last-Known-Good older than the active
// Revision boots while Ruralz Control is down.
func TestRetainKept(t *testing.T) {
	r := newRelayRig(t)
	k := signingtest.NewKey(t)
	good, gd := r.plugin(t, "good", k)
	canary, cd := r.plugin(t, "canary", k)
	old, od := r.plugin(t, "old", k)
	kept := []string{good}
	s := r.store(t, t.TempDir(), verifier(t, k), func(c *Config) { c.Kept = func() []string { return kept } })
	src := s.Plugins()
	for ref, d := range map[string]revision.Digest{good: gd, canary: cd, old: od} {
		if _, err := src.Fetch(t.Context(), ref, d); err != nil {
			t.Fatal(err)
		}
	}
	refs := []string{canary}
	s.Retain(context.Background(), refs)
	if !slices.Equal(refs, []string{canary}) {
		t.Errorf("Retain changed its caller's references to %v", refs)
	}
	r.control.Down()
	for name, tt := range map[string]struct {
		ref  string
		d    revision.Digest
		held bool
	}{
		"the active Revision's":  {canary, cd, true},
		"Last-Known-Good's":      {good, gd, true},
		"a retired Revision's":   {old, od, false},
		"a retired one, renamed": {strings.Replace(old, ":1.0.0", ":2.0.0", 1), od, false},
	} {
		if _, err := src.Fetch(t.Context(), tt.ref, tt.d); (err == nil) != tt.held {
			t.Errorf("%s artifact after Retain: Fetch = %v, want it held: %v", name, err, tt.held)
		}
	}
}

// TestNewRefusesRelay: a relay without its address or transport is a
// configuration error.
func TestNewRefusesRelay(t *testing.T) {
	for name, relay := range map[string]*Relay{
		"no address":   {Transport: func() *http.Transport { return &http.Transport{} }},
		"no transport": {Address: func() string { return "control.example:8091" }},
	} {
		if _, err := New(Config{DataDir: t.TempDir(), Relay: relay}); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: New = %v, want ErrConfig", name, err)
		}
	}
}

// TestPassedIsBounded: the digests remembered as passed never pass their
// bound, and Retain forgets those it drops.
func TestPassedIsBounded(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cur := s.trust.Load()
	for i := range maxPassed + 10 {
		s.pass(revision.Sum([]byte(time.Duration(i).String())), cur)
	}
	if n := len(s.passed); n > maxPassed || n == 0 {
		t.Errorf("%d digests remembered, want at most %d", n, maxPassed)
	}
	s.Retain(context.Background(), nil)
	if n := len(s.passed); n != 0 {
		t.Errorf("%d digests remembered after Retain dropped them", n)
	}
}
