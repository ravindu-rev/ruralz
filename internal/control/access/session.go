// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package access

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Principal kinds.
const (
	// KindSession is a user signed in to Ruralz Console.
	KindSession = "session"
	// KindToken is an API token's user.
	KindToken = "token"
	// KindBootstrap is the bootstrap credential.
	KindBootstrap = "bootstrap"
)

// Principal is who a request authenticated as.
type Principal struct {
	Kind string
	// User is the account, empty for the bootstrap credential.
	User string
	// TokenID is the API token's ID.
	TokenID string
	// Grants are the effective grants: the user's bindings, for a token
	// only those it carries that the user still holds.
	Grants []Grant
	// Operations, when set, are the only operations a token admits.
	Operations []string
	// CSRF is the value a session's writes must echo in X-Ruralz-CSRF.
	CSRF string
	// Expires is when the session or API token ends, zero for a token that
	// never does.
	Expires time.Time
}

// Allows reports whether the principal holds need in a scope covering s:
// a global grant covers every scope, and a scoped one only its own.
func (p Principal) Allows(need string, s Scope) bool {
	for _, g := range p.Grants {
		if Includes(g.Role, need) && (g.Scope.Kind == ScopeGlobal || g.Scope == s) {
			return true
		}
	}
	return false
}

// AllowsIn reports whether the principal holds need for a Cluster of an
// Environment, or for the Environment itself with an empty cluster: a
// global grant covers every Environment, an Environment's grant its
// Clusters, and a Cluster's grant that Cluster only.
func (p Principal) AllowsIn(need, environment, cluster string) bool {
	if environment != "" && p.Allows(need, Scope{Kind: ScopeEnvironment, Name: environment}) {
		return true
	}
	if cluster != "" {
		return p.Allows(need, Scope{Kind: ScopeCluster, Name: cluster})
	}
	return p.Allows(need, Global())
}

// AllowsAnywhere reports whether the principal holds need in any scope.
func (p Principal) AllowsAnywhere(need string) bool {
	return slices.ContainsFunc(p.Grants, func(g Grant) bool { return Includes(g.Role, need) })
}

// Admits reports whether a token's operation scope admits op; a principal
// without one admits every operation its grants allow.
func (p Principal) Admits(op string) bool {
	return len(p.Operations) == 0 || slices.Contains(p.Operations, op)
}

// Actor returns the principal as an audit actor.
func (p Principal) Actor() audit.Actor {
	switch p.Kind {
	case KindBootstrap:
		return audit.Actor{Kind: "bootstrap", Name: "bootstrap credential"}
	case KindToken:
		return audit.Actor{Kind: "token", Name: p.TokenID + " of " + p.User}
	}
	return audit.Actor{Kind: "user", Name: p.User}
}

// errAuth is the one failure of every rejected credential.
func errAuth(detail string) error { return errcode.Errorf(CodeAuthentication, "%s", detail) }

// Login signs a user in with password and TOTP code: it creates a session
// and returns its secret, the cookie value, with the session's CSRF value
// and expiry. A wrong password or code, an unknown user or a reused code
// is the same RZ-CP-026; the PBKDF2 work runs for an unknown user too.
func (d *Directory) Login(ctx context.Context, user, password, code string, source string) (secret, csrf string, expires time.Time, err error) {
	rec, _, ok, err := read[userRecord](d, bucketUsers, user)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if !ok || !rec.enrolled() {
		dummy := passwordHash{Salt: make([]byte, saltBytes), Iterations: d.o.Iterations, Hash: make([]byte, hashBytes)}
		dummy.verify(password)
		return "", "", time.Time{}, errAuth("sign-in failed")
	}
	if !rec.Password.verify(password) {
		return "", "", time.Time{}, errAuth("sign-in failed")
	}
	// Every refused sign-in reads alike, the TOTP failures included, so
	// the answer never tells which factor failed.
	stepOp, err := d.consumeTOTP(user, code)
	if err != nil {
		if c, _ := errcode.CodeOf(err); c == CodeAuthentication {
			return "", "", time.Time{}, errAuth("sign-in failed")
		}
		return "", "", time.Time{}, err
	}
	if secret, err = newSecret(d.o.Rand); err != nil {
		return "", "", time.Time{}, err
	}
	now := d.o.Clock.Now().UTC()
	expires = now.Add(SessionLifetime)
	op, err := put(bucketSessions, digest(secret), sessionRecord{User: user, Created: now, Expires: expires}, controlstore.Cond{Absent: true})
	if err != nil {
		return "", "", time.Time{}, err
	}
	e, err := d.entry(Who{Actor: audit.Actor{Kind: "user", Name: user}, Source: source}, audit.ActionSessionCreated, "session of "+user)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if err := d.propose(ctx, []controlstore.Op{stepOp, op}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return "", "", time.Time{}, errAuth("sign-in failed")
		}
		return "", "", time.Time{}, err
	}
	return secret, csrfValue(secret), expires, nil
}

// consumeTOTP checks a user's TOTP code and returns the op recording its
// step, which fails the entry when another request used that step or a
// later one meanwhile, so each code passes once.
func (d *Directory) consumeTOTP(user, code string) (controlstore.Op, error) {
	secret, ok, err := d.o.Sealer.Bytes(purposeTOTP, user)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errAuth("sign-in failed")
	}
	step, ok := totpMatch(secret, code, d.o.Clock.Now())
	if !ok {
		return nil, errAuth("the TOTP code is not valid")
	}
	last, idx, found, err := read[stepRecord](d, bucketTOTP, user)
	if err != nil {
		return nil, err
	}
	cond := controlstore.Cond{Absent: true}
	if found {
		if step <= last.Step {
			return nil, errAuth("the TOTP code was used")
		}
		cond = controlstore.Cond{Index: idx}
	}
	return put(bucketTOTP, user, stepRecord{Step: step}, cond)
}

// StepUp checks a fresh TOTP code of the acting user, consuming it, for
// an operation that needs step-up.
func (d *Directory) StepUp(ctx context.Context, user, code string) error {
	op, err := d.consumeTOTP(user, code)
	if err != nil {
		return err
	}
	if err := d.propose(ctx, []controlstore.Op{op}); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return errAuth("the TOTP code was used")
		}
		return err
	}
	return nil
}

// Logout ends the session of secret.
func (d *Directory) Logout(ctx context.Context, secret, source string) error {
	key := digest(secret)
	s, idx, ok, err := read[sessionRecord](d, bucketSessions, key)
	if err != nil {
		return err
	}
	if !ok {
		return errAuth("no such session")
	}
	e, err := d.entry(Who{Actor: audit.Actor{Kind: "user", Name: s.User}, Source: source}, audit.ActionSessionRevoked, "session of "+s.User)
	if err != nil {
		return err
	}
	if err := d.propose(ctx, []controlstore.Op{controlstore.Delete{Bucket: bucketSessions, Key: key, Cond: controlstore.Cond{Index: idx}}}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return nil
		}
		return err
	}
	return nil
}

// AuthenticateSession resolves a session cookie.
func (d *Directory) AuthenticateSession(secret string) (Principal, error) {
	if !isSecret(secret) {
		return Principal{}, errAuth("the session is not valid")
	}
	s, _, ok, err := read[sessionRecord](d, bucketSessions, digest(secret))
	if err != nil {
		return Principal{}, err
	}
	if !ok || !d.o.Clock.Now().Before(s.Expires) {
		return Principal{}, errAuth("the session is not valid or expired")
	}
	// A session created while its user was being deleted outlives the
	// deletion's sweep; it names no user, so it admits nothing.
	if _, _, exists, err := read[userRecord](d, bucketUsers, s.User); err != nil || !exists {
		return Principal{}, errAuth("the session is not valid or expired")
	}
	grants, err := d.bindingsOf(s.User)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Kind: KindSession, User: s.User, Grants: grants, CSRF: csrfValue(secret), Expires: s.Expires}, nil
}

// AuthenticateBearer resolves a bearer credential: an API token or the
// bootstrap credential.
func (d *Directory) AuthenticateBearer(credential string) (Principal, error) {
	if strings.HasPrefix(credential, BootstrapPrefix) {
		if !IsBootstrapCredential(credential) {
			return Principal{}, errAuth("the credential is not valid")
		}
		ok, err := d.bootstrapValid(credential)
		if err != nil {
			return Principal{}, err
		}
		if !ok {
			return Principal{}, errAuth("the bootstrap credential is not valid or expired")
		}
		return Principal{Kind: KindBootstrap}, nil
	}
	id, secret, ok := parseToken(credential)
	if !ok {
		return Principal{}, errAuth("the credential is not valid")
	}
	t, _, found, err := read[tokenRecord](d, bucketTokens, id)
	if err != nil {
		return Principal{}, err
	}
	if !found || subtle.ConstantTimeCompare([]byte(t.Hash), []byte(digest(secret))) != 1 {
		return Principal{}, errAuth("the API token is not valid")
	}
	if !t.Expires.IsZero() && !d.o.Clock.Now().Before(t.Expires) {
		return Principal{}, errAuth("the API token expired")
	}
	if _, _, exists, err := read[userRecord](d, bucketUsers, t.User); err != nil || !exists {
		return Principal{}, errAuth("the API token is not valid")
	}
	held, err := d.bindingsOf(t.User)
	if err != nil {
		return Principal{}, err
	}
	var grants []Grant
	for _, g := range t.Grants {
		if slices.Contains(held, g) {
			grants = append(grants, g)
		}
	}
	return Principal{Kind: KindToken, User: t.User, TokenID: t.ID, Grants: grants, Operations: t.Operations, Expires: t.Expires}, nil
}

// CreateBootstrap stores the bootstrap credential's hash, valid
// BootstrapLifetime from now, with its audit entry and with whatever else a
// first serve commits, all in one entry; a stored credential stays, and with
// it none of the others is written again.
func (d *Directory) CreateBootstrap(ctx context.Context, credential string, who Who, with ...controlstore.Op) error {
	if !IsBootstrapCredential(credential) {
		return fmt.Errorf("access: the bootstrap credential is %s and the base64url of 32 bytes", BootstrapPrefix)
	}
	op, err := put(bucketBootstrap, keyBootstrap, bootstrapRecord{Hash: digest(credential), Expires: d.o.Clock.Now().UTC().Add(BootstrapLifetime)}, controlstore.Cond{Absent: true})
	if err != nil {
		return err
	}
	e, err := d.entry(who, audit.ActionTokenCreated, "bootstrap credential")
	if err != nil {
		return err
	}
	if err := d.propose(ctx, append([]controlstore.Op{op}, with...), e); err != nil && !errors.Is(err, controlstore.ErrRejected) {
		return err
	}
	return nil
}

// HasBootstrap reports whether a bootstrap credential was stored.
func (d *Directory) HasBootstrap() (bool, error) {
	_, _, ok, err := read[bootstrapRecord](d, bucketBootstrap, keyBootstrap)
	return ok, err
}

// IsStoredBootstrap reports whether a bootstrap credential was stored, and
// whether it is credential, valid or not any more.
func (d *Directory) IsStoredBootstrap(credential string) (stored, same bool, err error) {
	rec, _, ok, err := read[bootstrapRecord](d, bucketBootstrap, keyBootstrap)
	if err != nil || !ok {
		return false, false, err
	}
	return true, subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(digest(credential))) == 1, nil
}

// bootstrapValid reports whether credential is the stored bootstrap
// credential and still valid: before its expiry, and until a global admin
// and a global security-admin exist and every join token it minted was
// redeemed.
func (d *Directory) bootstrapValid(credential string) (bool, error) {
	rec, _, ok, err := read[bootstrapRecord](d, bucketBootstrap, keyBootstrap)
	if err != nil || !ok {
		return false, err
	}
	if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(digest(credential))) != 1 || !d.o.Clock.Now().Before(rec.Expires) {
		return false, nil
	}
	bindings, err := list[Binding](d, bucketBindings)
	if err != nil {
		return false, err
	}
	enrolled := map[string]bool{}
	users, err := list[userRecord](d, bucketUsers)
	if err != nil {
		return false, err
	}
	for _, u := range users {
		enrolled[u.Name] = u.enrolled()
	}
	// The credential lasts until a global admin and a global
	// security-admin have enrolled, so an unredeemed enrollment never
	// leaves the deployment without either.
	var admin, secAdmin bool
	for _, b := range bindings {
		admin = admin || (b.Role == RoleAdmin && b.Scope.Kind == ScopeGlobal && enrolled[b.User])
		secAdmin = secAdmin || (b.Role == RoleSecurityAdmin && b.Scope.Kind == ScopeGlobal && enrolled[b.User])
	}
	if !admin || !secAdmin {
		return true, nil
	}
	pending := false
	_ = d.o.Store.View(func(v controlstore.View) {
		for _, id := range rec.JoinTokens {
			if _, ok := v.Record(joinTokenBucket, id); ok {
				pending = true
			}
		}
	})
	return pending, nil
}

// joinTokenBucket is internal/control/join's bucket of minted tokens.
const joinTokenBucket = "join-tokens"

// BootstrapJoinTokenOp returns the op that records a join token the
// bootstrap credential minted, which keeps it valid until redeemed; it
// fails the entry when the record changed meanwhile.
func (d *Directory) BootstrapJoinTokenOp(tokenID string) (controlstore.Op, error) {
	rec, idx, ok, err := read[bootstrapRecord](d, bucketBootstrap, keyBootstrap)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errAuth("no bootstrap credential")
	}
	rec.JoinTokens = append(rec.JoinTokens, tokenID)
	return put(bucketBootstrap, keyBootstrap, rec, controlstore.Cond{Index: idx})
}

// MayBootstrapCreate reports whether the bootstrap credential may create
// an account with grants: only global admin and security-admin bindings.
func MayBootstrapCreate(grants []Grant) bool {
	if len(grants) == 0 {
		return false
	}
	for _, g := range grants {
		if g.Scope.Kind != ScopeGlobal || (g.Role != RoleAdmin && g.Role != RoleSecurityAdmin) {
			return false
		}
	}
	return true
}

// Sweep deletes expired sessions and API tokens and returns how many.
func (d *Directory) Sweep(ctx context.Context) (int, error) {
	now := d.o.Clock.Now()
	var ops []controlstore.Op
	_ = d.o.Store.View(func(v controlstore.View) {
		v.Records(bucketSessions, "", func(r controlstore.Record) bool {
			var s sessionRecord
			if err := json.Unmarshal(r.Value, &s); err == nil && !now.Before(s.Expires) {
				ops = append(ops, controlstore.Delete{Bucket: bucketSessions, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			}
			return true
		})
		v.Records(bucketTokens, "", func(r controlstore.Record) bool {
			var t tokenRecord
			if err := json.Unmarshal(r.Value, &t); err == nil && !t.Expires.IsZero() && !now.Before(t.Expires) {
				ops = append(ops, controlstore.Delete{Bucket: bucketTokens, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			}
			return true
		})
		v.Records(bucketEnroll, "", func(r controlstore.Record) bool {
			var e enrollRecord
			if err := json.Unmarshal(r.Value, &e); err == nil && !now.Before(e.Expires) {
				ops = append(ops, controlstore.Delete{Bucket: bucketEnroll, Key: r.Key, Cond: controlstore.Cond{Index: r.ModifyIndex}})
			}
			return true
		})
	})
	n := 0
	for batch := range slices.Chunk(ops, controlstore.MaxSweepOps) {
		if err := d.propose(ctx, batch); err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}
