// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the auth.upstream-sigv4 Policy
// type (docs/architecture/08-security-and-identity.md "Upstream
// authentication"), which every binary links through checks.Table(). It
// lives apart from the Filter, which links aws-sdk-go-v2, so the offline
// checks import no module the CLI does not link
// (docs/engineering/02-repository-layout-and-conventions.md); the
// Filter's Build refuses the same configs through Problem.
package check

import (
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is the code of every rule: a config the Filter cannot use.
const CodeConfig = "RZ-CFG-005"

// The rules Check states; their messages name fields, never values.
var (
	// ErrRegion is a config.region that is not one host name label.
	ErrRegion = errors.New("is not an AWS region name: one host name label of lower-case letters, digits and hyphens")
	// ErrSource is a config.credentials value this release does not
	// serve.
	ErrSource = errors.New("is not a credential source this release serves")
	// ErrMissing is a field the credential source requires and the
	// config lacks.
	ErrMissing = errors.New("is required by credentials")
	// ErrNotTaken is a field the credential source does not take.
	ErrNotTaken = errors.New("is not taken by credentials")
)

// configError is one rule a config breaks, at config.<field>, under the
// config's credential source.
type configError struct {
	field  string
	source v1alpha1.SigV4Credentials
	err    error
}

// sourceFields returns the config fields each credential source takes and
// which of them it requires (docs/architecture/02-configuration-model.md
// "Registered from feature documents"): webIdentityTokenFile has a
// default, and instance-metadata takes none.
func sourceFields(s v1alpha1.SigV4Credentials) (takes, requires []string) {
	switch s {
	case v1alpha1.SigV4CredentialsStatic:
		return []string{"accessKeyId", "secretAccessKey", "sessionToken"}, []string{"accessKeyId", "secretAccessKey"}
	case v1alpha1.SigV4CredentialsWebIdentity:
		return []string{"roleArn", "webIdentityTokenFile"}, []string{"roleArn"}
	default:
		return nil, nil
	}
}

// presentFields returns the source-specific fields cfg holds, in field
// order.
func presentFields(cfg *v1alpha1.AuthUpstreamSigV4Config) []string {
	var out []string
	add := func(name string, present bool) {
		if present {
			out = append(out, name)
		}
	}
	add("accessKeyId", cfg.AccessKeyID != "")
	add("secretAccessKey", cfg.SecretAccessKey != nil)
	add("sessionToken", cfg.SessionToken != nil)
	add("roleArn", cfg.RoleARN != "")
	add("webIdentityTokenFile", cfg.WebIdentityTokenFile != "")
	return out
}

// configErrors returns every rule cfg breaks, each RZ-CFG-005: a region
// that cannot form the regional STS host name, which every source signs
// with; a credentials value this release does not serve; then each field
// the source does not take, and each it misses, in field order.
func configErrors(cfg *v1alpha1.AuthUpstreamSigV4Config) []configError {
	var out []configError
	if !regionName(cfg.Region) {
		out = append(out, configError{"region", cfg.Credentials, ErrRegion})
	}
	switch cfg.Credentials {
	case v1alpha1.SigV4CredentialsStatic, v1alpha1.SigV4CredentialsWebIdentity, v1alpha1.SigV4CredentialsInstanceMetadata:
	default:
		return append(out, configError{"credentials", cfg.Credentials, ErrSource})
	}
	takes, requires := sourceFields(cfg.Credentials)
	present := presentFields(cfg)
	for _, f := range present {
		if !slices.Contains(takes, f) {
			out = append(out, configError{f, cfg.Credentials, ErrNotTaken})
		}
	}
	for _, f := range requires {
		if !slices.Contains(present, f) {
			out = append(out, configError{f, cfg.Credentials, ErrMissing})
		}
	}
	return out
}

// regionName reports a region that is one host name label: 1 to 63
// lower-case letters, digits and hyphens, starting and ending with a
// letter or digit, so the STS host built from it names only that region.
func regionName(r string) bool {
	if r == "" || len(r) > 63 || r[0] == '-' || r[len(r)-1] == '-' {
		return false
	}
	for i := range len(r) {
		if c := r[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// messageOf returns the diagnostic message of e: a field the source
// misses or does not take names both.
func messageOf(e configError) string {
	if errors.Is(e.err, ErrMissing) || errors.Is(e.err, ErrNotTaken) {
		return "config." + e.field + " " + e.err.Error() + " " + string(e.source)
	}
	return "config." + e.field + " " + e.err.Error()
}

// ruleError is the Factory's refusal of a configError: its text is the
// diagnostic message Check reports, and it unwraps to the rule.
type ruleError struct {
	msg  string
	rule error
}

func (e *ruleError) Error() string { return e.msg }
func (e *ruleError) Unwrap() error { return e.rule }

// Problem returns the first rule cfg breaks as the RZ-CFG-005 the Filter's
// Factory refuses it with, unwrapping to the rule's error; nil for a
// config Check accepts.
func Problem(cfg *v1alpha1.AuthUpstreamSigV4Config) error {
	errs := configErrors(cfg)
	if len(errs) == 0 {
		return nil
	}
	return errcode.Wrap(CodeConfig, &ruleError{msg: messageOf(errs[0]), rule: errs[0].err})
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an auth.upstream-sigv4 Policy (a
// hub.PolicyCheck run at stage H by every binary), reporting each rule of
// configErrors at its spec.config field as RZ-CFG-005, exactly as the
// Factory refuses them on a Node. A missing field is reported at its path,
// which loc maps to the nearest authored ancestor. It reads no file or
// network. A resource whose Config is not a decoded
// AuthUpstreamSigV4Config yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AuthUpstreamSigV4Config)
	if !ok || cfg == nil {
		return
	}
	for _, e := range configErrors(cfg) {
		p := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field(e.field)}
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code:     CodeConfig,
			Severity: diag.SeverityError,
			Location: l,
			Resource: &diag.ResourceID{Kind: string(r.Kind), Name: r.Name},
			Path:     p,
			Message:  messageOf(e),
		})
	}
}
