// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// inspectHelp is the paragraph of ruralz plugin inspect --help.
const inspectHelp = `Reads the Plugin artifact REFERENCE, by tag or digest, and prints its
digest, ABI, the Phases and Capabilities its module states, its PDK version
and configSchema, and each signature: keyless with its issuer and subject,
or by key with the key's ID, and whether it verifies under the plugins policy
of the trust policy file. A module whose ABI, Phases or Capabilities differ
from its ArtifactConfig's is named on standard error.`

// configLimit bounds a Plugin artifact's config blob.
const configLimit = 1 << 20

// inspectCommand is one run of ruralz plugin inspect.
type inspectCommand struct {
	opts   Options
	reg    ociclient.Flags
	output string
}

// Flags binds the registry and trust policy flags and --output.
func (c *inspectCommand) Flags(f *command.Flags) {
	c.reg.Bind(f)
	f.Output(&c.output, "text", "text", "json")
}

// signatureInfo is one signature referrer as inspect shows it.
type signatureInfo struct {
	Referrer string `json:"referrer"`
	Keyless  bool   `json:"keyless"`
	Issuer   string `json:"issuer,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Key      string `json:"key,omitempty"`
	Verified bool   `json:"verified"`
	Error    string `json:"error,omitempty"`
}

// Run reads and prints the artifact.
func (c *inspectCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if len(args) != 1 {
		return command.Usagef("ruralz plugin inspect takes REFERENCE")
	}
	ref, err := signing.ParseReference(args[0])
	if err != nil {
		return command.Usagef("REFERENCE: %v", err)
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
	var verifier *signing.SigstoreVerifier
	if !policy.Empty() {
		if verifier, err = signing.NewSigstoreVerifier(policy); err != nil {
			return command.NoResultf("trust policy %s: %w", policyPath, err)
		}
	}
	repo, err := signing.NewRepository(ref, ociclient.RegistryOptions(c.opts.Registry, creds))
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: %w", err)
	}
	md := signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: ref.Digest}
	if ref.Digest.IsZero() {
		if md, err = repo.Resolve(ctx, ref.Tag); err != nil {
			return command.NoResultf("ruralz plugin inspect: %w", err)
		}
	}
	manifest, err := repo.FetchManifest(ctx, md)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: %w", err)
	}
	layout := signing.ArtifactLayout{ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig, LayerMediaType: hub.MediaTypeWasm, Layers: 1}
	layers, err := signing.ParseArtifact(manifest, layout)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: %s is no Plugin artifact: %w", md.Digest, err)
	}
	cfgDesc, err := manifestConfig(manifest)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: %w", err)
	}
	cfgBytes, err := repo.FetchBlob(ctx, cfgDesc, configLimit)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: the ArtifactConfig: %w", err)
	}
	var cfg pluginv1.ArtifactConfig
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(cfgBytes, &cfg); err != nil {
		return command.NoResultf("ruralz plugin inspect: the ArtifactConfig does not decode: %w", err)
	}
	module, err := repo.FetchBlob(ctx, layers[0].Descriptor, hub.MaxPluginBytes)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: the module: %w", err)
	}
	info, err := pluginhost.Inspect(module)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: the module: %w", err)
	}
	filter := info.ABI == v1alpha1.PluginABIProxyWasm
	if filter && !c.opts.servesItem(filterABI()) {
		return command.NoResultf("ruralz plugin inspect: the module is a filter: abi %s is %s and not in this build", info.ABI, filterABI().Tag())
	}
	// The artifact, its registry and its signatures choose the text below:
	// it prints Printable, so it cannot drive the terminal.
	if cfg.GetAbi() != string(info.ABI) {
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin inspect: the ArtifactConfig names the ABI %s; the module is built for %s\n",
			command.Printable(cfg.GetAbi()), info.ABI)
	}
	if !slices.Equal(cfg.GetPhases(), strs(info.Phases)) {
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin inspect: the ArtifactConfig lists the Phases [%s]; the module exports [%s]\n",
			command.Printable(strings.Join(cfg.GetPhases(), ", ")), strings.Join(strs(info.Phases), ", "))
	}
	if !slices.Equal(cfg.GetCapabilities(), strs(info.Capabilities)) {
		_, _ = fmt.Fprintf(sio.Stderr, "ruralz plugin inspect: the ArtifactConfig lists the Capabilities [%s]; the module requests [%s]\n",
			command.Printable(strings.Join(cfg.GetCapabilities(), ", ")), strings.Join(strs(info.Capabilities), ", "))
	}
	sigs, err := signatures(ctx, repo, md, verifier)
	if err != nil {
		return command.NoResultf("ruralz plugin inspect: signatures: %w", err)
	}
	name := ref.Registry + "/" + ref.Repository + "@" + md.Digest.String()
	var schema any
	if cfg.GetConfigSchema() != nil {
		schema = cfg.GetConfigSchema().AsMap()
	}
	if c.output == "json" {
		out := map[string]any{
			"reference": name, "digest": md.Digest.String(), "abi": cfg.GetAbi(),
			"phases": info.Phases, "capabilities": info.Capabilities, "pdkVersion": cfg.GetPdkVersion(),
			"configSchema": schema, "signatures": sigs,
		}
		if filter {
			out["abiVersion"], out["rootId"], out["unserved"] = info.FilterVersion, cfg.GetRootId(), info.Unserved
		}
		return command.WriteJSON(sio.Stdout, out)
	}
	schemaText := "none"
	if schema != nil {
		b, _ := json.Marshal(schema)
		schemaText = string(b)
	}
	rows := [][2]string{
		{"reference", name},
		{"abi", cfg.GetAbi()},
		{"phases", join(info.Phases)},
		{"capabilities", join(info.Capabilities)},
		{"pdkVersion", cfg.GetPdkVersion()},
		{"configSchema", schemaText},
		{"signatures", fmt.Sprint(len(sigs))},
	}
	if filter {
		rows = slices.Insert(rows, 2, [2]string{"abiVersion", info.FilterVersion}, [2]string{"rootId", cfg.GetRootId()})
		rows = slices.Insert(rows, 6, [2]string{"unserved", join(info.Unserved)})
	}
	for _, r := range rows {
		_, _ = fmt.Fprintf(sio.Stdout, "%-14s%s\n", r[0], command.Printable(r[1]))
	}
	for _, s := range sigs {
		who := s.Key
		if s.Keyless {
			who = s.Issuer + " " + s.Subject
		}
		state := "verified"
		if !s.Verified {
			state = "not verified: " + s.Error
		}
		kind := "key"
		if s.Keyless {
			kind = "keyless"
		}
		_, _ = fmt.Fprintf(sio.Stdout, "  %-8s %s  %s  %s\n", kind, command.Printable(s.Referrer), command.Printable(who), command.Printable(state))
	}
	return nil
}

// strs returns values as strings.
func strs[T ~string](vs []T) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = string(v)
	}
	return out
}

// manifestConfig returns the config descriptor of an artifact manifest.
func manifestConfig(manifest []byte) (signing.Descriptor, error) {
	var m struct {
		Config struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"config"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return signing.Descriptor{}, fmt.Errorf("the manifest does not decode: %w", err)
	}
	d, err := signing.ParseDigest(m.Config.Digest)
	if err != nil {
		return signing.Descriptor{}, fmt.Errorf("the manifest's config digest: %w", err)
	}
	return signing.Descriptor{MediaType: m.Config.MediaType, Digest: d, Size: m.Config.Size}, nil
}

// signatures returns every signature referrer of md, the first
// signing.MaxSignatures, each described and verified under verifier, nil
// when no trust policy can verify.
func signatures(ctx context.Context, repo *signing.Repository, md signing.Descriptor, verifier *signing.SigstoreVerifier) ([]signatureInfo, error) {
	refs, err := repo.Referrers(ctx, md, signing.MediaTypeSigstoreBundle, signing.MaxSignatures)
	if err != nil {
		return nil, err
	}
	layout := signing.ArtifactLayout{ArtifactType: signing.MediaTypeSigstoreBundle, ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: signing.MediaTypeSigstoreBundle, Layers: 1}
	out := []signatureInfo{}
	for _, r := range refs {
		s := signatureInfo{Referrer: r.Digest.String()}
		bundle, err := referrerBundle(ctx, repo, r, layout)
		if err != nil {
			s.Error = err.Error()
			out = append(out, s)
			continue
		}
		if bi, err := signing.DescribeBundle(bundle); err == nil {
			s.Keyless, s.Issuer, s.Subject, s.Key = bi.Keyless, bi.Issuer, bi.Subject, bi.Key
		}
		if verifier == nil {
			s.Error = "no trust policy names a plugins policy"
		} else if _, err := verifier.VerifyBundle(bundle, md.Digest); err != nil {
			s.Error = err.Error()
		} else {
			s.Verified = true
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b signatureInfo) int { return strings.Compare(a.Referrer, b.Referrer) })
	return out, nil
}

// referrerBundle fetches the Sigstore bundle a signature referrer carries.
func referrerBundle(ctx context.Context, repo *signing.Repository, r signing.Descriptor, layout signing.ArtifactLayout) ([]byte, error) {
	m, err := repo.FetchManifest(ctx, r)
	if err != nil {
		return nil, err
	}
	layers, err := signing.ParseArtifact(m, layout)
	if err != nil {
		return nil, err
	}
	return repo.FetchBlob(ctx, layers[0].Descriptor, signing.MaxSignatureBytes)
}
