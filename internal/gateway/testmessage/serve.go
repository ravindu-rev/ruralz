// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// atATime is how many requests have a place at a time (target).
	atATime = 4
	// beside is how much a request may have beside the base64 of its message (target): the
	// names and the brackets.
	beside = 1 << 20
)

// Codes of the problem documents.
const (
	codeTooLarge   = "RZ-RT-003"
	codeNoPlace    = "RZ-RT-005"
	codeNoMessage  = "RZ-RT-009"
	codeDrains     = "RZ-RT-016"
	codeNoRevision = "RZ-RT-024"
	codeNoJSON     = "RZ-RT-028"
)

// refusal is why a request gets no message to a source. detail is fixed text with nothing of
// the request.
type refusal struct{ code, detail string }

// ServeHTTP serves POST /test/messages, which the admin server routes and authenticates. The
// body is an adminapi.TestMessage. The answer has an adminapi.TestOutcome on a line of its own
// each time that the message has to wait and, as the last one, with what became of it. A client
// that goes away calls its message off.
func (d *Desk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	no := d.enter()
	if no == nil {
		defer d.leave()
		var m *message
		if m, no = d.receive(w, r); no == nil {
			d.answer(w, r, m)
			return
		}
	}
	p := problem.New(no.code, d.c.RequestID(r))
	p.Detail = no.detail
	if no.code == codeDrains {
		// A stream ends with this code as well, so none is registered with it.
		p.Status = http.StatusServiceUnavailable
	}
	problem.Write(w, p, nil)
}

// enter takes the place of a request, which leave gives back.
func (d *Desk) enter() *refusal {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.drains:
		return &refusal{code: codeDrains}
	case d.requests == atATime:
		return &refusal{code: codeNoPlace, detail: "the Node has as many messages to test as it takes at a time"}
	}
	d.requests++
	return nil
}

func (d *Desk) leave() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests--
}

// receive returns the message of r, for the source of the active snapshot that it names.
func (d *Desk) receive(w http.ResponseWriter, r *http.Request) (*message, *refusal) {
	snap := d.c.Active()
	if snap == nil {
		return nil, &refusal{code: codeNoRevision}
	}
	most := int64(0)
	for _, src := range snap.EventSources {
		most = max(most, largest(src))
	}
	in, no := decode(http.MaxBytesReader(w, r.Body, int64(base64.StdEncoding.EncodedLen(int(most)))+beside))
	if no != nil {
		return nil, no
	}
	src := snap.EventSources[in.Source]
	if src == nil {
		return nil, &refusal{code: codeNoMessage, detail: "the active Revision has no event source of this name"}
	}
	if why := check(src, in); why != "" {
		return nil, &refusal{code: codeNoMessage, detail: why}
	}
	m := newMessage(src, in)
	if sizeOf(m.Message) > largest(src) {
		return nil, &refusal{code: codeTooLarge, detail: "the event source reads no message that is so large"}
	}
	return m, nil
}

// largest returns the size of the largest message that src reads. A record of Kafka comes in a
// fetch.
func largest(src *snapshot.EventSource) int64 {
	if src.Protocol == v1alpha1.UpstreamProtocolKafka {
		return src.MaxFetchBytes
	}
	return ingress.MaxMessageBytes
}

// decode reads the one JSON object that body is.
func decode(body io.Reader) (*adminapi.TestMessage, *refusal) {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var in *adminapi.TestMessage
	err := dec.Decode(&in)
	if err == nil {
		if _, err = dec.Token(); errors.Is(err, io.EOF) && in != nil {
			return in, nil
		}
	}
	if _, long := errors.AsType[*http.MaxBytesError](err); long {
		return nil, &refusal{code: codeTooLarge, detail: "no event source of the active Revision reads a message that is so large"}
	}
	return nil, &refusal{code: codeNoJSON, detail: "the request body is not one JSON object with the members of a message"}
}

// check returns why a broker never gives src the message in, empty for one that it may give.
func check(src *snapshot.EventSource, in *adminapi.TestMessage) string {
	kafka, mqtt := src.Protocol == v1alpha1.UpstreamProtocolKafka, src.Protocol == v1alpha1.UpstreamProtocolMQTT
	switch err := brokermsg.CheckTopic(src.Protocol, in.Topic); {
	case err != nil:
		return "topic: " + err.Error()
	case !reads(src.Protocol, src.Topics, in.Topic):
		return "topic: the event source reads none of this name"
	case in.Key != nil && !kafka:
		return "key: only a record of Kafka has one"
	case in.Value == nil && !kafka:
		return "value: only a record of Kafka can be without one"
	case in.ContentType != "" && !mqtt:
		return "contentType: only a message of MQTT has one"
	case !in.Time.IsZero() && mqtt:
		return "time: a message of MQTT has none"
	}
	if err := brokermsg.CheckText(src.Protocol, in.ContentType); err != nil {
		return "contentType: " + err.Error()
	}
	for _, h := range in.Headers {
		if err := brokermsg.CheckHeader(src.Protocol, h.Name, string(h.Value)); err != nil {
			return "headers: " + err.Error()
		}
	}
	return ""
}

// answer gives m to its source and says on lines of NDJSON what becomes of it. The status goes
// out before that, so the client knows that the source has the message.
func (d *Desk) answer(w http.ResponseWriter, r *http.Request, m *message) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	out, lines := http.NewResponseController(w), json.NewEncoder(w)
	lines.SetEscapeHTML(false)
	if out.Flush() != nil {
		return
	}
	d.put(m)
	d.follow(ctx, m, func(o *adminapi.TestOutcome) {
		if lines.Encode(o) != nil || out.Flush() != nil {
			cancel()
		}
	})
}
