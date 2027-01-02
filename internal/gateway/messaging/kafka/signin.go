// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/oauth"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var (
	// errProof is the cause of a SCRAM sign-in in which the broker did not show
	// that it knows the password. The library's own error has the signature that
	// the broker should have sent.
	errProof = errors.New("the broker did not prove that it knows the password")
	// errNoAnswerToAWS is the cause of a broker that says nothing to a signed
	// request.
	errNoAnswerToAWS = errors.New("the broker did not confirm the signed request")
)

// mechanism returns how the library signs in to a broker, or nil for a
// connection without SASL. The library asks it for credentials at each sign-in,
// also when a broker wants another one on an open connection.
func (c *client) mechanism() (sasl.Mechanism, error) {
	in := c.conn.SignIn
	switch {
	case in.Basic != nil:
		return c.basic(in.Basic)
	case in.AccessToken != nil:
		return &guarded{Mechanism: oauth.Oauth(func(ctx context.Context) (oauth.Auth, error) {
			token, err := in.AccessToken(ctx)
			return oauth.Auth{Token: token, Extensions: in.Extensions}, err
		}), c: c}, nil
	case in.AWS != nil:
		return &guarded{Mechanism: &mskIAM{c: c}, c: c}, nil
	}
	return nil, nil
}

func (c *client) basic(b *messaging.Basic) (sasl.Mechanism, error) {
	shared := func(context.Context) (scram.Auth, error) {
		return scram.Auth{User: b.Username, Pass: string(b.Password.Reveal())}, nil
	}
	switch b.Mechanism {
	case v1alpha1.MessagingMechanismPlain:
		return &guarded{Mechanism: plain.Plain(func(context.Context) (plain.Auth, error) {
			return plain.Auth{User: b.Username, Pass: string(b.Password.Reveal())}, nil
		}), c: c}, nil
	case v1alpha1.MessagingMechanismSCRAMSHA256:
		return &guarded{Mechanism: scram.Sha256(shared), c: c, hides: errProof}, nil
	case v1alpha1.MessagingMechanismSCRAMSHA512:
		return &guarded{Mechanism: scram.Sha512(shared), c: c, hides: errProof}, nil
	default:
		return nil, fmt.Errorf("kafka has no SASL mechanism %q", b.Mechanism)
	}
}

// guarded is a mechanism of which no sign-in outlives the client, none waits
// longer than signInTimeout for its credentials, and no error shows them. The library
// signs in on a goroutine of its own, and a panic there is a sign-in that failed.
type guarded struct {
	sasl.Mechanism
	c *client
	// hides is the error in place of one that could show a secret.
	hides error
}

func (g *guarded) Authenticate(ctx context.Context, address string) (sasl.Session, []byte, error) {
	if !g.c.lines.begin() {
		return nil, nil, &messaging.Error{Kind: resilience.KindConnect, Err: messaging.ErrClosed}
	}
	defer g.c.lines.end()
	ctx, done := g.c.within(ctx, signInTimeout)
	defer done()
	var (
		s     sasl.Session
		first []byte
	)
	err := g.c.conn.Try(func() (err error) {
		s, first, err = g.Mechanism.Authenticate(ctx, address)
		return err
	})
	if err != nil {
		// Without credentials the Node cannot connect. No broker has refused it.
		if known, ok := errors.AsType[*messaging.Error](err); ok {
			return nil, nil, known
		}
		return nil, nil, &messaging.Error{Kind: resilience.KindConnect, Err: fmt.Errorf("no credentials for the sign-in: %w", late(ctx, err))}
	}
	return guardedSession{s: s, c: g.c, hides: g.hides}, first, nil
}

type guardedSession struct {
	s     sasl.Session
	c     *client
	hides error
}

func (g guardedSession) Challenge(answer []byte) (done bool, next []byte, err error) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		// No broker has refused anything.
		done, next, err = false, nil, &messaging.Error{Kind: resilience.KindConnect, Err: g.c.conn.Panicked(f)}
	})
	done, next, err = g.s.Challenge(answer)
	if err != nil {
		if g.hides != nil {
			err = g.hides
		}
		return false, nil, messaging.Refused(messaging.ReasonSignIn, err)
	}
	return done, next, nil
}

// mskIAM is the mechanism of Amazon MSK. The library has one that takes the
// region from the name of the broker, which a name of one's own does not have,
// and reads the environment, which the Node has no setting for.
type mskIAM struct{ c *client }

func (*mskIAM) Name() string { return "AWS_MSK_IAM" }

func (m *mskIAM) Authenticate(ctx context.Context, address string) (sasl.Session, []byte, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, nil, err
	}
	creds, err := m.c.conn.SignIn.AWS(ctx)
	if err != nil {
		return nil, nil, err
	}
	first, err := m.c.signed(ctx, creds, host)
	return mskSession{}, first, err
}

type mskSession struct{}

func (mskSession) Challenge(answer []byte) (bool, []byte, error) {
	if len(answer) == 0 {
		return false, nil, errNoAnswerToAWS
	}
	return true, nil, nil
}

// signed returns what signs in to host: the query of a presigned request as a
// JSON object, as https://github.com/aws/aws-msk-iam-auth has it. It holds for 15
// minutes.
func (c *client) signed(ctx context.Context, creds messaging.AWSCredentials, host string) ([]byte, error) {
	const noBody = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	r := &http.Request{
		Method: http.MethodGet,
		URL: &url.URL{
			Scheme: "kafka", Host: host, Path: "/",
			RawQuery: url.Values{"Action": {"kafka-cluster:Connect"}, "X-Amz-Expires": {"900"}}.Encode(),
		},
		Host:   host,
		Header: http.Header{},
	}
	// A signer remembers the key that it made from a secret, so each sign-in has
	// its own.
	uri, _, err := v4.NewSigner().PresignHTTP(ctx, aws.Credentials{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: string(creds.SecretKey.Reveal()),
		SessionToken:    string(creds.SessionToken.Reveal()),
	}, r, noBody, "kafka-cluster", creds.Region, c.conn.Clock.Now())
	if err != nil {
		return nil, fmt.Errorf("sign for Amazon MSK: %w", err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		return nil, errors.New("sign for Amazon MSK: the signer returned no URL")
	}
	all := map[string]string{"version": "2020_10_22", "host": host, "user-agent": clientID}
	for k, v := range u.Query() {
		all[strings.ToLower(k)] = v[0]
	}
	return json.Marshal(all)
}
