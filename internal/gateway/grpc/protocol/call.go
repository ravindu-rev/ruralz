// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package protocol knows the three protocols in which clients call gRPC methods,
// gRPC, gRPC-Web and Connect: which of them a request speaks, and what an answer
// that the Node gives by itself looks like in each
// (docs/architecture/07-multi-protocol.md "Status mapping"). The request handler
// uses it for what it refuses before a Route takes the request, and package grpc
// for the calls of its Routes.
package protocol

import (
	"net/http"
	"net/url"
	"strings"
)

// Protocol is what a client speaks.
type Protocol uint8

// The protocols.
const (
	// GRPC is gRPC as its own clients speak it, whose status stands in HTTP
	// trailers.
	GRPC Protocol = iota + 1
	// Web is gRPC-Web, whose trailers stand in the body.
	Web
	// Connect is Connect for a call whose messages may stream. Each of them, and
	// the status, stands in an envelope.
	Connect
	// ConnectUnary is Connect for a unary call. The bodies of the request and of
	// the response are the messages themselves, and an error has an HTTP status
	// of its own.
	ConnectUnary
)

// The codecs whose messages the Node can read.
const (
	Proto = "proto"
	JSON  = "json"
)

// Media types of gRPC-Web without a codec: of its binary form, and of the one that
// has base64 around the same bytes, for browsers that read a response as text
// (https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-WEB.md).
const (
	mediaWeb     = "application/grpc-web"
	mediaWebText = "application/grpc-web-text"
)

// Fields and parameters that tell of a Connect call, and the version there is.
const (
	headerContentType = "Content-Type"
	// VersionHeader is the field of a Connect request that names the version of
	// the protocol.
	VersionHeader = "Connect-Protocol-Version"
	// Version is its value.
	Version = "1"
	// VersionParam is the query parameter of a Connect GET that names the version
	// of the protocol.
	VersionParam = "connect"
	// ParamVersion is its value.
	ParamVersion = "v1"
	// CodecParam is the query parameter of a Connect GET that names the codec.
	CodecParam = "encoding"
)

// Call is what the header section and the query of a request say of the call
// that it is.
type Call struct {
	Protocol Protocol
	// Codec names the form of the messages: Proto, JSON, or one that the Node
	// does not know.
	Codec string
	// Get is set for a unary Connect call whose message is in the query of a GET.
	Get bool
	// Text is set for a gRPC-Web call whose client writes its messages as base64
	// text, and TextAnswer for one whose client reads the answer so.
	Text, TextAnswer bool
	// media is the media type of an answer with messages, which is mostly that of
	// the request.
	media string
	// noTrailers is set for a call over HTTP/1.0, whose responses have no trailers.
	noTrailers bool
}

// Media returns the content type of an answer with messages: that of the request,
// for a GET the one of its codec, and for gRPC-Web in the form that the client asks
// for.
func (c Call) Media() string { return c.media }

// Binary returns Media as connect-go has it, which knows no text form of gRPC-Web.
func (c Call) Binary() string {
	if !c.TextAnswer {
		return c.media
	}
	return mediaWeb + strings.TrimPrefix(c.media, mediaWebText)
}

// Of returns the call that r, a request of a Route for calls, is. ok is false for
// one that is no call of the three protocols: a method other than POST and GET, a
// POST with another content type, or a GET without the parameters of a Connect
// call.
func Of(r *http.Request) (c Call, ok bool) {
	switch r.Method {
	case http.MethodPost:
		c, ok = posted(r.Header)
	case http.MethodGet:
		c, ok = inQuery(r.URL)
	}
	c.noTrailers = !r.ProtoAtLeast(1, 1)
	return c, ok
}

// Sure is Of for a request that no Route for calls took. It might as well be one
// of another protocol then, so a unary Connect call has to say what it is: a POST
// of JSON by the version of its protocol, and a GET likewise.
func Sure(r *http.Request) (c Call, ok bool) {
	c, ok = Of(r)
	if !ok || c.Protocol != ConnectUnary || !c.Get && c.Codec == Proto {
		return c, ok
	}
	if c.Get {
		v, _ := param(r.URL, VersionParam)
		return c, v == ParamVersion
	}
	return c, len(r.Header[VersionHeader]) > 0
}

// posted returns the call of a POST with the header section h. The parameters of
// its content type say nothing: JSON is UTF-8, and the other forms are no text.
func posted(h http.Header) (Call, bool) {
	values := h[headerContentType]
	if len(values) != 1 {
		return Call{}, false
	}
	media, _, _ := strings.Cut(values[0], ";")
	media = strings.ToLower(strings.TrimSpace(media))
	sub, ok := strings.CutPrefix(media, "application/")
	if !ok || sub == "" {
		return Call{}, false
	}
	name, codec, coded := strings.Cut(sub, "+")
	if codec == "" {
		codec = Proto
	}
	switch name {
	case "grpc":
		return Call{Protocol: GRPC, Codec: codec, media: media}, true
	case "grpc-web", "grpc-web-text":
		c := Call{Protocol: Web, Codec: codec, Text: name == "grpc-web-text"}
		c.TextAnswer = textAnswer(h, c.Text)
		if c.media = mediaWeb; c.TextAnswer {
			c.media = mediaWebText
		}
		c.media += strings.TrimPrefix(sub, name)
		return c, true
	case "connect":
		if coded {
			return Call{Protocol: Connect, Codec: codec, media: media}, true
		}
	case Proto, JSON:
		if !coded {
			return Call{Protocol: ConnectUnary, Codec: name, media: media}, true
		}
	}
	return Call{Protocol: ConnectUnary, Codec: sub, media: media}, len(h[VersionHeader]) > 0
}

// textAnswer reports whether the client of a gRPC-Web call with the header section h
// reads the answer as text: when its Accept field names that form, and as it writes
// its messages when it names neither.
func textAnswer(h http.Header, text bool) bool {
	for _, v := range h["Accept"] {
		for r := range strings.SplitSeq(v, ",") {
			media, _, _ := strings.Cut(r, ";")
			media, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(media)), "+")
			switch media {
			case mediaWebText:
				return true
			case mediaWeb:
				text = false
			}
		}
	}
	return text
}

// inQuery returns the call of a GET for u.
func inQuery(u *url.URL) (Call, bool) {
	codec, ok := param(u, CodecParam)
	if !ok {
		_, ok = param(u, VersionParam)
	}
	return Call{Protocol: ConnectUnary, Codec: codec, Get: true, media: "application/" + codec}, ok
}

// param returns the first value of the query parameter name of u. It keeps
// nothing of the others, whose message may be long.
func param(u *url.URL, name string) (string, bool) {
	for pair := range strings.SplitSeq(u.RawQuery, "&") {
		k, v, _ := strings.Cut(pair, "=")
		if k != name {
			continue
		}
		if s, err := url.QueryUnescape(v); err == nil {
			return s, true
		}
		return "", true
	}
	return "", false
}
