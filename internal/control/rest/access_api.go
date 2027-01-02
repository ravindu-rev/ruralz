// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"fmt"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// documentResource is the API's own description.
func documentResource() resource {
	return resource{
		operations: []Operation{{Name: "openapi.get", Method: http.MethodGet, Path: "/api/v1/openapi.yaml", Role: access.RoleViewer, Scoped: true}},
		handlers:   func(s *Server) map[string]handler { return map[string]handler{"openapi.get": s.openAPI} },
	}
}

// sessionResource is signing in and out, and who a request acts as.
func sessionResource() resource {
	return resource{
		operations: []Operation{
			{Name: "session.create", Method: http.MethodPost, Path: "/api/v1/session", Placing: Leader, Public: true, MaxBody: maxSignInBody},
			{Name: "session.delete", Method: http.MethodDelete, Path: "/api/v1/session", Placing: Leader},
			{Name: "session.get", Method: http.MethodGet, Path: "/api/v1/session"},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"session.create": s.createSession, "session.delete": s.deleteSession, "session.get": s.getSession}
		},
	}
}

// accessResource is the users, role bindings, API tokens and commit
// signing keys.
func accessResource() resource {
	return resource{
		operations: []Operation{
			{Name: "access.get", Method: http.MethodGet, Path: "/api/v1/access", Role: access.RoleAdmin},
			{Name: "access.users.create", Method: http.MethodPost, Path: "/api/v1/access/users", Role: access.RoleAdmin, StepUp: true, Placing: Leader, Bootstrap: true, MaxBody: MaxBody},
			{Name: "access.enroll", Method: http.MethodPost, Path: "/api/v1/access/enroll", Placing: Leader, Public: true, MaxBody: maxSignInBody},
			{Name: "access.users.delete", Method: http.MethodDelete, Path: "/api/v1/access/users/{name}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
			{Name: "access.bindings.create", Method: http.MethodPost, Path: "/api/v1/access/bindings", Role: access.RoleAdmin, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "access.bindings.delete", Method: http.MethodDelete, Path: "/api/v1/access/bindings/{id}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
			{Name: "access.tokens.create", Method: http.MethodPost, Path: "/api/v1/access/tokens", Role: access.RoleAdmin, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "access.tokens.delete", Method: http.MethodDelete, Path: "/api/v1/access/tokens/{id}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
			{Name: "access.signing-keys.create", Method: http.MethodPost, Path: "/api/v1/access/users/{name}/signing-keys", Role: access.RoleAdmin, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "access.signing-keys.delete", Method: http.MethodDelete, Path: "/api/v1/access/users/{name}/signing-keys/{id}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"access.get": s.getAccess, "access.users.create": s.createUser, "access.users.delete": s.deleteUser, "access.enroll": s.enroll,
				"access.bindings.create": s.createBinding, "access.bindings.delete": s.deleteBinding,
				"access.tokens.create": s.createToken, "access.tokens.delete": s.deleteToken,
				"access.signing-keys.create": s.createSigningKey, "access.signing-keys.delete": s.deleteSigningKey,
			}
		},
	}
}

// openAPI serves the OpenAPI document.
func (s *Server) openAPI(w http.ResponseWriter, _ *request) error {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(s.o.OpenAPI)
	return err
}

// sessionRequest signs in.
type sessionRequest struct {
	User     string `json:"user"`
	Password string `json:"password"`
	TOTP     string `json:"totp"`
}

// sessionAnswer describes a new session.
type sessionAnswer struct {
	User    string    `json:"user"`
	Expires time.Time `json:"expires"`
}

// createSession signs a user in, throttled per user and source address,
// and sets the session and CSRF cookies.
func (s *Server) createSession(w http.ResponseWriter, req *request) error {
	var in sessionRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	keys := keysOf(in.User, req.source)
	if s.throttle.locked(keys) {
		s.throttle.refused()
		s.authFail.Add(0, 1)
		return errcode.Errorf(access.CodeAuthentication, "sign-in is locked for a while after repeated failures")
	}
	secret, csrf, expires, err := s.o.Access.Login(req.r.Context(), in.User, in.Password, in.TOTP, req.source)
	if err != nil {
		if c, _ := errcode.CodeOf(err); c == access.CodeAuthentication {
			s.throttle.fail(keys)
		}
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: CookieSession, Value: secret, Path: "/", Expires: expires, MaxAge: int(access.SessionLifetime / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	// The CSRF cookie is read by Ruralz Console's script, which echoes it.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: a double-submit CSRF cookie is readable by design; Secure and SameSite=Strict.
		Name: CookieCSRF, Value: csrf, Path: "/", Expires: expires, MaxAge: int(access.SessionLifetime / time.Second),
		Secure: true, SameSite: http.SameSiteStrictMode,
	})
	return writeJSON(w, http.StatusCreated, sessionAnswer{User: in.User, Expires: expires})
}

// deleteSession signs the session out and clears its cookies.
func (s *Server) deleteSession(w http.ResponseWriter, req *request) error {
	if req.principal.Kind != access.KindSession {
		return errcode.Errorf(access.CodeInvalid, "only a session signs out; revoke an API token under Access")
	}
	c, err := req.r.Cookie(CookieSession)
	if err != nil {
		return errcode.Errorf(access.CodeAuthentication, "no session")
	}
	if err := s.o.Access.Logout(req.r.Context(), c.Value, req.source); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: CookieSession, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.SetCookie(w, &http.Cookie{Name: CookieCSRF, Value: "", Path: "/", MaxAge: -1, Secure: true, SameSite: http.SameSiteStrictMode}) //nolint:gosec // G124: clears the double-submit CSRF cookie.
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// principalView is who a request acts as: the kind of its credential,
// the user, the grants in effect, the operations an API token is limited
// to, and when the credential ends.
type principalView struct {
	Kind       string         `json:"kind"`
	User       string         `json:"user"`
	Grants     []access.Grant `json:"grants"`
	Operations []string       `json:"operations,omitempty"`
	Expires    time.Time      `json:"expires,omitzero"`
}

// getSession answers any session or API token with its own user and
// grants, which need no role: Ruralz Console offers what they allow,
// while every operation still checks its own role.
func (s *Server) getSession(w http.ResponseWriter, req *request) error {
	p := req.principal
	v := principalView{Kind: p.Kind, User: p.User, Grants: p.Grants, Operations: p.Operations, Expires: p.Expires}
	if v.Grants == nil {
		v.Grants = []access.Grant{}
	}
	return writeJSON(w, http.StatusOK, v)
}

// getAccess lists users, bindings, API tokens and signing keys.
func (s *Server) getAccess(w http.ResponseWriter, _ *request) error {
	v, err := s.o.Access.List()
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, v)
}

// userRequest creates an account.
type userRequest struct {
	Name   string         `json:"name"`
	Grants []access.Grant `json:"grants"`
}

// userAnswer is a new account's one-time enrollment token, which its
// person redeems; the creator never learns the account's credentials.
type userAnswer struct {
	Name        string    `json:"name"`
	EnrollToken string    `json:"enrollToken"`
	Expires     time.Time `json:"expires"`
}

// enrollRequest redeems an enrollment token.
type enrollRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

// enrollAnswer is the account's TOTP enrollment, shown once.
type enrollAnswer struct {
	User    string `json:"user"`
	TOTPURI string `json:"totpUri"`
}

// enroll redeems an enrollment token with the person's own password and
// returns their TOTP enrollment.
func (s *Server) enroll(w http.ResponseWriter, req *request) error {
	var in enrollRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	user, uri, err := s.o.Access.Enroll(req.r.Context(), in.Token, in.Password, req.source)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, enrollAnswer{User: user, TOTPURI: uri})
}

// createUser creates an account; the bootstrap credential creates only
// global admin and security-admin accounts.
func (s *Server) createUser(w http.ResponseWriter, req *request) error {
	var in userRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if req.principal.Kind == access.KindBootstrap && !access.MayBootstrapCreate(in.Grants) {
		return errcode.Errorf(access.CodeDenied, "the bootstrap credential creates only global admin and security-admin accounts")
	}
	token, expires, err := s.o.Access.CreateUser(req.r.Context(), in.Name, in.Grants, req.who())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, userAnswer{Name: in.Name, EnrollToken: token, Expires: expires})
}

// notSelf refuses a principal's change to its own account or bindings.
func notSelf(req *request, user string) error {
	if req.principal.User != "" && req.principal.User == user {
		return errcode.Errorf(access.CodeDenied, "nobody edits their own bindings")
	}
	return nil
}

// deleteUser deletes an account.
func (s *Server) deleteUser(w http.ResponseWriter, req *request) error {
	name := req.r.PathValue("name")
	if err := notSelf(req, name); err != nil {
		return err
	}
	if err := s.o.Access.DeleteUser(req.r.Context(), name, req.who()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// bindingRequest creates a binding.
type bindingRequest struct {
	User  string       `json:"user"`
	Role  string       `json:"role"`
	Scope access.Scope `json:"scope"`
}

// createBinding binds a user to a role.
func (s *Server) createBinding(w http.ResponseWriter, req *request) error {
	var in bindingRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if err := notSelf(req, in.User); err != nil {
		return err
	}
	b, err := s.o.Access.CreateBinding(req.r.Context(), in.User, access.Grant{Role: in.Role, Scope: in.Scope}, req.who())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, b)
}

// deleteBinding deletes a binding.
func (s *Server) deleteBinding(w http.ResponseWriter, req *request) error {
	id := req.r.PathValue("id")
	b, ok, err := s.o.Access.Binding(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: binding %s", access.ErrNotFound, id)
	}
	if err := notSelf(req, b.User); err != nil {
		return err
	}
	if _, err := s.o.Access.DeleteBinding(req.r.Context(), id, req.who()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// tokenRequest issues an API token.
type tokenRequest struct {
	User       string         `json:"user"`
	Grants     []access.Grant `json:"grants,omitempty"`
	Operations []string       `json:"operations,omitempty"`
	Days       int            `json:"days,omitempty"`
	Never      bool           `json:"never,omitempty"`
}

// tokenAnswer carries the token, shown once, and its metadata.
type tokenAnswer struct {
	Token      string         `json:"token"`
	ID         string         `json:"id"`
	User       string         `json:"user"`
	Grants     []access.Grant `json:"grants"`
	Operations []string       `json:"operations,omitempty"`
	Created    time.Time      `json:"created"`
	Expires    time.Time      `json:"expires,omitzero"`
}

// createToken issues an API token, which carries only grants its issuer
// holds too, so no token acts with a role, approver above all, that its
// issuer could not use.
func (s *Server) createToken(w http.ResponseWriter, req *request) error {
	var in tokenRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if len(in.Grants) == 0 {
		held, err := s.o.Access.Grants(in.User)
		if err != nil {
			return err
		}
		in.Grants = held
	}
	for _, g := range in.Grants {
		if !req.principal.Allows(g.Role, g.Scope) {
			return errcode.Errorf(access.CodeDenied, "a token carries only grants its issuer holds; you hold no %s for %s", g.Role, g.Scope.Kind)
		}
	}
	tok, meta, err := s.o.Access.CreateToken(req.r.Context(), access.TokenSpec{
		User: in.User, Grants: in.Grants, Operations: in.Operations, Days: in.Days, Never: in.Never,
	}, req.who())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, tokenAnswer{
		Token: tok, ID: meta.ID, User: meta.User, Grants: meta.Grants, Operations: meta.Operations, Created: meta.Created, Expires: meta.Expires,
	})
}

// deleteToken revokes an API token.
func (s *Server) deleteToken(w http.ResponseWriter, req *request) error {
	if err := s.o.Access.DeleteToken(req.r.Context(), req.r.PathValue("id"), req.who()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// signingKeyRequest registers a commit signing key.
type signingKeyRequest struct {
	PublicKey string `json:"publicKey"`
}

// createSigningKey registers a public key that signs a user's commits.
func (s *Server) createSigningKey(w http.ResponseWriter, req *request) error {
	var in signingKeyRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	k, err := s.o.Access.CreateSigningKey(req.r.Context(), req.r.PathValue("name"), in.PublicKey, req.who())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, k)
}

// deleteSigningKey deletes a user's commit signing key.
func (s *Server) deleteSigningKey(w http.ResponseWriter, req *request) error {
	if err := s.o.Access.DeleteSigningKey(req.r.Context(), req.r.PathValue("name"), req.r.PathValue("id"), req.who()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
