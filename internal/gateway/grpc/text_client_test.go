// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// mediaText is the content type of the text form of gRPC-Web without its codec.
const mediaText = "application/grpc-web-text+"

// textWeb sends calls of gRPC-Web in the text form for connect-go, which knows the
// binary one alone.
type textWeb struct{ rt http.RoundTripper }

// RoundTrip implements http.RoundTripper.
func (t textWeb) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	codec := strings.TrimPrefix(req.Header.Get("Content-Type"), "application/grpc-web+")
	req.Header.Set("Content-Type", mediaText+codec)
	req.Header.Set("Accept", mediaText+codec)
	req.Body, req.ContentLength, req.GetBody = &inPieces{ReadCloser: req.Body}, -1, nil
	res, err := t.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if media := res.Header.Get("Content-Type"); media != mediaText+codec {
		_ = res.Body.Close()
		return nil, fmt.Errorf("the content type of the answer is %q, want %s", media, mediaText+codec)
	}
	res.Header.Set("Content-Type", "application/grpc-web+"+codec)
	res.Body, res.ContentLength = &ofPieces{Closer: res.Body, r: bufio.NewReader(res.Body)}, -1
	return res, nil
}

// inPieces reads as text what the reader in it has, each read of it as a piece with
// the padding that it needs.
type inPieces struct {
	io.ReadCloser
	text string
	err  error
}

// Read implements io.Reader.
func (t *inPieces) Read(p []byte) (int, error) {
	for t.text == "" {
		if t.err != nil {
			return 0, t.err
		}
		var b [1000]byte
		n, err := t.ReadCloser.Read(b[:])
		t.text, t.err = base64.StdEncoding.EncodeToString(b[:n]), err
	}
	n := copy(p, t.text)
	t.text = t.text[n:]
	return n, nil
}

// ofPieces reads what the text of r stands for, four characters at a time.
type ofPieces struct {
	io.Closer
	r    io.Reader
	data []byte
}

// Read implements io.Reader.
func (t *ofPieces) Read(p []byte) (int, error) {
	for len(t.data) == 0 {
		var text [4]byte
		if n, err := io.ReadFull(t.r, text[:]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				err = fmt.Errorf("the text of the answer ends with %q: %w", text[:n], err)
			}
			return 0, err
		}
		b, err := base64.StdEncoding.DecodeString(string(text[:]))
		if err != nil {
			return 0, fmt.Errorf("the answer holds %q: %w", text[:], err)
		}
		t.data = b
	}
	n := copy(p, t.data)
	t.data = t.data[n:]
	return n, nil
}

// written returns body as a request with the content type media has it: as text when
// that is the text form of gRPC-Web.
func written(media, body string) string {
	if !strings.HasPrefix(media, mediaText) {
		return body
	}
	return base64.StdEncoding.EncodeToString([]byte(body))
}

// read returns the body of an answer with the header section h, without the text
// form when it has that.
func read(tb testing.TB, h http.Header, body string) string {
	tb.Helper()
	if !strings.HasPrefix(h.Get("Content-Type"), mediaText) {
		return body
	}
	b, err := io.ReadAll(&ofPieces{r: strings.NewReader(body)})
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

// TestTextForm: the answer of a gRPC-Web call has the form that the Accept field of the
// request names, and the form of the request when that names none, whether the call has
// messages or ends without one. In text, everything up to a flush is a piece that can be
// read by itself.
func TestTextForm(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	pen := item("pen", 2)
	const text, binary = "application/grpc-web-text+proto", "application/grpc-web+proto"
	for _, tc := range []struct {
		name, media, accept, want string
	}{
		{"text", text, "", text},
		{"text that takes anything", text, "*/*", text},
		{"text for text", text, "application/grpc-web-text", text},
		{"bytes for text", text, "application/grpc-web+proto", binary},
		{"text for bytes", binary, "application/grpc-web-text", text},
		{"bytes for bytes", binary, "application/grpc-web", binary},
	} {
		for _, m := range []struct {
			name, path string
			code       connect.Code
		}{{"a unary call", cartPut, 0}, {"a stream", cartWatch, 0}, {"no Route", "/shop.v1.Nowhere/Put", connect.CodeUnimplemented}} {
			t.Run(m.name+", "+tc.name, func(t *testing.T) {
				fields := http.Header{}
				if tc.accept != "" {
					fields.Set("Accept", tc.accept)
				}
				a := n.plain(1).post(t, m.path, tc.media, enveloped(0, pen), fields)
				if media := a.header.Get("Content-Type"); media != tc.want {
					t.Errorf("the content type of the answer is %q, want %s", media, tc.want)
				}
				if m.code != 0 {
					if code, _, _ := a.ended(t, webText, false); code != m.code || a.body != "" {
						t.Errorf("the call ended with %v and the body %q, want %v and none", code, a.body, m.code)
					}
					return
				}
				end := enveloped(flagTrailer, "grpc-status: 0\r\n")
				want := enveloped(0, pen) + end
				if tc.want == text {
					want = written(text, enveloped(0, pen)) + written(text, end)
				}
				if a.body != want {
					t.Errorf("the body of the answer is %q, want %q", a.body, want)
				}
			})
		}
	}
}

// TestNoText: a call whose body is no base64, though its content type says so, breaks
// its protocol, and no Upstream gets it.
func TestNoText(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	want := titled("RZ-RT-017") + ": the body is no base64, as its content type says it is"
	message := enveloped(0, item("pens", 2))
	for _, tc := range []struct{ name, body string }{
		{"bytes", message},
		{"another alphabet", base64.URLEncoding.EncodeToString([]byte(message + "\xfb\xff"))},
		{"no padding", base64.RawStdEncoding.EncodeToString([]byte(message))},
		{"a line break", written(mediaText, message) + "\n"},
	} {
		for _, m := range []struct{ name, path string }{{"unary", cartPut}, {"stream", cartWatch}} {
			t.Run(tc.name+" in a "+m.name+" call", func(t *testing.T) {
				a := n.plain(1).send(t, http.MethodPost, m.path, strings.NewReader(tc.body), http.Header{"Content-Type": {"application/grpc-web-text"}})
				if code, text, msgs := a.ended(t, webText, false); code != connect.CodeInvalidArgument || text != want || len(msgs) > 0 {
					t.Errorf("the call ended with %v %q behind %q, want INVALID_ARGUMENT %q", code, text, msgs, want)
				}
			})
		}
	}
	if s.Calls() > 0 {
		t.Errorf("the Upstream got %d calls", s.Calls())
	}
}
