// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/secret"
)

// errNoJWT is the cause for a credentials file whose first part is no JWT.
var errNoJWT = errors.New("it holds no JWT of a user")

// login is how the client signs in, beside the client certificate of TLS or
// without one. The seed of an NKey stays in key, which signs the challenge of the
// server.
type login struct {
	user, password, token string
	key                   nkeys.KeyPair
	// public is the public part of key, and jwt the JWT of the user in its place.
	public, jwt string
}

// newLogin reads the secrets of s. Its errors tell nothing of them.
func newLogin(s messaging.SignIn) (login, error) {
	switch {
	case s.Basic != nil:
		return login{user: s.Basic.Username, password: string(s.Basic.Password.Reveal())}, nil
	case !s.Token.IsZero():
		return login{token: string(s.Token.Reveal())}, nil
	case !s.NKey.IsZero():
		key, err := userKey(s.NKey)
		if err != nil {
			return login{}, fmt.Errorf("the nkey: %w", err)
		}
		public, err := key.PublicKey()
		if err != nil {
			return login{}, fmt.Errorf("the nkey: %w", err)
		}
		return login{key: key, public: public}, nil
	case !s.JWT.IsZero():
		key, err := userKey(s.JWT)
		if err != nil {
			return login{}, fmt.Errorf("the credentials file: %w", err)
		}
		jwt, err := userJWT(s.JWT)
		if err != nil {
			return login{}, fmt.Errorf("the credentials file: %w", err)
		}
		return login{key: key, jwt: jwt}, nil
	}
	return login{}, nil
}

// userKey returns the key of the seed in v, which may stand in a credentials
// file or between blanks.
func userKey(v secret.Value) (nkeys.KeyPair, error) {
	text := v.Reveal()
	defer clear(text)
	return nkeys.ParseDecoratedUserNKey(text)
}

// userJWT returns the JWT of the credentials file in v. The library takes a file
// without the marks of its parts for a JWT as a whole, seed included, so what
// goes to the server has to look like a JWT.
func userJWT(v secret.Value) (string, error) {
	text := v.Reveal()
	defer clear(text)
	jwt, err := nkeys.ParseDecoratedJWT(text)
	if err != nil {
		return "", err
	}
	if strings.Count(jwt, ".") != 2 || strings.ContainsFunc(jwt, func(r rune) bool { return !inJWT(r) }) {
		return "", errNoJWT
	}
	return jwt, nil
}

func inJWT(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '.' || r == '-' || r == '_'
}

// none reports whether the client shows no credentials.
func (l *login) none() bool { return l.user == "" && l.password == "" && l.token == "" && l.key == nil }

// use sets how the library signs in.
func (l *login) use(o *nats.Options) {
	o.User, o.Password, o.Token = l.user, l.password, l.token
	if l.key == nil {
		return
	}
	o.SignatureCB = l.key.Sign
	if l.jwt != "" {
		o.UserJWT = func() (string, error) { return l.jwt, nil }
		return
	}
	o.Nkey = l.public
}
