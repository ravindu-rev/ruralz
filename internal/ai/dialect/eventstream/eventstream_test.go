// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package eventstream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// event returns a message with string headers.
func event(t testing.TB, payload string, headers ...string) []byte {
	t.Helper()
	var block []byte
	var err error
	for i := 0; i < len(headers); i += 2 {
		if block, err = AppendHeader(block, headers[i], headers[i+1]); err != nil { //nolint:gosec // G602: the headers come in pairs.
			t.Fatal(err)
		}
	}
	frame, err := Append(nil, Message{HeaderBlock: block, Payload: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// reseal writes both checksums of frame again, so a test reaches the checks
// behind them.
func reseal(frame []byte) []byte {
	binary.BigEndian.PutUint32(frame[8:], crc32.ChecksumIEEE(frame[:8]))
	end := len(frame) - 4
	binary.BigEndian.PutUint32(frame[end:], crc32.ChecksumIEEE(frame[:end]))
	return frame
}

// TestPublishedMessages parses the encoded messages that the AWS SDK for
// Python tests its own decoder with, and writes each again byte for byte
// (https://github.com/boto/botocore/blob/develop/tests/unit/test_eventstream.py).
func TestPublishedMessages(t *testing.T) {
	for _, c := range []struct {
		name, frame, payload string
		headers              []Header
	}{
		{"empty", "\x00\x00\x00\x10\x00\x00\x00\x00\x05\xc2H\xeb}\x98\xc8\xff", "", nil},
		{"payload alone", "\x00\x00\x00\x1d\x00\x00\x00\x00\xfdR\x8cZ{'foo':'bar'}\xc3e96", "{'foo':'bar'}", nil},
		{
			"string header",
			"\x00\x00\x00=\x00\x00\x00 \x07\xfd\x83\x96\x0ccontent-type\x07\x00\x10application/json{'foo':'bar'}\x8d\x9c\x08\xb1",
			"{'foo':'bar'}",
			[]Header{{[]byte("content-type"), TypeString, []byte("application/json")}},
		},
		{
			"every header type",
			"\x00\x00\x00\x62\x00\x00\x00\x52\x03\xb5\xcb\x9c" +
				"\x010\x00\x011\x01\x012\x02\x02\x013\x03\x00\x03" +
				"\x014\x04\x00\x00\x00\x04\x015\x05\x00\x00\x00\x00\x00\x00\x00\x05" +
				"\x016\x06\x00\x05bytes\x017\x07\x00\x04utf8" +
				"\x018\x08\x00\x00\x00\x00\x00\x00\x00\x08\x019\x090123456789abcdef" +
				"\x63\x35\x36\x71",
			"",
			[]Header{
				{[]byte("0"), TypeTrue, nil},
				{[]byte("1"), TypeFalse, nil},
				{[]byte("2"), TypeByte, []byte{2}},
				{[]byte("3"), TypeInt16, []byte{0, 3}},
				{[]byte("4"), TypeInt32, []byte{0, 0, 0, 4}},
				{[]byte("5"), TypeInt64, []byte{0, 0, 0, 0, 0, 0, 0, 5}},
				{[]byte("6"), TypeBytes, []byte("bytes")},
				{[]byte("7"), TypeString, []byte("utf8")},
				{[]byte("8"), TypeTimestamp, []byte{0, 0, 0, 0, 0, 0, 0, 8}},
				{[]byte("9"), TypeUUID, []byte("0123456789abcdef")},
			},
		},
		{
			"error",
			"\x00\x00\x00\x52\x00\x00\x00\x42\xbf\x23\x63\x7e" +
				"\x0d:message-type\x07\x00\x05error" +
				"\x0b:error-code\x07\x00\x04code" +
				"\x0e:error-message\x07\x00\x07message" +
				"\x6b\x6c\xea\x3d",
			"",
			[]Header{
				{[]byte(HeaderMessageType), TypeString, []byte("error")},
				{[]byte(HeaderErrorCode), TypeString, []byte("code")},
				{[]byte(HeaderErrorMessage), TypeString, []byte("message")},
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := Parse([]byte(c.frame))
			if err != nil {
				t.Fatal(err)
			}
			if string(m.Payload) != c.payload {
				t.Errorf("payload = %q, want %q", m.Payload, c.payload)
			}
			got := slices.Collect(m.Headers())
			if len(got) != len(c.headers) {
				t.Fatalf("%d headers, want %d", len(got), len(c.headers))
			}
			for i, h := range got {
				if !bytes.Equal(h.Name, c.headers[i].Name) || h.Type != c.headers[i].Type || !bytes.Equal(h.Value, c.headers[i].Value) {
					t.Errorf("header %d = %+v, want %+v", i, h, c.headers[i])
				}
				if got := m.Text(string(h.Name)); h.Type == TypeString && !bytes.Equal(got, h.Value) || h.Type != TypeString && got != nil {
					t.Errorf("Text(%s) = %q", h.Name, got)
				}
			}
			again, err := Append(nil, m)
			if err != nil || string(again) != c.frame {
				t.Errorf("Append = %q, %v, want %q", again, err, c.frame)
			}
		})
	}
}

// TestPublishedDamage checks the damaged messages of the same source.
func TestPublishedDamage(t *testing.T) {
	for _, c := range []struct {
		name, frame string
		want        error
	}{
		{"length", "\x01\x00\x00\x1d\x00\x00\x00\x00\xfdR\x8cZ{'foo':'bar'}\xc3e96", ErrChecksum},
		{"payload", "\x00\x00\x00\x1d\x00\x00\x00\x00\xfdR\x8cZ{'foo':'bar'\x8d\xc3e96", ErrChecksum},
		{
			"headers",
			"\x00\x00\x00=\x00\x00\x00 \x07\xfd\x83\x96\x0ccontent+type\x07\x00\x10application/json{'foo':'bar'}\x8d\x9c\x08\xb1",
			ErrChecksum,
		},
		{
			"header length",
			"\x00\x00\x00=\xff\x00\x01\x02\x07\xfd\x83\x96\x0ccontent-type\x07\x00\x10application/json{'foo':'bar'}\x8d\x9c\x08\xb1",
			ErrChecksum,
		},
		{
			"header length with right checksums",
			"\x00\x00\x00\x3d\xff\x00\x01\x02\x15\x83\xf5\xc2\x0ccontent-type\x07\x00\x10application/json{'foo':'bar'}\x2f\x37\x7f\x5d",
			ErrMalformed,
		},
		{
			"repeated header",
			"\x00\x00\x00\x24\x00\x00\x00\x14\x4b\xb9\x82\xd0\x04test\x04asdf\x04test\x04asdf\xf3\xf4\x75\x63",
			ErrMalformed,
		},
	} {
		if _, err := Parse([]byte(c.frame)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// TestDamagedMessages checks that a message whose checksums, lengths or
// headers are wrong is refused.
func TestDamagedMessages(t *testing.T) {
	good := event(t, `{"p":1}`, HeaderMessageType, "event", HeaderEventType, "metadata")
	for i := range good {
		damaged := slices.Clone(good)
		damaged[i] ^= 0x01
		if _, err := Parse(damaged); err == nil {
			t.Errorf("Parse accepts a message with byte %d changed", i)
		} else if !errors.Is(err, ErrChecksum) && !errors.Is(err, ErrMalformed) {
			t.Errorf("Parse with byte %d changed = %v", i, err)
		}
	}
	for n := range len(good) {
		if _, err := Parse(good[:n]); !errors.Is(err, ErrMalformed) {
			t.Errorf("Parse of the first %d bytes = %v, want ErrMalformed", n, err)
		}
	}
	block := func(b ...byte) []byte {
		frame, err := Append(nil, Message{HeaderBlock: b})
		if err != nil {
			t.Fatal(err)
		}
		return frame
	}
	short := slices.Clone(good)
	binary.BigEndian.PutUint32(short[4:], uint32(len(good))) //nolint:gosec // a test frame
	for name, frame := range map[string][]byte{
		"headers longer than the message": reseal(short),
		"name of no length":               block(0, 0),
		"name past the block":             block(9, 'a', 0),
		"no type":                         block(1, 'a'),
		"unknown type":                    block(1, 'a', 10),
		"value past the block":            block(1, 'a', 4, 0, 0),
		"value without its length":        block(1, 'a', 7, 0),
		"string past the block":           block(1, 'a', 7, 0, 2, 'x'),
		"repeated name":                   block(1, 'a', 0, 1, 'a', 1),
	} {
		if _, err := Parse(frame); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", name, err)
		}
	}
}

// TestManyHeaders: a message with any number of headers is read, takes what
// Cost says and no more, and may not repeat a name anywhere among them.
func TestManyHeaders(t *testing.T) {
	for _, n := range []int{1, 16, 17, 20_000} {
		var headers []string
		for i := range n {
			headers = append(headers, "header-"+strconv.Itoa(i), "v")
		}
		frame := event(t, "{}", headers...)
		var m Message
		var err error
		took := int64(allocs.Bytes(func() { m, err = Parse(frame) })) //nolint:gosec // a test allocates less than MaxInt64 bytes
		if err != nil {
			t.Fatal(err)
		}
		if took > Cost(frame)+4<<10 {
			t.Errorf("a message with %d headers takes %d bytes, and Cost is %d", n, took, Cost(frame))
		}
		if got := m.Text("header-" + strconv.Itoa(n-1)); string(got) != "v" {
			t.Errorf("the last of %d headers = %q", n, got)
		}
		if n == 1 {
			continue
		}
		headers[0] = "header-" + strconv.Itoa(n-1)
		if _, err = Parse(event(t, "{}", headers...)); !errors.Is(err, ErrMalformed) {
			t.Errorf("the first of %d headers has the name of the last one: %v, want ErrMalformed", n, err)
		}
	}
	if got := Cost([]byte("short")); got != 0 {
		t.Errorf("Cost of no message = %d", got)
	}
}

// TestWithText: another text in a header leaves the ones around it, their order
// and the message it was parsed from as they were.
func TestWithText(t *testing.T) {
	const payload = "{'foo':'bar'}"
	frame := event(t, payload, HeaderMessageType, "error", HeaderErrorMessage, "a message", HeaderErrorCode, "code")
	before := bytes.Clone(frame)
	m, err := Parse(frame)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"", "other", strings.Repeat("a", 1000), "a message"} {
		got, err := m.WithText(HeaderErrorMessage, text)
		if err != nil {
			t.Fatal(err)
		}
		out, err := Append(nil, got)
		if want := event(t, payload, HeaderMessageType, "error", HeaderErrorMessage, text, HeaderErrorCode, "code"); err != nil || !bytes.Equal(out, want) {
			t.Errorf("WithText(%.9q) = %q, %v, want %q", text, out, err, want)
		}
	}
	if got, err := m.WithText(HeaderEventType, "a"); err != nil || !bytes.Equal(got.HeaderBlock, m.HeaderBlock) {
		t.Errorf("a header that is not there: %q, %v", got.HeaderBlock, err)
	}
	if _, err := m.WithText(HeaderErrorCode, strings.Repeat("a", 1<<16)); !errors.Is(err, ErrMalformed) {
		t.Errorf("a text that does not fit: %v, want %v", err, ErrMalformed)
	}
	if !bytes.Equal(frame, before) {
		t.Errorf("the frame has changed to %q", frame)
	}
	// Only a header of type string has a text.
	flag := Message{HeaderBlock: []byte("\x011\x00")}
	if got, err := flag.WithText("1", "a"); err != nil || !bytes.Equal(got.HeaderBlock, flag.HeaderBlock) {
		t.Errorf("a boolean header: %q, %v", got.HeaderBlock, err)
	}
}

// TestAppendHeaderBounds checks that a header no frame can carry is refused
// when it is written.
func TestAppendHeaderBounds(t *testing.T) {
	for _, c := range []struct {
		name        string
		header, val int
		ok          bool
	}{
		{"longest", 255, 65535, true},
		{"empty value", 1, 0, true},
		{"no name", 0, 1, false},
		{"long name", 256, 1, false},
		{"long value", 1, 65536, false},
	} {
		block, err := AppendHeader(nil, strings.Repeat("n", c.header), strings.Repeat("v", c.val))
		if (err == nil) != c.ok || err != nil && (!errors.Is(err, ErrMalformed) || len(block) != 0) {
			t.Errorf("%s: %d bytes, %v", c.name, len(block), err)
		}
	}
}

// FuzzParse checks that a frame Parse accepts is one Append writes again
// byte for byte, and that no input panics.
func FuzzParse(f *testing.F) {
	f.Add(event(f, `{"contentBlockIndex":0,"delta":{"text":"hi"},"p":"abc"}`,
		HeaderEventType, "contentBlockDelta", HeaderContentType, "application/json", HeaderMessageType, "event"))
	f.Add(event(f, `{"message":"slow down"}`, HeaderExceptionType, "throttlingException", HeaderMessageType, "exception"))
	f.Add(event(f, "", HeaderErrorCode, "InternalError", HeaderErrorMessage, "boom", HeaderMessageType, "error"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, frame []byte) {
		m, err := Parse(frame)
		if err != nil {
			if !errors.Is(err, ErrChecksum) && !errors.Is(err, ErrMalformed) {
				t.Fatalf("Parse = %v", err)
			}
			if len(frame) < Overhead {
				return
			}
			// Right checksums take the input past the first checks.
			if m, err = Parse(reseal(slices.Clone(frame))); err != nil {
				return
			}
			frame = reseal(slices.Clone(frame))
		}
		again, err := Append(nil, m)
		if err != nil || !bytes.Equal(again, frame) {
			t.Fatalf("Append = %x, %v, want %x", again, err, frame)
		}
	})
}
