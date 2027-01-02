// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the auth.upstream-sigv4 Policy
// type (docs/architecture/08-security-and-identity.md "Upstream
// authentication"), which every binary links through checks.Table(). It
// lives apart from the Filter, which links aws-sdk-go-v2, so the offline
// checks import no module the CLI does not link
// (docs/engineering/02-repository-layout-and-conventions.md); the
// Filter's Build refuses the same configs through Problem. An AIProvider's
// credentials.sigv4 names its credential source with the same fields under
// the same rules (docs/architecture/02-configuration-model.md
// "AIProvider"), so Check and ProviderProblem hold it to them, and so do
// Check and BrokerProblem the messaging.credentials.sigv4 of an Upstream
// (docs/architecture/07-multi-protocol.md "Signing in to brokers").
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

// The rules Check states; a message starts with the field and names fields,
// never values.
var (
	// ErrRegion is a region that is not one host name label.
	ErrRegion = errors.New("is not an AWS region name: one host name label of lower-case letters, digits and hyphens")
	// ErrSource is a credential source this release does not serve.
	ErrSource = errors.New("is not a credential source this release serves")
	// ErrMissing is a field the credential source requires and the
	// config lacks.
	ErrMissing = errors.New("is required by the credential source")
	// ErrNotTaken is a field the credential source does not take.
	ErrNotTaken = errors.New("is not taken by the credential source")
)

// fieldSource is the field of a Policy's config that names the credential
// source.
const fieldSource = "credentials"

// configError is one rule a config breaks, at its field, under the config's
// credential source.
type configError struct {
	field  string
	source v1alpha1.SigV4Credentials
	err    error
}

// site is where a config sits: the path of its fields, the name its
// messages give it and its name for the field of the credential source.
type site struct {
	path         diag.Path
	name, source string
}

// policySite is the site of an auth.upstream-sigv4 Policy's config.
func policySite() site {
	return site{path: diag.Path{diag.Field("spec"), diag.Field("config")}, name: "config", source: fieldSource}
}

// providerSite is the site of an AIProvider's credentials.sigv4, whose
// field source names the credential source.
func providerSite() site {
	return site{
		path: diag.Path{diag.Field("spec"), diag.Field("credentials"), diag.Field("sigv4")},
		name: "credentials.sigv4", source: "source",
	}
}

// brokerSite is the site of an Upstream's messaging.credentials.sigv4, whose
// fields are those of an AIProvider's.
func brokerSite() site {
	return site{
		path: diag.Path{diag.Field("spec"), diag.Field("messaging"), diag.Field("credentials"), diag.Field("sigv4")},
		name: "messaging.credentials.sigv4", source: "source",
	}
}

// field returns the site's name of the config field f.
func (at site) field(f string) string {
	if f == fieldSource {
		return at.source
	}
	return f
}

// message returns the diagnostic message of e at the site: a field the
// source misses or does not take names both.
func (at site) message(e configError) string {
	field := at.name + "." + at.field(e.field) + " "
	switch {
	case errors.Is(e.err, ErrMissing):
		return field + "is required by " + at.source + " " + string(e.source)
	case errors.Is(e.err, ErrNotTaken):
		return field + "is not taken by " + at.source + " " + string(e.source)
	default:
		return field + e.err.Error()
	}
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
		return append(out, configError{fieldSource, cfg.Credentials, ErrSource})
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
	return problem(cfg, policySite())
}

// ProviderProblem is Problem for c, the credentials.sigv4 of an AIProvider.
func ProviderProblem(c *v1alpha1.AISigV4) error {
	return problem(ProviderConfig(c), providerSite())
}

// BrokerProblem is Problem for c, the messaging.credentials.sigv4 of an
// Upstream.
func BrokerProblem(c *v1alpha1.AISigV4) error {
	return problem(BrokerConfig(c), brokerSite())
}

// problem returns the first rule cfg, the config at a site, breaks.
func problem(cfg *v1alpha1.AuthUpstreamSigV4Config, at site) error {
	errs := configErrors(cfg)
	if len(errs) == 0 {
		return nil
	}
	return errcode.Wrap(CodeConfig, &ruleError{msg: at.message(errs[0]), rule: errs[0].err})
}

// ServiceBedrock is the service the attempts of a bedrock AIProvider are
// signed for.
const ServiceBedrock = "bedrock"

// ProviderConfig returns c, the credentials.sigv4 of a bedrock AIProvider,
// as the config of the auth.upstream-sigv4 Policy that signs alike: for the
// service bedrock and the Region of c, over the body, with the credentials
// of the source c names (docs/architecture/06-ai-llm-gateway.md
// "Credentials and trust boundaries").
func ProviderConfig(c *v1alpha1.AISigV4) *v1alpha1.AuthUpstreamSigV4Config {
	payload := v1alpha1.SigV4PayloadSigned
	cfg := BrokerConfig(c)
	cfg.Service, cfg.Payload = ServiceBedrock, &payload
	return cfg
}

// BrokerConfig returns c, the messaging.credentials.sigv4 of an Upstream, as
// the config of the Policy with the credentials of the source c names. It has
// no service and no payload, since the client of the broker signs.
func BrokerConfig(c *v1alpha1.AISigV4) *v1alpha1.AuthUpstreamSigV4Config {
	return &v1alpha1.AuthUpstreamSigV4Config{
		Region:               c.Region,
		Credentials:          c.Source,
		AccessKeyID:          c.AccessKeyID,
		SecretAccessKey:      c.SecretAccessKey,
		SessionToken:         c.SessionToken,
		RoleARN:              c.RoleARN,
		WebIdentityTokenFile: c.WebIdentityTokenFile,
	}
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an auth.upstream-sigv4 Policy (a
// hub.PolicyCheck run at stage H by every binary), reporting each rule of
// configErrors at its spec.config field as RZ-CFG-005, exactly as the
// Factory refuses them on a Node. On an AIProvider with credentials.sigv4
// it reports the same rules at spec.credentials.sigv4, and on an Upstream with
// messaging.credentials.sigv4 at spec.messaging.credentials.sigv4. A missing
// field is reported at its path, which loc maps to the nearest authored
// ancestor. It reads no file or network. A resource that holds none of them
// yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, at := configOf(r)
	if cfg == nil {
		return
	}
	for _, e := range configErrors(cfg) {
		p := at.path.Append(diag.Field(at.field(e.field)))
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
			Message:  at.message(e),
		})
	}
}

// configOf returns the config r holds and its site: the decoded config of
// an auth.upstream-sigv4 Policy, the credentials.sigv4 of an AIProvider or the
// messaging.credentials.sigv4 of an Upstream; nil for any other resource.
func configOf(r *hub.Resource) (*v1alpha1.AuthUpstreamSigV4Config, site) {
	if cfg, ok := r.Config.(*v1alpha1.AuthUpstreamSigV4Config); ok && cfg != nil {
		return cfg, policySite()
	}
	if p, ok := hub.Object[v1alpha1.AIProvider](r); ok && p != nil && p.Spec.Credentials != nil && p.Spec.Credentials.SigV4 != nil {
		return ProviderConfig(p.Spec.Credentials.SigV4), providerSite()
	}
	if u, ok := hub.Object[v1alpha1.Upstream](r); ok && u != nil && u.Spec.Messaging != nil && u.Spec.Messaging.Credentials != nil && u.Spec.Messaging.Credentials.SigV4 != nil {
		return BrokerConfig(u.Spec.Messaging.Credentials.SigV4), brokerSite()
	}
	return nil, site{}
}
