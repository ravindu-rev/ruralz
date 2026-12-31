// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ociclient is the CLI's access to OCI registries
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail"): the
// --registry-auth-file flag, whose file in the container credential file
// format replaces the standard one (config.json under DOCKER_CONFIG, else
// under ~/.docker, through the credential helpers it names); the
// --trust-policy-file flag, a file in the RURALZ_TRUST_POLICY_FILE form
// that defaults to that setting; and the fetches of Plugin artifacts,
// policy artifacts and pinned images that the online stage of ruralz bundle
// build, ruralz bundle push --oci and ruralz bundle validate --online runs,
// verified under that file's plugins policy, which trusts nothing without
// the file; its mode warn lets an artifact whose signature does not pass
// through, as on a Node. It also
// holds what ruralz plugin push and ruralz bundle push --oci share: the
// --key and --signing-config flags (SigningFlags) and the signed upload
// (Publisher).
// Each credential goes only to the registry host it is keyed by, and every
// registry connection goes through the proxy variables.
package ociclient

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// EnvTrustPolicyFile is the setting --trust-policy-file defaults to.
const EnvTrustPolicyFile = "RURALZ_TRUST_POLICY_FILE"

// Flags are the registry flags of one command.
type Flags struct {
	authFile  string
	trustFile string
}

// Bind binds --registry-auth-file and --trust-policy-file.
func (fl *Flags) Bind(f *command.Flags) {
	f.String(&fl.authFile, "registry-auth-file", "PATH", "",
		"Registry credentials in the container credential file format, in place of the standard file", command.CompleteFile)
	f.String(&fl.trustFile, "trust-policy-file", "PATH", "",
		"Trust policy file in the RURALZ_TRUST_POLICY_FILE form (default RURALZ_TRUST_POLICY_FILE)", command.CompleteFile)
}

// Env reads the process environment and the home directory; nil fields
// read the process's own.
type Env struct {
	LookupEnv func(string) (string, bool)
	Home      func() (string, error)
}

// lookup returns the configured environment reader, or os.LookupEnv.
func (e Env) lookup() func(string) (string, bool) {
	if e.LookupEnv == nil {
		return os.LookupEnv
	}
	return e.LookupEnv
}

// home returns the configured home directory, or the user's.
func (e Env) home() func() (string, error) {
	if e.Home == nil {
		return os.UserHomeDir
	}
	return e.Home
}

// Fetchers are the online stage's artifact fetches.
type Fetchers struct {
	// Policies fetches the policy artifacts of authz.opa and authz.cedar.
	Policies hub.PolicyArtifacts
	// Plugins fetches Plugin artifacts.
	Plugins hub.PluginArtifacts
	// Pinned fetches the images that hold pinned content.
	Pinned hub.PinnedImages
}

// Fetchers returns the online stage's artifact fetches over connections as
// base says: the credentials of --registry-auth-file, else of the standard
// file, and the plugins policy of --trust-policy-file, else of
// RURALZ_TRUST_POLICY_FILE. A missing
// --registry-auth-file, a credential or trust policy file that cannot be
// read, and a trust policy that does not compile exit 2; a missing
// standard credential file means anonymous pulls.
func (fl *Flags) Fetchers(ctx context.Context, env Env, base signing.RegistryOptions) (Fetchers, error) {
	creds, err := fl.Credentials(env)
	if err != nil {
		return Fetchers{}, err
	}
	policy, path, err := fl.PluginsPolicy(ctx, env)
	if err != nil {
		return Fetchers{}, err
	}
	var v *signing.SigstoreVerifier
	if policy.Mode != signing.ModeOff {
		if v, err = signing.NewSigstoreVerifier(policy); err != nil {
			return Fetchers{}, command.NoResultf("trust policy %s: %w", path, err)
		}
	}
	f := &fetcher{verifier: v, opts: RegistryOptions(base, creds)}
	return Fetchers{Policies: f, Plugins: pluginFetcher{f}, Pinned: pinnedFetcher{f}}, nil
}

// RegistryOptions returns the options of the CLI's registry connections:
// base with creds and the CLI's user agent, through the proxy variables
// unless base names a proxy function.
func RegistryOptions(base signing.RegistryOptions, creds *signing.Credentials) signing.RegistryOptions {
	base.Credentials, base.UserAgent = creds, "ruralz/"+buildinfo.Get().Version
	if base.Proxy == nil {
		base.Proxy = http.ProxyFromEnvironment
	}
	return base
}

// Credentials returns the registry credentials of --registry-auth-file,
// else of the standard credential file, none when it is missing. A missing
// --registry-auth-file and a file that cannot be read exit 2.
func (fl *Flags) Credentials(env Env) (*signing.Credentials, error) {
	var creds *signing.Credentials
	var err error
	if fl.authFile != "" {
		creds, err = signing.ReadCredentialFile(fl.authFile)
	} else {
		creds, err = signing.ReadDefaultCredentials(env.lookup(), env.home())
	}
	if err != nil {
		return nil, command.NoResultf("registry credentials: %w", err)
	}
	return creds, nil
}

// PluginsPolicy returns the plugins policy of the trust policy file
// (trustPolicy) with the file's path.
func (fl *Flags) PluginsPolicy(ctx context.Context, env Env) (signing.Policy, string, error) {
	tp, path, err := fl.trustPolicy(ctx, env)
	return tp.Plugins, path, err
}

// RevisionsPolicy returns the revisions policy of the trust policy file
// (trustPolicy), which OCI Revisions verify under, with the file's path.
func (fl *Flags) RevisionsPolicy(ctx context.Context, env Env) (signing.Policy, string, error) {
	tp, path, err := fl.trustPolicy(ctx, env)
	return tp.Revisions, path, err
}

// trustPolicy reads the trust policy file --trust-policy-file names, else
// RURALZ_TRUST_POLICY_FILE, and returns it with its path; without either,
// both policies trust nothing under enforce, and the path is "". A file
// that cannot be read or decoded exits 2.
func (fl *Flags) trustPolicy(ctx context.Context, env Env) (signing.TrustPolicyFile, string, error) {
	path := fl.trustFile
	if path == "" {
		path, _ = env.lookup()(EnvTrustPolicyFile)
	}
	if path == "" {
		return signing.TrustPolicyFile{}, "", nil
	}
	tp, err := signing.LoadTrustPolicyFile(ctx, path)
	if err != nil {
		return signing.TrustPolicyFile{}, path, command.NoResultf("trust policy: %w", err)
	}
	return *tp, path, nil
}

// PushVerifier returns the verifier a push checks its signature with
// before it uploads anything: that of policy, the member policy of the
// trust policy file at path, checking signatures whatever the policy's
// mode. A policy that trusts nothing exits 2, since it can verify none.
func PushVerifier(policy signing.Policy, member, path string) (*signing.SigstoreVerifier, error) {
	if policy.Empty() {
		return nil, command.NoResultf("no trust policy can verify the signature: name a %s policy with --trust-policy-file or %s", member, EnvTrustPolicyFile)
	}
	policy.Mode = signing.ModeEnforce
	v, err := signing.NewSigstoreVerifier(policy)
	if err != nil {
		return nil, command.NoResultf("trust policy %s: %w", path, err)
	}
	return v, nil
}

// fetcher pulls artifacts by digest, without a cache: each CLI run fetches
// what it checks.
type fetcher struct {
	verifier *signing.SigstoreVerifier
	opts     signing.RegistryOptions
}

// pull fetches the artifact that ref names as o says, under the fetcher's
// verifier (signing.PullArtifact). A reference that does not parse or is not
// pinned by digest is o.Code, as every deterministic failure of the pull is
// one of o's codes.
func (f *fetcher) pull(ctx context.Context, ref string, o signing.ArtifactOptions) (*signing.PulledArtifact, error) {
	r, err := signing.ParseReference(ref)
	if err != nil {
		return nil, errcode.Wrap(o.Code, err)
	}
	if r.Digest.IsZero() {
		return nil, errcode.Wrap(o.Code, fmt.Errorf("%s is not pinned by digest", ref))
	}
	repo, err := signing.NewRepository(r, f.opts)
	if err != nil {
		return nil, errcode.Wrap(o.Code, err)
	}
	o.Verifier = f.verifier
	return signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest}, o)
}

var _ hub.PolicyArtifacts = (*fetcher)(nil)

// Fetch returns the layers of the policy artifact ref names. A reference
// that is not pinned by digest, and every deterministic failure of the pull,
// is RZ-CFG-054.
func (f *fetcher) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	pulled, err := f.pull(ctx, ref, signing.ArtifactOptions{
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

// pluginFetcher pulls Plugin artifacts by digest through a fetcher.
type pluginFetcher struct{ f *fetcher }

var _ hub.PluginArtifacts = pluginFetcher{}

// Fetch returns the guest binary of the Plugin artifact image names, as a
// Node pulls it: an image not pinned by digest, a layout of another kind or
// content of another digest is RZ-CFG-028, a signature that does not pass
// RZ-CFG-033, and a binary past hub.MaxPluginBytes RZ-CFG-048, refused before
// it is fetched.
func (p pluginFetcher) Fetch(ctx context.Context, image string) ([]byte, error) {
	pulled, err := p.f.pull(ctx, image, signing.ArtifactOptions{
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

// pinnedFetcher pulls pinned images by digest through a fetcher.
type pinnedFetcher struct{ f *fetcher }

var _ hub.PinnedImages = pinnedFetcher{}

// Fetch returns the content of the image that a Bundle pins, as a Node pulls
// it: an image not pinned by digest, another layout and a signature that does
// not pass are RZ-CFG-063, more than limit bytes RZ-CFG-001, refused before
// they are fetched, and bytes of another digest RZ-CFG-027.
func (p pinnedFetcher) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	pulled, err := p.f.pull(ctx, image, signing.PinnedImageOptions(nil, limit))
	if err != nil {
		return nil, err
	}
	return pulled.Layers[0].Data, nil
}
