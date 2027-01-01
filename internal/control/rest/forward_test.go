// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// silentLeader is the Control Store of a replica whose leader falls silent
// before it takes a connection, before it takes the request on it, or once
// it answered with these bytes.
type silentLeader struct {
	Store
	connects, takes bool
	answer          string
}

func (silentLeader) LeaderInfo() int64 { return 0 }

func (s silentLeader) DialLeader(context.Context) (net.Conn, error) {
	if !s.connects {
		return nil, controlstore.Errorf(controlstore.ErrNoLeader, "dial the leader: controlstore: dial 192.0.2.1:8092: %w", raft.ErrSilent)
	}
	conn, leader := net.Pipe()
	go func() {
		defer func() { _ = leader.Close() }()
		if !s.takes {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(leader))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_, _ = io.WriteString(leader, s.answer)
	}()
	return silencedConn{conn}, nil
}

// silencedConn takes the end of a connection for the silence of the other
// replica.
type silencedConn struct{ net.Conn }

func (c silencedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, silenced(err)
}

func (c silencedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, silenced(err)
}

func silenced(err error) error {
	if err != nil {
		return raft.ErrSilent
	}
	return nil
}

// busyLeader is a leader that works on each request of a follower until the
// test answers it.
type busyLeader struct{ tasks chan task }

// task is a request that the leader works on, with its body.
type task struct {
	*http.Request
	body []byte
	// answer has the leader answer with a status, once.
	answer chan<- int
}

// followBusy returns a follower of a busyLeader, which has no more places with
// the leader, for calls and for uploads alike, than given.
func followBusy(t *testing.T, most, each int64) (*gitRig, busyLeader) {
	t.Helper()
	l := busyLeader{make(chan task, 16)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		answer := make(chan int, 1)
		l.tasks <- task{r, body, answer}
		select {
		case status := <-answer:
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "the leader's answer")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	follower := newGitRig(t)
	follower.o.Store = followerStore{address: srv.Listener.Addr().String()}
	follower.calls = newBudget("requests to the leader", most, each)
	follower.uploads = newBudget("uploads to the leader", most, each)
	return follower, l
}

// next returns the next request that reaches the leader.
func (l busyLeader) next(t *testing.T) task {
	t.Helper()
	return portlimittest.Receive(t, "a request at the leader", l.tasks)
}

// holds returns what the requests hold of b now, all of them and by source.
func (b *budget) holds() (all int64, by map[netaddr.Source]int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held, maps.Clone(b.by)
}

// nothingHeld waits until the requests of a follower hold no place and no
// byte, nor a source in the counts.
func nothingHeld(t *testing.T, r *gitRig) {
	t.Helper()
	for _, b := range []*budget{r.calls, r.uploads, r.waiting} {
		portlimittest.Eventually(t, "the end of what is held of "+b.of, func() bool {
			all, by := b.holds()
			return all == 0 && len(by) == 0
		})
	}
}

// shed reports whether a is the refusal of a request that found no room, which
// says so with these words.
func (a answer) shed(says string) bool {
	return a.status == http.StatusServiceUnavailable && a.Code == controlstream.CodeShed && a.header.Get("Retry-After") != "" && strings.Contains(a.Detail, says)
}

// Two paths that a follower forwards: that of a request without a body, and
// that of an upload.
const (
	callPath   = "/api/v1/rollouts/01JR/pause"
	uploadPath = "/api/v1/changes/validate"
)

// TestForwardShares sheds a request of a client that has its share of the
// places with the leader, while the follower still takes those of another one,
// and any request once all places are taken. Calls and uploads leave each
// other's places alone, and what the follower answers itself needs none.
func TestForwardShares(t *testing.T) {
	for _, tt := range []struct{ name, path, other string }{
		{"requests", callPath, uploadPath},
		{"uploads", uploadPath, callPath},
	} {
		t.Run(tt.name, func(t *testing.T) {
			follower, leader := followBusy(t, 3, 2)
			from := func(address, path string) answer {
				req := asked(t, http.MethodPost, path, "token", strings.NewReader("{}"))
				req.RemoteAddr = address
				return follower.answered(t, req)
			}
			answers := make(chan answer, 8)
			begin := func(address, path string) task {
				t.Helper()
				go func() { answers <- from(address, path) }()
				return leader.next(t)
			}
			end := func(task task) {
				t.Helper()
				task.answer <- http.StatusTeapot
				if a := portlimittest.Receive(t, "an answer", answers); a.status != http.StatusTeapot {
					t.Errorf("a request with a place is answered %d %s", a.status, a.body)
				}
			}

			first, second := begin("192.0.2.1:1", tt.path), begin("192.0.2.1:2", tt.path)
			if a := from("192.0.2.1:3", tt.path); !a.shed("no room for more " + tt.name + " to the leader from one address now") {
				t.Errorf("a request over the share of its address: %d %s", a.status, a.body)
			}
			third := begin("192.0.2.2:1", tt.path)
			if a := from("192.0.2.3:1", tt.path); !a.shed("no room for more " + tt.name + " to the leader now") {
				t.Errorf("a request that finds no place: %d %s", a.status, a.body)
			}
			end(begin("192.0.2.1:4", tt.other))
			if a := follower.send(t, http.MethodGet, "/api/v1/environments", "", nil, nil); a.status != http.StatusUnauthorized {
				t.Errorf("a request that the follower answers itself: %d %s", a.status, a.body)
			}

			end(first)
			fourth := begin("192.0.2.1:5", tt.path)
			for _, task := range []task{second, third, fourth} {
				end(task)
			}
			nothingHeld(t, follower)
		})
	}
}

// serves returns a listener on which r serves pipes, whose clients have one
// address.
func (r *gitRig) serves(t *testing.T) *portlimittest.Listener {
	t.Helper()
	ln := portlimittest.NewListener(t)
	srv := &http.Server{Handler: r.Server, ReadHeaderTimeout: readHeaderTimeout}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return ln
}

// TestSlowBodyHoldsNoPlace: a follower has the whole body of a request before
// the request takes a place with the leader, so a client that sends its body
// slowly, or never to its end, keeps no other one from the leader.
func TestSlowBodyHoldsNoPlace(t *testing.T) {
	follower, leader := followBusy(t, 1, 1)
	ln := follower.serves(t)
	const body = `{"user":"eve","password":"s3cret"}`
	begin := func() *portlimittest.Client {
		t.Helper()
		c := portlimittest.NewClient(t, ln.Dial(t))
		c.Send(fmt.Sprintf("POST /api/v1/session HTTP/1.1\r\nHost: c\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:8]))
		portlimittest.Eventually(t, "the start of the body", func() bool {
			all, _ := follower.waiting.holds()
			return all != 0
		})
		return c
	}
	others := func() {
		t.Helper()
		done := make(chan answer, 1)
		go func() { done <- follower.send(t, http.MethodPost, callPath, "token", nil, nil) }()
		leader.next(t).answer <- http.StatusTeapot
		if a := portlimittest.Receive(t, "the answer of another client", done); a.status != http.StatusTeapot {
			t.Errorf("while a body is on its way, another client is answered %d %s", a.status, a.body)
		}
	}

	c := begin()
	others()
	c.Send(body[8:])
	arrived := leader.next(t)
	if string(arrived.body) != body || arrived.ContentLength != int64(len(body)) {
		t.Errorf("the leader is sent %q of %d bytes, want %q", arrived.body, arrived.ContentLength, body)
	}
	arrived.answer <- http.StatusTeapot
	if resp := c.Answer(); resp.StatusCode != http.StatusTeapot {
		t.Errorf("once its body is there, the request is answered %d", resp.StatusCode)
	}
	nothingHeld(t, follower)

	late := begin()
	others()
	portlimittest.Due(t, follower.clk, follower.clk.Now().Add(portlimit.BodyTime))
	follower.clk.Advance(portlimit.BodyTime)
	if resp := late.Answer(); resp.StatusCode != http.StatusBadRequest || !strings.Contains(late.Text(resp), "did not arrive within 10s") {
		t.Errorf("a body that never ends is answered %d", resp.StatusCode)
	}
	nothingHeld(t, follower)
}

// TestForwardPlacesComeBack: whatever ends the leader's work on a request, the
// place is there for the next one, and an answer that its client does not take
// yet holds none.
func TestForwardPlacesComeBack(t *testing.T) {
	// taken waits until a request has its place.
	taken := func(t *testing.T, b *budget) {
		t.Helper()
		portlimittest.Eventually(t, "a request with a place", func() bool {
			all, _ := b.holds()
			return all == 1
		})
	}
	for _, tt := range []struct {
		name string
		run  func(t *testing.T, follower *gitRig, leader busyLeader)
	}{
		{"an answer that its client does not take yet", func(t *testing.T, follower *gitRig, leader busyLeader) {
			c := portlimittest.NewClient(t, follower.serves(t).Dial(t))
			c.Send("POST " + callPath + " HTTP/1.1\r\nHost: c\r\n\r\n")
			leader.next(t).answer <- http.StatusTeapot
			nothingHeld(t, follower)
			if resp := c.Answer(); resp.StatusCode != http.StatusTeapot || c.Text(resp) != "the leader's answer" {
				t.Errorf("the answer is %d", resp.StatusCode)
			}
		}},
		{"an answer that the leader breaks off", func(t *testing.T, follower *gitRig, _ busyLeader) {
			follower.o.Store = silentLeader{connects: true, takes: true, answer: "HTTP/1.1 200 OK\r\nContent-Length: 64\r\n\r\n[{"}
			c := portlimittest.NewClient(t, follower.serves(t).Dial(t))
			c.Send("POST " + callPath + " HTTP/1.1\r\nHost: c\r\n\r\n")
			if _, err := io.ReadAll(c.Answers); err != nil {
				t.Errorf("the connection goes on after an answer that broke off: %v", err)
			}
		}},
		{"a client that leaves", func(t *testing.T, follower *gitRig, leader busyLeader) {
			c := portlimittest.NewClient(t, follower.serves(t).Dial(t))
			c.Send("POST " + callPath + " HTTP/1.1\r\nHost: c\r\n\r\n")
			leader.next(t)
			taken(t, follower.calls)
			_ = c.Close()
		}},
		{"an upload whose client leaves", func(t *testing.T, follower *gitRig, _ busyLeader) {
			c := portlimittest.NewClient(t, follower.serves(t).Dial(t))
			c.Send("POST " + uploadPath + " HTTP/1.1\r\nHost: c\r\nContent-Length: 9\r\n\r\n{")
			taken(t, follower.uploads)
			_ = c.Close()
		}},
		{"an upload that is late", func(t *testing.T, follower *gitRig, _ busyLeader) {
			c := portlimittest.NewClient(t, follower.serves(t).Dial(t))
			c.Send("POST " + uploadPath + " HTTP/1.1\r\nHost: c\r\nContent-Length: 9\r\n\r\n{")
			taken(t, follower.uploads)
			portlimittest.Due(t, follower.clk, follower.clk.Now().Add(uploadTime))
			follower.clk.Advance(uploadTime)
			if resp := c.Answer(); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("an upload that is late is answered %d", resp.StatusCode)
			}
		}},
		{"a leader that is gone", func(t *testing.T, follower *gitRig, _ busyLeader) {
			follower.o.Store = silentLeader{}
			if a := follower.send(t, http.MethodPost, callPath, "token", nil, nil); a.Code != controlstore.CodeNoLeader {
				t.Errorf("without a leader the answer is %d %s", a.status, a.body)
			}
		}},
		{"a leader that falls silent", func(t *testing.T, follower *gitRig, _ busyLeader) {
			follower.o.Store = silentLeader{connects: true, takes: true}
			if a := follower.send(t, http.MethodPost, callPath, "token", nil, nil); a.Code != controlstore.CodeNoLeader {
				t.Errorf("the answer of a leader that falls silent is %d %s", a.status, a.body)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			follower, leader := followBusy(t, 1, 1)
			tt.run(t, follower, leader)
			nothingHeld(t, follower)
		})
	}
}

// halves has send send a request whose body is "{}". The first half of it is
// read once halves returns, and rest sends the second.
func halves(t *testing.T, send func(body io.Reader)) (rest func()) {
	t.Helper()
	body, client := io.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	go send(body)
	if _, err := io.WriteString(client, "{"); err != nil {
		t.Fatal(err)
	}
	return func() {
		_, _ = io.WriteString(client, "}")
		_ = client.Close()
	}
}

// TestWaitingBodiesHaveABound sheds a request whose body finds no room among
// those that a follower has read of the requests of its address, or of all,
// and gives the room back as soon as such a request is over.
func TestWaitingBodiesHaveABound(t *testing.T) {
	follower, leader := followBusy(t, 16, 16)
	follower.waiting = newBudget("request bodies", 4*firstRead, 2*firstRead)
	from := func(address string, body io.Reader) answer {
		req := asked(t, http.MethodPost, "/api/v1/session", "", body)
		req.RemoteAddr = address
		return follower.answered(t, req)
	}
	answers := make(chan answer, 8)
	// begin sends the start of a body, of which end sends the rest.
	begin := func(address string) (end func()) {
		t.Helper()
		rest := halves(t, func(body io.Reader) { answers <- from(address, body) })
		return func() {
			t.Helper()
			rest()
			got := leader.next(t)
			if string(got.body) != "{}" {
				t.Errorf("the leader is sent %q", got.body)
			}
			got.answer <- http.StatusTeapot
			if a := portlimittest.Receive(t, "an answer", answers); a.status != http.StatusTeapot {
				t.Errorf("a request whose body has room is answered %d %s", a.status, a.body)
			}
		}
	}

	first, second := begin("192.0.2.1:1"), begin("192.0.2.1:2")
	if a := from("192.0.2.1:3", strings.NewReader("{}")); !a.shed("no room for more request bodies from one address now") {
		t.Errorf("a body over the share of its address: %d %s", a.status, a.body)
	}
	third, fourth := begin("192.0.2.2:1"), begin("192.0.2.2:2")
	if a := from("192.0.2.3:1", strings.NewReader("{}")); !a.shed("no room for more request bodies now") {
		t.Errorf("a body that finds no room: %d %s", a.status, a.body)
	}
	// A request without a body needs none.
	go func() { answers <- from("192.0.2.1:4", http.NoBody) }()
	leader.next(t).answer <- http.StatusTeapot
	if a := portlimittest.Receive(t, "an answer", answers); a.status != http.StatusTeapot {
		t.Errorf("a request without a body: %d %s", a.status, a.body)
	}
	first()
	begin("192.0.2.1:5")()
	for _, end := range []func(){second, third, fourth} {
		end()
	}
	nothingHeld(t, follower)

	// A body takes room as it grows, and none for what is only announced.
	if a := from("192.0.2.1:6", strings.NewReader(strings.Repeat("a", 2*firstRead))); !a.shed("no room for more request bodies from one address now") {
		t.Errorf("a body that grows over the share of its address: %d %s", a.status, a.body)
	}
	nothingHeld(t, follower)
}

// TestPublicBodiesHaveABound: the leader has the same bound for the bodies of
// the requests that need no credential, whoever sends them, and serves each
// once it is there.
func TestPublicBodiesHaveABound(t *testing.T) {
	for _, op := range Operations() {
		if !op.Public || op.upload() {
			continue
		}
		t.Run(op.Name, func(t *testing.T) {
			leader := newGitRig(t)
			leader.waiting = newBudget("request bodies", 2*firstRead, firstRead)
			from := func(address string, body io.Reader) answer {
				req := asked(t, op.Method, op.Path, "", body)
				req.RemoteAddr = address
				return leader.answered(t, req)
			}
			served := func(a answer) {
				t.Helper()
				if a.status != http.StatusUnauthorized || a.Code != access.CodeAuthentication {
					t.Errorf("a request whose body has room is answered %d %s", a.status, a.body)
				}
			}
			answers := make(chan answer, 2)
			first := halves(t, func(body io.Reader) { answers <- from("192.0.2.1:1", body) })
			if a := from("192.0.2.1:2", strings.NewReader("{}")); !a.shed("no room for more request bodies from one address now") {
				t.Errorf("a body over the share of its address: %d %s", a.status, a.body)
			}
			second := halves(t, func(body io.Reader) { answers <- from("192.0.2.2:1", body) })
			if a := from("192.0.2.3:1", strings.NewReader("{}")); !a.shed("no room for more request bodies now") {
				t.Errorf("a body that finds no room: %d %s", a.status, a.body)
			}
			first()
			served(portlimittest.Receive(t, "an answer", answers))
			served(from("192.0.2.1:3", strings.NewReader("{}")))
			second()
			served(portlimittest.Receive(t, "an answer", answers))
			nothingHeld(t, leader)
		})
	}
}

// TestForwardedBodyIsWhole: the leader has the body that the client sent, and
// its length, whatever the size and however it arrives.
func TestForwardedBodyIsWhole(t *testing.T) {
	follower, leader := followBusy(t, 1, 1)
	for _, size := range []int{0, 1, firstRead - 1, firstRead, firstRead + 1, 2 * firstRead, MaxBody - 1, MaxBody} {
		sent := bytes.Repeat([]byte("a"), size)
		for name, body := range map[string]io.Reader{
			"declared":     bytes.NewReader(sent),
			"chunked":      struct{ io.Reader }{bytes.NewReader(sent)},
			"with its end": struct{ io.Reader }{iotest.DataErrReader(bytes.NewReader(sent))},
		} {
			done := make(chan answer, 1)
			go func() { done <- follower.send(t, http.MethodPost, "/api/v1/access/users", "", body, nil) }()
			got := leader.next(t)
			if !bytes.Equal(got.body, sent) || got.ContentLength != int64(size) || len(got.TransferEncoding) != 0 {
				t.Errorf("of %d bytes, %s, the leader is sent %d of %d %v", size, name, len(got.body), got.ContentLength, got.TransferEncoding)
			}
			got.answer <- http.StatusTeapot
			if a := portlimittest.Receive(t, "an answer", done); a.status != http.StatusTeapot {
				t.Errorf("%d bytes, %s: %d %s", size, name, a.status, a.body)
			}
		}
	}
	nothingHeld(t, follower)
}

// TestForwardToSilentLeader: a request whose leader falls silent is answered
// 503 with RZ-CP-004, which says so in plain words, and an answer in which
// it does is broken off.
func TestForwardToSilentLeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  silentLeader
		aborts bool
	}{
		{"takes no connection", silentLeader{}, false},
		{"takes no request", silentLeader{connects: true}, false},
		{"answers nothing", silentLeader{connects: true, takes: true}, false},
		{"answers half", silentLeader{connects: true, takes: true, answer: "HTTP/1.1 200 OK\r\nContent-Length: 64\r\n\r\n[{"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			follower := newGitRig(t)
			follower.o.Store = tc.store
			req := asked(t, http.MethodPost, "/api/v1/changes/validate", "token", strings.NewReader(`{"environment":"dev"}`))
			var a answer
			aborted := func() (aborted bool) {
				defer func() {
					if v := recover(); v != nil {
						if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
							panic(v)
						}
						aborted = true
					}
				}()
				a = follower.answered(t, req)
				return false
			}()
			if aborted != tc.aborts {
				t.Fatalf("the answer is broken off: %t, want %t", aborted, tc.aborts)
			}
			const says = controlstore.CodeNoLeader + ": forward to the leader: the replica was silent for 10s"
			if !tc.aborts && (a.status != http.StatusServiceUnavailable || a.Code != controlstore.CodeNoLeader || a.Detail != says) {
				t.Errorf("the answer is %d %s, want 503 %q", a.status, a.body, says)
			}
		})
	}
}
