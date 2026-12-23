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
	"github.com/ravindu-rev/ruralz/internal/jsonval"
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
	key := func(at, name string) (*PublicKey, error) {
		raw, err := readFile(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		pk, err := ParsePublicKey(raw)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", at, name, err)
		}
		return pk, nil
	}
	if out.Revisions, err = policyOf(doc.Revisions, "revisions", false, tr, key); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
	}
	if out.Plugins, err = policyOf(doc.Plugins, "plugins", true, tr, key); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTrustPolicyFile, err)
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

// policyOf converts one policy document, named member in its errors;
// absent means enforce with nothing trusted. warn is a mode of the Plugin
// trust policy only. key returns the trusted key an entry of keys names,
// at being that entry's place.
func policyOf(d *policyDocument, member string, warnAllowed bool, tr *TrustedRoot, key func(at, entry string) (*PublicKey, error)) (Policy, error) {
	p := Policy{Mode: ModeEnforce}
	if d == nil {
		return p, nil
	}
	switch d.Mode {
	case "", "enforce":
	case "off":
		p.Mode = ModeOff
	case "warn":
		if !warnAllowed {
			return Policy{}, fmt.Errorf("%s.mode warn is a mode of plugins only; want enforce or off", member)
		}
		p.Mode = ModeWarn
	default:
		want := "enforce or off"
		if warnAllowed {
			want = "enforce, warn or off"
		}
		return Policy{}, fmt.Errorf("%s.mode %q: want %s", member, d.Mode, want)
	}
	for _, id := range d.Identities {
		p.Identities = append(p.Identities, Identity(id))
	}
	for i, k := range d.Keys {
		at := fmt.Sprintf("%s.keys[%d]", member, i)
		if k == "" {
			return Policy{}, fmt.Errorf("%s is empty", at)
		}
		pk, err := key(at, k)
		if err != nil {
			return Policy{}, err
		}
		p.Keys = append(p.Keys, pk)
	}
	if len(p.Identities) > 0 {
		p.Root = tr
	}
	if _, err := NewSigstoreVerifier(p); err != nil {
		return Policy{}, fmt.Errorf("%s: %w", member, err)
	}
	return p, nil
}

// hasIdentities reports whether d names keyless identities.
func hasIdentities(d *policyDocument) bool { return d != nil && len(d.Identities) > 0 }

// pluginTrustMember names the Control-mode Plugin trust policy in errors.
const pluginTrustMember = "pluginTrustPolicy"

// maxPluginTrustDepth bounds the nesting of a Plugin trust policy, whose
// deepest member is its Sigstore trusted root.
const maxPluginTrustDepth = 32

// pluginTrustDocument is the form of pluginTrustPolicy, decoded strictly:
// the members of the trust policy file's plugins and the trusted root,
// each key and the root itself in place of the path of its file.
type pluginTrustDocument struct {
	policyDocument
	TrustedRoot json.RawMessage `json:"trustedRoot"`
}

// ParsePluginTrustPolicy decodes the Control-mode Plugin trust policy
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"), the JSON object pluginTrustPolicy of an anchor set
// and, before that, of Ruralz Control's process configuration: the mode,
// identities[] and keys[] of plugins in the trust policy file, and
// trustedRoot. An anchor set names no file of a Node, so a key is its PEM
// text and the trusted root the Sigstore trusted root's JSON object. No
// data, as of an anchor set without the member, enforces and trusts
// nothing. An unknown member fails, since a later release could narrow a
// policy with it. Every error matches ErrPolicy.
func ParsePluginTrustPolicy(data []byte) (Policy, error) {
	fail := func(err error) (Policy, error) {
		return Policy{}, fmt.Errorf("%w: %s: %w", ErrPolicy, pluginTrustMember, err)
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return Policy{Mode: ModeEnforce}, nil
	}
	if err := jsonval.Validate(data, jsonval.ScanOptions{MaxDepth: maxPluginTrustDepth}); err != nil {
		return fail(err)
	}
	if data[0] != '{' {
		return fail(errors.New("not a JSON object"))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var doc pluginTrustDocument
	if err := dec.Decode(&doc); err != nil {
		return fail(err)
	}
	var tr *TrustedRoot
	switch {
	case len(doc.TrustedRoot) > 0:
		var err error
		if tr, err = ParseTrustedRoot(doc.TrustedRoot); err != nil {
			return fail(fmt.Errorf("trustedRoot: %w", err))
		}
	case len(doc.Identities) > 0:
		return fail(errors.New("keyless identities need trustedRoot, a Sigstore trusted root"))
	}
	p, err := policyOf(&doc.policyDocument, pluginTrustMember, true, tr, func(at, text string) (*PublicKey, error) {
		pk, err := ParsePublicKey([]byte(text))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		return pk, nil
	})
	if err != nil {
		if !errors.Is(err, ErrPolicy) {
			err = fmt.Errorf("%w: %w", ErrPolicy, err)
		}
		return Policy{}, err
	}
	return p, nil
}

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
