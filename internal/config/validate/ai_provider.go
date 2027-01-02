// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"errors"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiProvider checks an AIProvider
// (docs/architecture/02-configuration-model.md "AIProvider"): a baseUrl that
// is an https URL with nothing behind its path (RZ-CFG-058) and, each
// RZ-CFG-005, a baseUrl where nothing else
// names a place, the credentials its dialect takes, the values of
// allowedBetas, the ratios of tokenEstimate and the tools of
// pricing.serverTools. The schema holds what a dialect requires, the form of
// every decimal and currency, and the least aboveTokens.
func (u *unit) aiProvider() {
	p, ok := hub.Object[v1alpha1.AIProvider](u.r)
	if !ok || p == nil {
		return
	}
	sp := &p.Spec
	u.baseURL(sp)
	u.providerCredentials(sp)
	u.allowedBetas(sp)
	u.tokenEstimate(sp.TokenEstimate)
	u.serverTools(sp)
}

// baseURL checks where a provider is called: every call runs over TLS, an
// ollama server's included, and adds its path to the URL, and an API key of
// Amazon Bedrock tells no AWS Region whose endpoint could be the default.
func (u *unit) baseURL(sp *v1alpha1.AIProviderSpec) {
	at := specPath(diag.Field("baseUrl"))
	switch {
	case sp.BaseURL != "" || u.f.node(at) != nil:
		_, err := provider.ParseBaseURL(sp.BaseURL)
		switch {
		case err == nil:
		case errors.Is(err, provider.ErrUserInfo):
			// The user information may be a secret, so the message leaves it out.
			u.report(CodeProviderURL, at, "baseUrl "+err.Error()+", which no call sends", "authenticate to the provider by credentials", nil)
		case errors.Is(err, provider.ErrNotBase):
			u.report(CodeProviderURL, at, "baseUrl "+quote(sp.BaseURL)+" "+err.Error()+", and every call adds the path of its operation to it",
				"write the URL without ? and #", nil)
		default:
			u.report(CodeProviderURL, at, "baseUrl "+quote(sp.BaseURL)+" "+err.Error(), "every call to a provider runs over TLS", nil)
		}
	case sp.Dialect == v1alpha1.AIDialectBedrock && provider.BaseURL(sp) == "":
		u.report(CodeSchema, at, "a bedrock provider without credentials.sigv4 needs a baseUrl, since nothing names its AWS Region",
			"such as https://bedrock-runtime.eu-central-1.amazonaws.com", nil)
	default:
	}
}

// providerCredentials checks the credentials of a provider: sigv4 on
// dialect bedrock only and oauth2 on every other, each under the rules of
// the auth.upstream-* Policy type that shares its fields, whose injected
// check reads an AIProvider too. Credentials the dialect does not take are
// one finding, their fields left alone.
func (u *unit) providerCredentials(sp *v1alpha1.AIProviderSpec) {
	c := sp.Credentials
	if c == nil {
		return
	}
	base := specPath(diag.Field("credentials"))
	bedrock := sp.Dialect == v1alpha1.AIDialectBedrock
	switch {
	case c.SigV4 != nil && !bedrock:
		u.report(CodeSchema, base.Append(diag.Field("sigv4")),
			"credentials.sigv4 signs for Amazon Bedrock, and this provider has dialect "+string(sp.Dialect), "use apiKey or oauth2", nil)
	case c.SigV4 != nil:
		u.check(v1alpha1.PolicyTypeAuthUpstreamSigV4)
	case c.OAuth2 != nil && bedrock:
		u.report(CodeSchema, base.Append(diag.Field("oauth2")),
			"credentials.oauth2 sends an OAuth2 access token, which dialect bedrock does not take", "use sigv4, or apiKey for a Bedrock API key", nil)
	case c.OAuth2 != nil:
		u.check(v1alpha1.PolicyTypeAuthUpstreamOAuth2)
	default:
	}
}

// allowedBetas checks the beta values a client may send: only a dialect whose
// requests name some, in a header or, on bedrock, in the anthropic_beta of a
// Converse or InvokeModel body, has any, and each entry is one value, as a member
// of the header's comma-separated list is.
func (u *unit) allowedBetas(sp *v1alpha1.AIProviderSpec) {
	if len(sp.AllowedBetas) == 0 {
		return
	}
	at := specPath(diag.Field("allowedBetas"))
	if !provider.Betas(sp.Dialect) {
		u.report(CodeSchema, at, "allowedBetas are the beta values of a request, and one of dialect "+string(sp.Dialect)+" has none",
			"only the dialects anthropic, openai and bedrock have them", nil)
		return
	}
	for _, b := range sp.AllowedBetas {
		u.w.charge(1)
		if why := betaProblem(b); why != "" {
			u.report(CodeSchema, at.Append(diag.Item(b)), "allowedBetas entry "+quote(b)+" "+why,
				"write each value a client may send as an entry of its own", nil)
		}
	}
}

// betaProblem says why b is not one beta value, or "".
func betaProblem(b string) string {
	switch {
	case b == "":
		return "is empty"
	case strings.Contains(b, ","):
		return "holds a comma"
	case strings.Contains(b, " "):
		return "holds a space"
	case strings.ContainsFunc(b, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return "holds a control byte"
	default:
		return ""
	}
}

// tokenEstimate checks that every ratio is above zero: a zero one would
// estimate every request at no token at all.
func (u *unit) tokenEstimate(e *v1alpha1.TokenEstimate) {
	if e == nil {
		return
	}
	base := specPath(diag.Field("tokenEstimate"))
	above := func(at diag.Path, ratio v1alpha1.Decimal) {
		u.w.charge(1)
		if !strings.ContainsAny(string(ratio), "123456789") {
			u.report(CodeSchema, at, "tokenEstimate ratio "+quote(string(ratio))+" is not above zero", "", nil)
		}
	}
	if e.Ratio != nil {
		above(base.Append(diag.Field("ratio")), *e.Ratio)
	}
	for _, m := range e.Models {
		above(base.Append(diag.Field("models"), diag.Keyed("model", m.Model), diag.Field("ratio")), m.Ratio)
	}
}

// serverTools checks that the usage of the provider's dialect counts the
// calls of every server tool it prices: the price of any other would never
// apply.
func (u *unit) serverTools(sp *v1alpha1.AIProviderSpec) {
	if sp.Pricing == nil {
		return
	}
	reported := provider.ServerTools(sp.Dialect)
	for _, t := range sp.Pricing.ServerTools {
		u.w.charge(1)
		if slices.Contains(reported, t.Tool) {
			continue
		}
		u.report(CodeSchema, specPath(diag.Field("pricing"), diag.Field("serverTools"), diag.Keyed("tool", string(t.Tool)), diag.Field("tool")),
			"the usage of dialect "+string(sp.Dialect)+" never reports "+string(t.Tool)+" calls, so this price never applies",
			"openai reports web_search, and anthropic web_search and web_fetch", nil)
	}
}

// provider returns the AIProvider name with its spec, nil when none
// resolves, which is the finding of the reference (RZ-CFG-009).
func (u *unit) provider(name string) (*hub.Resource, *v1alpha1.AIProviderSpec) {
	u.w.charge(1)
	r, ok := u.ix.lookup(v1alpha1.KindAIProvider, name)
	if !ok {
		return nil, nil
	}
	p, ok := hub.Object[v1alpha1.AIProvider](r)
	if !ok || p == nil {
		return nil, nil
	}
	return r, &p.Spec
}

// in returns the location of path in r, another resource of the Bundle, or
// that of its nearest authored ancestor there.
func (u *unit) in(r *hub.Resource, path diag.Path) diag.Location {
	return u.l.newFinder(r, u.w).path(path)
}
