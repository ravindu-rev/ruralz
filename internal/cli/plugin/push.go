// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/typescript"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pushHelp is the paragraph of ruralz plugin push --help.
const pushHelp = `Builds the Plugin project DIR and publishes its module to REFERENCE, a
repository and tag, as a signed Plugin artifact: the module as its one
layer, and an ArtifactConfig of the Phases and Capabilities the module
states, the project's configSchema and its PDK version. Signs with --key,
else keyless, with the OIDC token of SIGSTORE_ID_TOKEN, which GitLab CI's
id_tokens sets, or of GitHub Actions, and the services of --signing-config,
else of Sigstore's public-good instance, and verifies the signature under
the plugins policy of the trust policy file before it uploads anything. The
tag names the artifact once its signature is uploaded. Prints
REFERENCE@sha256:<digest>.`

// goPDKModule is the Go PDK's module path.
const goPDKModule = "github.com/ravindu-rev/ruralz/sdk/go"

// rustPDKCrate is the Rust PDK's crate name.
const rustPDKCrate = "ruralz-pdk"

// pushCommand is one run of ruralz plugin push.
type pushCommand struct {
	opts    Options
	reg     ociclient.Flags
	signing ociclient.SigningFlags
	output  string
}

// Flags binds the registry, trust policy and signing flags.
func (c *pushCommand) Flags(f *command.Flags) {
	c.reg.Bind(f)
	c.signing.Bind(f)
	f.Output(&c.output, "text", "text", "json")
}

// Run builds, signs, verifies and publishes.
func (c *pushCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return command.Usagef("ruralz plugin push takes REFERENCE and an optional DIR")
	}
	ref, err := ociclient.ParsePushReference(args[0])
	if err != nil {
		return err
	}
	if err := c.signing.Check(); err != nil {
		return err
	}
	p, err := c.opts.loadProject(ctx, sio, projectDir(args[1:]))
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
	verifier, err := ociclient.PushVerifier(policy, "plugins", policyPath)
	if err != nil {
		return err
	}
	signer, err := c.signing.Signer(env, c.opts.clock().Now(), c.opts.httpClient())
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
	repo, err := signing.NewRepository(ref, ociclient.RegistryOptions(c.opts.Registry, creds))
	if err != nil {
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	published, err := ociclient.Publisher{Repository: repo, Signer: signer, Verifier: verifier}.Publish(ctx, ref.Tag, ociclient.Artifact{
		Type:   hub.ArtifactTypePlugin,
		Config: ociclient.Blob{MediaType: hub.MediaTypePluginConfig, Content: cfg},
		Layers: []ociclient.Blob{{MediaType: hub.MediaTypeWasm, Content: b.module, Annotations: map[string]string{signing.AnnotationTitle: p.Name + ".wasm"}}},
	}, c.opts.clock().Now())
	switch {
	case errors.Is(err, ociclient.ErrUnverified):
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin push: %v (the plugins policy of %s)\n", err, policyPath)
		return command.Negative()
	case err != nil:
		return command.NoResultf("ruralz plugin push: %w", err)
	}
	name := ref.String() + "@" + published.Manifest.String()
	if c.output == "json" {
		out := map[string]any{
			"reference": name, "digest": published.Manifest.String(), "signature": published.Signature.String(), "signer": published.Signer,
		}
		if p.Spec.RootID != "" {
			out["rootId"] = p.Spec.RootID
		}
		return command.WriteJSON(sio.Stdout, out)
	}
	_, _ = fmt.Fprintln(sio.Stdout, name)
	if p.Spec.RootID != "" {
		// The standard output is the image alone, which scripts read.
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin push: a Plugin with this image needs rootId %q\n", p.Spec.RootID)
	}
	return nil
}

// artifactConfig returns the module's ArtifactConfig in its JSON
// encoding, its members in the message's order: the ABI, the Phases and
// Capabilities the module states, the project's configSchema, the PDK
// version and the root ID of a filter, checked to decode as the message.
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
		RootID       string         `json:"rootId,omitempty"`
	}{ABI: string(p.Spec.ABI), Phases: phases, Capabilities: caps, ConfigSchema: p.Spec.ConfigSchema, PDKVersion: pdk, RootID: p.Spec.RootID})
	if err != nil {
		return nil, err
	}
	if err := protojson.Unmarshal(cfg, &pluginv1.ArtifactConfig{}); err != nil {
		return nil, fmt.Errorf("the ArtifactConfig does not decode: %w", err)
	}
	return cfg, nil
}

// pdkVersion returns the PDK version the project builds with: the Go PDK
// module's version its go.mod requires, the ruralz-pdk version its
// Cargo.lock resolved, the @ruralz/pdk version its packages hold, or the
// Ruralz.Pdk version its packages.lock.json resolved. A filter of the
// proxy-wasm ABI builds with none.
func pdkVersion(p *Project) (string, error) {
	if p.Spec.ABI == v1alpha1.PluginABIProxyWasm {
		return "", nil
	}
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
	case LanguageTypeScript:
		return typescript.PDKVersion(p.Dir)
	case LanguageCSharp:
		return csharp.PDKVersion(p.Dir)
	}
	return "", fmt.Errorf("language %q", p.Language)
}
