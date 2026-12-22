// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
)

// ErrTrustPolicyFile reports a trust policy file that cannot be used: one
// that does not parse under the restricted YAML profile, holds an unknown
// key or a value of the wrong form, names a file that cannot be read or
// does not decode, or a policy that does not compile. A file-mode Node
// refuses to start on it.
var ErrTrustPolicyFile = errors.New("signing: invalid trust policy file")

// maxEnvironmentName is the longest Environment name: an RFC 1123 label,
// the rule of every metadata.name.
const maxEnvironmentName = 63

// TrustPolicyFile is the content of the file RURALZ_TRUST_POLICY_FILE
// names (docs/architecture/08-security-and-identity.md "Signed Revisions
// and Plugin artifacts"): a file-mode Node's Environment and its two trust
// policies. The zero value is the empty policy of an unset file: both
// policies enforce and trust nothing, so every signed pull is refused.
type TrustPolicyFile struct {
	// Environment is the Node's Environment, which an OCI Revision's
	// signature must bind; empty when the file names none.
	Environment string
	// Revisions is the OCI Revision trust policy: enforce or off.
	Revisions Policy
	// Plugins is the Plugin trust policy, which also covers OCI policy
	// artifacts: enforce, warn or off.
	Plugins Policy
}

// trustPolicyDocument is the file's form, decoded strictly.
type trustPolicyDocument struct {
	Environment string          `json:"environment"`
	TrustedRoot string          `json:"trustedRoot"`
	Revisions   *policyDocument `json:"revisions"`
	Plugins     *policyDocument `json:"plugins"`
}

// policyDocument is the form of revisions and plugins.
type policyDocument struct {
	Mode       string             `json:"mode"`
	Identities []identityDocument `json:"identities"`
	Keys       []string           `json:"keys"`
}

// identityDocument is the form of one trusted keyless identity.
type identityDocument struct {
	Issuer         string `json:"issuer"`
	Subject        string `json:"subject"`
	IssuerPattern  string `json:"issuerPattern"`
	SubjectPattern string `json:"subjectPattern"`
}

// LoadTrustPolicyFile reads the trust policy file at path, a YAML file read
// through the restricted YAML profile, JSON accepted (by a .json name),
// with camelCase keys, and the files it names: trustedRoot, the Sigstore
// trusted root JSON file, required when either policy names keyless
// identities, and each policy's keys[], PEM public keys. A relative path
// in the file resolves against the file's directory. Each policy compiles
// as NewSigstoreVerifier compiles it, so a pattern that does not compile
// or an identity without both of its parts fails here. Every error
// matches ErrTrustPolicyFile.
func LoadTrustPolicyFile(ctx context.Context, path string) (*TrustPolicyFile, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the trust policy file the operator names in RURALZ_TRUST_POLICY_FILE.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	dir := filepath.Dir(path)
	return ParseTrustPolicyFile(ctx, data, path, func(name string) ([]byte, error) {
		if !filepath.IsAbs(name) {
			name = filepath.Join(dir, name)
		}
		return os.ReadFile(name) //nolint:gosec // G304: a trusted root or key file the operator's trust policy file names.
	})
}

// ParseTrustPolicyFile is LoadTrustPolicyFile on the file's bytes: name is
// the file name diagnostics carry and the format comes from its extension,
// YAML unless it ends in .json; readFile reads the files the policy names,
// resolving relative paths.
func ParseTrustPolicyFile(ctx context.Context, data []byte, name string, readFile func(string) ([]byte, error)) (*TrustPolicyFile, error) {
	doc, err := decodeTrustPolicy(ctx, data, name)
	if err != nil {
		return nil, err
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrTrustPolicyFile, fmt.Sprintf(format, args...))
	}
	if doc.Environment != "" && !validEnvironment(doc.Environment) {
		return nil, fail("environment %q is not an Environment name: an RFC 1123 label of 1 to %d characters", doc.Environment, maxEnvironmentName)
	}
	out := &TrustPolicyFile{Environment: doc.Environment}
	keyless := hasIdentities(doc.Revisions) || hasIdentities(doc.Plugins)
	var tr *TrustedRoot
	switch {
	case doc.TrustedRoot != "":
		raw, err := readFile(doc.TrustedRoot)
		if err != nil {
			return nil, fail("trustedRoot: %v", err)
		}
		if tr, err = ParseTrustedRoot(raw); err != nil {
			return nil, fail("trustedRoot %s: %v", doc.TrustedRoot, err)
		}
	case keyless:
		return nil, fail("keyless identities need trustedRoot, a Sigstore trusted root JSON file")
	}
	if out.Revisions, err = policyOf(doc.Revisions, "revisions", false, tr, readFile); err != nil {
		return nil, err
	}
	if out.Plugins, err = policyOf(doc.Plugins, "plugins", true, tr, readFile); err != nil {
		return nil, err
	}
	return out, nil
}

// decodeTrustPolicy parses data under the restricted profile and decodes
// its one document strictly: an unknown key or a value of another type is
// an error.
func decodeTrustPolicy(ctx context.Context, data []byte, name string) (*trustPolicyDocument, error) {
	format := profile.FormatYAML
	if strings.EqualFold(filepath.Ext(name), ".json") {
		format = profile.FormatJSON
	}
	docs, ds, err := profile.Parse(ctx, data, 0, name, format, profile.Options{})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	if len(ds) > 0 {
		var b bytes.Buffer
		_ = diag.WriteText(&b, ds)
		return nil, fmt.Errorf("%w: %s", ErrTrustPolicyFile, strings.TrimSpace(b.String()))
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("%w: want one mapping, found %d documents", ErrTrustPolicyFile, len(docs))
	}
	var js bytes.Buffer
	if err := profile.EncodeJSON(&js, docs[0].Root, profile.EncodeOptions{Verbatim: true}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	dec := json.NewDecoder(&js)
	dec.DisallowUnknownFields()
	var doc trustPolicyDocument
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: data after the mapping", ErrTrustPolicyFile)
	}
	return &doc, nil
}

// policyOf converts one policy of the file, absent meaning enforce with
// nothing trusted. warn is a mode of the Plugin trust policy only.
func policyOf(d *policyDocument, member string, warnAllowed bool, tr *TrustedRoot, readFile func(string) ([]byte, error)) (Policy, error) {
	p := Policy{Mode: ModeEnforce}
	if d == nil {
		return p, nil
	}
	mode, err := policyMode(d.Mode, member, warnAllowed)
	if err != nil {
		return Policy{}, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	p.Mode = mode
	for _, id := range d.Identities {
		p.Identities = append(p.Identities, Identity(id))
	}
	for i, k := range d.Keys {
		if k == "" {
			return Policy{}, fmt.Errorf("%w: %s.keys[%d] is empty", ErrTrustPolicyFile, member, i)
		}
		raw, err := readFile(k)
		if err != nil {
			return Policy{}, fmt.Errorf("%w: %s.keys[%d]: %w", ErrTrustPolicyFile, member, i, err)
		}
		key, err := ParsePublicKey(raw)
		if err != nil {
			return Policy{}, fmt.Errorf("%w: %s.keys[%d] %s: %w", ErrTrustPolicyFile, member, i, k, err)
		}
		p.Keys = append(p.Keys, key)
	}
	if len(p.Identities) > 0 {
		p.Root = tr
	}
	if _, err := NewSigstoreVerifier(p); err != nil {
		return Policy{}, fmt.Errorf("%w: %s: %w", ErrTrustPolicyFile, member, err)
	}
	return p, nil
}

// policyMode returns the mode a trust policy's member names, enforce when
// it names none.
func policyMode(mode, member string, warnAllowed bool) (Mode, error) {
	switch mode {
	case "", "enforce":
		return ModeEnforce, nil
	case "off":
		return ModeOff, nil
	case "warn":
		if !warnAllowed {
			return ModeEnforce, fmt.Errorf("%s.mode warn is a mode of plugins only; want enforce or off", member)
		}
		return ModeWarn, nil
	default:
		want := "enforce or off"
		if warnAllowed {
			want = "enforce, warn or off"
		}
		return ModeEnforce, fmt.Errorf("%s.mode %q: want %s", member, mode, want)
	}
}

// controlPolicyDocument is the form of the Control-mode Plugin trust
// policy, decoded strictly.
type controlPolicyDocument struct {
	Mode        string             `json:"mode"`
	TrustedRoot json.RawMessage    `json:"trustedRoot"`
	Identities  []identityDocument `json:"identities"`
	Keys        []string           `json:"keys"`
}

// ParsePluginTrustPolicy decodes the Control-mode Plugin trust policy
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"): the JSON object that Ruralz Control's process
// configuration and each anchor set hold as pluginTrustPolicy. It has the
// members of the plugins policy of a trust policy file, but travels whole,
// so keys holds the PEM public keys themselves and trustedRoot the
// Sigstore trusted root's JSON object. Empty data is the empty policy,
// which enforces and trusts nothing. Every error matches ErrPolicy.
func ParsePluginTrustPolicy(data []byte) (Policy, error) {
	p := Policy{Mode: ModeEnforce}
	if len(bytes.TrimSpace(data)) == 0 {
		return p, nil
	}
	fail := func(err error) (Policy, error) {
		return Policy{}, fmt.Errorf("%w: pluginTrustPolicy: %w", ErrPolicy, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var doc controlPolicyDocument
	if err := dec.Decode(&doc); err != nil {
		return fail(err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fail(errors.New("data after the mapping"))
	}
	mode, err := policyMode(doc.Mode, "pluginTrustPolicy", true)
	if err != nil {
		return Policy{}, fmt.Errorf("%w: %w", ErrPolicy, err)
	}
	p.Mode = mode
	for _, id := range doc.Identities {
		p.Identities = append(p.Identities, Identity(id))
	}
	for i, k := range doc.Keys {
		key, err := ParsePublicKey([]byte(k))
		if err != nil {
			return fail(fmt.Errorf("keys[%d]: %w", i, err))
		}
		p.Keys = append(p.Keys, key)
	}
	if len(doc.TrustedRoot) > 0 && !bytes.Equal(doc.TrustedRoot, []byte("null")) {
		tr, err := ParseTrustedRoot(doc.TrustedRoot)
		if err != nil {
			return fail(fmt.Errorf("trustedRoot: %w", err))
		}
		if len(p.Identities) > 0 {
			p.Root = tr
		}
	} else if len(p.Identities) > 0 {
		return fail(errors.New("keyless identities need trustedRoot, the Sigstore trusted root's JSON object"))
	}
	if _, err := NewSigstoreVerifier(p); err != nil {
		return fail(err)
	}
	return p, nil
}

// hasIdentities reports whether d names keyless identities.
func hasIdentities(d *policyDocument) bool { return d != nil && len(d.Identities) > 0 }

// validEnvironment reports whether s is an RFC 1123 label of 1 to 63
// characters, the form of every metadata.name.
func validEnvironment(s string) bool {
	if s == "" || len(s) > maxEnvironmentName {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		lower := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !lower && (c != '-' || i == 0 || i == len(s)-1) {
			return false
		}
	}
	return true
}

// WarnPlugins returns the trust policy file ruralz dev run gives the
// ruralzd it launches, in JSON (docs/reference/01-cli-and-api-surface.md
// "Plugin, AI and development verbs"): the file at path, decoded and
// checked for unknown keys as a Node decodes it, with its plugins policy's
// mode set to warn, a plugins policy added when it has none, and its
// trustedRoot and keys[] paths made absolute against the file's directory,
// since the copy lives elsewhere; with an empty path, a file holding only
// plugins: {mode: warn}. The Node reads the copy at start, so whatever
// else the file gets wrong still refuses it there.
func WarnPlugins(ctx context.Context, path string) ([]byte, error) {
	doc := &trustPolicyDocument{}
	if path != "" {
		data, err := os.ReadFile(path) //nolint:gosec // G304: the trust policy file the developer names in RURALZ_TRUST_POLICY_FILE.
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
		}
		if doc, err = decodeTrustPolicy(ctx, data, path); err != nil {
			return nil, err
		}
		dir := filepath.Dir(path)
		abs := func(p string) string {
			if p == "" || filepath.IsAbs(p) {
				return p
			}
			return filepath.Join(dir, p)
		}
		doc.TrustedRoot = abs(doc.TrustedRoot)
		for _, pd := range []*policyDocument{doc.Revisions, doc.Plugins} {
			if pd == nil {
				continue
			}
			for i, k := range pd.Keys {
				pd.Keys[i] = abs(k)
			}
		}
	}
	if doc.Plugins == nil {
		doc.Plugins = &policyDocument{}
	}
	doc.Plugins.Mode = "warn"
	return json.Marshal(doc)
}
