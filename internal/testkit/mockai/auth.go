// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Credentials are what the account of the mock knows. Any of them passes, so
// a test can rotate one after the other. A call that carries a credential
// header field or a credential in its query beside the one that passes is
// refused, whichever provider the field belongs to: nothing a client sent
// may reach a provider
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries").
type Credentials struct {
	// APIKey is taken in the field of the dialect: x-api-key of anthropic,
	// x-goog-api-key of gemini, Authorization: Bearer of the others.
	APIKey string
	// Token reports whether an OAuth2 access token is good, which every
	// dialect but bedrock takes as Authorization: Bearer. It is called
	// concurrently.
	Token func(token string) bool
	// AWS are the keys a call of bedrock may be signed with, for the service
	// bedrock in Region.
	AWS    awssig.Keys
	Region string
}

// none reports whether c lets nothing pass, which only an ollama server
// without authentication does.
func (c *Credentials) none() bool {
	return c.APIKey == "" && c.Token == nil && c.AWS.AccessKeyID == ""
}

// validate checks c for the dialect d.
func (c *Credentials) validate(d v1alpha1.AIDialect) error {
	bedrock := d == v1alpha1.AIDialectBedrock
	switch {
	case c.none() && d != v1alpha1.AIDialectOllama:
		return fmt.Errorf("no Credentials, without which %s takes no call", d)
	case c.Token != nil && bedrock:
		return errors.New("bedrock takes no OAuth2 token")
	case c.AWS != (awssig.Keys{}) && !bedrock:
		return fmt.Errorf("%s takes no AWS signature", d)
	case c.AWS.AccessKeyID != "" && c.Region == "":
		return errors.New("AWS keys without the Region they sign for")
	}
	return nil
}

// Auth is how a call authenticated.
type Auth string

// The ways to authenticate.
const (
	// AuthNone is a call that carried no credential.
	AuthNone Auth = ""
	// AuthKey is a call with the API key.
	AuthKey Auth = "key"
	// AuthToken is a call with an OAuth2 access token.
	AuthToken Auth = "token"
	// AuthSignature is a call signed with the AWS keys.
	AuthSignature Auth = "signature"
)

// keyField is the header field in which the dialect d takes its key, and
// what stands before the key. It is the one field that the design names, so
// a key in another field that a provider takes one in, such as a bearer
// token for anthropic, does not pass.
func keyField(d v1alpha1.AIDialect) (field, scheme string) {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return "X-Api-Key", "" // https://platform.claude.com/docs/en/api/overview
	case v1alpha1.AIDialectGemini:
		return "X-Goog-Api-Key", "" // https://ai.google.dev/gemini-api/docs/api-key
	default:
		return "Authorization", "Bearer "
	}
}

// credentialFields returns the credentials that r, whose body was read,
// carries, by the name of the header field, the trailer field or the query
// parameter, sorted.
func credentialFields(r *http.Request) []string {
	var out []string
	credential := func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasPrefix(lower, "x-amz-") ||
			slices.Contains([]string{"authorization", "proxy-authorization", "x-api-key", "x-goog-api-key", "api-key", "cookie"}, lower)
	}
	for name := range r.Header {
		if credential(name) {
			out = append(out, name)
		}
	}
	for name := range r.Trailer {
		if credential(name) {
			out = append(out, "trailer "+name)
		}
	}
	query, _ := url.ParseQuery(r.URL.RawQuery)
	for name := range query {
		if slices.Contains([]string{"key", "access_token", "api_key", "X-Amz-Signature", "X-Amz-Credential", "X-Amz-Security-Token"}, name) {
			out = append(out, "?"+name)
		}
	}
	slices.Sort(out)
	return out
}

// authenticate checks the credentials of r, whose body was body. It returns
// how r authenticated and, for a signed call, what it was signed with; or
// why the account refuses it.
func (c *Credentials) authenticate(d v1alpha1.AIDialect, r *http.Request, body []byte) (Auth, awssig.Signature, error) {
	fields := credentialFields(r)
	if len(fields) == 0 {
		if c.none() {
			return AuthNone, awssig.Signature{}, nil
		}
		return AuthNone, awssig.Signature{}, errors.New("the call carries no credential")
	}
	auth := r.Header.Values("Authorization")
	if len(auth) == 1 && strings.HasPrefix(auth[0], "AWS4-") {
		return c.signed(r, body, fields)
	}
	field, scheme := keyField(d)
	for _, x := range []struct {
		how    Auth
		field  string
		scheme string
		good   func(string) bool
	}{
		{AuthKey, field, scheme, func(s string) bool { return c.APIKey != "" && s == c.APIKey }},
		{AuthToken, "Authorization", "Bearer ", func(s string) bool { return c.Token != nil && c.Token(s) }},
	} {
		v := r.Header.Values(x.field)
		if len(v) != 1 {
			continue
		}
		if secret, ok := strings.CutPrefix(v[0], x.scheme); !ok || !x.good(secret) {
			continue
		}
		if len(fields) > 1 {
			return AuthNone, awssig.Signature{}, fmt.Errorf("beside %s the call carries the credentials %q", x.field, fields)
		}
		return x.how, awssig.Signature{}, nil
	}
	return AuthNone, awssig.Signature{}, fmt.Errorf("none of the credentials the call carries in %q passes", fields)
}

// signed checks the AWS signature of r, beside which only the x-amz-* fields
// that belong to it may stand.
func (c *Credentials) signed(r *http.Request, body []byte, fields []string) (Auth, awssig.Signature, error) {
	if c.AWS.AccessKeyID == "" {
		return AuthNone, awssig.Signature{}, errors.New("the account has no AWS keys")
	}
	s, err := awssig.Verify(r, body, c.AWS)
	if err != nil {
		return AuthNone, awssig.Signature{}, err
	}
	if s.Service != "bedrock" || s.Region != c.Region {
		return AuthNone, s, fmt.Errorf("the call is signed for the service %q in %q, not for bedrock in %q", s.Service, s.Region, c.Region)
	}
	for _, f := range fields {
		if !slices.Contains([]string{"Authorization", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"}, f) {
			return AuthNone, s, fmt.Errorf("beside its signature the call carries %s", f)
		}
	}
	return AuthSignature, s, nil
}
