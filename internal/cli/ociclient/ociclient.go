// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ociclient is the CLI's access to OCI registries
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail"): the
// --registry-auth-file flag, whose file in the container credential file
// format replaces the standard one (config.json under DOCKER_CONFIG, else
// under ~/.docker, through the credential helpers it names); the
// --trust-policy-file flag, a file in the RURALZ_TRUST_POLICY_FILE form
// that defaults to that setting; and the policy artifact fetch the online
// stage of ruralz bundle build and ruralz bundle validate --online runs,
// verified under that file's plugins policy, which trusts nothing without
// the file; its mode warn lets an artifact whose signature does not pass
// through, as on a Node. Each credential goes only to the registry host it
// is keyed by.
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

// PolicyArtifacts returns the online stage's policy artifact fetcher: the
// credentials of --registry-auth-file, else of the standard file, and the
// plugins policy of --trust-policy-file, else of RURALZ_TRUST_POLICY_FILE.
// A missing --registry-auth-file, a credential or trust policy file that
// cannot be read, and a trust policy that does not compile exit 2; a
// missing standard credential file means anonymous pulls.
func (fl *Flags) PolicyArtifacts(ctx context.Context, env Env) (hub.PolicyArtifacts, error) {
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
	path := fl.trustFile
	if path == "" {
		path, _ = env.lookup()(EnvTrustPolicyFile)
	}
	policy := signing.Policy{Mode: signing.ModeEnforce}
	if path != "" {
		tp, err := signing.LoadTrustPolicyFile(ctx, path)
		if err != nil {
			return nil, command.NoResultf("trust policy: %w", err)
		}
		policy = tp.Plugins
	}
	var v *signing.SigstoreVerifier
	if policy.Mode != signing.ModeOff {
		if v, err = signing.NewSigstoreVerifier(policy); err != nil {
			return nil, command.NoResultf("trust policy %s: %w", path, err)
		}
	}
	return &fetcher{
		verifier: v,
		opts:     signing.RegistryOptions{Credentials: creds, UserAgent: "ruralz/" + buildinfo.Get().Version},
	}, nil
}

// fetcher pulls policy artifacts by digest, without a cache: each CLI run
// fetches what it checks.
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
		signing.ArtifactOptions{ArtifactType: hub.ArtifactTypePolicy, Code: hub.CodeEngineArtifact, Verifier: f.verifier})
	if err != nil {
		return nil, err
	}
	out := make([]hub.PolicyLayer, len(pulled.Layers))
	for i, l := range pulled.Layers {
		out[i] = hub.PolicyLayer{MediaType: l.MediaType, Title: l.Title, Data: l.Data}
	}
	return out, nil
}
