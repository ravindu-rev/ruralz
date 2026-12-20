// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// pushHelp is the paragraph of ruralz plugin push --help.
const pushHelp = `Builds the Plugin project DIR and publishes its module to REFERENCE, a
repository and tag, as a signed Plugin artifact: the module as its one
layer, and an ArtifactConfig of the Phases and Capabilities the module
states, the project's configSchema and its PDK version. Signs with --key,
else keyless, with the OIDC token of SIGSTORE_ID_TOKEN or GitHub Actions and
the services of --signing-config, else of Sigstore's public-good instance,
and verifies the signature under the plugins policy of the trust policy file
before it uploads anything. Prints REFERENCE@sha256:<digest>.`

// envCosignPassword holds the password of --key's encrypted key file.
const envCosignPassword = "COSIGN_PASSWORD"

// goPDKModule is the Go PDK's module path.
const goPDKModule = "github.com/ravindu-rev/ruralz/sdk/go"

// rustPDKCrate is the Rust PDK's crate name.
const rustPDKCrate = "ruralz-pdk"

// pushCommand is one run of ruralz plugin push.
type pushCommand struct {
	opts          Options
	reg           ociclient.Flags
	key           string
	signingConfig string
	output        string
}

// Flags binds the registry, trust policy and signing flags.
func (c *pushCommand) Flags(f *command.Flags) {
	c.reg.Bind(f)
	f.String(&c.key, "key", "PATH", "",
		"Sign with this key: cosign's encrypted key file, its password in COSIGN_PASSWORD, or an unencrypted PKCS #8 ECDSA P-256 key (default: keyless)", command.CompleteFile)
	f.String(&c.signingConfig, "signing-config", "PATH", "",
		"The Sigstore signing configuration keyless signing uses (default: Sigstore's public-good instance)", command.CompleteFile)
	f.Output(&c.output, "text", "text", "json")
}

// Run builds, signs, verifies and publishes.
func (c *pushCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return command.Usagef("ruralz plugin push takes REFERENCE and an optional DIR")
	}
	ref, err := signing.ParseReference(args[0])
	if err != nil {
		return command.Usagef("REFERENCE: %v", err)
	}
	if ref.Tag == "" || !ref.Digest.IsZero() {
		return command.Usagef("REFERENCE must name a repository and a tag, without a digest: push prints the digest")
	}
	if c.key != "" && c.signingConfig != "" {
		return command.Usagef("--signing-config configures keyless signing; --key signs with a key")
	}
	p, err := loadProject(ctx, sio, projectDir(args[1:]))
	if err != nil {
		return err
	}
	env := ociclient.Env{LookupEnv: sio.LookupEnv}
	creds, err := c.reg.Credentials(env)
	if err != nil {
		return err
	}
	policy, policyPath, err := c.reg.PluginsPolicy(ctx, env)
	if err != nil {
		return err
	}
	if policy.Empty() {
		return command.NoResultf("no trust policy can verify the signature: name a plugins policy with --trust-policy-file or %s", ociclient.EnvTrustPolicyFile)
	}
	verifier, err := signing.NewSigstoreVerifier(policy)
	if err != nil {
		return command.NoResultf("trust policy %s: %w", policyPath, err)
	}
	signer, err := c.signer(sio)
	if err != nil {
		return err
	}
	b, err := build(ctx, sio, c.opts, p)
	if err != nil {
		return err
	}
	pdk, err := pdkVersion(p)
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	cfg, err := artifactConfig(p, b, pdk)
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	now := c.opts.clock().Now()
	cfgDesc := signing.Descriptor{MediaType: hub.MediaTypePluginConfig, Digest: revision.Sum(cfg), Size: int64(len(cfg))}
	layerDesc := signing.Descriptor{
		MediaType: hub.MediaTypeWasm, Digest: revision.Sum(b.module), Size: int64(len(b.module)),
		Annotations: map[string]string{signing.AnnotationTitle: p.Name + ".wasm"},
	}
	manifest, err := signing.ArtifactManifest(hub.ArtifactTypePlugin, cfgDesc, []signing.Descriptor{layerDesc},
		map[string]string{"org.opencontainers.image.created": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	md := signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: revision.Sum(manifest), Size: int64(len(manifest)), ArtifactType: hub.ArtifactTypePlugin}
	statement, err := signing.SignatureStatement(md.Digest, nil)
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	bundle, err := signer.Sign(ctx, statement)
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	sig, err := verifier.VerifyBundle(bundle, md.Digest)
	if err != nil {
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin push: the signature does not verify under the plugins policy of %s, so nothing was uploaded: %v\n", policyPath, err)
		return command.Negative()
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: ref.Registry, Repository: ref.Repository}, c.registryOptions(creds))
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	if _, err := repo.PushBlob(ctx, hub.MediaTypePluginConfig, cfg); err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	if _, err := repo.PushBlob(ctx, hub.MediaTypeWasm, b.module); err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	pushed, err := repo.PushManifest(ctx, signing.MediaTypeImageManifest, manifest, ref.Tag)
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	if pushed.Digest != md.Digest {
		return command.NoResultf("ruralz plugin push: the registry stored the manifest as %s, not %s", pushed.Digest, md.Digest)
	}
	referrer, err := signing.PushSignature(ctx, repo, md, bundle, now)
	if err != nil {
		return command.NoResultf("ruralz plugin push: the artifact %s is published, its signature not: %w", md.Digest, err)
	}
	name := ref.Registry + "/" + ref.Repository + ":" + ref.Tag + "@" + md.Digest.String()
	if c.output == "json" {
		return command.WriteJSON(sio.Stdout, map[string]any{"reference": name, "digest": md.Digest.String(), "signature": referrer.Digest.String(), "signer": sig.Signer})
	}
	_, _ = fmt.Fprintln(sio.Stdout, name)
	return nil
}

// signer returns the key signer of --key, its password in
// COSIGN_PASSWORD, else the keyless signer on the services of
// --signing-config, else Sigstore's public-good instance's, with the
// ambient OIDC token. A key or configuration that cannot be used exits 2.
func (c *pushCommand) signer(sio command.IO) (signing.Signer, error) {
	if c.key != "" {
		pw, set := sio.LookupEnv(envCosignPassword)
		s, err := signing.LoadKeySigner(c.key, []byte(pw), set)
		if err != nil {
			return nil, command.NoResult(err)
		}
		return s, nil
	}
	data := signing.PublicGoodSigningConfig()
	if c.signingConfig != "" {
		var err error
		if data, err = os.ReadFile(c.signingConfig); err != nil {
			return nil, command.NoResultf("--signing-config: %w", err)
		}
	}
	svc, err := signing.ParseSigningConfig(data, c.opts.clock().Now())
	if err != nil {
		return nil, command.NoResult(err)
	}
	client := c.opts.httpClient()
	return signing.NewKeylessSigner(svc, signing.AmbientToken(sio.LookupEnv, client), client), nil
}

// registryOptions returns the registry connection of the command: the
// configured base with creds and the CLI's user agent.
func (c *pushCommand) registryOptions(creds *signing.Credentials) signing.RegistryOptions {
	o := c.opts.Registry
	o.Credentials, o.UserAgent = creds, "ruralz/"+buildinfo.Get().Version
	if o.Proxy == nil {
		o.Proxy = http.ProxyFromEnvironment
	}
	return o
}

// artifactConfig returns the module's ArtifactConfig in its JSON
// encoding, its members in the message's order: the ABI, the Phases and
// Capabilities the module states, the project's configSchema and the PDK
// version, checked to decode as the message.
func artifactConfig(p *Project, b built, pdk string) ([]byte, error) {
	phases := make([]string, len(b.info.Phases))
	for i, v := range b.info.Phases {
		phases[i] = string(v)
	}
	caps := make([]string, len(b.info.Capabilities))
	for i, v := range b.info.Capabilities {
		caps[i] = string(v)
	}
	cfg, err := json.Marshal(struct {
		ABI          string         `json:"abi"`
		Phases       []string       `json:"phases"`
		Capabilities []string       `json:"capabilities"`
		ConfigSchema map[string]any `json:"configSchema,omitempty"`
		PDKVersion   string         `json:"pdkVersion"`
	}{ABI: string(p.Spec.ABI), Phases: phases, Capabilities: caps, ConfigSchema: p.Spec.ConfigSchema, PDKVersion: pdk})
	if err != nil {
		return nil, err
	}
	if err := protojson.Unmarshal(cfg, &pluginv1.ArtifactConfig{}); err != nil {
		return nil, fmt.Errorf("the ArtifactConfig does not decode: %w", err)
	}
	return cfg, nil
}

// pdkVersion returns the PDK version the project builds with: the Go PDK
// module's version its go.mod requires, or the ruralz-pdk version its
// Cargo.lock resolved.
func pdkVersion(p *Project) (string, error) {
	switch p.Language {
	case LanguageGo:
		data, err := os.ReadFile(filepath.Join(p.Dir, "go.mod"))
		if err != nil {
			return "", err
		}
		inRequire := false
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if i := strings.Index(line, "//"); i >= 0 {
				line = strings.TrimSpace(line[:i])
			}
			switch {
			case line == "require (":
				inRequire = true
				continue
			case inRequire && line == ")":
				inRequire = false
				continue
			}
			f := strings.Fields(line)
			if !inRequire && len(f) == 3 && f[0] == "require" {
				f = f[1:]
			} else if !inRequire {
				continue
			}
			if len(f) == 2 && f[0] == goPDKModule {
				return f[1], nil
			}
		}
		return "", fmt.Errorf("%s requires no %s", filepath.Join(p.Dir, "go.mod"), goPDKModule)
	case LanguageRust:
		data, err := os.ReadFile(filepath.Join(p.Dir, "Cargo.lock"))
		if err != nil {
			return "", err
		}
		var name string
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "[[package]]" {
				name = ""
				continue
			}
			k, v, ok := strings.Cut(line, " = ")
			if !ok {
				continue
			}
			v = strings.Trim(v, `"`)
			switch k {
			case "name":
				name = v
			case "version":
				if name == rustPDKCrate {
					return v, nil
				}
			}
		}
		return "", fmt.Errorf("%s resolves no %s", filepath.Join(p.Dir, "Cargo.lock"), rustPDKCrate)
	}
	return "", fmt.Errorf("language %q", p.Language)
}
