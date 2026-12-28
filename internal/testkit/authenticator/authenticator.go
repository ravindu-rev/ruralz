// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package authenticator is the authenticator app of a person who has an
// account in Ruralz Control: it computes the one-time codes of the account's
// TOTP secret (RFC 6238 with HMAC-SHA-1, 6 digits and 30-second steps,
// docs/architecture/08-security-and-identity.md "Operator identity, SSO and
// RBAC") in code of its own that shares nothing with Ruralz Control.
//
// Ruralz Control takes a code of the step it is in or of one next to it, and
// each code once. A step has the code of one of the two before it about twice
// in a million, and its code is then refused as used. Fresh passes over such a
// step, so that no test depends on the secret its account was given.
package authenticator

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP, as Ruralz Control computes it.
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"
)

// StepLength is how long the code of a step stands.
const StepLength = 30 * time.Second

// App is an authenticator app that holds the secret of one account.
type App struct{ secret []byte }

// New returns the App that scanned an otpauth URI. Its errors do not repeat the
// URI, which holds the secret.
func New(uri string) (*App, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, errors.New("the otpauth URI is malformed")
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil || len(secret) == 0 {
		return nil, errors.New("the otpauth URI holds no secret in base32")
	}
	return &App{secret: secret}, nil
}

// StepOf returns the step that t is in.
func StepOf(t time.Time) int64 { return t.Unix() / int64(StepLength/time.Second) }

// StartOf returns the time at which a step begins.
func StartOf(step int64) time.Time { return time.Unix(step*int64(StepLength/time.Second), 0) }

// Code returns the code of a step.
func (a *App) Code(step int64) string {
	mac := hmac.New(sha1.New, a.secret)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step))) //nolint:gosec // G115: steps since 1970 are positive.
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[at:])&0x7fffffff%1_000_000)
}

// Fresh returns the first step from step on whose code neither of the two steps
// before it has. Ruralz Control accepts that code in the step and in the one
// before it, whatever codes of earlier steps it has taken.
func (a *App) Fresh(step int64) int64 {
	for slices.Contains([]string{a.Code(step - 2), a.Code(step - 1)}, a.Code(step)) {
		step++
	}
	return step
}

// Wrong returns a code that Ruralz Control accepts neither in step nor in one
// next to it.
func (a *App) Wrong(step int64) string {
	near := make([]string, 0, 5)
	for s := step - 2; s <= step+2; s++ {
		near = append(near, a.Code(s))
	}
	for n := 0; ; n++ {
		if code := fmt.Sprintf("%06d", n); !slices.Contains(near, code) {
			return code
		}
	}
}
