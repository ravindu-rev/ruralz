// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Header fields that the Node alone writes into the request of a message, and that no other
// request has (docs/architecture/07-multi-protocol.md "A message as a request").
const (
	headerTopic       = "Ruralz-Topic"
	headerMessageID   = "Ruralz-Message-Id"
	headerMessageKey  = "Ruralz-Message-Key"
	headerMessageNull = "Ruralz-Message-Null"
	headerMessageTime = "Ruralz-Message-Time"
	headerClientID    = "Ruralz-Client-Id"
)

// Header fields of which a message has none, since only a hop of HTTP writes them.
const (
	headerForwarded        = "Forwarded"
	headerForwardedXPrefix = "X-Forwarded-"
)

// headerRetryAfter is how long an Upstream wants to be left alone.
const headerRetryAfter = "Retry-After"

// load makes r the request of the message: its path, its header fields and the length of its
// body, which LendBody reads where it is. As much is read of the header section as net/http
// reads of that of a client, 256 KiB and 500 values, and cut says that the message has more.
// So harden can count it, and what the records tell of a request that is refused for its size
// is the same as for a client's.
func (m *message) load(r *http.Request) {
	m.path, m.pathCode = messagePath(m.Topic, routematch.LevelSeparator(m.protocol()))
	room := listener.MaxHeaderBytes - targetSize(r.Method, m.Scheme, r.Host, len(m.path))
	if room < 0 {
		m.path, m.pathCode, m.cut = "/", "", true
	}
	routematch.SetRequestPath(r.URL, m.path)
	h, whole := messageFields(m.Arrival, room, http.DefaultMaxHeaderValueCount)
	r.Header, r.ContentLength = h, int64(len(m.Value))
	m.cut = m.cut || !whole
	if d := m.Device; d != nil && d.TLS != nil {
		r.TLS = d.TLS.State
	}
}

// messagePath returns the path of a message of topic, whose levels sep separates. Where no path
// can have the topic, it returns why, with what the records show in its place.
func messagePath(topic string, sep byte) (path, code string) {
	path, err := routematch.TopicPath(topic, sep)
	if err == nil {
		return path, ""
	}
	if code, _ = errcode.CodeOf(err); code == "" {
		code = codeRejected
	}
	path = "/" + url.PathEscape(topic)
	if sep == routematch.SlashLevels {
		path = strings.ReplaceAll(path, "%2F", "/")
	}
	return path, code
}

// messageFields returns the header fields that the message of a has as a request
// (docs/architecture/07-multi-protocol.md "A message as a request"), each under its canonical
// name: those of the Node, the content type, and the headers of the message in their order, but
// for the ones that HTTP cannot carry and those that belong to a hop or to the Node. They have
// at most this many lines, and take at most room bytes as fieldListSize counts them. What does
// not fit is left out, and whole is false then.
func messageFields(a *ingress.Arrival, room int64, lines int) (h http.Header, whole bool) {
	m := a.Message
	n := min(len(m.Headers)+7, lines)
	h, whole = make(http.Header, n), true
	// One array has the values, as that of net/http.
	values := make([]string, 0, n)
	fits := func(name string, value int) bool {
		size := lineSize(name, value)
		if lines < 1 || size > room {
			whole = false
			return false
		}
		lines, room = lines-1, room-size
		return true
	}
	put := func(name, value string) {
		if vs, ok := h[name]; ok {
			h[name] = append(vs, value)
			return
		}
		values = append(values, value)
		h[name] = values[len(values)-1 : len(values) : len(values)]
	}
	own := func(name, value string) {
		if value != "" && httpfield.ValidValue(value) && fits(name, len(value)) {
			put(name, value)
		}
	}

	own(headerTopic, m.Topic)
	own(headerMessageID, m.ID())
	if len(m.Key) > 0 && httpfield.ValidValue(m.Key) && fits(headerMessageKey, len(m.Key)) {
		put(headerMessageKey, string(m.Key))
	}
	if m.Value == nil && a.Scheme == string(v1alpha1.UpstreamProtocolKafka) {
		// Its body is as empty as that of a record with a value of no bytes.
		own(headerMessageNull, "true")
	}
	if !m.Time.IsZero() {
		own(headerMessageTime, m.Time.UTC().Format(time.RFC3339Nano))
	}
	if a.Device != nil {
		own(headerClientID, a.Device.ClientID)
	}
	own(headerContentType, m.ContentType)
	_, typed := h[headerContentType]
	for i := range m.Headers {
		f := &m.Headers[i]
		if !httpfield.IsToken(f.Name) || !httpfield.ValidValue(f.Value) || !fromMessage(f.Name) {
			continue
		}
		name := http.CanonicalHeaderKey(f.Name)
		if typed && name == headerContentType {
			// The property of the message says what it is, whatever the headers add.
			continue
		}
		if fits(name, len(f.Value)) {
			put(name, f.Value)
		}
	}
	return h, whole
}

// fromMessage reports whether the request of a message has its header name, in any letter case:
// not one that belongs to a connection of HTTP or that frames a body there, nor one with which an
// intermediary of HTTP tells of its client, nor one that the Node writes itself.
func fromMessage(name string) bool {
	switch httpfield.Protect(name) {
	case httpfield.Pseudo, httpfield.HopByHop, httpfield.HostField, httpfield.Framing:
		return false
	case httpfield.Unprotected, httpfield.TraceContext, httpfield.ExpectField:
	}
	if n := len(headerForwardedXPrefix); len(name) >= n && strings.EqualFold(name[:n], headerForwardedXPrefix) {
		return false
	}
	return !strings.EqualFold(name, headerForwarded) && !ofMessage(name)
}

// ofMessage reports whether name is one of the header fields that the Node alone writes, and only
// into the request of a message: in any letter case, and with "_" in the place of "-", since some
// services read the two alike.
func ofMessage(name string) bool {
	const prefix = "ruralz"
	if len(name) < len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) {
		return false
	}
	name = strings.ReplaceAll(name, "_", "-")
	for _, own := range [...]string{headerTopic, headerMessageID, headerMessageKey, headerMessageNull, headerMessageTime, headerClientID} {
		if strings.EqualFold(name, own) {
			return true
		}
	}
	return false
}

// dropOfMessage removes from section, the header or the trailer section of a request that is no
// message, the fields that only a message has. So whoever reads one of them later reads what a
// Node or a Policy wrote, and never what a client did.
func dropOfMessage(section http.Header) {
	for name := range section {
		if ofMessage(name) {
			delete(section, name)
		}
	}
}
