// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/awspartition"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// MaxResponseBytes caps the web identity token file and each STS and
// IMDSv2 response at 64 KiB, the auth.upstream-oauth2 token response cap;
// a larger one fails the fetch.
const MaxResponseBytes = 64 << 10

// IMDSAddress is the address of the instance metadata service, which only
// a RURALZ_FETCH_ALLOW entry holding 169.254.169.254 lets a Node reach
// (docs/architecture/08-security-and-identity.md "Secrets" rule 6).
const IMDSAddress = "http://169.254.169.254"

// Protocol values of AWS STS and IMDSv2.
const (
	stsAction    = "AssumeRoleWithWebIdentity"
	stsVersion   = "2011-06-15"
	formEncoding = "application/x-www-form-urlencoded; charset=utf-8"

	imdsTokenPath = "/latest/api/token" //nolint:gosec // G101: an IMDSv2 path, not a credential
	imdsRolesPath = "/latest/meta-data/iam/security-credentials/"
	// headerIMDSTTL asks IMDSv2 for a session token living
	// imdsTokenSeconds, long enough for the fetch that uses it alone;
	// headerIMDSToken sends it.
	headerIMDSTTL    = "X-Aws-Ec2-Metadata-Token-Ttl-Seconds"
	headerIMDSToken  = "X-Aws-Ec2-Metadata-Token" //nolint:gosec // G101: a header name, not a credential
	imdsTokenSeconds = "60"
	imdsSuccess      = "Success"
)

// Fetch failures. Their messages are fixed: a response is never echoed,
// since it may carry credentials, and a token never reaches one.
var (
	errTokenFileSize = tokenFile(errors.New("web identity token file exceeds 64 KiB"))
	errNoWebToken    = tokenFile(errors.New("web identity token file is empty"))
	errSTSMalformed  = invalid("STS response is not an AssumeRoleWithWebIdentity result")
	errIMDSMalformed = invalid("IMDSv2 credentials response is not a JSON object")
	errIMDSToken     = invalid("IMDSv2 answered no session token of visible ASCII characters")
	errNoRole        = invalid("IMDSv2 lists no IAM role for the instance")
	errIMDSCode      = invalid("IMDSv2 credentials Code is not Success")
	errNoKeys        = invalid("response has no access key ID, secret access key or session token")
	errKeyChars      = invalid("response access key ID or session token is not visible ASCII")
	errExpiration    = invalid("response Expiration is not an RFC 3339 time")
	errResponseSize  = invalid("response exceeds 64 KiB")
	errKeyless       = errors.New("the source is not keyless")
)

// tokenFile returns err as the failure of a fetch that has no web identity token
// to send.
func tokenFile(err error) error { return upstreamcred.Failure(emit.AIRefreshSecret, err) }

// invalid returns the failure of a fetch whose response holds no usable
// credentials.
func invalid(text string) error {
	return upstreamcred.Failure(emit.AIRefreshInvalid, errors.New(text))
}

// statusError is an answer other than 200.
type statusError struct {
	// service is "STS" or "IMDSv2".
	service string
	status  int
	// code is the STS error code when it is one of knownSTSCodes; "".
	code string
}

func (e *statusError) Error() string {
	msg := e.service + " answered status " + strconv.Itoa(e.status)
	if e.code != "" {
		msg += " with error " + e.code
	}
	return msg
}

// reason returns the reason that the fetch counts as: that of the status, or
// unavailable for an error code that asks for another try.
func (e *statusError) reason() int {
	switch e.code {
	case "IDPCommunicationError", "InternalFailure", "ServiceUnavailable", "Throttling":
		return emit.AIRefreshUnavailable
	default:
		return upstreamcred.ReasonOfStatus(e.status)
	}
}

// knownSTSCodes returns the STS error codes a fetch failure may name: the
// errors of AssumeRoleWithWebIdentity and the common ones STS answers.
// Only these are repeated, so no value a server chose reaches a log.
func knownSTSCodes() []string {
	return []string{
		"AccessDenied", "ExpiredTokenException", "IDPCommunicationError", "IDPRejectedClaim",
		"InternalFailure", "InvalidIdentityToken", "InvalidParameterValue", "MalformedPolicyDocument",
		"PackedPolicyTooLarge", "RegionDisabledException", "ServiceUnavailable", "Throttling", "ValidationError",
	}
}

// STSEndpoint returns the regional STS endpoint of region,
// https://sts.<region>.<domain>, the domain being that of the region's AWS
// partition (internal/awspartition).
func STSEndpoint(region string) string {
	return "https://sts." + region + "." + awspartition.Domain(region)
}

// awsSource obtains the keyless credentials of one Policy: the
// upstreamcred.Source of its registry entry.
type awsSource struct {
	p      keyless
	client *http.Client
}

var _ upstreamcred.Source = (*awsSource)(nil)

// Fetch implements upstreamcred.Source: web-identity exchanges the token
// file at STS, instance-metadata asks IMDSv2. The credential's Value is
// the *Credentials, its lifetime from start to the response's Expiration.
func (a *awsSource) Fetch(ctx context.Context, _ secret.Store, start time.Time) (upstreamcred.Credential, error) {
	var (
		c   *Credentials
		exp time.Time
		err error
	)
	switch a.p.source {
	case v1alpha1.SigV4CredentialsWebIdentity:
		c, exp, err = a.webIdentity(ctx)
	case v1alpha1.SigV4CredentialsInstanceMetadata:
		c, exp, err = a.instanceMetadata(ctx)
	default:
		err = errKeyless
	}
	if err != nil {
		return upstreamcred.Credential{}, err
	}
	return upstreamcred.Credential{Value: c, Obtained: start, Expires: exp}, nil
}

// CloseIdleConnections implements upstreamcred.Source.
func (a *awsSource) CloseIdleConnections() { a.client.CloseIdleConnections() }

// webIdentity reads the projected token and exchanges it at the regional
// STS endpoint through AssumeRoleWithWebIdentity, unsigned, for the
// credentials of config.roleArn, in the session ruralz-<node.id>.
func (a *awsSource) webIdentity(ctx context.Context) (*Credentials, time.Time, error) {
	tok, err := readToken(a.p.tokenFile)
	if err != nil {
		return nil, time.Time{}, err
	}
	form := url.Values{
		"Action":           {stsAction},
		"Version":          {stsVersion},
		"RoleArn":          {a.p.roleARN},
		"RoleSessionName":  {a.p.session},
		"WebIdentityToken": {string(tok)},
	}
	clear(tok)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.p.endpoint+"/", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("STS request: %w", err)
	}
	req.Header.Set("Content-Type", formEncoding)
	body, err := a.roundTrip(req, "STS")
	if err != nil {
		return nil, time.Time{}, err
	}
	var r struct {
		XMLName xml.Name `xml:"AssumeRoleWithWebIdentityResponse"`
		Result  struct {
			Credentials struct {
				AccessKeyID     string `xml:"AccessKeyId"`
				SecretAccessKey string `xml:"SecretAccessKey"`
				SessionToken    string `xml:"SessionToken"`
				Expiration      string `xml:"Expiration"`
			} `xml:"Credentials"`
		} `xml:"AssumeRoleWithWebIdentityResult"`
	}
	if xml.Unmarshal(body, &r) != nil {
		return nil, time.Time{}, errSTSMalformed
	}
	k := r.Result.Credentials
	return credentialsOf(k.AccessKeyID, k.SecretAccessKey, k.SessionToken, k.Expiration)
}

// readToken returns the web identity token in path, trimmed of
// surrounding white space, as a token file ends with a newline; it reads
// the file anew on every fetch, since the kubelet rotates it.
func readToken(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: config.webIdentityTokenFile, the path the Revision names for the token
	if err != nil {
		return nil, tokenFile(fmt.Errorf("web identity token file: %w", err))
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, MaxResponseBytes+1))
	if err != nil {
		return nil, tokenFile(fmt.Errorf("web identity token file: %w", err))
	}
	if len(b) > MaxResponseBytes {
		clear(b)
		return nil, errTokenFileSize
	}
	t := bytes.Trim(b, " \t\r\n")
	if len(t) == 0 {
		return nil, errNoWebToken
	}
	return t, nil
}

// instanceMetadata obtains the instance's credentials from IMDSv2: a
// session token from a PUT, the instance's IAM role, the first the
// security-credentials listing names, and that role's credentials, each
// request carrying the session token.
func (a *awsSource) instanceMetadata(ctx context.Context) (*Credentials, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, a.p.endpoint+imdsTokenPath, http.NoBody)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("IMDSv2 request: %w", err)
	}
	req.Header.Set(headerIMDSTTL, imdsTokenSeconds)
	tok, err := a.roundTrip(req, "IMDSv2")
	if err != nil {
		return nil, time.Time{}, err
	}
	session := string(bytes.TrimSpace(tok))
	if session == "" || !visibleASCII(session) {
		return nil, time.Time{}, errIMDSToken
	}
	roles, err := a.imdsGet(ctx, imdsRolesPath, session)
	if err != nil {
		return nil, time.Time{}, err
	}
	role := firstLine(roles)
	if role == "" {
		return nil, time.Time{}, errNoRole
	}
	body, err := a.imdsGet(ctx, imdsRolesPath+url.PathEscape(role), session)
	if err != nil {
		return nil, time.Time{}, err
	}
	var r struct {
		Code            string
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		Token           string
		Expiration      string
	}
	if json.Unmarshal(body, &r) != nil {
		return nil, time.Time{}, errIMDSMalformed
	}
	if r.Code != imdsSuccess {
		return nil, time.Time{}, errIMDSCode
	}
	return credentialsOf(r.AccessKeyID, r.SecretAccessKey, r.Token, r.Expiration)
}

// imdsGet sends an IMDSv2 GET of path with the session token.
func (a *awsSource) imdsGet(ctx context.Context, path, session string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.p.endpoint+path, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("IMDSv2 request: %w", err)
	}
	req.Header.Set(headerIMDSToken, session)
	return a.roundTrip(req, "IMDSv2")
}

// firstLine returns the first non-empty line of b, trimmed.
func firstLine(b []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			return l
		}
	}
	return ""
}

// roundTrip sends req and returns the body of a 200 answer; any other
// status is a statusError, naming at most a known STS error code.
func (a *awsSource) roundTrip(req *http.Request, service string) ([]byte, error) {
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request: %w", service, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s response: %w", service, err)
	}
	if len(body) > MaxResponseBytes {
		return nil, errResponseSize
	}
	if resp.StatusCode != http.StatusOK {
		se := &statusError{service: service, status: resp.StatusCode}
		if service == "STS" {
			se.code = stsCodeOf(body)
		}
		return nil, upstreamcred.Failure(se.reason(), se)
	}
	return body, nil
}

// stsCodeOf returns the code of an STS error response when it is a known
// one; "" for any other body.
func stsCodeOf(body []byte) string {
	var r struct {
		Error struct {
			Code string `xml:"Code"`
		} `xml:"Error"`
	}
	if xml.Unmarshal(body, &r) != nil || !slices.Contains(knownSTSCodes(), r.Error.Code) {
		return ""
	}
	return r.Error.Code
}

// credentialsOf validates the members of a credentials response: an
// access key ID and a session token of visible ASCII, which headers carry
// unchanged, a secret access key, and an RFC 3339 Expiration.
func credentialsOf(id, key, token, expiration string) (*Credentials, time.Time, error) {
	if id == "" || key == "" || token == "" {
		return nil, time.Time{}, errNoKeys
	}
	if !visibleASCII(id) || !visibleASCII(token) {
		return nil, time.Time{}, errKeyChars
	}
	exp, err := time.Parse(time.RFC3339, strings.TrimSpace(expiration))
	if err != nil {
		return nil, time.Time{}, errExpiration
	}
	return &Credentials{
		AccessKeyID:     id,
		SecretAccessKey: secret.NewValue([]byte(key)),
		SessionToken:    secret.NewValue([]byte(token)),
	}, exp, nil
}

// visibleASCII reports a value made only of the characters 0x21 to 0x7E.
func visibleASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
