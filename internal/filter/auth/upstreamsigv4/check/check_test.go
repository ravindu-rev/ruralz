// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// exampleKeyID is the AWS documentation's example access key ID.
const exampleKeyID = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's published example key ID, not a credential

// keyRef and tokenRef are the static secrets of the test configs.
func keyRef() v1alpha1.SecretRef {
	return v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/aws/keys.json", Key: "secretAccessKey"}
}

func tokenRef() v1alpha1.SecretRef {
	return v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/aws/keys.json", Key: "sessionToken"}
}

// staticConfig returns a valid static config with a session token.
func staticConfig() *v1alpha1.AuthUpstreamSigV4Config {
	return &v1alpha1.AuthUpstreamSigV4Config{
		Region: "us-east-1", Service: "lambda", Credentials: v1alpha1.SigV4CredentialsStatic,
		AccessKeyID:     exampleKeyID,
		SecretAccessKey: &v1alpha1.SecretValue{SecretRef: keyRef()},
		SessionToken:    &v1alpha1.SecretValue{SecretRef: tokenRef()},
	}
}

// TestCheck checks the offline rules: config.region is one host name
// label, and each credential source takes and requires its own fields, all
// RZ-CFG-005 at the field, in field order.
func TestCheck(t *testing.T) {
	web := func(mods ...func(*v1alpha1.AuthUpstreamSigV4Config)) *v1alpha1.AuthUpstreamSigV4Config {
		c := &v1alpha1.AuthUpstreamSigV4Config{Region: "eu-central-1", Service: "s3", Credentials: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: "arn:aws:iam::123456789012:role/gateway"}
		for _, m := range mods {
			m(c)
		}
		return c
	}
	for _, tc := range []struct {
		name string
		cfg  *v1alpha1.AuthUpstreamSigV4Config
		// want are "<field>: <message>" in order.
		want []string
	}{
		{"static", staticConfig(), nil},
		{"static without a session token", func() *v1alpha1.AuthUpstreamSigV4Config { c := staticConfig(); c.SessionToken = nil; return c }(), nil},
		{"web-identity", web(), nil},
		{"web-identity with a token file", web(func(c *v1alpha1.AuthUpstreamSigV4Config) { c.WebIdentityTokenFile = "/var/run/token" }), nil},
		{"instance-metadata", &v1alpha1.AuthUpstreamSigV4Config{Region: "ap-southeast-4", Service: "sqs", Credentials: v1alpha1.SigV4CredentialsInstanceMetadata}, nil},
		{"static missing its keys", &v1alpha1.AuthUpstreamSigV4Config{Region: "us-east-1", Service: "s3", Credentials: v1alpha1.SigV4CredentialsStatic}, []string{
			"accessKeyId: config.accessKeyId is required by credentials static",
			"secretAccessKey: config.secretAccessKey is required by credentials static",
		}},
		{"static with a role", func() *v1alpha1.AuthUpstreamSigV4Config {
			c := staticConfig()
			c.RoleARN = "arn:aws:iam::1:role/r"
			return c
		}(), []string{
			"roleArn: config.roleArn is not taken by credentials static",
		}},
		{"web-identity with keys and no role", web(func(c *v1alpha1.AuthUpstreamSigV4Config) {
			c.RoleARN, c.AccessKeyID, c.SessionToken = "", exampleKeyID, &v1alpha1.SecretValue{SecretRef: tokenRef()}
		}), []string{
			"accessKeyId: config.accessKeyId is not taken by credentials web-identity",
			"sessionToken: config.sessionToken is not taken by credentials web-identity",
			"roleArn: config.roleArn is required by credentials web-identity",
		}},
		{"instance-metadata with a token file", &v1alpha1.AuthUpstreamSigV4Config{Region: "us-west-2", Service: "s3", Credentials: v1alpha1.SigV4CredentialsInstanceMetadata, WebIdentityTokenFile: "/t"}, []string{
			"webIdentityTokenFile: config.webIdentityTokenFile is not taken by credentials instance-metadata",
		}},
		{"unknown source", &v1alpha1.AuthUpstreamSigV4Config{Region: "us-west-2", Service: "s3", Credentials: "profile"}, []string{
			"credentials: config.credentials is not a credential source this release serves",
		}},
		{"region with a path", web(func(c *v1alpha1.AuthUpstreamSigV4Config) { c.Region = "us-east-1/x" }), []string{"region: config.region " + ErrRegion.Error()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "aws"}, Config: tc.cfg}
			var got []string
			Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) {
				if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.Resource == nil || d.Resource.Name != "aws" {
					t.Errorf("diagnostic %+v, want an RZ-CFG-005 error of the Policy", d)
				}
				field := d.Path[len(d.Path)-1].Name
				if d.File != d.Path.String() || !strings.HasPrefix(d.Path.String(), "spec.config.") {
					t.Errorf("diagnostic at %s located %q", d.Path, d.File)
				}
				got = append(got, field+": "+d.Message)
			})
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("Check =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			err := Problem(tc.cfg)
			if tc.want == nil && err != nil {
				t.Errorf("Problem = %v, want none", err)
			}
			if tc.want != nil {
				if code, _ := errcode.CodeOf(err); code != CodeConfig || !strings.HasSuffix(err.Error(), ": "+strings.SplitN(tc.want[0], ": ", 2)[1]) {
					t.Errorf("Problem = %v, want RZ-CFG-005 with the first rule's message", err)
				}
			}
		})
	}
	Check(nil, nil, func(diag.Diagnostic) { t.Error("a nil resource yielded a diagnostic") })
	Check(&hub.Resource{Config: &v1alpha1.CORSConfig{}}, nil, func(diag.Diagnostic) { t.Error("another type's config yielded a diagnostic") })
}

// TestRegionName checks the region rule: one host name label of
// lower-case letters, digits and hyphens.
func TestRegionName(t *testing.T) {
	for r, want := range map[string]bool{
		"us-east-1": true, "cn-northwest-1": true, "us-gov-west-1": true, "eusc-de-east-1": true, "a": true,
		strings.Repeat("a", 63): true, strings.Repeat("a", 64): false,
		"": false, "US-EAST-1": false, "us_east_1": false, "us-east-1.": false, "-us": false, "us-": false,
		"us-east-1/x": false, "us-east-1.evil.example": false, "us east": false,
	} {
		if got := regionName(r); got != want {
			t.Errorf("regionName(%q) = %v, want %v", r, got, want)
		}
	}
}

// TestRuleErrorsUnwrap checks that a refusal unwraps to its rule.
func TestRuleErrorsUnwrap(t *testing.T) {
	cfg := staticConfig()
	cfg.Region = "Bad"
	err := Problem(cfg)
	if !errors.Is(err, ErrRegion) {
		t.Errorf("configProblem = %v, want ErrRegion", err)
	}
	if Problem(staticConfig()) != nil {
		t.Error("a valid config has a problem")
	}
}
