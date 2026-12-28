// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package awssig

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// suiteKeys are the credentials of AWS's signing test suite.
func suiteKeys() Keys {
	return Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"} //nolint:gosec // G101: AWS's published example key, not a credential
}

// suiteTime is the signing time of AWS's signing test suite.
const suiteTime = "20150830T123600Z"

// authorization returns the Authorization value of a suite case.
func authorization(signed, signature string) string {
	return algorithm + " Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=" + signed + ", Signature=" + signature
}

// request returns a request as a server receives it, with target as its
// request target and the header lines given as name and value pairs.
func request(t *testing.T, method, target, body string, header ...string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader(body))
	r.RequestURI, r.Host = target, "example.amazonaws.com"
	r.Header = http.Header{}
	for i := 0; i < len(header); i += 2 {
		r.Header.Add(header[i], header[i+1]) //nolint:gosec // G602: the fields come in pairs.
	}
	return r
}

// TestVerifyVectors: requests of AWS's own signing test suite
// (https://github.com/awslabs/aws-c-auth/tree/main/tests/aws-signing-test-suite/v4)
// verify as they were signed, and their scope, time and signed fields come
// back.
func TestVerifyVectors(t *testing.T) {
	const token = "6e86291e8372ff2a2260956d9b8aae1d763fbf315fa00fa31553b73ebf194267" //nolint:gosec // G101: AWS's published example token, not a credential
	tests := []struct {
		name, method, target, body string
		header                     []string
		signed, signature, token   string
	}{
		{"get-vanilla", "GET", "/", "", nil, "host;x-amz-date", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31", ""},
		{
			"get-vanilla-query-order-encoded", "GET", "/?Param-3=Value3&Param=Value2&%E1%88%B4=Value1", "", nil,
			"host;x-amz-date", "371d3713e185cc334048618a97f809c9ffe339c62934c032af5a0e595648fcac", "",
		},
		{"get-utf8", "GET", "/\u1234", "", nil, "host;x-amz-date", "8318018e0b0f223aa2bbf98705b62bb787dc9c0e678f255a891fd03141be5d85", ""},
		{"get-space-normalized", "GET", "/example space/", "", nil, "host;x-amz-date", "652487583200325589f1fba4c7e578f72c47cb61beeca81406b39ddec1366741", ""},
		{
			"get-header-key-duplicate", "GET", "/", "",
			[]string{"My-Header1", "value2", "My-Header1", "value2", "My-Header1", "value1"},
			"host;my-header1;x-amz-date", "c9d5ea9f3f72853aea855b47ea873832890dbdd183b4468f858259531a5138ea", "",
		},
		{
			"get-header-value-trim", "GET", "/", "",
			[]string{"My-Header1", " value1", "My-Header2", ` "a   b   c"`},
			"host;my-header1;my-header2;x-amz-date", "acc3ed3afb60bb290fc8d2dd0098b9911fcaa05412b367055dee359757a9c736", "",
		},
		{
			"get-vanilla-with-session-token", "GET", "/", "",
			[]string{"X-Amz-Security-Token", token},
			"host;x-amz-date;x-amz-security-token", "07ec1639c89043aa0e3e2de82b96708f198cceab042d4a97044c66dd9f74e7f8", token,
		},
		{
			"post-x-www-form-urlencoded", "POST", "/", "Param1=value1",
			[]string{"Content-Type", "application/x-www-form-urlencoded", "X-Amz-Content-Sha256", "9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e"},
			"content-length;content-type;host;x-amz-content-sha256;x-amz-date", "d3875051da38690788ef43de4db0d8f280229d82040bfac253562e56c3f20e0b", "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := request(t, tt.method, tt.target, tt.body, append(slices.Clone(tt.header), "X-Amz-Date", suiteTime, "Authorization", authorization(tt.signed, tt.signature))...)
			k := suiteKeys()
			k.SessionToken = tt.token
			s, err := Verify(r, []byte(tt.body), k)
			if err != nil {
				t.Fatalf("Verify = %v, want the signature of the suite to verify", err)
			}
			if s.Time != suiteTime || s.Region != "us-east-1" || s.Service != "service" || strings.Join(s.Headers, ";") != tt.signed {
				t.Errorf("Verify = %+v, want %s, us-east-1, service and %s", s, suiteTime, tt.signed)
			}
		})
	}
}

// TestVerifyOutgoing: a request that was signed and not sent yet, which has
// no request target of its own, verifies by its URL and its host.
func TestVerifyOutgoing(t *testing.T) {
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.amazonaws.com/?Param-3=Value3&Param=Value2&%E1%88%B4=Value1", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = ""
	r.Header.Set("X-Amz-Date", suiteTime)
	r.Header.Set("Authorization", authorization("host;x-amz-date", "371d3713e185cc334048618a97f809c9ffe339c62934c032af5a0e595648fcac"))
	if _, err := Verify(r, nil, suiteKeys()); err != nil {
		t.Errorf("Verify = %v, want the signature of the suite to verify", err)
	}
}

// TestVerifyRefuses: a request that is not the one that was signed, or that
// an AWS service refuses whatever its signature, does not verify, for the
// reason given.
func TestVerifyRefuses(t *testing.T) {
	const (
		signed    = "content-length;content-type;host;x-amz-content-sha256;x-amz-date"
		signature = "d3875051da38690788ef43de4db0d8f280229d82040bfac253562e56c3f20e0b"
		body      = "Param1=value1"
		hash      = "9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e"
	)
	tests := []struct {
		name string
		edit func(r *http.Request, k *Keys)
		body string
		want string
	}{
		{"another method", func(r *http.Request, _ *Keys) { r.Method = "PUT" }, body, "does not match the canonical request"},
		{"another path", func(r *http.Request, _ *Keys) { r.RequestURI = "/x" }, body, "does not match the canonical request"},
		{"another query", func(r *http.Request, _ *Keys) { r.RequestURI = "/?a=b" }, body, "does not match the canonical request"},
		{"another host", func(r *http.Request, _ *Keys) { r.Host = "example.com" }, body, "does not match the canonical request"},
		{"another field value", func(r *http.Request, _ *Keys) { r.Header.Set("Content-Type", "text/plain") }, body, "does not match the canonical request"},
		{"another secret", func(_ *http.Request, k *Keys) { k.SecretAccessKey = "other" }, body, "does not match the canonical request"},
		{"another key", func(_ *http.Request, k *Keys) { k.AccessKeyID = "AKIDOTHER" }, body, `access key ID "AKIDEXAMPLE" is not known`},
		{"another body", func(*http.Request, *Keys) {}, "Param1=value2", "is not the SHA-256 of the body"},
		{"another body without its hash", func(r *http.Request, _ *Keys) { r.Header.Del("X-Amz-Content-Sha256") }, "Param1=value2", "x-amz-content-sha256 did not arrive"},
		{"another day", func(r *http.Request, _ *Keys) { r.Header.Set("X-Amz-Date", "20150831T000000Z") }, body, "is not of the credential's day"},
		{"another time", func(r *http.Request, _ *Keys) { r.Header.Set("X-Amz-Date", "20150830T123601Z") }, body, "does not match the canonical request"},
		{"a signed field that did not arrive", func(r *http.Request, _ *Keys) { r.Header.Del("Content-Type") }, body, "content-type did not arrive"},
		{"an unsigned x-amz field", func(r *http.Request, _ *Keys) { r.Header.Set("X-Amz-Target", "t") }, body, "x-amz-target arrived unsigned"},
		{"a token no key has", func(r *http.Request, _ *Keys) { r.Header.Set("X-Amz-Security-Token", "t") }, body, "is not the session token"},
		{"a missing token", func(_ *http.Request, k *Keys) { k.SessionToken = "t" }, body, "is not the session token"},
		{"no signed host", func(r *http.Request, _ *Keys) {
			r.Header.Set("Authorization", authorization("content-type;x-amz-content-sha256;x-amz-date", signature))
		}, body, "are not sorted names with host among them"},
		{"an authorization without a signature", func(r *http.Request, _ *Keys) {
			r.Header.Set("Authorization", algorithm+" Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host")
		}, body, "has no Signature"},
		{"a scope of another form", func(r *http.Request, _ *Keys) {
			r.Header.Set("Authorization", algorithm+" Credential=AKIDEXAMPLE/20150830/aws4_request, SignedHeaders=host, Signature=x")
		}, body, "credential scope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := request(t, "POST", "/", body, "Content-Type", "application/x-www-form-urlencoded", "X-Amz-Content-Sha256", hash,
				"X-Amz-Date", suiteTime, "Authorization", authorization(signed, signature))
			k := suiteKeys()
			if _, err := Verify(r, []byte(body), k); err != nil {
				t.Fatalf("Verify of the untouched request = %v", err)
			}
			tt.edit(r, &k)
			if _, err := Verify(r, []byte(tt.body), k); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Verify = %v, want an error with %q", err, tt.want)
			}
		})
	}
	bearer := request(t, "GET", "/", "", "Authorization", "Bearer key")
	if _, err := Verify(bearer, nil, suiteKeys()); !errors.Is(err, ErrUnsigned) {
		t.Errorf("Verify of a bearer token = %v, want ErrUnsigned", err)
	}
}
