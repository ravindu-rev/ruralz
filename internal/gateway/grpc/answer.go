// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// ending is how a call ends that has no answer yet.
type ending struct {
	st field.Status
	// message is the one message of the answer, when has tells that there is one:
	// a stream may end with OK and without any.
	// zipped tells that the message is compressed.
	message     []byte
	has, zipped bool
	// trailer is the metadata behind the message, and late tells that response
	// headers of the Upstream go ahead of the status.
	trailer http.Header
	late    bool
}

// respond makes u, the whole response of the call's leg, the answer of the call.
func (v *served) respond(ctx context.Context, u *snapshot.UpstreamResponse) {
	// An Upstream that ends a call without a message sends all it says in one
	// block, which gRPC takes for the metadata behind the messages. The Policies
	// find it in the header section, and what they add there goes ahead.
	var block http.Header
	if u.Trailer == nil {
		block = maps.Clone(u.Header)
	}
	r, ok := v.c.Respond(ctx, u)
	if !ok {
		return
	}
	e := v.outcome(&r)
	switch {
	case r.Generated || r.Cached:
	case u.Trailer != nil:
		e.trailer, e.late = u.Trailer, true
	default:
		ahead := make(http.Header, len(r.Header))
		e.trailer = make(http.Header, len(block))
		for name, values := range r.Header {
			if _, ok := block[name]; ok {
				e.trailer[name] = values
			} else {
				ahead[name] = values
			}
		}
		r.Header = ahead
	}
	v.conclude(ctx, r, e)
}

// conclude answers the call with r, what the response Phases left, as e has it.
func (v *served) conclude(ctx context.Context, r snapshot.Reply, e ending) {
	if r.Status == http.StatusNotModified && (r.Cached || v.t.call.Get && !r.Generated) {
		// A client that has the message of a Connect GET asked for one that is new:
		// a success, whose HTTP status is no status of a call.
		v.c.End(int(transcode.OK), "")
		v.c.Answer(ctx)
		return
	}
	if e.has && len(e.message) >= compressFrom && v.t.zips() {
		zipped, _, err := body.Build(v.c.Exchange(), len(e.message)/4, func(to *jsonval.Buffer) error { return v.s.lib.deflate(to, e.message) })
		if err != nil {
			e = v.replace(&r, codeBudget, "")
		} else {
			e.message, e.zipped = zipped, true
		}
	}
	w := v.commit(&r, &e)
	if e.st.Code != transcode.OK {
		v.deny(ctx, w, &e)
		return
	}
	v.s.lib.write(ctx, w, v.t, &answer{message: e.message, zipped: e.zipped, trailer: e.trailer, stream: func(out *outlet) error {
		maps.Copy(out.trailer(), e.trailer)
		if !e.has {
			return nil
		}
		return out.only(e.message, e.zipped)
	}})
}

// commit commits r, the answer of the call, which ends as e says as far as it is
// known, and returns the writer it goes to. When the ending protocol was there
// first, e is what that ends the call with.
func (v *served) commit(r *snapshot.Reply, e *ending) http.ResponseWriter {
	r.Header, e.trailer = metadata(r.Header), metadata(e.trailer)
	if v.t.call.Get {
		// The message of a GET is compressed as the client takes it, and may be
		// stored on its way.
		r.Header["Vary"] = append(slices.Clone(r.Header["Vary"]), "Accept-Encoding")
	}
	end := v.c.Commit(*r)
	if end != "" {
		// What the Upstream said is of no use to the client any more.
		*e = ending{st: protocol.Refused(v.c.Problem(end).Status, end, "")}
	}
	v.c.End(int(e.st.Code), end)
	return v.c.Writer()
}

// deny writes e, whose status is not OK, as the answer of a call that had no
// message.
func (v *served) deny(ctx context.Context, w http.ResponseWriter, e *ending) {
	if e.late && v.t.call.Protocol == protocol.Web {
		// The status of an answer without a body stands in the header section,
		// where a client takes all there is for the metadata behind the messages.
		v.s.lib.write(ctx, w, v.t, &answer{stream: func(out *outlet) error {
			if err := out.open(); err != nil {
				return err
			}
			return protocol.Error(&e.st, e.trailer)
		}})
		return
	}
	a := v.s.lib.errors.Answer(v.t.call, &e.st, e.trailer)
	h := w.Header()
	maps.Copy(h, a.Header)
	if v.unfit != nil {
		// The client may have compressed the call in a way that the Node does not
		// read, so it learns of the one that it does.
		_, accepted := codings(v.t.call.Protocol)
		h[accepted] = []string{gzipCoding}
	}
	w.WriteHeader(a.Status)
	if len(a.Body) > 0 {
		// A client that is gone is no failure of the call.
		_, _ = w.Write(a.Body)
	}
	maps.Copy(h, a.Trailer)
}

// outcome returns how the call ends that r answers. The status of an Upstream
// stands in the header section, as does that of a stored answer, and of one that a
// Policy gives in the words of gRPC. Any other answer ends the call as its HTTP
// status says, which a Policy may have changed.
func (v *served) outcome(r *snapshot.Reply) ending {
	if st, ok := field.StatusOf(r.Header); ok && st.Code != transcode.OK {
		return ending{st: st}
	}
	success := r.Status >= http.StatusOK && r.Status < http.StatusMultipleChoices
	switch {
	case !success || r.Code != "" && r.Generated:
		return ending{st: protocol.Refused(r.Status, r.Code, r.Detail)}
	case r.Generated:
		return v.made(r)
	default:
		// The messages of a stream are not in its response.
		return ending{message: r.Body, has: !v.streams}
	}
}

// made returns how a call ends that a Policy answers itself with success: its body
// is the JSON form of the reply, the one form in which Policies know messages. One
// without a body is a message without fields.
func (v *served) made(r *snapshot.Reply) ending {
	if v.unfit != nil {
		// The Node has no form for the answer of a call that it cannot serve.
		code, _ := errcode.CodeOf(v.unfit)
		return v.replace(r, code, detailOf(v.unfit))
	}
	if v.m == nil {
		if len(r.Body) > 0 {
			return v.replace(r, codeUndecided, "a Policy answers with a body, and the descriptors do not have the method")
		}
		return ending{has: true}
	}
	x, limit := v.c.Exchange(), v.s.limits.MaxResponseBodyBytes
	msg, held, err := messageOf(x, v.m.reply, r.Body, limit)
	if err == nil && v.json() {
		msg, _, err = textOf(x, v.m.reply, msg, limit)
		x.Release(held)
	}
	if err != nil {
		no := v.s.lib.undecided(err)
		return v.replace(r, no.Code, no.Detail)
	}
	return ending{message: msg, has: true}
}

// notReply is what a client learns of a Policy that answers its call with a body
// of something else.
const notReply = "a Policy answers with a body that is no reply of the method"

// replace puts the answer of the Node with code in the place of r and returns how
// it ends the call. The response Phases are over by then.
func (v *served) replace(r *snapshot.Reply, code, detail string) ending {
	p := v.c.Problem(code)
	*r = snapshot.Reply{Status: p.Status, Header: http.Header{}, Generated: true, Code: code, Detail: detail}
	return ending{st: protocol.Refused(p.Status, code, detail)}
}

// metadata returns the fields of h, a section of a response as the Policies left
// it, that are metadata of the call in the form a client gets them.
func metadata(h http.Header) http.Header {
	out := make(http.Header, len(h))
	maps.Copy(out, h)
	field.Clean(out)
	return out
}
