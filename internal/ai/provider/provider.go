// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package provider says what the Node knows of the LLM provider account
// that an AIProvider describes
// (docs/architecture/02-configuration-model.md "AIProvider"): where it is
// called, what its dialect offers, which header fields hold credentials
// and what it prices. Validation binds the account's secrets to the place
// it is called at, and the Node sends them nowhere else.
package provider

import (
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/awspartition"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What is wrong with a base URL that the Node never calls. The caller names the
// field.
var (
	// ErrNotHTTPS is one that is no absolute https URL with a host: every call to
	// a provider runs over TLS.
	ErrNotHTTPS = errors.New("is not an https URL")
	// ErrUserInfo is one with a user name or a password, which no call sends: the
	// credentials of an AIProvider alone authenticate to it. Whoever reports it
	// leaves the URL out, which may hold a secret.
	ErrUserInfo = errors.New("holds user information")
	// ErrNotBase is one with a query or a fragment, behind which no path fits.
	ErrNotBase = errors.New("has a query or a fragment")
)

// ParseBaseURL parses raw, the base URL of a provider: an https URL with a host
// and, where the API is served behind one, a path
// (docs/architecture/02-configuration-model.md "AIProvider"). It refuses any
// other one with ErrNotHTTPS, ErrUserInfo or ErrNotBase.
func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "":
		return nil, ErrNotHTTPS
	case u.User != nil:
		return nil, ErrUserInfo
	case strings.ContainsAny(raw, "?#"):
		return nil, ErrNotBase
	default:
		return u, nil
	}
}

// BaseURL returns the base URL the Node calls the provider p at: its
// baseUrl, else the public API of its dialect, which for bedrock is that of
// the AWS Region credentials.sigv4 signs for. It is "" where nothing names
// one: an ollama server runs where its operator puts it, and the API key of
// a bedrock provider tells no Region.
func BaseURL(p *v1alpha1.AIProviderSpec) string {
	if p.BaseURL != "" {
		return p.BaseURL
	}
	switch p.Dialect {
	case v1alpha1.AIDialectOpenAI:
		return "https://api.openai.com"
	case v1alpha1.AIDialectAnthropic:
		return "https://api.anthropic.com"
	case v1alpha1.AIDialectGemini:
		return "https://generativelanguage.googleapis.com"
	case v1alpha1.AIDialectMistral:
		return "https://api.mistral.ai"
	case v1alpha1.AIDialectBedrock:
		if p.Credentials == nil || p.Credentials.SigV4 == nil || p.Credentials.SigV4.Region == "" {
			return ""
		}
		region := p.Credentials.SigV4.Region
		return "https://bedrock-runtime." + region + "." + awspartition.Domain(region)
	default:
		return ""
	}
}

// RunsGuardrails reports whether the provider p runs a guardrail that the header of a
// request in the API of OpenAI names. The runtime endpoints of Amazon Bedrock do, and no
// other server of that API, its mantle endpoints included
// (https://docs.aws.amazon.com/bedrock/latest/userguide/endpoints.html).
func RunsGuardrails(p *v1alpha1.AIProviderSpec) bool {
	u, err := url.Parse(p.BaseURL)
	return err == nil && p.Dialect == v1alpha1.AIDialectOpenAI && bedrockRuntime(u.Hostname())
}

// bedrockRuntime reports whether host is a name that AWS gives a runtime endpoint of
// Bedrock: that of a Region, over IPv4 alone or IPv6 too, FIPS or not, or that of an
// interface endpoint in a VPC.
func bedrockRuntime(host string) bool {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(host), "."), ".")
	inside := ""
	if strings.HasPrefix(labels[0], "vpce-") {
		labels, inside = labels[1:], "vpce."
	}
	if len(labels) < 3 || labels[0] != "bedrock-runtime" && labels[0] != "bedrock-runtime-fips" {
		return false
	}
	domain := strings.Join(labels[2:], ".")
	return domain == inside+awspartition.Domain(labels[1]) || inside == "" && domain == "api.aws"
}

// CallURL returns the URL at which the provider of dialect d with the base URL
// base, one that ParseBaseURL accepts, serves path, the escaped path of an
// operation of its API, with query, a raw query. The path follows that of base.
// The path of a gemini base that holds a version of the API, as that of Gemini
// models on Vertex AI does, stands for the version path starts with
// (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and estimates").
// base itself does not change.
func CallURL(d v1alpha1.AIDialect, base *url.URL, path, query string) (*url.URL, error) {
	if d == v1alpha1.AIDialectGemini && slices.ContainsFunc(strings.Split(base.Path, "/"), version) {
		if first, rest, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/"); ok && version(first) {
			path = "/" + rest
		}
	}
	u := *base
	u.RawPath, u.RawQuery = strings.TrimRight(base.EscapedPath(), "/")+path, query
	var err error
	if u.Path, err = url.PathUnescape(u.RawPath); err != nil {
		return nil, err
	}
	return &u, nil
}

// version reports whether segment, one of a path, is the version of an API,
// such as v1 or v1beta1.
func version(segment string) bool {
	const digits = "0123456789"
	number, ok := strings.CutPrefix(segment, "v")
	stage := strings.TrimLeft(number, digits)
	return ok && stage != number && slices.Contains([]string{"", "alpha", "beta"}, strings.TrimRight(stage, digits))
}
