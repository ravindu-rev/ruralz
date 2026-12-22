// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package access is Ruralz Control's operator identity
// (docs/architecture/04-control-plane-and-gitops.md "RBAC and SSO",
// docs/architecture/08-security-and-identity.md "Operator identity, SSO
// and RBAC"): local accounts with PBKDF2 passwords and RFC 6238 TOTP,
// role bindings global or per Environment or Cluster, scoped expiring API
// tokens, same-site sessions, the public keys that sign users' commits,
// and the one-time bootstrap credential of the first serve. Every record lives in the Control Store; secrets are
// stored as hashes, and TOTP secrets sealed under the key-encryption key.
// Each change commits with its audit entry in one entry.
package access

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// The seven built-in roles.
const (
	RoleViewer        = "viewer"
	RoleOperator      = "operator"
	RoleEditor        = "editor"
	RoleApprover      = "approver"
	RoleSecurityAdmin = "security-admin"
	RoleAdmin         = "admin"
	RoleAuditor       = "auditor"
)

// Roles returns the roles.
func Roles() []string {
	return []string{RoleViewer, RoleOperator, RoleEditor, RoleApprover, RoleSecurityAdmin, RoleAdmin, RoleAuditor}
}

// Includes reports whether holding role grants need: operator, editor
// and security-admin include viewer; admin includes those and auditor;
// no role includes approver.
func Includes(role, need string) bool {
	if role == need {
		return true
	}
	switch role {
	case RoleOperator, RoleEditor, RoleSecurityAdmin:
		return need == RoleViewer
	case RoleAdmin:
		return need != RoleApprover
	}
	return false
}

// Scope kinds of a binding.
const (
	ScopeGlobal      = "global"
	ScopeEnvironment = "environment"
	ScopeCluster     = "cluster"
)

// Scope is where a binding applies: everywhere, one Environment or one
// Cluster.
type Scope struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// Global is the global scope.
func Global() Scope { return Scope{Kind: ScopeGlobal} }

// Grant is a role in a scope.
type Grant struct {
	Role  string `json:"role"`
	Scope Scope  `json:"scope"`
}

// Binding binds a user to a grant.
type Binding struct {
	ID   string `json:"id"`
	User string `json:"user"`
	Grant
}

// Codes of access failures.
const (
	// CodeAuthentication is RZ-CP-026: a missing, invalid or expired
	// credential, or a locked sign-in.
	CodeAuthentication = "RZ-CP-026"
	// CodeInvalid is RZ-CP-025: an invalid request.
	CodeInvalid = "RZ-CP-025"
	// CodeDenied is RZ-CP-007: an RBAC or separation-of-duties denial.
	CodeDenied = "RZ-CP-007"
)

// Errors.
var (
	// ErrNotFound reports an absent user, binding or token.
	ErrNotFound = errors.New("access: not found")
	// ErrExists reports a user that exists.
	ErrExists = errors.New("access: exists")
)

// Buckets of the Control Store.
const (
	bucketUsers     = "access-users"
	bucketBindings  = "access-bindings"
	bucketTokens    = "access-tokens"
	bucketSessions  = "access-sessions"
	bucketTOTP      = "access-totp"
	bucketBootstrap = "access-bootstrap"
	bucketEnroll    = "access-enroll"
	keyBootstrap    = "credential"
	purposeTOTP     = "totp"
)

// Limits (targets).
const (
	// SessionLifetime is a session's absolute lifetime.
	SessionLifetime = 8 * time.Hour
	// DefaultTokenDays is the lifetime of an API token that asks for none;
	// MinTokenDays and MaxTokenDays bound one that does.
	DefaultTokenDays = 90
	MinTokenDays     = 1
	MaxTokenDays     = 365
	// BootstrapLifetime is the bootstrap credential's validity.
	BootstrapLifetime = 24 * time.Hour
	// EnrollmentLifetime is an enrollment token's validity; an account
	// whose token expired is deleted and created again.
	EnrollmentLifetime = time.Hour
)

// Records.
type (
	userRecord struct {
		Name string `json:"name"`
		// Password is zero until the account enrolls.
		Password passwordHash `json:"password"`
		Created  time.Time    `json:"created"`
	}
	enrollRecord struct {
		User    string    `json:"user"`
		Expires time.Time `json:"expires"`
	}
	tokenRecord struct {
		ID         string    `json:"id"`
		User       string    `json:"user"`
		Hash       string    `json:"hash"`
		Grants     []Grant   `json:"grants"`
		Operations []string  `json:"operations,omitempty"`
		Created    time.Time `json:"created"`
		Expires    time.Time `json:"expires,omitzero"`
	}
	sessionRecord struct {
		User    string    `json:"user"`
		Created time.Time `json:"created"`
		Expires time.Time `json:"expires"`
	}
	stepRecord struct {
		Step int64 `json:"step"`
	}
	bootstrapRecord struct {
		Hash       string    `json:"hash"`
		Expires    time.Time `json:"expires"`
		JoinTokens []string  `json:"joinTokens,omitempty"`
	}
)

// Store is what access needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
}

// Sealer seals TOTP secrets under the key-encryption key.
type Sealer interface {
	SealBytesOp(purpose, id string, b []byte) (controlstore.Put, error)
	Bytes(purpose, id string) ([]byte, bool, error)
	DeleteSealedOp(purpose, id string) controlstore.Delete
}

// Options configure a Directory.
type Options struct {
	Store  Store
	Sealer Sealer
	// Clock times sessions, tokens, TOTP and audit entries; nil is
	// clock.Real().
	Clock clock.Clock
	// Rand supplies salts, secrets and IDs; nil is crypto/rand.Reader.
	Rand io.Reader
	// Iterations is the PBKDF2 iteration count of new passwords; zero is
	// DefaultIterations.
	Iterations int
}

// Directory is the operator identity of one replica's Control Store.
type Directory struct {
	o Options
}

// New returns a Directory.
func New(o Options) *Directory {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.Iterations <= 0 {
		o.Iterations = DefaultIterations
	}
	return &Directory{o: o}
}

// Who is the principal acting, for audit entries.
type Who struct {
	Actor  audit.Actor
	Role   string
	Source string
}

// entry builds an audit entry of an access change.
func (d *Directory) entry(who Who, action, target string) ([]byte, error) {
	return audit.Entry{
		Time: d.o.Clock.Now(), Actor: who.Actor, Role: who.Role, Action: action, Target: target, Source: who.Source, Result: audit.ResultSuccess,
	}.Encode()
}

// put builds a Put of a JSON record.
func put(bucket, key string, v any, cond controlstore.Cond) (controlstore.Put, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return controlstore.Put{}, err
	}
	return controlstore.Put{Bucket: bucket, Key: key, Value: b, Cond: cond}, nil
}

// propose commits ops with audit entries in one entry; a rejected entry
// is ErrExists or ErrNotFound by the caller's reading, returned as is.
func (d *Directory) propose(ctx context.Context, ops []controlstore.Op, entries ...[]byte) error {
	if len(entries) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: entries})
	}
	_, err := d.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops})
	return err
}

// read decodes one record; false when absent.
func read[T any](d *Directory, bucket, key string) (T, uint64, bool, error) {
	var v T
	var idx uint64
	var found bool
	var decodeErr error
	if err := d.o.Store.View(func(view controlstore.View) {
		r, ok := view.Record(bucket, key)
		if !ok {
			return
		}
		found, idx = true, r.ModifyIndex
		decodeErr = json.Unmarshal(r.Value, &v)
	}); err != nil {
		return v, 0, false, err
	}
	if decodeErr != nil {
		return v, 0, false, fmt.Errorf("access: %s/%s: %w", bucket, key, decodeErr)
	}
	return v, idx, found, nil
}

// list decodes every record of a bucket.
func list[T any](d *Directory, bucket string) ([]T, error) {
	var out []T
	var decodeErr error
	if err := d.o.Store.View(func(view controlstore.View) {
		view.Records(bucket, "", func(r controlstore.Record) bool {
			var v T
			if err := json.Unmarshal(r.Value, &v); err != nil {
				decodeErr = fmt.Errorf("access: %s/%s: %w", bucket, r.Key, err)
				return false
			}
			out = append(out, v)
			return true
		})
	}); err != nil {
		return nil, err
	}
	return out, decodeErr
}

// Forms of the names that requests carry.
const (
	// UserNamePattern is a user name's form.
	UserNamePattern = `^[a-z0-9][a-z0-9._-]{0,63}$`
	// MaxScopeName bounds the name of a scope's Environment or Cluster.
	MaxScopeName = 253
)

// userName is a user name's form.
func userName() *regexp.Regexp { return regexp.MustCompile(UserNamePattern) }

// checkGrant validates a grant's role and scope.
func checkGrant(g Grant) error {
	if !slices.Contains(Roles(), g.Role) {
		return errcode.Errorf(CodeInvalid, "role %q is not one of %v", g.Role, Roles())
	}
	switch g.Scope.Kind {
	case ScopeGlobal:
		if g.Scope.Name != "" {
			return errcode.Errorf(CodeInvalid, "a global scope names nothing")
		}
	case ScopeEnvironment, ScopeCluster:
		if g.Scope.Name == "" || len(g.Scope.Name) > MaxScopeName {
			return errcode.Errorf(CodeInvalid, "a %s scope names one %s", g.Scope.Kind, g.Scope.Kind)
		}
	default:
		return errcode.Errorf(CodeInvalid, "scope kind %q is not global, environment or cluster", g.Scope.Kind)
	}
	return nil
}

// newID returns a new ULID.
func (d *Directory) newID() (string, error) {
	u, err := ulid.New(d.o.Clock.Now(), d.o.Rand)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// CreateUser creates a local account with its bindings, not enrolled
// yet, and returns its one-time enrollment token and the token's expiry.
// The account has no password or TOTP secret until its person redeems the
// token with Enroll, so its creator never knows its credentials.
func (d *Directory) CreateUser(ctx context.Context, name string, grants []Grant, who Who) (string, time.Time, error) {
	if !userName().MatchString(name) {
		return "", time.Time{}, errcode.Errorf(CodeInvalid, "user name %q is not 1 to 64 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit", name)
	}
	for _, g := range grants {
		if err := checkGrant(g); err != nil {
			return "", time.Time{}, err
		}
	}
	secret, err := newSecret(d.o.Rand)
	if err != nil {
		return "", time.Time{}, err
	}
	now := d.o.Clock.Now().UTC()
	expires := now.Add(EnrollmentLifetime)
	u, err := put(bucketUsers, name, userRecord{Name: name, Created: now}, controlstore.Cond{Absent: true})
	if err != nil {
		return "", time.Time{}, err
	}
	enroll, err := put(bucketEnroll, digest(secret), enrollRecord{User: name, Expires: expires}, controlstore.Cond{Absent: true})
	if err != nil {
		return "", time.Time{}, err
	}
	ops := []controlstore.Op{u, enroll, d.o.Sealer.DeleteSealedOp(purposeTOTP, name), controlstore.Delete{Bucket: bucketTOTP, Key: name}}
	ue, err := d.entry(who, audit.ActionUserChanged, "user "+name+" created")
	if err != nil {
		return "", time.Time{}, err
	}
	entries := [][]byte{ue}
	for _, g := range grants {
		op, e, err := d.bindingOp(name, g, who)
		if err != nil {
			return "", time.Time{}, err
		}
		ops, entries = append(ops, op), append(entries, e)
	}
	if err := d.propose(ctx, ops, entries...); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return "", time.Time{}, fmt.Errorf("%w: user %s", ErrExists, name)
		}
		return "", time.Time{}, err
	}
	return EnrollPrefix + secret, expires, nil
}

// Enroll redeems an enrollment token: it sets the account's password and
// a new TOTP secret, sealed, consumes the token and audits, in one entry,
// and returns the account and its secret's otpauth URI, which only this
// answer carries. A token that is not valid, expired or used is
// RZ-CP-026.
func (d *Directory) Enroll(ctx context.Context, token, password, source string) (string, string, error) {
	secret, ok := strings.CutPrefix(token, EnrollPrefix)
	if !ok || !isSecret(secret) {
		return "", "", errAuth("the enrollment token is not valid, expired or used")
	}
	key := digest(secret)
	rec, recIdx, found, err := read[enrollRecord](d, bucketEnroll, key)
	if err != nil {
		return "", "", err
	}
	if !found || !d.o.Clock.Now().Before(rec.Expires) {
		return "", "", errAuth("the enrollment token is not valid, expired or used")
	}
	if n := utf8.RuneCountInString(password); n < MinPassword || n > MaxPassword || !utf8.ValidString(password) {
		return "", "", errcode.Errorf(CodeInvalid, "a password is %d to %d characters", MinPassword, MaxPassword)
	}
	u, userIdx, exists, err := read[userRecord](d, bucketUsers, rec.User)
	if err != nil {
		return "", "", err
	}
	if !exists {
		return "", "", errAuth("the enrollment token is not valid, expired or used")
	}
	if u.Password, err = hashPassword(d.o.Rand, password, d.o.Iterations); err != nil {
		return "", "", err
	}
	totp := make([]byte, totpSecretSize)
	if _, err := io.ReadFull(d.o.Rand, totp); err != nil {
		return "", "", err
	}
	userOp, err := put(bucketUsers, rec.User, u, controlstore.Cond{Index: userIdx})
	if err != nil {
		return "", "", err
	}
	sealed, err := d.o.Sealer.SealBytesOp(purposeTOTP, rec.User, totp)
	if err != nil {
		return "", "", err
	}
	e, err := d.entry(Who{Actor: audit.Actor{Kind: "user", Name: rec.User}, Source: source}, audit.ActionUserChanged, "user "+rec.User+" enrolled")
	if err != nil {
		return "", "", err
	}
	ops := []controlstore.Op{userOp, sealed, controlstore.Delete{Bucket: bucketEnroll, Key: key, Cond: controlstore.Cond{Index: recIdx}}, controlstore.Delete{Bucket: bucketTOTP, Key: rec.User}}
	if err := d.propose(ctx, ops, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return "", "", errAuth("the enrollment token is not valid, expired or used")
		}
		return "", "", err
	}
	return rec.User, totpURI(rec.User, totp), nil
}

// bindingOp builds a new binding's Put and audit entry.
func (d *Directory) bindingOp(user string, g Grant, who Who) (controlstore.Op, []byte, error) {
	id, err := d.newID()
	if err != nil {
		return nil, nil, err
	}
	op, err := put(bucketBindings, id, Binding{ID: id, User: user, Grant: g}, controlstore.Cond{Absent: true})
	if err != nil {
		return nil, nil, err
	}
	e, err := d.entry(who, audit.ActionBindingChanged, fmt.Sprintf("binding %s: %s %s %s created", id, user, g.Role, scopeText(g.Scope)))
	return op, e, err
}

// scopeText renders a scope for audit targets.
func scopeText(s Scope) string {
	if s.Kind == ScopeGlobal {
		return "global"
	}
	return s.Kind + " " + s.Name
}

// DeleteUser deletes an account with its bindings, API tokens, signing
// keys, sessions and TOTP secret.
func (d *Directory) DeleteUser(ctx context.Context, name string, who Who) error {
	_, idx, ok, err := read[userRecord](d, bucketUsers, name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: user %s", ErrNotFound, name)
	}
	ops := []controlstore.Op{
		controlstore.Delete{Bucket: bucketUsers, Key: name, Cond: controlstore.Cond{Index: idx}},
		d.o.Sealer.DeleteSealedOp(purposeTOTP, name),
		controlstore.Delete{Bucket: bucketTOTP, Key: name},
	}
	ue, err := d.entry(who, audit.ActionUserChanged, "user "+name+" deleted")
	if err != nil {
		return err
	}
	entries := [][]byte{ue}
	bindings, err := list[Binding](d, bucketBindings)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if b.User != name {
			continue
		}
		ops = append(ops, controlstore.Delete{Bucket: bucketBindings, Key: b.ID})
		e, err := d.entry(who, audit.ActionBindingChanged, fmt.Sprintf("binding %s: %s %s %s deleted", b.ID, b.User, b.Role, scopeText(b.Scope)))
		if err != nil {
			return err
		}
		entries = append(entries, e)
	}
	tokens, err := list[tokenRecord](d, bucketTokens)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t.User == name {
			ops = append(ops, controlstore.Delete{Bucket: bucketTokens, Key: t.ID})
		}
	}
	signingKeys, err := d.SigningKeys()
	if err != nil {
		return err
	}
	for _, k := range signingKeys {
		if k.User != name {
			continue
		}
		ops = append(ops, controlstore.Delete{Bucket: bucketSigningKeys, Key: k.ID})
		e, err := d.entry(who, audit.ActionUserChanged, signingKeyDeleted(k))
		if err != nil {
			return err
		}
		entries = append(entries, e)
	}
	_ = d.o.Store.View(func(v controlstore.View) {
		v.Records(bucketSessions, "", func(r controlstore.Record) bool {
			var s sessionRecord
			if json.Unmarshal(r.Value, &s) == nil && s.User == name {
				ops = append(ops, controlstore.Delete{Bucket: bucketSessions, Key: r.Key})
			}
			return true
		})
		v.Records(bucketEnroll, "", func(r controlstore.Record) bool {
			var e enrollRecord
			if json.Unmarshal(r.Value, &e) == nil && e.User == name {
				ops = append(ops, controlstore.Delete{Bucket: bucketEnroll, Key: r.Key})
			}
			return true
		})
	})
	if err := d.propose(ctx, ops, entries...); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return fmt.Errorf("%w: user %s", ErrNotFound, name)
		}
		return err
	}
	return nil
}

// CreateBinding binds an existing user to a grant and returns the
// binding.
func (d *Directory) CreateBinding(ctx context.Context, user string, g Grant, who Who) (Binding, error) {
	if err := checkGrant(g); err != nil {
		return Binding{}, err
	}
	guard, err := d.userGuard(user)
	if err != nil {
		return Binding{}, err
	}
	id, err := d.newID()
	if err != nil {
		return Binding{}, err
	}
	b := Binding{ID: id, User: user, Grant: g}
	op, err := put(bucketBindings, id, b, controlstore.Cond{Absent: true})
	if err != nil {
		return Binding{}, err
	}
	e, err := d.entry(who, audit.ActionBindingChanged, fmt.Sprintf("binding %s: %s %s %s created", id, user, g.Role, scopeText(g.Scope)))
	if err != nil {
		return Binding{}, err
	}
	if err := d.propose(ctx, []controlstore.Op{guard, op}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return Binding{}, fmt.Errorf("%w: user %s", ErrNotFound, user)
		}
		return Binding{}, err
	}
	return b, nil
}

// userGuard returns an op rewriting a user's record unchanged on the
// condition that it is the one read, so an entry that needs the user
// fails if the user was deleted meanwhile; ErrNotFound when absent.
func (d *Directory) userGuard(user string) (controlstore.Op, error) {
	cur, idx, ok, err := read[userRecord](d, bucketUsers, user)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: user %s", ErrNotFound, user)
	}
	return put(bucketUsers, user, cur, controlstore.Cond{Index: idx})
}

// DeleteBinding deletes a binding and returns it.
func (d *Directory) DeleteBinding(ctx context.Context, id string, who Who) (Binding, error) {
	b, idx, ok, err := read[Binding](d, bucketBindings, id)
	if err != nil {
		return Binding{}, err
	}
	if !ok {
		return Binding{}, fmt.Errorf("%w: binding %s", ErrNotFound, id)
	}
	e, err := d.entry(who, audit.ActionBindingChanged, fmt.Sprintf("binding %s: %s %s %s deleted", b.ID, b.User, b.Role, scopeText(b.Scope)))
	if err != nil {
		return Binding{}, err
	}
	if err := d.propose(ctx, []controlstore.Op{controlstore.Delete{Bucket: bucketBindings, Key: id, Cond: controlstore.Cond{Index: idx}}}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return Binding{}, fmt.Errorf("%w: binding %s", ErrNotFound, id)
		}
		return Binding{}, err
	}
	return b, nil
}

// Binding returns a binding.
func (d *Directory) Binding(id string) (Binding, bool, error) {
	b, _, ok, err := read[Binding](d, bucketBindings, id)
	return b, ok, err
}

// bindingsOf returns a user's grants.
func (d *Directory) bindingsOf(user string) ([]Grant, error) {
	all, err := list[Binding](d, bucketBindings)
	if err != nil {
		return nil, err
	}
	var out []Grant
	for _, b := range all {
		if b.User == user {
			out = append(out, b.Grant)
		}
	}
	return out, nil
}

// CredentialBuckets are the buckets of credentials a restore drops:
// sessions, API tokens, and unredeemed bootstrap and enrollment tokens.
func CredentialBuckets() []string {
	return []string{bucketSessions, bucketTokens, bucketBootstrap, bucketEnroll}
}

// AutomationOperations are the operations a token that never expires may
// be scoped to: the replacement Job's (docs/operations/01-deployment-topologies.md
// "T4"), reading the trust root and replacing a voter, whose server ID it
// learns from the list of replicas.
func AutomationOperations() []string {
	return []string{"trust.get", "replicas.list", "replicas.create", "replicas.delete"}
}

// Grants returns a user's grants.
func (d *Directory) Grants(user string) ([]Grant, error) { return d.bindingsOf(user) }

// TokenSpec is an API token to issue.
type TokenSpec struct {
	// User is the token's principal.
	User string
	// Grants are a subset of the user's bindings; none takes them all.
	Grants []Grant
	// Operations, when set, are the only operations the token admits.
	Operations []string
	// Days is the lifetime, MinTokenDays to MaxTokenDays; zero is
	// DefaultTokenDays.
	Days int
	// Never issues a token without expiry, which needs Operations.
	Never bool
}

// Token is an issued API token's metadata, without its secret.
type Token struct {
	ID         string    `json:"id"`
	User       string    `json:"user"`
	Grants     []Grant   `json:"grants"`
	Operations []string  `json:"operations,omitempty"`
	Created    time.Time `json:"created"`
	Expires    time.Time `json:"expires,omitzero"`
}

// CreateToken issues an API token and returns it with its metadata; the
// token is shown only in this answer.
func (d *Directory) CreateToken(ctx context.Context, spec TokenSpec, who Who) (string, Token, error) {
	guard, err := d.userGuard(spec.User)
	if err != nil {
		return "", Token{}, err
	}
	held, err := d.bindingsOf(spec.User)
	if err != nil {
		return "", Token{}, err
	}
	grants := spec.Grants
	if len(grants) == 0 {
		grants = held
	}
	for _, g := range grants {
		if !slices.Contains(held, g) {
			return "", Token{}, errcode.Errorf(CodeInvalid, "user %s holds no %s binding %s", spec.User, g.Role, scopeText(g.Scope))
		}
	}
	for _, op := range spec.Operations {
		if op == "_unmatched" || !slices.Contains(catalog.ControlOperations(), op) {
			return "", Token{}, errcode.Errorf(CodeInvalid, "operation %q is not in the operation registry", op)
		}
	}
	now := d.o.Clock.Now().UTC()
	var expires time.Time
	switch {
	case spec.Never && (len(spec.Operations) == 0 || slices.ContainsFunc(spec.Operations, func(op string) bool { return !slices.Contains(AutomationOperations(), op) })):
		return "", Token{}, errcode.Errorf(CodeInvalid, "only a token scoped to %v may never expire", AutomationOperations())
	case spec.Never:
	case spec.Days == 0:
		expires = now.Add(DefaultTokenDays * 24 * time.Hour)
	case spec.Days < MinTokenDays || spec.Days > MaxTokenDays:
		return "", Token{}, errcode.Errorf(CodeInvalid, "a token lives %d to %d days", MinTokenDays, MaxTokenDays)
	default:
		expires = now.Add(time.Duration(spec.Days) * 24 * time.Hour)
	}
	id, err := d.newID()
	if err != nil {
		return "", Token{}, err
	}
	secret, err := newSecret(d.o.Rand)
	if err != nil {
		return "", Token{}, err
	}
	rec := tokenRecord{ID: id, User: spec.User, Hash: digest(secret), Grants: grants, Operations: spec.Operations, Created: now, Expires: expires}
	op, err := put(bucketTokens, id, rec, controlstore.Cond{Absent: true})
	if err != nil {
		return "", Token{}, err
	}
	e, err := d.entry(who, audit.ActionTokenCreated, "API token "+id+" for "+spec.User)
	if err != nil {
		return "", Token{}, err
	}
	if err := d.propose(ctx, []controlstore.Op{guard, op}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return "", Token{}, fmt.Errorf("%w: user %s", ErrNotFound, spec.User)
		}
		return "", Token{}, err
	}
	return TokenPrefix + id + "." + secret, rec.token(), nil
}

// enrolled reports whether the account has set its password.
func (u userRecord) enrolled() bool { return len(u.Password.Hash) > 0 }

// token returns a record's metadata; a token without grants, one of a
// user without bindings, lists none rather than null.
func (t tokenRecord) token() Token {
	grants := t.Grants
	if grants == nil {
		grants = []Grant{}
	}
	return Token{ID: t.ID, User: t.User, Grants: grants, Operations: t.Operations, Created: t.Created, Expires: t.Expires}
}

// DeleteToken revokes an API token.
func (d *Directory) DeleteToken(ctx context.Context, id string, who Who) error {
	t, idx, ok, err := read[tokenRecord](d, bucketTokens, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: token %s", ErrNotFound, id)
	}
	e, err := d.entry(who, audit.ActionSessionRevoked, "API token "+id+" of "+t.User)
	if err != nil {
		return err
	}
	if err := d.propose(ctx, []controlstore.Op{controlstore.Delete{Bucket: bucketTokens, Key: id, Cond: controlstore.Cond{Index: idx}}}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return fmt.Errorf("%w: token %s", ErrNotFound, id)
		}
		return err
	}
	return nil
}

// View is the access state the Access resource shows, without secrets.
type View struct {
	Users       []UserView   `json:"users"`
	Bindings    []Binding    `json:"bindings"`
	Tokens      []Token      `json:"tokens"`
	SigningKeys []SigningKey `json:"signingKeys"`
}

// UserView is an account without its password or TOTP secret.
type UserView struct {
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	Enrolled bool      `json:"enrolled"`
}

// List returns the users, bindings, API tokens and signing keys.
func (d *Directory) List() (View, error) {
	users, err := list[userRecord](d, bucketUsers)
	if err != nil {
		return View{}, err
	}
	bindings, err := list[Binding](d, bucketBindings)
	if err != nil {
		return View{}, err
	}
	tokens, err := list[tokenRecord](d, bucketTokens)
	if err != nil {
		return View{}, err
	}
	signingKeys, err := d.SigningKeys()
	if err != nil {
		return View{}, err
	}
	v := View{Users: []UserView{}, Bindings: bindings, Tokens: []Token{}, SigningKeys: append([]SigningKey{}, signingKeys...)}
	for _, u := range users {
		v.Users = append(v.Users, UserView{Name: u.Name, Created: u.Created, Enrolled: u.enrolled()})
	}
	for _, t := range tokens {
		v.Tokens = append(v.Tokens, t.token())
	}
	if v.Bindings == nil {
		v.Bindings = []Binding{}
	}
	return v, nil
}

// csrfValue derives the CSRF token of a session secret: the double-submit
// cookie value writes echo in X-Ruralz-CSRF.
func csrfValue(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("ruralz.csrf.v1"))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
