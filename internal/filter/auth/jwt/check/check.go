// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the auth.jwt Policy type
// (docs/architecture/02-configuration-model.md "Semantic validation"):
// the config rules the schema cannot state, which stage H runs in every
// binary through internal/filter/builtin/checks.Table(), and which the
// auth.jwt Filter's Build refuses from the same rule set. It lives beside
// the Filter rather than in it because the Filter links jwx, a module
// cmd/ruralz must not link, while checks.Table() links into all three
// binaries (docs/engineering/02-repository-layout-and-conventions.md
// "Package layers"). It imports the standard library and configuration
// contracts only, reads no file and opens no connection.
package check

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes of the findings, each registered in internal/errcode.
const (
	// CodeHTTPS is an issuers[].jwksUrl that is not an absolute https URL
	// with a host.
	CodeHTTPS = "RZ-CFG-037"
	// CodeSchema is any other config rule: no issuers, an issuer that is
	// empty, named twice or without audiences, or a challenge whose parameters
	// no client can use.
	CodeSchema = "RZ-CFG-005"
)

var _ hub.PolicyCheck = Check

// Finding is one rule an auth.jwt config breaks.
type Finding struct {
	// Code is CodeSchema, or CodeHTTPS for a jwksUrl.
	Code string
	// Path is the key-aware path under spec.config.
	Path diag.Path
	// Message is the message Check reports.
	Message string
	// Issuer and Cause are the issuer and the error of a jwksUrl finding,
	// which Err wraps.
	Issuer string
	Cause  error
}

// Err returns the error the auth.jwt Factory refuses the config with: the
// code and "auth.jwt: <message>", or for a jwksUrl "auth.jwt: issuer
// <issuer>: <cause>".
func (f Finding) Err() error {
	if f.Code == CodeHTTPS && f.Cause != nil {
		return errcode.Wrap(CodeHTTPS, fmt.Errorf("auth.jwt: issuer %q: %w", f.Issuer, f.Cause))
	}
	return errcode.Errorf(f.Code, "auth.jwt: %s", f.Message)
}

// Findings returns every rule cfg breaks beyond the schema: those of its
// issuers (issuerFindings), then those of its challenge (challengeFindings).
// The Factory refuses the first and Check reports them all, so an offline
// run reports what activation refuses. A nil cfg has no findings.
func Findings(cfg *v1alpha1.AuthJWTConfig) []Finding {
	if cfg == nil {
		return nil
	}
	return append(issuerFindings(cfg.Issuers), challengeFindings(cfg.Challenge)...)
}

// issuerFindings returns the rules that list breaks, in issuer order and,
// within an issuer, in rule order: at least one issuer; a non-empty issuer,
// named once, with at least one audience (CodeSchema); a jwksUrl that is an
// absolute https URL with a host (CodeHTTPS, TB-10).
func issuerFindings(list []v1alpha1.JWTIssuer) []Finding {
	issuers := diag.Path{diag.Field("issuers")}
	if len(list) == 0 {
		return []Finding{{Code: CodeSchema, Path: issuers, Message: "config.issuers is empty"}}
	}
	var out []Finding
	seen := make(map[string]bool, len(list))
	for _, is := range list {
		entry := issuers.Append(diag.Keyed("issuer", is.Issuer))
		if is.Issuer == "" {
			out = append(out, Finding{Code: CodeSchema, Path: entry.Append(diag.Field("issuer")), Message: "config.issuers has an empty issuer"})
		} else if seen[is.Issuer] {
			out = append(out, Finding{Code: CodeSchema, Path: entry, Message: "issuer " + strconv.Quote(is.Issuer) + " is listed twice"})
		}
		seen[is.Issuer] = true
		if len(is.Audiences) == 0 {
			out = append(out, Finding{Code: CodeSchema, Path: entry.Append(diag.Field("audiences")), Message: "issuer " + strconv.Quote(is.Issuer) + " has no audiences"})
		}
		if err := checkJWKSURL(is.JWKSURL); err != nil {
			out = append(out, Finding{Code: CodeHTTPS, Path: entry.Append(diag.Field("jwksUrl")), Message: err.Error(), Issuer: is.Issuer, Cause: err})
		}
	}
	return out
}

// challengeFindings returns the rules that the challenge c breaks
// (CodeSchema): it has at least one parameter; its resourceMetadata is a URL
// that a client can fetch without a credential (checkMetadataURL), and each
// of its scopes is a scope-token of RFC 6749 section 3.3. A nil c breaks
// none.
func challengeFindings(c *v1alpha1.JWTChallenge) []Finding {
	if c == nil {
		return nil
	}
	challenge := diag.Path{diag.Field("challenge")}
	if c.ResourceMetadata == nil && len(c.Scopes) == 0 {
		return []Finding{{Code: CodeSchema, Path: challenge, Message: "config.challenge sets neither resourceMetadata nor a scope"}}
	}
	var out []Finding
	if c.ResourceMetadata != nil {
		if err := checkMetadataURL(*c.ResourceMetadata); err != nil {
			out = append(out, Finding{Code: CodeSchema, Path: challenge.Append(diag.Field("resourceMetadata")), Message: err.Error()})
		}
	}
	for _, s := range c.Scopes {
		msg := ""
		switch {
		case s == "":
			msg = "config.challenge.scopes has an empty scope"
		case !isScopeToken(s):
			msg = "scope " + strconv.Quote(s) + " has a character that no OAuth 2.0 scope has"
		default:
			continue
		}
		out = append(out, Finding{Code: CodeSchema, Path: challenge.Append(diag.Field("scopes"), diag.Item(s)), Message: msg})
	}
	return out
}

// Check is the offline check of an auth.jwt Policy (a hub.PolicyCheck run
// at stage H by every binary): every finding the Factory refuses, at its
// path under spec.config. An issuer that is empty, named twice or without
// audiences and a challenge that no client can use are RZ-CFG-005; a jwksUrl
// that is not an absolute https URL with a host is RZ-CFG-037 at
// spec.config.issuers[issuer=<issuer>].jwksUrl.
// A resource whose Config is not a decoded AuthJWTConfig yields nothing;
// the schema reports missing and malformed members. A nil loc places
// findings at no location.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AuthJWTConfig)
	if !ok || cfg == nil {
		return
	}
	for _, f := range Findings(cfg) {
		p := diag.Path{diag.Field("spec"), diag.Field("config")}.Append(f.Path...)
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code:     f.Code,
			Severity: diag.SeverityError,
			Location: l,
			Resource: r.ResourceID(),
			Path:     p,
			Message:  f.Message,
		})
	}
}

// checkJWKSURL returns an error unless s is an absolute https URL with a
// host (TB-10); the scheme compares ignoring case.
func checkJWKSURL(s string) error {
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return errors.New("jwksUrl is not a URL")
	case u.Scheme != "https" || u.Opaque != "":
		return errors.New("jwksUrl is not an https URL")
	case u.Hostname() == "":
		return errors.New("jwksUrl has no host")
	}
	return nil
}

// checkMetadataURL returns an error unless s is an absolute https URL with a
// host, of the characters a URL has (RFC 3986 section 2), without user
// information and without a fragment: every client that gets a 401 reads it,
// and fetches the document it names. The error leaves the URL out, whose user
// information may be a secret.
func checkMetadataURL(s string) error {
	u, err := url.Parse(s)
	switch {
	case err != nil, u.Scheme != "https", u.Opaque != "", strings.ContainsFunc(s, notInURL):
		return errors.New("config.challenge.resourceMetadata is not an absolute https URL")
	case u.User != nil:
		return errors.New("config.challenge.resourceMetadata holds user information")
	case u.Hostname() == "":
		return errors.New("config.challenge.resourceMetadata has no host")
	case strings.Contains(s, "#"):
		return errors.New("config.challenge.resourceMetadata has a fragment")
	}
	return nil
}

// notInURL reports whether r is no character of a URL (RFC 3986 section 2).
func notInURL(r rune) bool {
	return r <= ' ' || r >= 0x7f || strings.ContainsRune("\"<>\\^`{|}", r)
}

// isScopeToken reports whether s is a scope-token (RFC 6749 section 3.3): one
// or more visible ASCII characters other than the double quote and the
// backslash.
func isScopeToken(s string) bool {
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return s != ""
}
