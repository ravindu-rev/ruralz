// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ociclient is the CLI's access to OCI registries
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail"): the
// --registry-auth-file flag, whose file in the container credential file
// format replaces the standard one (config.json under DOCKER_CONFIG, else
// under ~/.docker, through the credential helpers it names); the
// --trust-policy-file flag, a file in the RURALZ_TRUST_POLICY_FILE form
// that defaults to that setting; and the Plugin and policy artifact
// fetches the online stage of ruralz bundle build and ruralz bundle
// validate --online runs, verified under that file's plugins policy, which
// trusts nothing without the file; its mode warn lets an artifact whose
// signature does not pass through, as on a Node. Each credential goes only
// to the registry host it is keyed by.
package ociclient

import (
	"context"
	"fmt"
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
}

// Fetchers returns the online stage's artifact fetches: the credentials of
// --registry-auth-file, else of the standard file, and the plugins policy
// of --trust-policy-file, else of RURALZ_TRUST_POLICY_FILE. A missing
// --registry-auth-file, a credential or trust policy file that cannot be
// read, and a trust policy that does not compile exit 2; a missing
// standard credential file means anonymous pulls.
func (fl *Flags) Fetchers(ctx context.Context, env Env) (Fetchers, error) {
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
	f := &fetcher{
		verifier: v,
		opts:     signing.RegistryOptions{Credentials: creds, UserAgent: "ruralz/" + buildinfo.Get().Version},
	}
	return Fetchers{Policies: f, Plugins: pluginFetcher{f}}, nil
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
// --trust-policy-file names, else RURALZ_TRUST_POLICY_FILE, with the
// file's path; without either, the policy trusts nothing under enforce,
// and the path is "". A file that cannot be read or decoded exits 2.
func (fl *Flags) PluginsPolicy(ctx context.Context, env Env) (signing.Policy, string, error) {
	path := fl.trustFile
	if path == "" {
		path, _ = env.lookup()(EnvTrustPolicyFile)
	}
	if path == "" {
		return signing.Policy{Mode: signing.ModeEnforce}, "", nil
	}
	tp, err := signing.LoadTrustPolicyFile(ctx, path)
	if err != nil {
		return signing.Policy{}, path, command.NoResultf("trust policy: %w", err)
	}
	return tp.Plugins, path, nil
}

// fetcher pulls artifacts by digest, without a cache: each CLI run fetches
// what it checks.
type fetcher struct {
	verifier *signing.SigstoreVerifier
	opts     signing.RegistryOptions
}

var _ hub.PolicyArtifacts = (*fetcher)(nil)

// Fetch returns the layers of the policy artifact ref names, pulled and
// checked (signing.PullArtifact). A reference that is not pinned by
// digest, and every deterministic failure of the pull, is RZ-CFG-054.
func (f *fetcher) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	r, err := signing.ParseReference(ref)
	if err != nil {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, err)
	}
	if r.Digest.IsZero() {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, fmt.Errorf("%s is not pinned by digest", ref))
	}
	repo, err := signing.NewRepository(r, f.opts)
	if err != nil {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, err)
	}
	pulled, err := signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest},
		signing.ArtifactOptions{ArtifactLayout: signing.ArtifactLayout{ArtifactType: hub.ArtifactTypePolicy}, Code: hub.CodeEngineArtifact, Verifier: f.verifier})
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

// Fetch returns the guest binary of the Plugin artifact image names,
// pulled and checked (signing.PullArtifact) as a Node pulls it: an image
// not pinned by digest, a layout of another kind or content of another
// digest is RZ-CFG-028, a signature that does not pass RZ-CFG-033, and a
// binary past hub.MaxPluginBytes RZ-CFG-048, refused before it is fetched.
func (p pluginFetcher) Fetch(ctx context.Context, image string) ([]byte, error) {
	r, err := signing.ParseReference(image)
	if err != nil {
		return nil, errcode.Wrap(hub.CodePluginArtifact, err)
	}
	if r.Digest.IsZero() {
		return nil, errcode.Wrap(hub.CodePluginArtifact, fmt.Errorf("%s is not pinned by digest", image))
	}
	repo, err := signing.NewRepository(r, p.f.opts)
	if err != nil {
		return nil, errcode.Wrap(hub.CodePluginArtifact, err)
	}
	pulled, err := signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest},
		signing.ArtifactOptions{
			ArtifactLayout: signing.ArtifactLayout{
				ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig,
				LayerMediaType: hub.MediaTypeWasm, Layers: 1,
			},
			Code: hub.CodePluginArtifact, SignatureCode: hub.CodePluginSignature, SizeCode: hub.CodePluginStructure,
			Verifier: p.f.verifier, MaxBytes: hub.MaxPluginBytes,
		})
	if err != nil {
		return nil, err
	}
	return pulled.Layers[0].Data, nil
}
