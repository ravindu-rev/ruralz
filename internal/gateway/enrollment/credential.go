// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
)

// ErrCredential reports an Enrollment credential that cannot be read.
var ErrCredential = enrollcred.ErrCredential

// Credential is what a Node presents to Enroll and what pins that dial. It
// holds a secret: its String is redacted.
type Credential struct {
	// Token is the text EnrollRequest.token carries.
	Token string
	// ServerCA and TrustRoot are the fingerprints of the 8091 server CA and
	// of the trust root, sha256:<64 hex>: the first pins the dial, the
	// second the answer.
	ServerCA, TrustRoot string
	// Cluster is the Cluster the credential enrolls into, which the answer
	// must name; "" when only Ruralz Control knows it, as for a Kubernetes
	// service account token.
	Cluster string
	// OneTime is set for a credential that enrolls one Node once: the Node
	// never offers it again after it did.
	OneTime bool
}

// String names the credential without its secret.
func (c Credential) String() string {
	if c.Cluster == "" {
		return "Enrollment credential of the Cluster Ruralz Control names"
	}
	return "Enrollment credential of Cluster " + c.Cluster
}

// CredentialSource reads the credential a Node enrolls with. An Enrollment
// reads it anew each time, since the operator or the platform replaces a
// spent or expired one while the Node runs.
type CredentialSource interface {
	Read(ctx context.Context) (Credential, error)
}

// TokenFile is the CredentialSource of RURALZ_ENROLLMENT_TOKEN_FILE. Path
// names a file that holds the token ruralz node token minted, or a
// Kubernetes service account token with its two fingerprints beside it
// (internal/enrollcred).
type TokenFile struct{ Path string }

// Read returns the credential the file holds now. Its errors name the file
// and never quote its content.
func (f TokenFile) Read(context.Context) (Credential, error) {
	c, err := enrollcred.Read(f.Path)
	if err != nil {
		return Credential{}, err
	}
	if p, ok := c.Pins(); ok {
		return Credential{Token: c.Token(), ServerCA: p.ServerCA, TrustRoot: p.TrustRoot}, nil
	}
	t, err := enrolltoken.Parse(c.Token())
	if err != nil {
		return Credential{}, fmt.Errorf("%w: %s: %w", ErrCredential, f.Path, err)
	}
	return Credential{Token: c.Token(), ServerCA: t.ServerCA, TrustRoot: t.TrustRoot, Cluster: t.Cluster, OneTime: true}, nil
}
