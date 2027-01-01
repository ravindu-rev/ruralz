// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE codes that this driver tells apart
// (https://www.postgresql.org/docs/current/errcodes-appendix.html).
const (
	codeUnknownDatabase  = "3D000"
	codeUnknownSchema    = "3F000"
	codeUnknownTable     = "42P01"
	codeUnknownParameter = "42704"
	codeInvalidParameter = "22023"
	codeNoPrivilege      = "42501"
	codeNotAuthorized    = "28000"
	codeWrongPassword    = "28P01"
	codeDuplicate        = "23505"
	codeLockTimeout      = "55P03"
	codeCanceled         = "57014"
	codeCannotConnectNow = "57P03"
	codeTooManyClients   = "53300"
	// A statement that the session prepared is missing, or one that it did not
	// prepare is there.
	codeUnknownStatement   = "26000"
	codeDuplicateStatement = "42P05"
)

// told is an error whose text is for the operator as it is.
type told struct{ error }

// Unwrap returns the error itself.
func (t told) Unwrap() error { return t.error }

// refusedError is why the server did not do what a transaction asked.
type refusedError struct {
	// code is the SQLSTATE.
	code string
	text string
}

// Error implements error.
func (e *refusedError) Error() string { return e.text }

// pgCode returns the SQLSTATE of err, when the server sent it, or "".
func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// changedNothing reports whether the transaction that ended with err changed
// nothing for certain: the server rolled it back, or never saw it.
func changedNothing(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		// What ends a whole session can come after its transaction committed,
		// as while that waits for a standby.
		return pe.SeverityUnlocalized == "ERROR"
	}
	return errors.Is(err, pgx.ErrTxCommitRollback) || pgconn.SafeToRetry(err)
}

// reason returns what an operator is told of err, with which a call to the
// database within ctx ended. It repeats nothing of the connection string, as
// the errors of pgx do: the server, the user, the database.
func (d *database) reason(ctx context.Context, err error) error {
	var t told
	if errors.As(err, &t) {
		return t.error
	}
	var ce *pgconn.ConnectError
	connecting := errors.As(err, &ce)
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case connecting:
			return fmt.Errorf("the server lets no connection in: %s (SQLSTATE %s)", refusal(pe.Code), pe.Code)
		case pe.Code == codeLockTimeout, pe.Code == codeCanceled:
			return errTookTooLong
		case d.names(pe.Message, false):
			return &refusedError{code: pe.Code, text: fmt.Sprintf("the database refused it (SQLSTATE %s)", pe.Code)}
		default:
			return &refusedError{code: pe.Code, text: fmt.Sprintf("the database refused it: %s (SQLSTATE %s)", pe.Message, pe.Code)}
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	causes := d.causes(err)
	slices.Sort(causes)
	text := strings.Join(slices.Compact(causes), "; ")
	if connecting {
		return fmt.Errorf("there is no connection to the database: %s", text)
	}
	return fmt.Errorf("the connection to the database broke: %s", text)
}

// refusal says why a server lets a connection not in.
func refusal(code string) string {
	switch code {
	case codeWrongPassword:
		return "the password is wrong or missing"
	case codeNotAuthorized:
		return "the user may not log in, or not from here"
	case codeUnknownDatabase:
		return "it has no database of that name"
	case codeNoPrivilege:
		return "the user may not use the database"
	case codeUnknownParameter, codeInvalidParameter:
		return "the connection string holds a parameter that it does not take"
	case codeTooManyClients:
		return "it has as many clients as it takes"
	case codeCannotConnectNow:
		return "it starts, stops or recovers"
	default:
		return "its log says why"
	}
}

// causes returns what is at the bottom of err: one text for each server that
// pgx tried.
func (d *database) causes(err error) []string {
	var many interface{ Unwrap() []error }
	if errors.As(err, &many) {
		var out []string
		for _, e := range many.Unwrap() {
			out = append(out, d.causes(e)...)
		}
		return out
	}
	if text := knownCause(err); text != "" {
		return []string{text}
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(next) {
		err = next
	}
	if text := err.Error(); !d.names(text, true) {
		return []string{text}
	}
	return []string{"its cause names a part of the connection string"}
}

// knownCause says in other words what caused err, where its own words name the
// server or say too little; "" for every other cause.
func knownCause(err error) string {
	var dns *net.DNSError
	var host x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var late interface{ Timeout() bool }
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		return "the host name of the server does not resolve"
	case errors.As(err, &dns):
		return "the host name of the server could not be looked up"
	case errors.As(err, &host):
		return "the certificate of the server is for another host name"
	case errors.As(err, &authority):
		return "the certificate of the server is signed by no authority that this replica trusts"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "the certificate of the server expired, or is not valid yet"
	case errors.As(err, &invalid):
		return "the certificate of the server is not valid"
	case errors.Is(err, pgconn.ErrReadOnlyConnection):
		return "the server is a standby, or read-only"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "the server closed it"
	case errors.As(err, &late) && late.Timeout():
		return "the server did not answer in time"
	default:
		return ""
	}
}

// names reports whether text holds the password of the connection string, or,
// when all, any name in it.
func (d *database) names(text string, all bool) bool {
	c := d.settings.Load()
	if c == nil {
		return false
	}
	parts := []string{c.Password}
	if all {
		parts = append(parts, c.Host, c.User, c.Database)
		for _, f := range c.Fallbacks {
			parts = append(parts, f.Host)
		}
	}
	return slices.ContainsFunc(parts, func(p string) bool { return p != "" && strings.Contains(text, p) })
}
