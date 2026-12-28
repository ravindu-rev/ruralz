// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// typeGRPC is the media type of a gRPC call, which a +proto may follow.
const typeGRPC = "application/grpc"

// frameHeader is the size of what precedes each message of a call: a flag,
// 1 for a compressed message, and the message's length.
const frameHeader = 5

// encode makes the case's messages the body of the call: a call is a request
// whose body, and whose answer, is a sequence of framed messages. Its method
// is looked up only where a message is sent or expected, since a call without
// one needs no descriptors, as one to a method that nothing serves.
func (p *prepared) encode(pinned []pinnedSet) error {
	if p.header.Get("Content-Type") == "" {
		p.header.Set("Content-Type", typeGRPC)
	}
	if p.header.Get("Te") == "" {
		p.header.Set("Te", "trailers")
	}
	if len(p.req.messages) == 0 && len(p.exp.messages) == 0 {
		return nil
	}
	m, err := p.lookup(pinned)
	if err != nil {
		return fmt.Errorf("descriptors: %w", err)
	}
	for i, msg := range p.req.messages {
		b, err := m.encode(msg)
		if err != nil {
			return fmt.Errorf("request messages[%d] %w", i, err)
		}
		p.body = append(p.body, 0)
		p.body = binary.BigEndian.AppendUint32(p.body, uint32(len(b))) //nolint:gosec // G115: the messages of a case file are far below 4 GiB
		p.body = append(p.body, b...)
	}
	for i, msg := range p.exp.messages {
		want, err := m.expect(msg)
		if err != nil {
			return fmt.Errorf("expect messages[%d] %w", i, err)
		}
		p.expected = append(p.expected, want)
	}
	p.method = m
	return nil
}

// call runs a grpc case: it sends every message, ends its side of the call
// and checks the status and the headers of the answer, then its gRPC status,
// its messages and its trailers.
func (p *prepared) call(ctx context.Context) []string {
	resp, fails := p.send(ctx, http.MethodPost)
	if resp == nil {
		return fails
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ProtoMajor != 2 {
		return []string{withoutHTTP2(resp.Proto)}
	}
	fails = p.checkHead(resp)
	if resp.StatusCode != p.exp.status || (p.exp.grpcStatus == nil && p.exp.messages == nil && p.exp.trailers == nil) {
		// What answers with another status answers no gRPC call.
		return fails
	}
	if got := resp.Header.Get("Content-Type"); !isGRPC(mediaType(got)) {
		return append(fails, fmt.Sprintf("content-type is %q, want %s", p.secrets.hide(got), typeGRPC))
	}
	r := messageReader{r: resp.Body, encoding: resp.Header.Get("Grpc-Encoding"), keep: len(p.exp.messages), room: p.held}
	err := r.readAll()
	if err == nil {
		err = ended(ctx)
	}
	if err != nil {
		return append(fails, p.callEnded(ctx, &r, err))
	}
	trailer := resp.Trailer
	if resp.ContentLength == 0 && len(trailer.Values("Grpc-Status")) == 0 {
		// An answer that ends with its header holds its trailers there.
		trailer = resp.Header
	}
	if p.exp.grpcStatus != nil {
		fails = append(fails, p.checkStatus(*p.exp.grpcStatus, trailer)...)
	}
	fails = append(fails, p.checkMessages(&r)...)
	return append(fails, p.checkFields("trailer", p.exp.trailers, trailer)...)
}

// withoutHTTP2 is the failure of a call to a target that answers in proto.
func withoutHTTP2(proto string) string {
	return "the target answered in " + proto + ", and gRPC needs HTTP/2"
}

// isGRPC reports the media type of a gRPC answer.
func isGRPC(mediaType string) bool {
	return mediaType == typeGRPC || strings.HasPrefix(mediaType, typeGRPC+"+")
}

// callEnded is the failure of a call whose answer r could not read to its
// end.
func (p *prepared) callEnded(ctx context.Context, r *messageReader, err error) string {
	switch {
	case timedOut(ctx):
		return "the response did not end within " + bound() + ", after " + messageCount(r.count)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "the response was cut off after " + messageCount(r.count)
	case errors.Is(err, errTooLarge) && r.count == 0:
		return "messages[0] is larger than " + formatSize(p.held)
	case errors.Is(err, errTooLarge):
		return fmt.Sprintf("messages[0] to messages[%d] are larger than %s together", r.count, formatSize(p.held))
	default:
		if frame, ok := errors.AsType[frameError](err); ok {
			return fmt.Sprintf("messages[%d] %s", r.count, p.secrets.hide(string(frame)))
		}
		return "reading the response failed after " + messageCount(r.count) + ": " + p.secrets.hide(err.Error())
	}
}

// messageCount names n messages.
func messageCount(n int) string {
	switch n {
	case 0:
		return "no message"
	case 1:
		return "1 message"
	default:
		return strconv.Itoa(n) + " messages"
	}
}

// checkStatus returns the failure of the gRPC status in trailer against want.
func (p *prepared) checkStatus(want int, trailer http.Header) []string {
	v := strings.Join(trailer.Values("Grpc-Status"), ", ")
	if v == "" {
		return []string{fmt.Sprintf("grpc-status missing, want %d", want)}
	}
	got, err := strconv.Atoi(v)
	if err == nil && got == want {
		return nil
	}
	shown := p.secrets.hide(v)
	if err != nil || shown != v {
		shown = strconv.Quote(shown)
	}
	if m := decodeMessage(trailer.Get("Grpc-Message")); m != "" {
		shown += " with message " + strconv.Quote(p.secrets.hide(m))
	}
	return []string{fmt.Sprintf("grpc-status %s, want %d", shown, want)}
}

// decodeMessage returns the text of a grpc-message, which holds a byte outside
// printable ASCII and a percent sign as %XX. An escape that is none stays as
// it is.
func decodeMessage(v string) string {
	if !strings.Contains(v, "%") {
		return v
	}
	out := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		if v[i] == '%' && i+2 < len(v) {
			if b, err := strconv.ParseUint(v[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(b))
				i += 2
				continue
			}
		}
		out = append(out, v[i])
	}
	return string(out)
}

// checkMessages returns the failures of the messages that r read: as many as
// the case expects, each a subset match.
func (p *prepared) checkMessages(r *messageReader) []string {
	want := p.exp.messages
	if want == nil {
		return nil
	}
	if r.count != len(want) {
		return []string{fmt.Sprintf("%s came back, want %d", messageCount(r.count), len(want))}
	}
	var fails []string
	for i, w := range want {
		path := fmt.Sprintf("messages[%d]", i)
		got, err := p.method.receive(r.messages[i])
		if err != nil {
			fails = append(fails, path+" "+p.secrets.hide(err.Error()))
			continue
		}
		fails = append(fails, p.secrets.subset(path, p.method.form(w, p.expected[i]), p.method.form(w, got))...)
	}
	return fails
}

// frameError is why a case cannot read a message that a call returned; its
// text completes a sentence that starts with the message.
type frameError string

func (e frameError) Error() string { return string(e) }

// messageReader reads the messages of a call's answer.
type messageReader struct {
	r io.Reader
	// encoding is the grpc-encoding of the answer.
	encoding string
	// keep is how many messages are kept, from the first on, and room how
	// many bytes they may still take; the others are only counted.
	keep int
	room int64
	// messages are those kept, decompressed, and count is how many came.
	messages [][]byte
	count    int
}

// readAll reads every message up to the end of the answer.
func (r *messageReader) readAll() error {
	for {
		var head [frameHeader]byte
		if _, err := io.ReadFull(r.r, head[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if head[0] > 1 {
			return frameError(fmt.Sprintf("has the flag %d, which gRPC does not define", head[0]))
		}
		size := int64(binary.BigEndian.Uint32(head[1:]))
		if err := r.message(head[0] == 1, size); err != nil {
			return err
		}
		r.count++
	}
}

// message reads the next message, of size bytes, and keeps it when it is one
// of the first.
func (r *messageReader) message(compressed bool, size int64) error {
	if r.count >= r.keep {
		return whole(io.CopyN(io.Discard, r.r, size))
	}
	if size > r.room {
		return errTooLarge
	}
	var buf bytes.Buffer
	if err := whole(io.CopyN(&buf, r.r, size)); err != nil {
		return err
	}
	msg := buf.Bytes()
	if compressed {
		var err error
		if msg, err = r.decompress(msg); err != nil {
			return err
		}
	}
	r.messages = append(r.messages, msg)
	r.room -= int64(len(msg))
	return nil
}

// whole returns the error of a copy of n bytes; a source that ended before
// them is one that was cut off.
func whole(_ int64, err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// decompress returns the content of a compressed message. A target compresses
// only as the grpc-accept-encoding of the case allows it, and gzip is the one
// coding that every gRPC implementation knows.
func (r *messageReader) decompress(msg []byte) ([]byte, error) {
	switch r.encoding {
	case "gzip":
	case "", "identity":
		return nil, frameError("is compressed, and the response names no grpc-encoding")
	default:
		return nil, frameError(fmt.Sprintf("is compressed with %q, and a case reads gzip alone", r.encoding))
	}
	zr, err := gzip.NewReader(bytes.NewReader(msg))
	if err == nil {
		msg, err = readAll(zr, r.room)
	}
	if errors.Is(err, errTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, frameError("is not gzip: " + err.Error())
	}
	return msg, nil
}
