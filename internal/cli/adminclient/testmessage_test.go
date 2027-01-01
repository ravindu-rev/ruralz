// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package adminclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// Tests for /test/messages: the message that goes out, the lines of the answer as they come,
// and an answer that is none or that ends before its last line.

// answers has a Node that takes each message and answers with lines, one at a time as it gets
// them, until it gets no more. The request of each message goes to bodies.
func answers(t *testing.T) (c *Client, rec *recorder, lines chan string, bodies chan []byte) {
	t.Helper()
	rec, lines, bodies = &recorder{}, make(chan string, 16), make(chan []byte, 1)
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost {
			t.Errorf("the Node got a %s, %v", r.Method, err)
		}
		bodies <- body
		w.Header().Set("Content-Type", "application/x-ndjson")
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					return
				}
				_, _ = io.WriteString(w, l)
				_ = rc.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	c, _ = newTestClient(t, Config{URL: srv.URL, TokenFile: tokenFile(t, testToken), Timeout: time.Second})
	return c, rec, lines, bodies
}

// message is a message with a value that is no text.
func message() *adminapi.TestMessage {
	return &adminapi.TestMessage{Source: "orders", Topic: "orders.created", Value: []byte{0xff, 0}}
}

// TestTestMessage checks a message and its answer: the request with the operator token and the
// message in JSON, and each line as it comes, up to the last one, without a deadline.
func TestTestMessage(t *testing.T) {
	c, rec, lines, bodies := answers(t)
	clk := c.clock.(interface{ Advance(d time.Duration) })
	told, done := make(chan adminapi.TestOutcome, 4), make(chan error, 1)
	go func() {
		done <- c.TestMessage(t.Context(), message(), func(o adminapi.TestOutcome) { told <- o })
	}()
	var got adminapi.TestMessage
	if body := <-bodies; json.Unmarshal(body, &got) != nil || got.Source != "orders" || got.Topic != "orders.created" || !bytes.Equal(got.Value, []byte{0xff, 0}) || got.Key != nil {
		t.Errorf("the Node got %s", body)
	}
	if got := rec.all(); len(got) != 1 || got[0].uri != PathTestMessages || got[0].header.Get("Authorization") != "Bearer "+testToken ||
		got[0].header.Get("Content-Type") != "application/json" || got[0].header.Get("Traceparent") == "" {
		t.Errorf("the requests were %+v", got)
	}
	waits := adminapi.TestOutcome{Attempts: 1, Status: 503, Code: "RZ-UP-004"}
	lines <- `{"attempts":1,"status":503,"code":"RZ-UP-004"}` + "\n"
	if o := <-told; o != waits {
		t.Errorf("the first line is %+v, want %+v", o, waits)
	}
	clk.Advance(time.Hour)
	select {
	case err := <-done:
		t.Fatalf("the call has ended with %v while the message waits", err)
	default:
	}
	lines <- `{"attempts":2,"status":400,"result":"dead-letter","deadLetter":{"upstream":"rejected","topic":"bad","key":null,"value":"/wA="}}` + "\n"
	o := <-told
	if o.Attempts != 2 || o.Result != adminapi.TestDeadLetter || o.DeadLetter == nil || o.DeadLetter.Topic != "bad" || !bytes.Equal(o.DeadLetter.Value, []byte{0xff, 0}) {
		t.Errorf("the last line is %+v", o)
	}
	// Nothing after that line matters.
	if err := <-done; err != nil {
		t.Errorf("TestMessage = %v", err)
	}
}

// TestTestMessageWithoutAnEnd checks the answers that do not say what became of the message.
// What they did say has been told.
func TestTestMessageWithoutAnEnd(t *testing.T) {
	const waits = `{"attempts":1,"status":503}` + "\n"
	for _, tt := range []struct {
		name, answer, want string
		told               int
	}{
		{"an answer without a line", "", "the /test/messages body ended without what became of the message", 0},
		{"one that says only that the message waits", waits, "the /test/messages body ended without what became of the message", 1},
		{"one that breaks off", waits + `{"attempts":2,`, "the /test/messages body broke off: unexpected EOF", 1},
		{"one that is no JSON", waits + "<html>", "the /test/messages body does not decode: invalid character '<'", 1},
		{"one with another type", `{"attempts":"two"}`, "the /test/messages body does not decode: json: cannot unmarshal string", 0},
		{"one with a value that is no base64", `{"attempts":1,"result":"dead-letter","deadLetter":{"value":"?"}}`, "the /test/messages body does not decode: json: cannot unmarshal string into Go struct field TestOutcome.deadLetter.value", 0},
		{"one that is too long", waits + `{"deadLetter":{"value":"` + strings.Repeat("A", 1<<10) + `"}}`, "the /test/messages body exceeds 1 KiB", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _, lines, _ := answers(t)
			c.limits.testAnswer = 1 << 10
			if tt.answer != "" {
				lines <- tt.answer
			}
			close(lines)
			told := 0
			err := c.TestMessage(t.Context(), message(), func(adminapi.TestOutcome) { told++ })
			want, code := "POST "+c.URL()+"/test/messages: "+tt.want, command.Code(t.Context(), err)
			if err == nil || !strings.HasPrefix(err.Error(), want) || code != command.ExitNoResult {
				t.Errorf("TestMessage = %v (exit %d), want %s (exit %d)", err, code, want, command.ExitNoResult)
			}
			if told != tt.told {
				t.Errorf("%d lines were told, want %d", told, tt.told)
			}
		})
	}
}

// TestTestMessageRefused checks a Node that takes no message: its problem document says why.
func TestTestMessageRefused(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { writeProblem(w, r, "RZ-RT-020") })
	c, _ := newTestClient(t, Config{URL: srv.URL})
	err := c.TestMessage(t.Context(), message(), func(o adminapi.TestOutcome) { t.Errorf("the client tells %+v", o) })
	if !isProblemCode(err, "RZ-RT-020") {
		t.Errorf("TestMessage = %v, want the problem RZ-RT-020", err)
	}
}

// TestTestMessageCalledOff checks that the end of the context ends the call, and with it the
// request, by which the Node knows that nobody waits for the message any more.
func TestTestMessageCalledOff(t *testing.T) {
	gone := make(chan struct{})
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"attempts":1,"status":503}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(gone)
	})
	c, _ := newTestClient(t, Config{URL: srv.URL})
	ctx, interrupt := interruptible(t)
	var told []int
	err := c.TestMessage(ctx, message(), func(o adminapi.TestOutcome) {
		told = append(told, o.Attempts)
		interrupt()
	})
	wantInterrupted(ctx, t, err)
	if !slices.Equal(told, []int{1}) || errors.Is(err, io.EOF) {
		t.Errorf("the client has told %v and returns %v", told, err)
	}
	within(t, "the end of the request", gone)
}
