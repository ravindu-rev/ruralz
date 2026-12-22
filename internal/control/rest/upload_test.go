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
	"github.com/ravindu-rev/ruralz/internal/controlstream"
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
	long := `{"user":"` + strings.Repeat("a", MaxBody) + `"}`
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

// followerStore is the Control Store of a replica that does not lead.
type followerStore struct {
	Store
	address string
}

func (followerStore) LeaderInfo() int64 { return 0 }

func (s followerStore) DialLeader(ctx context.Context) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "tcp", s.address)
}

// TestBodyTime ends a request whose body does not arrive in time, on the
// leader and on a follower that forwards it, and not one whose body did.
func TestBodyTime(t *testing.T) {
	leader := newGitRig(t)
	leader.define(t)
	editor := leader.token(t, "eve", access.RoleEditor, "")
	t.Run("leader", func(t *testing.T) { slowBody(t, leader, editor) })
	t.Run("follower", func(t *testing.T) {
		follower, _, _ := leader.follow(t)
		slowBody(t, follower, editor)
	})
	// Once the body is there, its time limit is gone.
	if a := leader.post(t, "/api/v1/changes/validate", editor, map[string]any{"environment": "dev"}); a.status != http.StatusBadGateway {
		t.Errorf("a whole body is answered %d %s", a.status, a.body)
	}
	if n := leader.clk.Pending(); n != 0 {
		t.Errorf("%d time limits outlive their requests", n)
	}
}

// slowBody sends the start of a body to r and no more until its time limit
// passed.
func slowBody(t *testing.T, r *gitRig, editor string) {
	t.Helper()
	srv := httptest.NewServer(r.Server)
	t.Cleanup(srv.Close)
	body, client := io.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/v1/revisions", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+editor)
	type result struct {
		status int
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
		done <- result{resp.StatusCode, string(b), err}
	}()
	if _, err := io.WriteString(client, `{"environment":"dev","files":[`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(uploadTime)); err != nil {
		t.Fatalf("no time limit is armed: %v", err)
	}
	r.clk.Advance(uploadTime)
	select {
	case got := <-done:
		if got.err != nil || got.status != http.StatusBadRequest || !strings.Contains(got.text, "did not arrive within 2m0s") {
			t.Errorf("a slow body is answered %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("a slow body holds its request past the time limit")
	}
	if r.held.held != 0 {
		t.Errorf("the slow body still holds %d bytes", r.held.held)
	}
	if n := r.clk.Pending(); n != 0 {
		t.Errorf("%d time limits outlive their requests", n)
	}
}

// TestUploadBudget sheds a request with source files when the ones being
// answered hold all the room for such bodies, and takes it once they do not.
func TestUploadBudget(t *testing.T) {
	r := newGitRig(t)
	r.define(t)
	editor := r.token(t, "eve", access.RoleEditor, "")
	push := func() answer {
		return r.send(t, http.MethodPost, "/api/v1/revisions", editor, streamed(`{"environment":"dev"}`, nil), nil)
	}
	if !r.held.take(maxHeld-maxPushBody+1) || r.held.take(maxPushBody) {
		t.Fatal("the budget does not hold to its size")
	}
	if a := push(); a.status != http.StatusServiceUnavailable || a.Code != controlstream.CodeShed || a.header.Get("Retry-After") == "" {
		t.Errorf("a push without room: %d %s", a.status, a.body)
	}
	r.held.give(1)
	if a := push(); a.status != http.StatusBadRequest {
		t.Errorf("a push with room: %d %s", a.status, a.body)
	}
	if r.held.held != maxHeld-maxPushBody {
		t.Errorf("the push left %d bytes held, want none of its own", r.held.held-(maxHeld-maxPushBody))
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
