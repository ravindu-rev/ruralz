// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The messaging.credentials.sigv4 of an Upstream: the credential sources of
// auth.upstream-sigv4 for the client of a message broker
// (docs/architecture/07-multi-protocol.md "Signing in to brokers").

// testBroker is the Upstream of these tests.
const testBroker = "order-events"

// brokerKeys returns the BrokerKeys of c for testBroker; the test's cleanup
// closes them.
func brokerKeys(t *testing.T, src Sources, c *v1alpha1.AISigV4, h upstreamcred.Holder) *BrokerKeys {
	t.Helper()
	k, err := src.BrokerKeys(testBroker, c, h)
	if err != nil {
		t.Fatalf("BrokerKeys: %v", err)
	}
	t.Cleanup(func() { _ = k.Close() })
	return k
}

// wantKeys fails unless k gives the credentials of id, key and token.
func wantKeys(t *testing.T, k *BrokerKeys, id, key, token string) {
	t.Helper()
	c, err := k.Credentials(t.Context())
	if err != nil || c.AccessKeyID != id || string(c.SecretAccessKey.Reveal()) != key || string(c.SessionToken.Reveal()) != token {
		t.Errorf("Credentials = %s %q %q, %v; want %s %q %q", c.AccessKeyID, c.SecretAccessKey.Reveal(), c.SessionToken.Reveal(), err, id, key, token)
	}
}

// TestBrokerKeysStatic: static keys are the fields of the Upstream and the
// secrets of the newest values, so a rotated key signs the next sign-in; one
// that is gone or empty is RZ-AUTH-020, naming the field and nothing secret.
func TestBrokerKeysStatic(t *testing.T) {
	secrets := newMemSecrets()
	secrets.set(keyRef(), exampleSecret+"\n")
	secrets.set(tokenRef(), exampleToken)
	k := brokerKeys(t, Sources{}, staticProvider(), upstreamcred.Holder{Secrets: secrets})
	wantKeys(t, k, exampleKeyID, exampleSecret, exampleToken)
	secrets.set(keyRef(), "rotated-key")
	wantKeys(t, k, exampleKeyID, "rotated-key", exampleToken)
	if c, static, err := k.Static(); err != nil || !static || c.AccessKeyID != exampleKeyID || string(c.SecretAccessKey.Reveal()) != "rotated-key" || string(c.SessionToken.Reveal()) != exampleToken {
		t.Errorf("Static = %s %q %q, %v, %v; want the keys of Credentials", c.AccessKeyID, c.SecretAccessKey.Reveal(), c.SessionToken.Reveal(), static, err)
	}

	refused := func(cause error, want string) {
		t.Helper()
		_, err := k.Credentials(t.Context())
		wantAuthError(t, err, cause, want)
		_, static, err := k.Static()
		wantAuthError(t, err, cause, want)
		if !static {
			t.Error("Static reports static keys as keyless")
		}
	}
	secrets.drop(tokenRef())
	refused(errTokenGone, "messaging.credentials.sigv4.sessionToken")
	secrets.set(tokenRef(), exampleToken)
	secrets.set(keyRef(), " \n")
	refused(errNoCredentials, "secret access key")
}

// TestBrokerKeysKeyless: the keyless sources serve an Upstream from a registry
// entry of its own, which an AIProvider and a Policy of the same name do not
// share; the snapshots of the Upstream share it, and it ends with the last of
// them.
func TestBrokerKeysKeyless(t *testing.T) {
	h := newKeyless(t)
	web := &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: testRoleARN, WebIdentityTokenFile: h.tokens}
	first := brokerKeys(t, h.src, web, upstreamcred.Holder{})
	wantKeys(t, first, stsKeyID+"1", "sts-secret-1", "sts-token-1")
	second := brokerKeys(t, h.src, web, upstreamcred.Holder{})
	wantKeys(t, second, stsKeyID+"1", "sts-secret-1", "sts-token-1")
	if n := len(h.sts.requests()); n != 1 || h.reg.Len() != 1 {
		t.Errorf("%d fetches and %d entries for two snapshots, want one of each", n, h.reg.Len())
	}
	provider, err := h.src.Signer(testBroker, web, upstreamcred.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	policy := h.build(testBroker, h.webConfig())
	if n := h.reg.Len(); n != 3 {
		t.Errorf("an Upstream, an AIProvider and a Policy of one name hold %d entries, want one each", n)
	}
	_, _, _, _ = provider.Close(), policy.Close(), first.Close(), first.Close()
	if n := h.reg.Len(); n != 1 {
		t.Errorf("%d entries while the second snapshot holds the keys, want 1", n)
	}
	_ = second.Close()
	if n := h.reg.Len(); n != 0 {
		t.Errorf("%d entries after the last snapshot, want 0", n)
	}

	imds := brokerKeys(t, h.src, &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}, upstreamcred.Holder{})
	if c, static, err := imds.Static(); static || err != nil || c.AccessKeyID != "" {
		t.Errorf("Static = %s, %v, %v for a keyless source, want none", c.AccessKeyID, static, err)
	}
	wantKeys(t, imds, imdsKeyID, "imds-secret", "imds-token")
}

// TestBrokerKeysFailure: credentials that STS refuses are RZ-AUTH-020, counted
// by their reason and logged with the name of the Upstream, without what STS or
// the Node sent.
func TestBrokerKeysFailure(t *testing.T) {
	h := newKeyless(t)
	h.sts.setResponder(stsError(http.StatusForbidden, "AccessDenied"))
	reasons := &recReasons{}
	k := brokerKeys(t, h.src, &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: testRoleARN, WebIdentityTokenFile: h.tokens},
		upstreamcred.Holder{Reasons: reasons.handles()})
	_, err := k.Credentials(t.Context())
	if code, _ := errcode.CodeOf(err); code != CodeUpstreamAuth || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("Credentials = %v, want %s with the STS error code", err, CodeUpstreamAuth)
	}
	h.waitFetches(1)
	reasons.only(t, emit.RefreshDenied)
	logs := h.logs.String()
	if !strings.Contains(logs, `"upstream":"`+testBroker+`"`) || strings.Contains(logs, `"policy"`) {
		t.Errorf("log = %s, want the warning to name the Upstream", logs)
	}
	if strings.Contains(logs+err.Error(), "projected-token-1") {
		t.Errorf("the token of the Node reached the log or the error: %s %v", logs, err)
	}
}

// TestBrokerKeysRefusals: BrokerKeys refuses what validation refuses, a static
// secret the Revision does not hold and a keyless source without a registry,
// each naming the field of the Upstream.
func TestBrokerKeysRefusals(t *testing.T) {
	bad := staticProvider()
	bad.RoleARN = testRoleARN
	for _, tt := range []struct {
		name    string
		c       *v1alpha1.AISigV4
		secrets secret.Store
		code    string
		want    string
	}{
		{"a field the source does not take", bad, newMemSecrets(), CodeConfig, "messaging.credentials.sigv4.roleArn is not taken by source static"},
		{"an unresolved key", staticProvider(), newMemSecrets(), CodeUnresolved, "messaging.credentials.sigv4.secretAccessKey file:/etc/ruralz/aws/keys.json#secretAccessKey is not resolved"},
		{"no registry", &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}, nil, "", ErrNoCredentialSource.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k, err := Sources{}.BrokerKeys(testBroker, tt.c, upstreamcred.Holder{Secrets: tt.secrets})
			if code, _ := errcode.CodeOf(err); k != nil || err == nil || code != tt.code || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("BrokerKeys = %v, %v; want code %q and %q", k, err, tt.code, tt.want)
			}
		})
	}
}
