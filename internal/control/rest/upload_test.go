// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// streamed is a body of unknown length: what a reader gives, then an error.
func streamed(text string, err error) io.Reader {
	if err == nil {
		return struct{ io.Reader }{strings.NewReader(text)}
	}
	return io.MultiReader(strings.NewReader(text), failing{err})
}

type failing struct{ error }

func (f failing) Read([]byte) (int, error) { return 0, f.error }

// TestBodyFailures answers a body that is too long with 413 and one that
// breaks off with 400, whichever way the operation reads it, on the leader
// and on a follower that forwards it.
func TestBodyFailures(t *testing.T) {
	r := newGitRig(t)
	r.define(t)
	editor := r.token(t, "eve", access.RoleEditor, "")
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(leader.Close)
	follower := newGitRig(t)
	follower.o.Store = followerStore{address: leader.Listener.Addr().String()}
	long := `{"user":"` + strings.Repeat("a", maxSignInBody) + `"}`
	for _, tt := range []struct {
		name, path string
		body       io.Reader
		length     int64
		status     int
		says       string
	}{
		{"a declared length past the limit", "/api/v1/revisions", failing{errors.New("read")}, maxPushBody + 1, http.StatusRequestEntityTooLarge, "too large"},
		{"a longer body than declared operations take", "/api/v1/session", streamed(long, nil), -1, http.StatusRequestEntityTooLarge, "too large"},
		{"an edit past the limit", "/api/v1/changes/validate", streamed(`{"environment":"`+strings.Repeat("a", maxEditBody)+`"}`, nil), -1, http.StatusRequestEntityTooLarge, "too large"},
		{"a body that breaks off", "/api/v1/session", streamed(`{"user":`, io.ErrUnexpectedEOF), -1, http.StatusBadRequest, "the request body broke off"},
		{"files that break off", "/api/v1/revisions", streamed(`{"environment":"dev","files":[`, io.ErrUnexpectedEOF), -1, http.StatusBadRequest, "the request body broke off"},
	} {
		send := func(s *Server) answer {
			t.Helper()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.path, tt.body)
			req.ContentLength = tt.length
			req.Header.Set("Authorization", "Bearer "+editor)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			a := answer{status: rec.Code, body: rec.Body.Bytes()}
			if err := json.Unmarshal(a.body, &a.problemDoc); err != nil {
				t.Fatalf("%s: %d %s", tt.name, a.status, a.body)
			}
			return a
		}
		if a := send(r.Server); a.status != tt.status || a.Code != access.CodeInvalid || !strings.Contains(a.Detail, tt.says) {
			t.Errorf("%s: %d %s, want %d", tt.name, a.status, a.body, tt.status)
		}
	}
	for name, tt := range map[string]struct {
		body   io.Reader
		status int
		code   string
	}{
		"too long":   {streamed(long, nil), http.StatusRequestEntityTooLarge, access.CodeInvalid},
		"breaks off": {streamed(`{"user":`, io.ErrUnexpectedEOF), http.StatusBadRequest, access.CodeInvalid},
		"whole":      {streamed(`{}`, nil), http.StatusTeapot, ""},
	} {
		if a := follower.send(t, http.MethodPost, "/api/v1/session", "", tt.body, nil); a.status != tt.status || a.Code != tt.code {
			t.Errorf("a follower's body, %s: %d %s, want %d", name, a.status, a.body, tt.status)
		}
	}
	if r.held.held != 0 || follower.held.held != 0 {
		t.Errorf("refused bodies still hold %d and %d bytes", r.held.held, follower.held.held)
	}
}

// TestBodySizes takes a body up to the limit of its operation, on the leader
// and on a follower that forwards it, and answers one byte more with 413: 16 KiB
// where the body is the credential, and 1 MiB for any other operation without
// files.
func TestBodySizes(t *testing.T) {
	r := newGitRig(t)
	r.define(t)
	root := r.token(t, "root", access.RoleAdmin, "")
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(leader.Close)
	follower := newGitRig(t)
	follower.o.Store = followerStore{address: leader.Listener.Addr().String()}
	for path, most := range map[string]int{
		"/api/v1/session": 16 << 10, "/api/v1/access/enroll": 16 << 10, "/api/v1/access/users": 1 << 20, "/api/v1/access/bindings": 1 << 20,
	} {
		for name, server := range map[string]*gitRig{"the leader": r, "a follower": follower} {
			for over := range 2 {
				// A member that no operation knows, so the leader reads the body and refuses it.
				body := `{"none":"` + strings.Repeat("a", most+over-len(`{"none":""}`)) + `"}`
				a := server.send(t, http.MethodPost, path, root, strings.NewReader(body), nil)
				if tooLarge := a.status == http.StatusRequestEntityTooLarge; tooLarge != (over == 1) {
					t.Errorf("%s answers %d bytes to %s with %d %s", name, len(body), path, a.status, a.body)
				}
			}
		}
	}
}

// followerStore is the Control Store of a replica that does not lead.
type followerStore struct {
	Store
	address string
}

func (followerStore) LeaderInfo() int64 { return 0 }

func (s followerStore) DialLeader(ctx context.Context) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "tcp", s.address)
}

// TestBodyTime ends a request whose body does not arrive in the time of its
// operation, whether that reads it or not, on the leader and on a follower
// that forwards it, and not one whose body did.
func TestBodyTime(t *testing.T) {
	leader := newGitRig(t)
	leader.define(t)
	editor := leader.token(t, "eve", access.RoleEditor, "")
	follower, _, _ := leader.follow(t)
	for replica, r := range map[string]*gitRig{"leader": leader, "follower": follower} {
		srv := httptest.NewServer(r.Server)
		t.Cleanup(srv.Close)
		for _, tt := range []struct {
			name, method, path string
			within             time.Duration
		}{
			{"a Bundle", http.MethodPost, "/api/v1/revisions", uploadTime},
			{"an edit", http.MethodPost, "/api/v1/changes", uploadTime},
			{"an edit to check", http.MethodPost, "/api/v1/changes/validate", uploadTime},
			{"an event of a forge", http.MethodPost, "/api/v1/hooks/git", uploadTime},
			{"any other body", http.MethodPost, "/api/v1/session", portlimit.BodyTime},
			{"a body that the operation does not read", http.MethodPost, "/api/v1/rollouts/01JR/pause", portlimit.BodyTime},
			{"one that a follower does not forward", http.MethodGet, "/api/v1/environments", portlimit.BodyTime},
		} {
			// An upload that a follower forwards has its time on the leader too.
			on := []*gitRig{r}
			if r == follower && tt.within == uploadTime {
				on = append(on, leader)
			}
			t.Run(replica+" "+tt.name, func(t *testing.T) { slowBody(t, on, srv, editor, tt.method, tt.path, tt.within) })
		}
	}
	// Once the body is there, its time limit is gone.
	if a := leader.post(t, "/api/v1/changes/validate", editor, map[string]any{"environment": "dev"}); a.status != http.StatusBadGateway {
		t.Errorf("a whole body is answered %d %s", a.status, a.body)
	}
	portlimittest.Idle(t, leader.clk)
	if n := leader.held.held + follower.held.held; n != 0 {
		t.Errorf("the slow bodies still hold %d bytes", n)
	}
}

// slowBody sends the start of a body to srv and no more until its time limit
// passed, which the replicas on have armed by then, that of srv first.
func slowBody(t *testing.T, on []*gitRig, srv *httptest.Server, editor, method, path string, within time.Duration) {
	t.Helper()
	body, client := io.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+editor)
	// The signature that a forge's event has to have.
	req.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	type result struct {
		status int
		closes bool
		text   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		done <- result{resp.StatusCode, resp.Close, string(b), err}
	}()
	if _, err := io.WriteString(client, `{"environment":"dev","files":[`); err != nil {
		t.Fatal(err)
	}
	for _, r := range on {
		portlimittest.Due(t, r.clk, r.clk.Now().Add(within))
	}
	on[0].clk.Advance(within)
	got := portlimittest.Receive(t, "the answer to a slow body", done)
	if got.err != nil || got.status != http.StatusBadRequest || !got.closes || !strings.Contains(got.text, "did not arrive within "+within.String()) {
		t.Errorf("a slow body is answered %+v", got)
	}
	for _, r := range on {
		portlimittest.Idle(t, r.clk)
	}
}

// TestBodyThatNobodyReads runs an operation that reads no body once the one
// that its request brings is over, on a follower without it, and answers 413
// where that is longer than what is read past.
func TestBodyThatNobodyReads(t *testing.T) {
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if b, err := io.ReadAll(req.Body); len(b) != 0 || err != nil || req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
			t.Errorf("the leader is sent %d bytes of %d %v: %v", len(b), req.ContentLength, req.TransferEncoding, err)
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(leader.Close)
	r, follower := newGitRig(t), newGitRig(t)
	follower.o.Store = followerStore{address: leader.Listener.Addr().String()}
	viewer := r.token(t, "vic", access.RoleViewer, "")
	for _, tt := range []struct {
		name   string
		size   int
		length int64
		long   bool
	}{
		{"no body", 0, 0, false},
		{"a body", 5, 5, false},
		{"a body in chunks", 5, -1, false},
		{"the longest that is read past", portlimit.MaxUnread, portlimit.MaxUnread, false},
		{"a longer one", portlimit.MaxUnread + 1, portlimit.MaxUnread + 1, true},
		{"a longer one in chunks", portlimit.MaxUnread + 1, -1, true},
	} {
		for _, at := range []struct {
			r            *gitRig
			method, path string
			status       int
		}{
			{r, http.MethodGet, "/api/v1/environments", http.StatusOK},
			{follower, http.MethodPost, "/api/v1/rollouts/01JR/pause", http.StatusTeapot},
		} {
			req := asked(t, at.method, at.path, viewer, strings.NewReader(strings.Repeat("a", tt.size)))
			if req.ContentLength = tt.length; tt.length < 0 {
				req.TransferEncoding = []string{"chunked"}
			}
			a := at.r.answered(t, req)
			if tt.long && (a.status != http.StatusRequestEntityTooLarge || a.Code != access.CodeInvalid || a.header.Get("Connection") != "close") {
				t.Errorf("%s with %s: %d %s, want 413 and the end of the connection", at.path, tt.name, a.status, a.body)
			}
			if !tt.long && a.status != at.status {
				t.Errorf("%s with %s: %d %s, want %d", at.path, tt.name, a.status, a.body, at.status)
			}
		}
	}
}

// TestUploadBudget sheds a request with source files when the ones being
// answered hold all the room for such bodies, or all that its address may
// have, and takes it once they do not. A body of unknown length needs the room
// of the longest.
func TestUploadBudget(t *testing.T) {
	r := newGitRig(t)
	r.define(t)
	editor := r.token(t, "eve", access.RoleEditor, "")
	push := func(address string) answer {
		req := asked(t, http.MethodPost, "/api/v1/revisions", editor, streamed(`{"environment":"dev"}`, nil))
		req.RemoteAddr = address
		return r.answered(t, req)
	}
	hold := func(from netaddr.Source, n int64) {
		t.Helper()
		if err := r.held.take(from, n); err != nil {
			t.Fatal(err)
		}
	}
	const client, another = "192.0.2.7:52110", "192.0.2.8:52110"
	hold("192.0.2.9", maxPushBody)
	hold("192.0.2.10", 1)
	if a := push(client); !a.shed("no room for more requests with source files now") {
		t.Errorf("a push without room: %d %s", a.status, a.body)
	}
	r.held.give("192.0.2.10", 1)
	if a := push(client); a.status != http.StatusBadRequest {
		t.Errorf("a push with room: %d %s", a.status, a.body)
	}
	if all, _ := r.held.holds(); all != maxPushBody {
		t.Errorf("the push left %d bytes held, want none of its own", all-maxPushBody)
	}

	r.held.give("192.0.2.9", maxPushBody)
	hold("192.0.2.7", 1)
	if a := push(client); !a.shed("no room for more requests with source files from one address now") {
		t.Errorf("a push over the share of its address: %d %s", a.status, a.body)
	}
	if a := push(another); a.status != http.StatusBadRequest {
		t.Errorf("a push from another address: %d %s", a.status, a.body)
	}
}

// TestObject reads a JSON object member by member as strictly as the other
// requests are read, and at most as many files as a Bundle has.
func TestObject(t *testing.T) {
	many := func(n int) string {
		return `{"files":[` + strings.TrimSuffix(strings.Repeat(`{"path":"a","text":""},`, n), ",") + `]}`
	}
	for _, tt := range []struct{ name, body, says string }{
		{"no body", "", "unexpected EOF"},
		{"an array", `[]`, "a JSON value that starts with { is missing"},
		{"no value", `null`, "a JSON value that starts with { is missing"},
		{"cut short", `{"name":"a"`, "unexpected "},
		{"cut short in its files", `{"files":[{"path":"a","text":""}`, "files: unexpected "},
		{"two values", `{"name":"a"}{}`, "more than one value"},
		{"text after it", `{"name":"a"} x`, "invalid character"},
		{"a member twice", `{"name":"a","name":"b"}`, `member "name" is there twice`},
		{"a member in another case", `{"Name":"a"}`, `unknown field "Name"`},
		{"another type", `{"name":1}`, "name: "},
		{"files of another type", `{"files":{}}`, "files: a JSON value that starts with [ is missing"},
		{"an unknown member of a file", `{"files":[{"path":"a","text":"","mode":7}]}`, "mode"},
		{"both contents", `{"files":[{"path":"a","text":"","base64":""}]}`, "exactly one of text and base64"},
		{"bad base64", `{"files":[{"path":"a","base64":"?"}]}`, "base64"},
		{"too many files", many(gitops.MaxFiles + 1), "it holds more than 20000 files"},
	} {
		var name string
		err := object(strings.NewReader(tt.body), func(dec *json.Decoder, member string) (bool, error) {
			switch member {
			case "name":
				return true, dec.Decode(&name)
			case "files":
				_, err := edits(dec)
				return true, err
			}
			return false, nil
		})
		if err == nil || codeOf(err) != access.CodeInvalid || !strings.Contains(err.Error(), tt.says) {
			t.Errorf("%s: %v, want RZ-CP-025 with %q", tt.name, err, tt.says)
		}
	}
	var got []gitops.EditedFile
	if err := object(strings.NewReader(many(gitops.MaxFiles)+"\n"), func(dec *json.Decoder, _ string) (_ bool, err error) {
		got, err = edits(dec)
		return true, err
	}); err != nil || len(got) != gitops.MaxFiles {
		t.Errorf("as many files as a Bundle has: %d, %v", len(got), err)
	}
}
