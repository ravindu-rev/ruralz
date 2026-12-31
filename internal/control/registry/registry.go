// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package registry is Ruralz Control's client of the OCI registries that
// registries[] of its process configuration lists
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration" and "Building and recording a Revision"). It dials no
// other host but those an entry names in redirectHosts[], and those only for
// the redirects of that registry, and sends a registry only the credentials
// of that registry's own entry, a redirect none. The builder's online checks
// fetch Plugin and policy artifacts through it, and the Plugin pull relay
// opens its repositories with it.
package registry

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// ErrNotAllowed reports a registry that registries[] does not list.
var ErrNotAllowed = errors.New("the registry is not in registries[] of the process configuration")

// Options configure a Client.
type Options struct {
	// Registries returns registries[] of the process configuration in
	// force. The client reads it for every repository it opens, so a
	// reload applies to the next one.
	Registries func() []config.Registry
	// TrustPolicy returns the Plugin trust policy Nodes verify under, in
	// the form signing.ParsePluginTrustPolicy reads. The client reads it
	// for every artifact it fetches.
	TrustPolicy func() ([]byte, error)
	// RootCAs verify registry certificates; nil uses the system roots,
	// which SSL_CERT_FILE and SSL_CERT_DIR extend on Linux and replace on
	// macOS.
	RootCAs *x509.CertPool
	// Proxy picks a proxy per request; nil connects directly.
	Proxy func(*http.Request) (*url.URL, error)
	// Clock arms the fetch deadlines; nil means clock.Real().
	Clock clock.Clock
}

// remembered is how many artifacts a Client knows the signatures of, more
// than a Bundle names.
const remembered = 10_000

// Client opens repositories of the allowlisted registries. It is safe for
// concurrent use.
type Client struct {
	o Options

	mu sync.Mutex
	// signatures are what the last fetch of each artifact found, and order
	// names the artifacts, the longest remembered first.
	signatures map[string]Signatures
	order      []string
}

// Signatures is what a fetch of an artifact found of its signatures.
type Signatures struct {
	// Signers names who made each signature that verified: "<issuer>
	// <subject>" for a keyless one, "key sha256:<64 hex>" for a key.
	Signers []string
	// Unverified is why none verified under mode warn, empty otherwise.
	Unverified string
}

// New returns a client over o.
func New(o Options) *Client { return &Client{o: o, signatures: map[string]Signatures{}} }

// Signatures returns what the last fetch of an artifact found of its
// signatures, false when none was made or the trust policy checked none. The
// artifact is REGISTRY/REPOSITORY@sha256:<64 hex>, the registry in lower
// case.
func (c *Client) Signatures(artifact string) (Signatures, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.signatures[artifact]
	return s, ok
}

// remember keeps what a fetch found of an artifact's signatures, nil for a
// trust policy that checks none.
func (c *Client) remember(r signing.Reference, s *Signatures) {
	artifact := strings.ToLower(r.Registry) + "/" + r.Repository + "@" + r.Digest.String()
	c.mu.Lock()
	defer c.mu.Unlock()
	_, known := c.signatures[artifact]
	switch {
	case s == nil:
		if known {
			delete(c.signatures, artifact)
			c.order = slices.DeleteFunc(c.order, func(a string) bool { return a == artifact })
		}
		return
	case !known:
		if len(c.order) == remembered {
			delete(c.signatures, c.order[0])
			c.order = slices.Delete(c.order, 0, 1)
		}
		c.order = append(c.order, artifact)
	}
	c.signatures[artifact] = *s
}

// Repository returns the repository of a registry that registries[] lists,
// its host matched without regard to case and its port included, and an
// error matching ErrNotAllowed for any other. The repository refuses every
// redirect to a host that the entry's redirectHosts[] does not name, and
// every other request to a host registries[] does not list: a registry whose
// token service runs on another host needs that host listed too. The
// credentials are those the entry's credentialsFile holds for this registry;
// an entry without one pulls anonymously.
func (c *Client) Repository(registry, repository string) (*signing.Repository, error) {
	entries := c.o.Registries()
	e, ok := entry(entries, registry)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotAllowed, registry)
	}
	var creds *signing.Credentials
	if e.CredentialsFile != "" {
		var err error
		if creds, err = signing.ReadCredentialFile(e.CredentialsFile); err != nil {
			return nil, fmt.Errorf("the credentials of registry %s: %w", e.Host, err)
		}
	}
	return signing.NewRepository(signing.Reference{Registry: strings.ToLower(registry), Repository: repository}, signing.RegistryOptions{
		Credentials: creds, RootCAs: c.o.RootCAs, Proxy: c.o.Proxy,
		AllowRedirect: func(hostport string) error { return redirect(e, hostport) },
		AllowHost:     func(hostport string) bool { _, ok := entry(entries, hostport); return ok },
		UserAgent:     "ruralz-control/" + buildinfo.Get().Version, Clock: c.o.Clock,
	})
}

// redirect returns why the registry of an entry may not redirect a download
// to host, nil when redirectHosts[] names it. The address of a redirect may
// spell the port of https out, which the setting may leave out.
func redirect(e config.Registry, host string) error {
	plain := func(h string) string { return strings.TrimSuffix(strings.ToLower(h), ":443") }
	if slices.ContainsFunc(e.RedirectHosts, func(h string) bool { return plain(h) == plain(host) }) {
		return nil
	}
	return fmt.Errorf("redirectHosts[] of registries[] entry %s does not name it", e.Host)
}

// entry returns the entry of registries[] that lists host.
func entry(entries []config.Registry, host string) (config.Registry, bool) {
	for _, e := range entries {
		if strings.EqualFold(e.Host, host) {
			return e, true
		}
	}
	return config.Registry{}, false
}

// verifier returns the verifier of the Plugin trust policy in force, nil
// under mode off.
func (c *Client) verifier() (*signing.SigstoreVerifier, error) {
	raw, err := c.o.TrustPolicy()
	if err != nil {
		return nil, fmt.Errorf("the Plugin trust policy: %w", err)
	}
	p, err := signing.ParsePluginTrustPolicy(raw)
	if err != nil {
		return nil, err
	}
	if p.Mode == signing.ModeOff {
		return nil, nil
	}
	return signing.NewSigstoreVerifier(p)
}

// pull fetches the artifact ref names by digest, within the 64 MiB and 30 s
// fetch limits, checked and verified as o and the Plugin trust policy say.
// A reference of another form, or one not pinned by digest, carries o.Code.
func (c *Client) pull(ctx context.Context, ref string, o signing.ArtifactOptions) (*signing.PulledArtifact, error) {
	r, err := signing.ParseReference(ref)
	if err != nil {
		return nil, errcode.Wrap(o.Code, err)
	}
	if r.Digest.IsZero() {
		return nil, errcode.Wrap(o.Code, fmt.Errorf("%s is not pinned by digest", ref))
	}
	repo, err := c.Repository(r.Registry, r.Repository)
	if err != nil {
		return nil, errcode.Wrap(o.Code, err)
	}
	if o.Verifier, err = c.verifier(); err != nil {
		return nil, errcode.Wrap(o.Code, err)
	}
	pulled, err := signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest}, o)
	if err != nil {
		return nil, err
	}
	var found *Signatures
	if o.Verifier != nil {
		found = &Signatures{}
		for _, s := range pulled.Signatures {
			if !slices.Contains(found.Signers, s.Signer) {
				found.Signers = append(found.Signers, s.Signer)
			}
		}
		if pulled.Unverified != nil {
			found.Unverified = pulled.Unverified.Error()
		}
	}
	c.remember(r, found)
	return pulled, nil
}

// Policies returns the online stage's fetches of OCI policy artifacts,
// verified under the Plugin trust policy.
func (c *Client) Policies() hub.PolicyArtifacts { return policies{c} }

// Plugins returns the online stage's fetches of Plugin artifacts, verified
// under the Plugin trust policy.
func (c *Client) Plugins() hub.PluginArtifacts { return plugins{c} }

// Pinned returns the online stage's fetches of pinned images, verified under
// the Plugin trust policy.
func (c *Client) Pinned() hub.PinnedImages { return pinnedImages{c} }

// policies fetches policy artifacts through a Client.
type policies struct{ c *Client }

// Fetch returns the layers of the policy artifact ref names. A registry
// outside registries[] and every deterministic failure of the pull are
// RZ-CFG-054.
func (p policies) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	pulled, err := p.c.pull(ctx, ref, signing.ArtifactOptions{
		ArtifactLayout: signing.ArtifactLayout{ArtifactType: hub.ArtifactTypePolicy}, Code: hub.CodeEngineArtifact,
	})
	if err != nil {
		return nil, err
	}
	out := make([]hub.PolicyLayer, len(pulled.Layers))
	for i, l := range pulled.Layers {
		out[i] = hub.PolicyLayer{MediaType: l.MediaType, Title: l.Title, Data: l.Data}
	}
	return out, nil
}

// plugins fetches Plugin artifacts through a Client.
type plugins struct{ c *Client }

// Fetch returns the guest binary of the Plugin artifact image names, as a
// Node pulls it: a registry outside registries[], an image not pinned by
// digest, a layout of another kind or content of another digest is
// RZ-CFG-028, a signature that does not pass RZ-CFG-033, and a binary past
// hub.MaxPluginBytes RZ-CFG-048, refused before it is fetched.
func (p plugins) Fetch(ctx context.Context, image string) ([]byte, error) {
	pulled, err := p.c.pull(ctx, image, signing.ArtifactOptions{
		ArtifactLayout: signing.ArtifactLayout{
			ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig,
			LayerMediaType: hub.MediaTypeWasm, Layers: 1,
		},
		Code: hub.CodePluginArtifact, SignatureCode: hub.CodePluginSignature, SizeCode: hub.CodePluginStructure,
		MaxBytes: hub.MaxPluginBytes,
	})
	if err != nil {
		return nil, err
	}
	return pulled.Layers[0].Data, nil
}

// pinnedImages fetches pinned images through a Client.
type pinnedImages struct{ c *Client }

// Fetch returns the content of the image that a Bundle pins, as a Node pulls
// it: a registry outside registries[], another layout and a signature that
// does not pass are RZ-CFG-063, more than limit bytes RZ-CFG-001, refused
// before they are fetched, and bytes of another digest RZ-CFG-027.
func (p pinnedImages) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	pulled, err := p.c.pull(ctx, image, signing.PinnedImageOptions(nil, limit))
	if err != nil {
		return nil, err
	}
	return pulled.Layers[0].Data, nil
}
