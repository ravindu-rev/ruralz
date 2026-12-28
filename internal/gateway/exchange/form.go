// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// forms are the JSON forms of the messages of a unary call
// (docs/architecture/07-multi-protocol.md "JSON calls and edited messages"). A
// body always holds the message itself, so one that nobody changes is forwarded
// byte for byte. What Policies and CEL read in its place is its text, made when
// the first of them asks, and what one writes is a message again at once.
type forms struct {
	request, reply snapshot.Form
	// text tells that the client gets the text of the reply.
	text bool
	// unary is set for every unary call, with forms or without (SetForms).
	unary bool
	// sent holds the fields of the client's header section that describe the
	// message as it was sent, while Policies see those of its text.
	sent    [len(describing)][]string
	covered bool
}

// describing are the fields that say what the bytes of a body are.
var describing = [...]string{headerContentType, "Content-Encoding", headerContentLength}

const (
	headerContentType   = "Content-Type"
	headerContentLength = "Content-Length"
	mediaTypeJSON       = "application/json"
)

// shown is the text of one version of a body that is a message, and what it
// charged to the account of its holder.
type shown struct {
	done bool
	text []byte
	err  error
	held int64
}

// of returns the text of message, a body that arrived under rawLimit, which f
// converts the first time, charged to acct before it takes the memory.
func (s *shown) of(f snapshot.Form, acct *body.Account, message []byte, rawLimit int64) ([]byte, error) {
	if s.done {
		return s.text, s.err
	}
	s.done = true
	text, err := body.Build(acct, len(message), textCap(rawLimit), func(limit int64) ([]byte, error) {
		return f.AppendText(nil, message, limit)
	})
	if err != nil {
		s.err = err
		return nil, err
	}
	s.text, s.held = slices.Clip(text), int64(cap(text))
	return s.text, nil
}

// drop forgets the text and returns its charge to acct.
func (s *shown) drop(acct *body.Account) {
	held := s.held
	*s = shown{}
	acct.Release(held)
}

// textCap returns the most bytes the text of a message may have that arrived
// under rawLimit: what a decoded value may take, and at least the text of a
// message without fields.
func textCap(rawLimit int64) int64 { return max(body.DecodedCap(rawLimit), int64(len("{}"))) }

// toPolicy returns err, why a message and its text do not convert, as a Policy
// gets it: without its RZ code, which is for a request the Node itself refuses,
// so that the Policy's failureMode decides.
func toPolicy(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, filter.ErrTooLarge):
		return filter.ErrTooLarge
	case errors.Is(err, filter.ErrBudget):
		return filter.ErrBudget
	default:
		return fmt.Errorf("exchange: the message has no such JSON form: %s", err.Error())
	}
}

// presentJSON has h describe the text of a message.
func presentJSON(h http.Header) {
	for _, k := range describing {
		delete(h, k)
	}
	h[headerContentType] = []string{mediaTypeJSON}
}

// SetForms makes the request a unary call (snapshot.Call.Unary): f holds for its
// reply from here on, wherever that comes from.
func (x *Request) SetForms(f snapshot.Forms) {
	x.forms = forms{request: f.Request, reply: f.Reply, text: f.Text, unary: true}
}

// GateMessage reads m, the one message of a unary call, whole and makes it the
// gated request body (snapshot.Call): Policies and CEL read and rewrite its
// JSON form where m has one, and the reply of the call likewise. A client's text
// is a message from here on, and the legs send what m.Transcoded makes of it. The
// errors are those of PrepareBody and of the conversion, which has a code. A body
// that Policies read has to be a message of its method (BodyNeeds.StrictJSON); any
// other is the Upstream's to judge.
func (x *Request) GateMessage(ctx context.Context, m *snapshot.Message) error {
	x.invalidateRequestView()
	x.gated = false
	x.SetForms(m.Forms)
	x.out.Transcoded = m.Transcoded
	limit := x.limits.MaxRequestBodyBytes
	if err := x.reqBody.PrepareMessage(ctx, m.Body, m.Length, limit, x.pool.budget, x.stripe); err != nil {
		return err
	}
	if m.Text {
		text, _ := x.reqBody.Gated()
		msg, err := converted(&x.acct, m.Request, nil, text, limit)
		if err == nil {
			if err = x.reqBody.ReplaceReserved(msg, int64(cap(msg)), &x.acct); err != nil {
				x.acct.Release(int64(cap(msg)))
			}
		}
		if err != nil {
			x.reqBody.Reset()
			return err
		}
	}
	x.gated = true
	if m.Request == nil || x.route == nil || !x.route.Body.RequestGate && !x.route.Body.StrictJSON {
		return nil
	}
	for i, k := range describing {
		x.forms.sent[i] = x.hdr[k]
	}
	x.forms.covered = true
	presentJSON(x.hdr)
	return x.strictJSON()
}

// converted returns the message of at most limit bytes that text is the JSON form
// of, and that was edited from was unless that is nil. acct is charged for its
// memory before it is taken, spare capacity included: the caller hands that on
// with the message, or gives it back.
func converted(acct *body.Account, f snapshot.Form, was, text []byte, limit int64) ([]byte, error) {
	return body.Build(acct, len(was)+len(text), limit, func(limit int64) ([]byte, error) {
		return f.AppendMessage(nil, was, text, limit)
	})
}

// Uncover puts the client's own fields back that described its message, for the
// records of the request.
func (x *Request) Uncover() {
	if !x.forms.covered {
		return
	}
	x.forms.covered = false
	for i, k := range describing {
		if v := x.forms.sent[i]; v != nil {
			x.hdr[k] = v
		} else {
			delete(x.hdr, k)
		}
	}
}

// requestText returns what Policies read of the gated request body: the text of
// a message that has a form, else the body itself. It is safe for concurrent
// use, as the view of the body is.
func (x *Request) requestText() ([]byte, error) {
	b, _ := x.reqBody.Gated()
	f := x.forms.request
	if f == nil {
		return b, nil
	}
	sd := &x.bodyDec
	sd.mu.Lock()
	defer sd.mu.Unlock()
	return sd.text.of(f, &x.acct, b, x.limits.MaxRequestBodyBytes)
}

// replyForm returns the form of the message that the client response holds, nil
// when it holds none: only an Upstream's OK comes with one, which it stays
// whatever other success a Policy makes of it.
func (x *Request) replyForm() snapshot.Form {
	if r := &x.resp; r.generated || r.status < http.StatusOK || r.status >= http.StatusMultipleChoices {
		return nil
	}
	return x.forms.reply
}

// ReadyReply makes the text of the reply for a client that gets it so, once the
// response Phases are over. Its error has the code of the answer in the place of
// a message whose text cannot be made.
func (x *Request) ReadyReply() error {
	f := x.replyForm()
	if f == nil || !x.forms.text {
		return nil
	}
	b := x.resp.literal
	if x.resp.gated {
		b, _ = x.respBody.Gated()
	}
	text, err := x.respText.of(f, &x.acct, b, x.limits.MaxResponseBodyBytes)
	if err == nil && int64(len(text)) > max(x.limits.MaxResponseBodyBytes, int64(len("{}"))) {
		return fmt.Errorf("exchange: the text of the reply: %w", filter.ErrTooLarge)
	}
	return err
}
