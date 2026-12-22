// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// pushHelp is the paragraph of ruralz bundle push --help.
const pushHelp = `With --oci, renders the Bundle for --env and publishes its Revision to
REFERENCE, a repository and tag, for file-mode Nodes. The signature binds the
Environment and a sequence, one more than the highest the repository's tags
carry for it, so a Node refuses an older Revision: to roll back, push that
Revision again. Signs with --key, else keyless, with the OIDC token of
SIGSTORE_ID_TOKEN, which GitLab CI's id_tokens sets, or of GitHub Actions, and
the services of --signing-config, else of Sigstore's public-good instance, and
verifies the signature under the revisions policy of --trust-policy-file
before it uploads anything. The tag names the Revision once its signature is
uploaded. Prints REFERENCE@sha256:<digest>. The online stage does not run:
run ruralz bundle build first.

Without --oci, sending the source Bundle to Ruralz Control is Planned (M2).`

// PushSpec returns the ruralz bundle push command.
func PushSpec(o Options) command.Spec {
	return command.Spec{
		Path:    []string{"bundle", "push"},
		Summary: "Send source to Ruralz Control, or a signed Revision to OCI",
		Help:    pushHelp,
		Args:    []command.Arg{dirArg()},
		New:     func() command.Command { return &pushCommand{opts: o} },
	}
}

// pushCommand is one run of ruralz bundle push.
type pushCommand struct {
	opts     Options
	f        *command.Flags
	bundle   bundleFlags
	registry ociclient.Flags
	signing  ociclient.SigningFlags
	oci      string
	output   string
}

// Flags binds the Bundle flags, --oci with its registry and signing flags,
// and --output text or json.
func (c *pushCommand) Flags(f *command.Flags) {
	c.f = f
	c.bundle.bind(f)
	f.String(&c.oci, "oci", "REFERENCE", "", "Publish the signed Revision to this repository and tag", command.CompleteNone)
	c.registry.Bind(f)
	c.signing.Bind(f)
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// ociFlags are the flags that serve --oci only.
func ociFlags() []string {
	return []string{"key", "signing-config", "trust-policy-file", "registry-auth-file"}
}

// pushResult is the JSON output of ruralz bundle push --oci: a push that
// published nothing leaves out what it would have named.
type pushResult struct {
	Digest      string          `json:"digest,omitempty"`
	Revision    string          `json:"revision,omitempty"`
	Environment string          `json:"environment"`
	Reference   string          `json:"reference,omitempty"`
	Manifest    string          `json:"manifest,omitempty"`
	Sequence    uint64          `json:"sequence,omitempty"`
	Signature   string          `json:"signature,omitempty"`
	Signer      string          `json:"signer,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics"`
}

// Run publishes the Revision.
func (c *pushCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if err := c.bundle.check(); err != nil {
		return err
	}
	if c.bundle.env == "" {
		return command.Usagef("--env is required: a push renders one Environment")
	}
	if !c.f.IsSet("oci") {
		for _, name := range ociFlags() {
			if c.f.IsSet(name) {
				return command.Usagef("--%s serves --oci", name)
			}
		}
		return command.NoResultf("sending the source Bundle to Ruralz Control is Planned (M2) and not in this build: name a repository with --oci")
	}
	return c.pushOCI(ctx, sio, args[0])
}

// pushOCI renders the Bundle dir names for --env, signs its Revision with
// the next sequence of the repository --oci names and publishes it there.
// Everything the command line names is checked before the Bundle is read,
// and the Bundle before a registry is called.
func (c *pushCommand) pushOCI(ctx context.Context, sio command.IO, dir string) error {
	ref, err := ociclient.ParsePushReference(c.oci)
	if err != nil {
		return err
	}
	if err := c.signing.Check(); err != nil {
		return err
	}
	env := c.opts.registryEnv(sio)
	creds, err := c.registry.Credentials(env)
	if err != nil {
		return err
	}
	policy, policyPath, err := c.registry.RevisionsPolicy(ctx, env)
	if err != nil {
		return err
	}
	verifier, err := ociclient.PushVerifier(policy, "revisions", policyPath)
	if err != nil {
		return err
	}
	signer, err := c.signing.Signer(env, c.opts.timer().Now(), c.opts.httpClient())
	if err != nil {
		return err
	}
	repo, err := signing.NewRepository(ref, ociclient.RegistryOptions(c.opts.registry, creds))
	if err != nil {
		return command.NoResult(err)
	}

	inv, err := start(sio, c.opts)
	if err != nil {
		return err
	}
	if _, err := inv.readEnvironments(ctx, c.bundle.environments); err != nil {
		return err
	}
	src, err := inv.source(dir)
	if err != nil {
		return err
	}
	res, err := inv.p.Run(ctx, inv.request(src, &c.bundle))
	if err != nil {
		return sourceError(dir, err)
	}
	inv.stderrDiagnostics(res.Diagnostics, "")
	out := pushResult{Environment: c.bundle.env}
	if out.Diagnostics, err = diagnosticsJSON(res.Diagnostics); err != nil {
		return command.NoResult(err)
	}
	if res.Validated == nil || res.HasErrors() {
		if c.output == outputJSON {
			if err := inv.writeJSON(out); err != nil {
				return err
			}
		}
		return command.Negative()
	}
	rev := res.Validated.Revision
	out.Digest, out.Revision = rev.Digest.String(), rev.Digest.Short()

	if out.Sequence, err = signing.NextSequence(ctx, repo, verifier, c.bundle.env); err != nil {
		return command.NoResultf("the sequence of the next Revision of Environment %s: %w", c.bundle.env, err)
	}
	published, err := publishRevision(ctx, ociclient.Publisher{Repository: repo, Signer: signer, Verifier: verifier}, ref.Tag, rev, c.bundle.env, out.Sequence, c.opts)
	switch {
	case errors.Is(err, ociclient.ErrUnverified):
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz bundle push: %v (the revisions policy of %s)\n", err, policyPath)
		return command.Negative()
	case err != nil:
		return command.NoResult(err)
	}
	out.Reference = ref.String() + "@" + published.Manifest.String()
	out.Manifest, out.Signature, out.Signer = published.Manifest.String(), published.Signature.String(), published.Signer
	if c.output == outputJSON {
		return inv.writeJSON(out)
	}
	return inv.writeStdout([]byte(out.Reference + "\n"))
}

// publishRevision publishes rev under tag as an OCI Revision
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"): the OCI empty config, the canonical content as the
// one layer, and a signature binding environment and sequence.
func publishRevision(ctx context.Context, p ociclient.Publisher, tag string, rev revision.Revision, environment string, sequence uint64, o Options) (ociclient.Published, error) {
	return p.Publish(ctx, tag, ociclient.Artifact{
		Type:   signing.ArtifactTypeRevision,
		Config: ociclient.Blob{MediaType: signing.MediaTypeEmpty, Content: []byte(signing.EmptyConfig)},
		Layer:  ociclient.Blob{MediaType: signing.MediaTypeCanonical, Content: rev.Content},
		Signed: signing.RevisionAnnotations(environment, sequence),
	}, o.timer().Now())
}

// registryEnv returns the environment the registry, trust policy and
// signing flags read: the configured one, else the invocation's.
func (o Options) registryEnv(sio command.IO) ociclient.Env {
	env := o.env
	if env.LookupEnv == nil {
		env.LookupEnv = sio.LookupEnv
	}
	return env
}

// httpClient returns the client of the Sigstore services and the CI's
// token service: the configured one, or one through the proxy variables.
func (o Options) httpClient() *http.Client {
	if o.http == nil {
		return &http.Client{Transport: http.DefaultTransport}
	}
	return o.http
}
