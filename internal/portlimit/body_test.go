// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// post is a request with a body of length bytes, of which body is sent.
func post(length int, body string) string {
	return fmt.Sprintf("POST / HTTP/1.1\r\nHost: a\r\nContent-Length: %d\r\n\r\n%s", length, body)
}

// unread serves h, which reads no body, and limited one that may.
func unread(h http.HandlerFunc) func(*clocktest.Fake) http.Handler {
	return func(clk *clocktest.Fake) http.Handler { return Unread(clk, h) }
}

func limited(h http.HandlerFunc) func(*clocktest.Fake) http.Handler {
	return func(clk *clocktest.Fake) http.Handler { return Limit(clk, h) }
}

// ok answers "ok".
func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

// TestUnreadBodyThatIsLate closes a connection whose body, which nothing
// reads, is not there in its time, and runs nothing for it, however the
// request says how long it is.
func TestUnreadBodyThatIsLate(t *testing.T) {
	for name, request := range map[string]string{
		"nothing of it":     post(5, ""),
		"a part of it":      post(5, "hell"),
		"chunked":           "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",
		"without its end":   "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n",
		"with Connection":   "POST / HTTP/1.1\r\nHost: a\r\nConnection: close\r\nContent-Length: 5\r\n\r\n",
		"of an HTTP/1.0 id": "POST / HTTP/1.0\r\nHost: a\r\nContent-Length: 5\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := serve(t, unread(func(http.ResponseWriter, *http.Request) { t.Error("the operation ran") }))
			c := r.dial(t)
			c.Send(request)
			portlimittest.Due(t, r.clk, epoch().Add(BodyTime))
			r.clk.Advance(BodyTime - time.Nanosecond)
			if n := r.ln.Open(); n != 1 {
				t.Fatal("the connection closed before the time was over")
			}
			r.clk.Advance(time.Nanosecond)
			c.Closed()
			portlimittest.Eventually(t, "the end of the connection", func() bool { return r.ln.Open() == 0 })
			portlimittest.Idle(t, r.clk)
		})
	}
}

// TestUnreadBodyThatIsLong closes a connection whose body is longer than what
// is read past, before it arrives when its header tells.
func TestUnreadBodyThatIsLong(t *testing.T) {
	r := serve(t, unread(func(http.ResponseWriter, *http.Request) { t.Error("the operation ran") }))
	c := r.dial(t)
	c.Send(post(MaxUnread+1, ""))
	c.Closed()
	c = r.dial(t)
	c.Send("POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n")
	go func() { _, _ = fmt.Fprintf(c, "%x\r\n%s\r\n", MaxUnread+1, strings.Repeat("a", MaxUnread+1)) }()
	c.Closed()
}

// TestUnreadBodyIsReadPast runs an operation once the body it does not read
// is over, invited or not, up to the most that is read past, and then the
// next request of the connection.
func TestUnreadBodyIsReadPast(t *testing.T) {
	r := serve(t, unread(ok))
	c := r.dial(t)
	for name, body := range map[string]string{"a short body": "hello", "the longest": strings.Repeat("a", MaxUnread)} {
		c.Send(post(len(body), body))
		if resp := c.Answer(); resp.StatusCode != http.StatusOK || resp.Close || c.Text(resp) != "ok" {
			t.Errorf("%s: %s, close %v", name, resp.Status, resp.Close)
		}
	}
	c.Send("POST / HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")
	if line, err := c.Answers.ReadString('\n'); err != nil || line != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("a client that waits to be asked for its body gets %q, %v", line, err)
	}
	if line, _ := c.Answers.ReadString('\n'); line != "\r\n" {
		t.Fatalf("the informational answer goes on with %q", line)
	}
	c.Send("hello")
	if resp := c.Answer(); resp.StatusCode != http.StatusOK || resp.Close || c.Text(resp) != "ok" {
		t.Errorf("an invited body: %s, close %v", resp.Status, resp.Close)
	}
	portlimittest.Idle(t, r.clk)
}

// TestLongAnswerAfterABody lets an answer run past the time of its body, on
// whose end net/http begins to watch for a client that goes away, and leaves
// the next request of the connection alone.
func TestLongAnswerAfterABody(t *testing.T) {
	gone, more := make(chan struct{}), make(chan struct{})
	r := serve(t, unread(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		select {
		case <-more:
			_, _ = io.WriteString(w, "b")
		case <-r.Context().Done():
			close(gone)
		}
	}))
	c := r.dial(t)
	c.Send(post(5, "hello"))
	resp := c.Answer()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	portlimittest.Idle(t, r.clk)
	r.clk.Advance(time.Hour)
	more <- struct{}{}
	if text := c.Text(resp); text != "b" {
		t.Errorf("the rest of the answer is %q", text)
	}
	portlimittest.Idle(t, r.clk)
	r.clk.Advance(time.Hour)
	c.Send(post(5, "hello"))
	resp = c.Answer()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gone:
		t.Error("the operation takes its client for gone")
	default:
	}
	_ = c.Close()
	portlimittest.Receive(t, "the operation to see that its client went away", gone)
}

// TestBodyOfAnOperation gives a body that an operation reads its time, or
// what the operation gives it, and fails the read after it. The operation
// still answers, and the connection closes.
func TestBodyOfAnOperation(t *testing.T) {
	for name, tt := range map[string]struct{ given, want time.Duration }{
		"the time of every body": {0, BodyTime},
		"more time":              {2 * time.Minute, 2 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			r := serve(t, limited(func(w http.ResponseWriter, r *http.Request) {
				body := BodyOf(r)
				if tt.given != 0 {
					body.Within(tt.given)
				}
				b, err := io.ReadAll(r.Body)
				if string(b) != "hell" || !errors.Is(err, ErrLate) || !body.Late() {
					t.Errorf("a late body reads %q and %v", b, err)
				}
				if _, err := r.Body.Read(make([]byte, 1)); !errors.Is(err, ErrLate) {
					t.Errorf("a late body reads on with %v", err)
				}
				http.Error(w, "late", http.StatusBadRequest)
			}))
			c := r.dial(t)
			c.Send(post(5, "hell"))
			portlimittest.Due(t, r.clk, epoch().Add(tt.want))
			r.clk.Advance(tt.want)
			if resp := c.Answer(); resp.StatusCode != http.StatusBadRequest || !resp.Close || c.Text(resp) != "late\n" {
				t.Errorf("a late body is answered %s, close %v", resp.Status, resp.Close)
			}
			c.Closed()
		})
	}
	r := serve(t, limited(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s %v %v", b, err, BodyOf(r).Late()) //nolint:gosec // G705: the answer of a test's server.
	}))
	c := r.dial(t)
	for range 2 {
		c.Send(post(5, "hello"))
		if resp := c.Answer(); resp.Close || c.Text(resp) != "hello <nil> false" {
			t.Errorf("a whole body is answered %s, close %v", resp.Status, resp.Close)
		}
		portlimittest.Idle(t, r.clk)
	}
}

// refuse answers a request of whose body it reads as much as the path says,
// having given the body more time.
func refuse(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		BodyOf(r).Within(time.Hour)
		if r.URL.Path != "/" {
			if _, err := io.ReadFull(r.Body, make([]byte, len(r.URL.Path))); err != nil {
				t.Errorf("read a part of the body: %v", err)
			}
		}
		_ = r.Body.Close()
		if _, err := r.Body.Read(make([]byte, 1)); !errors.Is(err, http.ErrBodyReadAfterClose) {
			t.Errorf("a closed body reads %v", err)
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "no")
		_ = http.NewResponseController(w).Flush()
		if err := r.Context().Err(); err != nil && r.Header.Get("Late") == "" {
			t.Errorf("the answer broke the request off: %v", err)
		}
	}
}

// TestRestOfABody answers a request whose body the operation left once the
// rest arrived, which has BodyTime from then on and no more, and leaves the
// connection to the next request. A connection whose rest is late, longer
// than what is read past or was never asked for closes after the answer.
func TestRestOfABody(t *testing.T) {
	for _, tt := range []struct {
		name, request string
		// rest is sent after the request, and late says that the time has to
		// pass before the answer.
		rest        string
		late, close bool
	}{
		{name: "it is there", request: post(5, "hello")},
		{name: "it comes", request: post(5, ""), rest: "hello"},
		{name: "it comes in chunks", request: "POST /ab HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n", rest: "0\r\n\r\n"},
		{name: "it is late", request: "POST / HTTP/1.1\r\nHost: a\r\nLate: 1\r\nContent-Length: 5\r\n\r\nhell", late: true, close: true},
		{name: "its end is late", request: "POST /ab HTTP/1.1\r\nHost: a\r\nLate: 1\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n", late: true, close: true},
		{name: "it is long", request: post(MaxUnread+1, ""), close: true},
		{name: "nobody asked for it", request: "POST / HTTP/1.1\r\nHost: a\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n", close: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := serve(t, limited(refuse(t)))
			c := r.dial(t)
			c.Send(tt.request)
			if tt.rest != "" {
				portlimittest.Due(t, r.clk, epoch().Add(BodyTime))
				c.Send(tt.rest)
			}
			if tt.late {
				portlimittest.Due(t, r.clk, epoch().Add(BodyTime))
				r.clk.Advance(BodyTime)
			}
			resp := c.Answer()
			if resp.StatusCode != http.StatusForbidden || resp.Close != tt.close {
				t.Errorf("%s, close %v", resp.Status, resp.Close)
			}
			if text := c.Text(resp); text != "no" {
				t.Errorf("the answer is %q", text)
			}
			if tt.close {
				c.Closed()
				return
			}
			c.Send(post(5, "hello"))
			if resp := c.Answer(); resp.StatusCode != http.StatusForbidden || c.Text(resp) != "no" {
				t.Errorf("the next request: %s", resp.Status)
			}
		})
	}
}

// TestRestOfALongBodyInChunks answers a request whose body goes on past what
// is read past, and does not break its own answer off for it.
func TestRestOfALongBodyInChunks(t *testing.T) {
	r := serve(t, limited(refuse(t)))
	c := r.dial(t)
	c.Send("POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n")
	go func() { _, _ = fmt.Fprintf(c, "%x\r\n%s", 2*MaxUnread, strings.Repeat("a", 2*MaxUnread)) }()
	if resp := c.Answer(); resp.StatusCode != http.StatusForbidden || !resp.Close || c.Text(resp) != "no" {
		t.Errorf("%s, close %v", resp.Status, resp.Close)
	}
	c.Closed()
}

// TestLongBodyIsGivenUpOnce answers an operation that tried to read past a
// body at once, without a second wait for the end of it.
func TestLongBodyIsGivenUpOnce(t *testing.T) {
	r := serve(t, limited(func(w http.ResponseWriter, r *http.Request) {
		if err := BodyOf(r).Discard(); !errors.Is(err, ErrLong) {
			t.Errorf("a long body: %v, want ErrLong", err)
		}
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	c := r.dial(t)
	c.Send("POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n")
	go func() { _, _ = fmt.Fprintf(c, "%x\r\n%s\r\n", MaxUnread+1, strings.Repeat("a", MaxUnread+1)) }()
	if resp := c.Answer(); resp.StatusCode != http.StatusRequestEntityTooLarge || !resp.Close {
		t.Errorf("%s, close %v", resp.Status, resp.Close)
	}
}

// TestAbortedRequest closes the connection of a request whose operation broke
// its answer off, without a wait for the rest of its body.
func TestAbortedRequest(t *testing.T) {
	r := serve(t, limited(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	c := r.dial(t)
	c.Send(post(5, "hell"))
	c.Closed()
	portlimittest.Idle(t, r.clk)
}

// TestRequestsWithoutABody arms no limit for a request without a body, whose
// methods have nothing to do. Over HTTP/2 a client that declares a length of
// zero may leave its stream open, which is no body either.
func TestRequestsWithoutABody(t *testing.T) {
	op := limited(func(w http.ResponseWriter, r *http.Request) {
		body := BodyOf(r)
		body.Within(time.Hour)
		rest, err := io.ReadAll(r.Body)
		_, _ = fmt.Fprint(w, body == nil, body.Late(), body.Discard(), len(rest), err) //nolint:gosec // G705: the answer of a test's server.
	})
	const want = "true false <nil> 0 <nil>"
	t.Run("HTTP/1.1", func(t *testing.T) {
		r := serve(t, op)
		c := r.dial(t)
		for _, request := range []string{"GET / HTTP/1.1\r\nHost: a\r\n\r\n", post(0, "")} {
			c.Send(request)
			if text := c.Text(c.Answer()); text != want {
				t.Errorf("a request without a body is told %q", text)
			}
		}
	})
	t.Run("HTTP/2", func(t *testing.T) {
		s := serveStreams(t, 1<<16, op)
		s.get(t, "/", want)
	})
	t.Run("a stream that is left open", func(t *testing.T) {
		open, client := io.Pipe()
		defer func() { _ = client.Close() }()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", open)
		req.ProtoMajor, req.ContentLength = 2, 0
		clk, w := clocktest.New(epoch()), httptest.NewRecorder()
		op(clk).ServeHTTP(w, req)
		if text := w.Body.String(); text != want {
			t.Errorf("a request of length zero is told %q", text)
		}
	})
}
