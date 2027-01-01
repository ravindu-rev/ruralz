// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// echoStatus answers a status request with who sent it to whom, and what.
func echoStatus(r *replica) controlstore.StatusHandler {
	return func(_ context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
		if kind == "refused" {
			return nil, controlstore.Errorf(controlstore.ErrFinalize, "not now")
		}
		return json.Marshal(fmt.Sprintf("%s to %s: %s %s", from.ServerID, r.id, kind, payload))
	}
}

// sendStatus sends a status request while time passes.
func (r *replica) sendStatus(kind, payload string) (string, error) {
	r.d.t.Helper()
	var out json.RawMessage
	var err error
	r.d.do("the status request answered", time.Minute, func() { out, err = r.SendStatus(context.Background(), kind, json.RawMessage(payload)) })
	var s string
	_ = json.Unmarshal(out, &s)
	return s, err
}

// TestSendStatus: the leader answers the status requests of every replica, its
// own included, without any time passing, and its refusals keep their code.
func TestSendStatus(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(r *replica, cfg *Config) { cfg.StatusHandler = echoStatus(r) }
		a, b, _ := d.three()
		began := d.clk.Now()
		for r, want := range map[*replica]string{a: `a to a: acks {"n":1}`, b: `b to a: acks {"n":1}`} {
			if got, err := r.sendStatus("acks", `{"n":1}`); err != nil || got != want {
				t.Errorf("SendStatus on %s = %q, %v, want %q", r.id, got, err, want)
			}
			_, err := r.sendStatus("refused", `{}`)
			var refused *controlstore.StatusError
			if !errors.As(err, &refused) || refused.Code != controlstore.CodeFinalize || !strings.Contains(refused.Detail, "not now") {
				t.Errorf("SendStatus on %s that the handler refuses = %v, want its code and detail", r.id, err)
			}
			for _, kind := range []string{"", controlstore.StatusReplica} {
				if _, err := r.sendStatus(kind, `{}`); !errors.Is(err, controlstore.ErrInvalid) {
					t.Errorf("SendStatus of kind %q = %v, want ErrInvalid", kind, err)
				}
			}
		}
		if _, err := b.sendStatus("acks", `"`+strings.Repeat("x", frame.MaxHeader)+`"`); err == nil {
			t.Error("SendStatus of more than 64 KiB succeeds")
		}
		if d.clk.Now() != began {
			t.Errorf("the requests took %s", d.clk.Since(began))
		}
	})
}

// TestStatusWithoutAHandler: a leader that serves no status kinds refuses them
// with a code.
func TestStatusWithoutAHandler(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.start("a")
		b := d.start("b")
		_, err := b.sendStatus("acks", `{}`)
		var refused *controlstore.StatusError
		if !errors.As(err, &refused) || refused.Code != controlstore.CodeNoLeader {
			t.Errorf("SendStatus = %v, want a refusal with RZ-CP-004", err)
		}
	})
}

// TestStatusRequestToASilentLeader: a request whose leader vanished goes, after
// 10 s, to the replica that leads by then, and fails with RZ-CP-004 when none
// does.
func TestStatusRequestToASilentLeader(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(r *replica, cfg *Config) { cfg.StatusHandler = echoStatus(r) }
		a, b, c := d.three()
		c.stop()
		d.pass(time.Second)
		a.crash()
		began := d.clk.Now()
		if got, err := b.sendStatus("acks", `1`); err != nil || got != "b to b: acks 1" {
			t.Errorf("SendStatus = %q, %v, want it answered by the next leader", got, err)
		}
		if took := d.clk.Since(began); took < 8*time.Second || took > controlstore.SilenceLimit {
			t.Errorf("the request took %s, want %s at most", took, controlstore.SilenceLimit)
		}
		c.open()
		c.joined()
		d.db.stop()
		defer d.db.serve()
		began = d.clk.Now()
		if _, err := c.sendStatus("acks", `1`); !errors.Is(err, controlstore.ErrNoLeader) || !errors.Is(err, controlstore.ErrSilent) {
			t.Errorf("SendStatus without a database = %v, want RZ-CP-004 that the leader was silent", err)
		}
		if took := d.clk.Since(began); took > controlstore.SilenceLimit+2*callTimeout {
			t.Errorf("the request took %s", took)
		}
	})
}

// TestLeaderStopsBeforeItAnswers: a status request and a connection that the
// leader did not read before it stopped go to the next leader at once, without a
// wait for an answer, and the next leader may be this replica itself.
func TestLeaderStopsBeforeItAnswers(t *testing.T) {
	for _, next := range []controlstore.ServerID{"b", "c"} {
		for name, ask := range leaderAsked() {
			t.Run(name+" follows to "+string(next), func(t *testing.T) {
				bubble(t, func(t *testing.T, d *deployment) {
					d.tweak = answerWithID
					a, b, _ := d.three()
					for _, r := range d.all {
						if r.id != next {
							r.db.refuse("take")
						}
					}
					a.db.refuse("takeMail")
					began := d.clk.Now()
					answered := ask(b)
					synctest.Wait()
					a.stop()
					d.until("answered", time.Minute, func() bool { return len(answered) == 1 })
					if by := <-answered; by != string(next) {
						t.Errorf("it was answered by %q, want %q", by, next)
					}
					if took := d.clk.Since(began); took >= time.Second {
						t.Errorf("the answer took %s", took)
					}
				})
			})
		}
	}
}

// TestLeaderAskedBeforeItServes: a replica whose lease the others see already
// answers a status request and a connection that come before its leader
// services start, once they did.
func TestLeaderAskedBeforeItServes(t *testing.T) {
	for name, ask := range leaderAsked() {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				d.tweak = answerWithID
				a, b := d.start("a"), d.start("b")
				b.db.refuse("take")
				// The leader does not hear from c, so c has to make itself a
				// member before it leads, and that takes until the test says so.
				c := d.add("c")
				c.db.refuse("post")
				c.open()
				d.until("the log read", time.Minute, func() bool { return isClosed(c.read) })
				member := make(chan struct{})
				c.db.faulty(func(op string) fault {
					if op == "append" {
						<-member
					}
					return faultNone
				})
				a.stop()
				d.until("c seen with the lease", time.Minute, func() bool { id, _ := b.Leader(); return id == "c" })
				if c.LeaderInfo() != 0 {
					t.Fatal("c leads already")
				}
				began := d.clk.Now()
				answered := ask(b)
				synctest.Wait()
				if len(answered) != 0 {
					t.Errorf("it was answered by %q before c leads", <-answered)
				}
				close(member)
				d.until("answered", time.Minute, func() bool { return len(answered) == 1 })
				if by := <-answered; by != "c" {
					t.Errorf("it was answered by %q, want c", by)
				}
				if took := d.clk.Since(began); took >= time.Second {
					t.Errorf("the answer took %s", took)
				}
			})
		})
	}
}

// answerWithID has a replica answer status requests and forwarded connections
// with its ID.
func answerWithID(r *replica, cfg *Config) {
	answer := json.RawMessage(strconv.Quote(string(r.id)))
	cfg.StatusHandler = func(context.Context, controlstore.PeerIdentity, string, json.RawMessage) (json.RawMessage, error) {
		return answer, nil
	}
	cfg.ForwardHandler = func(_ context.Context, c *controlstore.PeerConn) { _, _ = c.Write(answer) }
}

// leaderAsked returns what a replica asks of the leader, by name. Each returns
// at once, and tells later which replica answered, or why none did.
func leaderAsked() map[string]func(r *replica) <-chan string {
	ask := func(send func(r *replica) ([]byte, error)) func(r *replica) <-chan string {
		return func(r *replica) <-chan string {
			answered := make(chan string, 1)
			go func() {
				answer, err := send(r)
				if err != nil {
					answered <- err.Error()
					return
				}
				answered <- strings.Trim(string(answer), `"`)
			}()
			return answered
		}
	}
	return map[string]func(r *replica) <-chan string{
		"status request": ask(func(r *replica) ([]byte, error) {
			return r.SendStatus(context.Background(), "acks", json.RawMessage(`1`))
		}),
		"connection": ask(func(r *replica) ([]byte, error) {
			conn, err := r.DialLeader(context.Background())
			switch {
			case err == nil:
				return io.ReadAll(conn)
			case errors.Is(err, controlstore.ErrInvalid) && r.LeaderInfo() == 1:
				return []byte(r.id), nil
			default:
				return nil, err
			}
		}),
	}
}

// TestStatusRequestsAtOnce: a leader serves 64 status requests at once and
// refuses the next, and the requests that wait for one transaction share the
// next one.
func TestStatusRequestsAtOnce(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		release := make(chan struct{})
		d.tweak = func(_ *replica, cfg *Config) {
			cfg.StatusHandler = func(context.Context, controlstore.PeerIdentity, string, json.RawMessage) (json.RawMessage, error) {
				<-release
				return json.RawMessage(`"done"`), nil
			}
		}
		d.start("a")
		b := d.start("b")
		held := make(chan struct{})
		posts := 0
		b.db.faulty(func(op string) fault {
			if op == "post" {
				posts++
				<-held
			}
			return faultNone
		})
		errs := make(chan error, servedAsks+1)
		send := func() {
			_, err := b.SendStatus(context.Background(), "acks", json.RawMessage(`1`))
			errs <- err
		}
		go send()
		synctest.Wait()
		for range servedAsks {
			go send()
		}
		synctest.Wait()
		close(held)
		synctest.Wait()
		if posts != 2 {
			t.Errorf("%d requests took %d transactions, want the first's and one for all others", servedAsks+1, posts)
		}
		// One is refused at once, and nobody else leads, so it fails.
		d.until("one answered", time.Minute, func() bool { return len(errs) == 1 })
		if err := <-errs; !errors.Is(err, controlstore.ErrNoLeader) || !strings.Contains(err.Error(), "serves 64 status requests") {
			t.Errorf("the request past the limit = %v", err)
		}
		close(release)
		synctest.Wait()
		for range servedAsks {
			if err := <-errs; err != nil {
				t.Errorf("a request within the limit = %v", err)
			}
		}
	})
}

// stranger is a process that holds the key-encryption key, and writes letters
// of its own making.
type stranger struct {
	d       *deployment
	db      *access
	process string
	box     mailbox
	keys    keyring
	sealers map[controlstore.ServerID]*sealer
	opener  *opener
}

// stranger opens a mailbox for letters to a process of the test, which counts
// as the newest one of each replica in whose name it writes.
func (d *deployment) stranger() *stranger {
	d.t.Helper()
	process, err := ulid.New(d.clk.Now().Add(time.Hour), nil)
	if err != nil {
		d.t.Fatal(err)
	}
	s := &stranger{
		d: d, db: &access{m: d.db}, process: process.String(), keys: keyring{testKEK("the key of the deployment")},
		sealers: map[controlstore.ServerID]*sealer{},
	}
	s.opener = &opener{
		keys: s.keys, store: d.db.copied().store, process: s.process, heard: map[controlstore.ServerID]*writer{},
		members: func() []controlstore.Member { return nil },
	}
	if s.box, err = s.db.mailbox(d.t.Context(), s.process); err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(s.box.close)
	return s
}

// seal returns a letter in the name of the replica id.
func (s *stranger) seal(to *replica, id controlstore.ServerID, e envelope, payload string) letter {
	s.d.t.Helper()
	if s.sealers[id] == nil {
		seals, err := newSealer(s.keys, id, s.process)
		if err != nil {
			s.d.t.Fatal(err)
		}
		s.sealers[id] = seals
	}
	l, err := s.sealers[id].seal(s.opener.store, 0, to.process, e, []byte(payload))
	if err != nil {
		s.d.t.Fatal(err)
	}
	return l
}

// post puts letters as they are into the mailboxes they name.
func (s *stranger) post(ls ...letter) {
	s.d.t.Helper()
	if err := s.db.post(s.d.t.Context(), ls); err != nil {
		s.d.t.Fatal(err)
	}
	synctest.Wait()
}

// write sends a letter in the name of the replica id.
func (s *stranger) write(to *replica, id controlstore.ServerID, e envelope, payload string) {
	s.d.t.Helper()
	s.post(s.seal(to, id, e, payload))
}

// read returns the next letter to the stranger, if there is one.
func (s *stranger) read() (e envelope, payload string, ok bool) {
	s.d.t.Helper()
	ls, err := s.box.take(s.d.t.Context())
	if err != nil {
		s.d.t.Fatal(err)
	}
	if len(ls) == 0 {
		return envelope{}, "", false
	}
	l, err := s.opener.open(ls[0])
	if err != nil {
		s.d.t.Fatal(err)
	}
	return l.envelope, string(l.payload), true
}

// TestLeaderAuthorizesLetters: the leader answers no status request and lets in
// no connection of a replica that is no member, and a removed one does not
// become a member again by reporting.
func TestLeaderAuthorizesLetters(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		served := 0
		d.tweak = func(r *replica, cfg *Config) {
			cfg.StatusHandler = echoStatus(r)
			cfg.ForwardHandler = func(context.Context, *controlstore.PeerConn) { served++ }
		}
		a, b := d.start("a"), d.start("b")
		var err error
		d.do("the removal answered", time.Minute, func() { err = a.RemoveVoter(t.Context(), "b", nil) })
		if err != nil {
			t.Fatal(err)
		}
		b.wantHalt(controlstore.HaltRemoved)
		s := d.stranger()
		report := func(id controlstore.ServerID) string {
			req, err := json.Marshal(controlstore.StatusRequest{Kind: controlstore.StatusReplica, Replica: &controlstore.ReplicaStatus{
				ServerID: id, Address: address(id), BinaryVersion: testVersion,
			}})
			if err != nil {
				t.Fatal(err)
			}
			return string(req)
		}
		for name, tc := range map[string]struct {
			id      controlstore.ServerID
			payload string
			says    string
		}{
			"a status kind of a stranger":  {"x", `{"kind":"acks","payload":1}`, "neither a member nor pending"},
			"a status kind of a removed":   {"b", `{"kind":"acks","payload":1}`, "is revoked"},
			"the report of a removed":      {"b", report("b"), "is revoked"},
			"a report for another replica": {"x", report("y"), "only its own status"},
			"a malformed sender":           {"", `{"kind":"acks","payload":1}`, "server ID"},
			"a malformed request":          {"a", `{"kind":`, "malformed"},
			"an unknown field":             {"a", `{"kind":"acks","more":1}`, "malformed"},
		} {
			s.write(a, tc.id, envelope{Type: letterAsk, ID: "q"}, tc.payload)
			e, payload, ok := s.read()
			var resp controlstore.StatusResponse
			if err := json.Unmarshal([]byte(payload), &resp); !ok || err != nil || e.Type != letterAnswer || e.ID != "q" || resp.Accepted || !strings.Contains(resp.Detail, tc.says) {
				t.Errorf("%s: the answer = %+v %s, %v, want a refusal that says %q", name, e, payload, err, tc.says)
			}
		}
		for _, id := range []controlstore.ServerID{"x", "b", ""} {
			s.write(a, id, envelope{Type: letterOpen, ID: "c" + string(id), Seq: 1}, "")
			if e, _, ok := s.read(); !ok || e.Type != letterReset || e.Detail == "" {
				t.Errorf("a connection of %q = %+v, want it reset", id, e)
			}
		}
		if served != 0 {
			t.Errorf("the forward handler served %d connections", served)
		}
		if got := a.memberAddresses(); len(got) != 1 {
			t.Errorf("the members are %v, want a alone", got)
		}
		// The report of a replica that is new makes it a member.
		s.write(a, "x", envelope{Type: letterAsk, ID: "q"}, report("x"))
		if got := a.memberAddresses(); got["x"] != address("x") {
			t.Errorf("the members are %v, want x among them", got)
		}
	})
}

// TestStrayLetters: a letter that belongs to nothing changes nothing, and the
// letters after it arrive.
func TestStrayLetters(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(r *replica, cfg *Config) { cfg.StatusHandler = echoStatus(r) }
		a, b := d.start("a"), d.start("b")
		s := d.stranger()
		for _, e := range []envelope{{Type: letterData, ID: "none", Seq: 1}, {Type: letterAnswer, ID: "none"}, {Type: "other", ID: "none"}} {
			s.write(a, "x", e, "{}")
		}
		if got, err := b.sendStatus("acks", `1`); err != nil || got != "b to a: acks 1" {
			t.Errorf("SendStatus after stray letters = %q, %v", got, err)
		}
	})
}

// TestMailOfAGoneReplica: a replica that stops leaves no letters behind, and the
// leader removes those to one that vanished after a minute.
func TestMailOfAGoneReplica(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		s := d.stranger()
		process := b.process
		b.crash()
		if err := s.db.post(t.Context(), []letter{{To: process, From: s.process, Sender: "x", Body: []byte("late")}}); err != nil {
			t.Fatal(err)
		}
		left := func() int {
			d.db.mu.Lock()
			defer d.db.mu.Unlock()
			return len(d.db.mail)
		}
		if left() != 1 {
			t.Fatalf("%d letters wait", left())
		}
		d.until("the letter gone", mailAge+2*mailInterval, func() bool { return left() == 0 })
		d.pass(time.Second)
		a.db.refuse("takeMail")
		if err := s.db.post(t.Context(), []letter{{To: a.process, From: s.process, Sender: "x", Body: []byte("unread")}}); err != nil {
			t.Fatal(err)
		}
		a.stop()
		if left() != 0 {
			t.Errorf("the replica stopped and left %d letters to it", left())
		}
	})
}
