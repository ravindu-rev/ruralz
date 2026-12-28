// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Rules are what one validation.graphql Policy asks of an operation that a
// client sends (docs/architecture/07-multi-protocol.md "Depth, complexity and
// persisted queries").
type Rules struct {
	Limits Limits
	// Automatic lets a client send the hash of a document alone, and register
	// the document by sending it with its hash.
	Automatic bool
	// Trusted, unless nil, holds the only documents that run, whatever
	// Automatic says, and nothing registers.
	Trusted *Trusted
	// Session bounds the operations of a session that the Policy applies to.
	Session Session
}

// RulesOf returns the rules of a validation.graphql Policy with the config c
// whose trustedDocuments pins trusted, nil when it pins none. A field that c
// leaves out has its default, and with nil all have.
func RulesOf(c *v1alpha1.ValidationGraphQLConfig, trusted *Trusted) Rules {
	rs := Rules{Limits: LimitsOf(c), Automatic: true, Trusted: trusted, Session: SessionOf(c)}
	if c != nil && c.AutomaticPersistedQueries != nil {
		rs.Automatic = *c.AutomaticPersistedQueries
	}
	return rs
}

// DefaultRules returns the rules of an operation that no validation.graphql
// Policy applies to.
func DefaultRules() Rules { return RulesOf(nil, nil) }

const (
	// messageOtherHash refuses a document that is not the one its hash names.
	// It would register under the hash of another one.
	messageOtherHash = "the document is not the one that extensions.persistedQuery names by its hash"
	// messageUntrusted refuses a document that a Policy does not name.
	messageUntrusted = "the document is none of the trusted documents of this Route"
)

// Unknown returns the answer to a request that names its document by a hash
// alone which Admit did not find, on a Route that would check it by rules: a
// refusal where one of them trusts a set of documents,
// PersistedQueryNotSupported where one takes no hash alone, and
// PersistedQueryNotFound, which asks the client to send the document, for any
// other.
func Unknown(rules ...Rules) *Error {
	e := notFound(nil)
	for _, rs := range rules {
		if rs.Trusted != nil {
			return refuse(messageUntrusted)
		}
		if !rs.Automatic {
			e = notSupported()
		}
	}
	return e
}

// notFound is the answer to the hash of a document that is not known, because
// of cause unless that is nil.
func notFound(cause error) *Error {
	return &Error{Code: CodeQueryNotFound, Message: messageQueryNotFound, Cause: cause}
}

// notSupported is the answer to a hash alone where clients send documents.
func notSupported() *Error {
	return &Error{Code: CodeQueryNotSupported, Message: messageQueryNotSupported}
}

// Checker is the operation of a request as a validation.graphql Policy sees
// it. The value that the Decoder of a GraphQL Route makes of a request is one,
// which the Filter finds in its Exchange; an Admission is what stands behind
// it.
type Checker interface {
	// Check refuses the operation when it breaks rs, with an *Error.
	Check(rs Rules) error
}

// Schema is what an operation is checked by on a Route that has the schema of it,
// in federation mode. An Admission asks it with the limits of each Policy, after
// the checks that need no schema, and so it says nothing of a schema to who sends
// a document that is not trusted.
type Schema interface {
	// Check refuses the operation o when it is not valid by the schema, or when it
	// costs more than l allows. Its error is an *Error, or that of the memory that
	// the operation takes of its request.
	Check(o *Operation, l Limits) error
}

// Admission is one operation that a client sends, in a request of its own or
// on a session, on its way through the checks of its Route: Admit reads it,
// Check holds it to the rules of each Policy that applies, Settle ends the
// checks, and Reread reads what the Policies have made of it. Readmit begins
// with a request that has been through all this before. It belongs to one
// goroutine.
type Admission struct {
	// request is what the operation was read from. It has the memory of both, and
	// that of text alone once the checks are over.
	request *Request
	// operation is what runs, until the checks are over.
	operation *Operation
	// text is its canonical text, the one that was checked.
	text string
	// get is set for the operation of a GET.
	get bool
	// document is the text the operation was read from, until the checks are
	// over, and hash its Hash, empty until something asks for it.
	document string
	hash     string
	// alone is set when the client sent the hash without the document, and
	// both when it sent the two.
	alone bool
	both  bool
	// saved is set for the operation of a request that the Node wrote itself, so
	// that its document is not the one that a client has sent.
	saved bool
	// schema is that of the Route, nil for one that has none.
	schema Schema
	// rules are those the operation has passed.
	rules []Rules
}

var _ Checker = (*Admission)(nil)

// Admit returns the operation that r runs, of the document the client sent, or
// of the one that docs finds for the hash it sent alone. Its error is an
// *Error: CodeQueryNotFound for a hash that docs does not know, and when docs
// fails, since the client then sends the document; Unknown says what to answer
// it. Any other is that of Request.Operation, or refuses a document that is not
// the one its hash names. docs may be nil.
//
// r is the Admission's from then on, which gives back what is reserved for it, or
// has with an error.
func Admit(ctx context.Context, r *Request, docs Documents) (_ *Admission, err error) {
	defer func() {
		if err != nil {
			r.Free()
		}
	}()
	a := &Admission{request: r, get: r.get, hash: r.Hash, alone: r.Query == "" && r.Hash != "", both: r.Query != "" && r.Hash != ""}
	if a.both && Hash(r.Query) != r.Hash {
		return nil, refuse(messageOtherHash)
	}
	if a.alone {
		if err := r.find(ctx, docs); err != nil {
			return nil, err
		}
	}
	o, err := r.Operation()
	if err != nil {
		return nil, err
	}
	a.operation, a.text, a.document = o, o.text, r.Query
	return a, nil
}

// Readmit returns the operation that r runs, a request which went to an Upstream
// before, as Operation.QueryString or Body wrote it, and which the Node is about to
// send again by itself. Its checks begin anew, since the rules may be others by now.
// The document that the client sent is gone, so one that trusts a set of documents
// looks for the operation in them instead. Its error is that of Request.Operation. r
// is the Admission's, as it is with Admit.
func Readmit(r *Request) (*Admission, error) {
	o, err := r.Operation()
	if err != nil {
		r.Free()
		return nil, err
	}
	return &Admission{request: r, get: r.get, operation: o, text: o.text, document: r.Query, saved: true}, nil
}

// By has the checks go by the schema s too, in the place of what a Route without
// one counts. It comes before the first of them.
func (a *Admission) By(s Schema) { a.schema = s }

// Operation returns the operation, or nil once its checks are over.
func (a *Admission) Operation() *Operation { return a.operation }

// Free gives back all that is reserved for a, which nobody uses any more.
func (a *Admission) Free() {
	a.operation, a.text, a.document = nil, "", ""
	a.request.Free()
}

// Check refuses the operation when it breaks rs, the rules of a Policy that
// applies to it. Its error is an *Error: PersistedQueryNotSupported for a hash
// alone where rs takes none, else CodeRefused.
func (a *Admission) Check(rs Rules) error {
	switch {
	case rs.Trusted != nil:
		if !a.among(rs.Trusted) {
			return refuse(messageUntrusted)
		}
	case a.alone && !rs.Automatic:
		return notSupported()
	default:
	}
	if err := rs.Limits.Check(a.operation); err != nil {
		return err
	}
	var err error
	if a.schema != nil {
		err = a.schema.Check(a.operation, rs.Limits)
	} else {
		err = rs.Limits.CheckFields(a.operation)
	}
	if err != nil {
		return err
	}
	a.rules = append(a.rules, rs)
	return nil
}

// among reports whether t has the document of the operation. One that a client
// sent is looked up by the hash of what it sent, so it is the trusted one to the
// byte.
func (a *Admission) among(t *Trusted) bool {
	if a.saved {
		return t.runs(a.text)
	}
	if a.hash == "" {
		a.hash = Hash(a.document)
	}
	return t.has(a.hash)
}

// Settle ends the checks once every Policy that applies has made its own. It
// holds an operation that none applied to to the DefaultRules, which is its
// one error, an *Error. A document that the client sent with its hash then
// registers in store, if that is not nil, unless it is past MaxRegisteredBytes
// or one of the rules has no automatic persisted queries or trusts a set of
// documents. Callers settle an operation only once its request was
// authenticated and passed every check, so no other request registers one. Only the
// canonical text of the operation stays then, and stays reserved, for Reread.
func (a *Admission) Settle(ctx context.Context, store Store) error {
	if err := a.CheckDefaults(); err != nil {
		return err
	}
	a.Register(ctx, store)
	return nil
}

// CheckDefaults is the first half of Settle: it holds an operation that no Policy
// applied to to the DefaultRules.
func (a *Admission) CheckDefaults() error {
	if len(a.rules) > 0 {
		return nil
	}
	return a.Check(DefaultRules())
}

// Register is the second half of Settle, for a caller that has more to ask of the
// operation than the rules do: it registers the document, if it is one that does,
// and lets go of it and of what was read from it, with the memory of that.
func (a *Admission) Register(ctx context.Context, store Store) {
	if store != nil && a.registers() {
		// A document that does not register runs all the same, and its client
		// sends it again.
		_ = store.Register(ctx, a.hash, a.document)
	}
	a.operation, a.document = nil, ""
	a.request.Free(a.text)
}

// registers reports whether the document registers under its hash.
func (a *Admission) registers() bool {
	for _, rs := range a.rules {
		if !rs.Automatic || rs.Trusted != nil {
			return false
		}
	}
	return a.both && len(a.document) <= MaxRegisteredBytes
}

// Reread returns the operation of body, the normalized request as the Policies
// of the Route have left it, once the checks are over. When they have changed
// more than its variables and extensions, it is another operation than the one
// that was checked, and is held to the same rules. With other variables alone it
// may still cost more, where there is a schema to say so. Its error is an *Error, or
// that of m, where what it takes is reserved until Operation.Free.
func (a *Admission) Reread(body []byte, m Memory) (_ *Operation, err error) {
	r, err := DecodeBody(body, m)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			r.Free()
		}
	}()
	r.get = a.get
	o, err := r.Operation()
	if err != nil {
		return nil, err
	}
	if o.text == a.text {
		for i := 0; a.schema != nil && i < len(a.rules); i++ {
			if err := a.schema.Check(o, a.rules[i].Limits); err != nil {
				return nil, err
			}
		}
		return o, nil
	}
	other := &Admission{operation: o, document: r.Query, schema: a.schema}
	for _, rs := range a.rules {
		if err := other.Check(rs); err != nil {
			return nil, err
		}
	}
	return o, nil
}
