// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// testKEK is a key-encryption key of the tests; each name is another one.
type testKEK string

// ID implements KEK.
func (k testKEK) ID() string { return controlstore.Sum([]byte(k)).String() }

// Derive implements KEK.
func (k testKEK) Derive(purpose string, salt []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(k), salt, purpose, 32)
}

// served counts what a leader served for its followers.
type served struct {
	asks, conns int
}

// countServed has the replicas of the deployment count what they serve. They
// echo what a connection carries.
func (d *deployment) countServed() *served {
	n := &served{}
	tweak := d.tweak
	d.tweak = func(r *replica, cfg *Config) {
		if tweak != nil {
			tweak(r, cfg)
		}
		cfg.StatusHandler = func(context.Context, controlstore.PeerIdentity, string, json.RawMessage) (json.RawMessage, error) {
			n.asks++
			return json.RawMessage(`"served"`), nil
		}
		cfg.ForwardHandler = func(_ context.Context, c *controlstore.PeerConn) {
			n.conns++
			_, _ = io.Copy(c, c)
		}
	}
	return n
}

// letters returns every letter that was written so far.
func (d *deployment) letters() []letter {
	d.t.Helper()
	synctest.Wait()
	d.db.mu.Lock()
	defer d.db.mu.Unlock()
	return slices.Clone(d.db.posted)
}

// echo sends text to the leader over a connection of its own, and returns what
// came back.
func (r *replica) echo(text string) (string, error) {
	r.d.t.Helper()
	c, err := r.dial()
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	got := make([]byte, len(text))
	r.d.do("the echo back", time.Minute, func() {
		if _, err = c.Write([]byte(text)); err == nil {
			_, err = io.ReadFull(c, got)
		}
	})
	return string(got), err
}

// TestChangedLetter: a letter of which any field was changed on its way, or
// that comes from another deployment, is dropped before anything acts on it.
// The same letter as it was written is served.
func TestChangedLetter(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(_ *replica, cfg *Config) { cfg.PreviousKEK = testKEK("the key before") }
		n := d.countServed()
		a, b := d.start("a"), d.start("b")
		s := d.stranger()
		written := s.seal(a, "b", envelope{Type: letterAsk, ID: "q", Seq: 3}, `{"kind":"acks","payload":1}`)
		change := map[string]func(l *letter){
			"To":     func(l *letter) { l.To = b.process },
			"From":   func(l *letter) { l.From = a.process },
			"Sender": func(l *letter) { l.Sender = "a" },
			"Key":    func(l *letter) { l.Key = testKEK("the key before").ID() },
			"Number": func(l *letter) { l.Number++ },
			"Type":   func(l *letter) { l.Type = letterOpen },
			"ID":     func(l *letter) { l.ID = "r" },
			"Seq":    func(l *letter) { l.Seq++ },
			"Body":   func(l *letter) { l.Body = slices.Clone(l.Body); l.Body[0] ^= 1 },
		}
		for _, f := range reflect.VisibleFields(reflect.TypeFor[letter]()) {
			fn := change[f.Name]
			if fn == nil {
				t.Fatalf("this test does not change the field %s of a letter", f.Name)
			}
			l := written
			fn(&l)
			if reflect.DeepEqual(l, written) {
				t.Fatalf("the change of %s changes nothing", f.Name)
			}
			before := a.office.dropped + b.office.dropped + a.logs.count("dropped letters") + b.logs.count("dropped letters")
			s.post(l)
			after := a.office.dropped + b.office.dropped + a.logs.count("dropped letters") + b.logs.count("dropped letters")
			if n.asks != 0 || n.conns != 0 || after != before+1 {
				t.Errorf("with another %s the letter was served (%+v), or not counted as dropped", f.Name, *n)
			}
			if e, _, ok := s.read(); ok {
				t.Errorf("with another %s the letter was answered with %+v", f.Name, e)
			}
		}
		s.opener.store = "another deployment"
		s.write(a, "b", envelope{Type: letterAsk, ID: "q"}, `{"kind":"acks","payload":1}`)
		if n.asks != 0 {
			t.Error("a letter of another deployment was served")
		}
		s.opener.store = a.store
		s.post(written)
		if e, payload, ok := s.read(); !ok || e.Type != letterAnswer || e.ID != "q" || !strings.Contains(payload, "served") || n.asks != 1 {
			t.Errorf("the letter as it was written is answered with %+v %s, want it served", e, payload)
		}
	})
}

// TestRepeatedLetter: a letter that comes a second time is dropped. Nothing is
// served twice, and a replica that is gone does not look alive, whether its
// letters come again at once or once it started again.
func TestRepeatedLetter(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		n := d.countServed()
		a, b := d.start("a"), d.start("b")
		if _, err := b.sendStatus("acks", `1`); err != nil {
			t.Fatal(err)
		}
		if got, err := b.echo("once"); err != nil || got != "once" {
			t.Fatalf("the leader echoes %q, %v", got, err)
		}
		letters := d.letters()
		s := d.stranger()
		again := func(when string) {
			t.Helper()
			s.post(letters...)
			for _, l := range letters {
				s.post(l)
			}
			if *n != (served{asks: 1, conns: 1}) {
				t.Errorf("%s the leader served %+v, want each once", when, *n)
			}
		}
		again("with its letters once more")
		b.stop()
		b.open()
		b.joined()
		again("with the letters of a process before")
		b.crash()
		d.pass(time.Minute)
		heard := func() time.Time {
			for _, r := range a.LiveReports() {
				if r.ServerID == "b" {
					return r.At
				}
			}
			return time.Time{}
		}
		last := heard()
		letters = d.letters()
		again("with the letters of a replica that is gone")
		if got := heard(); got != last {
			t.Errorf("the leader heard from the replica that is gone at %s, want %s", got, last)
		}
	})
}

// TestReplicaWithAnotherKey: a replica with another key-encryption key is not
// heard, and the leader's log names it and its key. A new one becomes no member
// and is never ready, and the requests of one that is a member already fail as
// with a silent leader.
func TestReplicaWithAnotherKey(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		another := map[controlstore.ServerID]bool{"c": true}
		d.tweak = func(r *replica, cfg *Config) {
			if another[r.id] {
				cfg.KEK = testKEK("another key of " + string(r.id))
			}
		}
		n := d.countServed()
		a, b, c := d.start("a"), d.start("b"), d.add("c")
		b.stop()
		another["b"] = true
		b.open()
		c.open()
		d.until("b loaded", time.Minute, b.loaded)
		if _, err := b.sendStatus("acks", `1`); !errors.Is(err, controlstore.ErrNoLeader) || !errors.Is(err, controlstore.ErrSilent) {
			t.Errorf("SendStatus = %v, want RZ-CP-004 that the leader was silent", err)
		}
		if _, err := b.echo("x"); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("DialLeader = %v, want RZ-CP-004", err)
		}
		if *n != (served{}) {
			t.Errorf("the leader served %+v", *n)
		}
		d.pass(time.Minute)
		if c.loaded() || c.Waiting() != "no leader has taken this replica in yet" {
			t.Errorf("the new replica is ready %v, waiting for %q", c.loaded(), c.Waiting())
		}
		if got := a.memberAddresses(); len(got) != 2 || got["c"] != "" {
			t.Errorf("the members are %v, want a and b alone", got)
		}
		named := 0
		for _, id := range []string{"b", "c"} {
			if a.logs.count("server_id="+id+" kek_id="+testKEK("another key of "+id).ID()) > 0 {
				named++
			}
		}
		if named == 0 {
			t.Errorf("the leader's log names neither replica with its key:\n%s", a.logs.text())
		}
	})
}

// TestKeyReplacement: while the key-encryption key is replaced, replicas with
// the old key and with the new one understand each other as long as one of two
// holds both, whichever leads. They use the new key as soon as both hold it. A
// member does not understand the leader where neither holds both.
func TestKeyReplacement(t *testing.T) {
	oldKey, newKey := testKEK("the old key"), testKEK("the new key")
	type keys struct{ kek, previous KEK }
	before, during, after := keys{kek: oldKey}, keys{newKey, oldKey}, keys{kek: newKey}
	for name, tc := range map[string]struct {
		leader, follower keys
		want             KEK
	}{
		"the leader first":                       {during, before, oldKey},
		"the follower first":                     {before, during, oldKey},
		"both with both keys":                    {during, during, newKey},
		"the leader without the old key first":   {after, during, newKey},
		"the follower without the old key first": {during, after, newKey},
		"the leader without both":                {after, before, nil},
		"the follower without both":              {before, after, nil},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				follower := tc.follower
				d.tweak = func(r *replica, cfg *Config) {
					k := follower
					if r.id == "a" {
						k = tc.leader
					}
					cfg.KEK, cfg.PreviousKEK = k.kek, k.previous
				}
				d.countServed()
				d.start("a")
				if tc.want == nil {
					// It became a member with the key of the leader.
					follower = tc.leader
					b := d.start("b")
					b.stop()
					follower = tc.follower
					b.open()
					d.until("b loaded", time.Minute, b.loaded)
					if _, err := b.sendStatus("acks", `1`); !errors.Is(err, controlstore.ErrSilent) {
						t.Errorf("SendStatus = %v, want a leader that is silent", err)
					}
					return
				}
				b := d.start("b")
				if _, err := b.sendStatus("acks", `1`); err != nil {
					t.Errorf("SendStatus = %v", err)
				}
				if got, err := b.echo("both ways"); err != nil || got != "both ways" {
					t.Errorf("the leader echoes %q, %v", got, err)
				}
				for _, l := range d.letters() {
					if l.Key != tc.want.ID() {
						t.Errorf("replica %s seals a letter under %s, want %s", l.Sender, l.Key, tc.want.ID())
					}
				}
			})
		})
	}
}

// holds reports whether b holds the text, as it is or as PostgreSQL or JSON
// write bytes.
func holds(b []byte, text string) bool {
	raw := []byte(text)
	// Base64 depends on where the text begins; the middle of each of the three
	// forms does not.
	for skip := range 3 {
		if form := base64.StdEncoding.EncodeToString(raw[skip:]); bytes.Contains(b, []byte(form[:len(form)-4])) {
			return true
		}
	}
	return bytes.Contains(b, raw) || bytes.Contains(bytes.ToLower(b), []byte(hex.EncodeToString(raw)))
}

// TestCredentialsStaySealed: the database holds nothing that could be read of
// the requests that a follower forwards, nor of their answers: no session, no
// API token, no material of a Node.
func TestCredentialsStaySealed(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		canaries := []string{"canary-of-a-session-cookie", "canary-of-an-api-token", "canary-of-an-enroll-request", "canary-of-an-enroll-response", "canary-of-a-refusal"}
		d.tweak = func(_ *replica, cfg *Config) {
			cfg.StatusHandler = func(_ context.Context, _ controlstore.PeerIdentity, kind string, _ json.RawMessage) (json.RawMessage, error) {
				if kind == "refused" {
					return nil, errors.New(canaries[4])
				}
				return json.Marshal(canaries[3])
			}
			cfg.ForwardHandler = func(_ context.Context, c *controlstore.PeerConn) { _, _ = io.Copy(c, c) }
		}
		d.start("a")
		b := d.start("b")
		request := "POST /api/v1/rollouts HTTP/1.1\r\nCookie: session=" + canaries[0] + "\r\nAuthorization: Bearer " + canaries[1] + "\r\n\r\n"
		if got, err := b.echo(request); err != nil || got != request {
			t.Fatalf("the leader echoes %q, %v", got, err)
		}
		if got, err := b.sendStatus("enroll", `{"token":"`+canaries[2]+`"}`); err != nil || got != canaries[3] {
			t.Fatalf("SendStatus = %q, %v", got, err)
		}
		if _, err := b.sendStatus("refused", `{}`); err == nil || !strings.Contains(err.Error(), canaries[4]) {
			t.Fatalf("SendStatus = %v, want the refusal", err)
		}
		letters := d.letters()
		if len(letters) < 6 {
			t.Fatalf("only %d letters passed through the database", len(letters))
		}
		st := d.db.copied()
		for _, canary := range canaries {
			for _, l := range letters {
				if holds(fmt.Appendf(nil, "%s %s %s %s %s %s %s", l.To, l.From, l.Sender, l.Key, l.Type, l.ID, l.Body), canary) {
					t.Errorf("a letter of type %s holds %q", l.Type, canary)
				}
			}
			for _, e := range st.entries {
				if holds(e.Data, canary) {
					t.Errorf("entry %d holds %q", e.Index, canary)
				}
			}
		}
	})
}

// behind is a clock that is behind the deployment's.
type behind struct {
	*clocktest.Fake
	by time.Duration
}

// Now implements clock.Clock.
func (c behind) Now() time.Time { return c.Fake.Now().Add(-c.by) }

// TestNoNonceRepeatsUnderAKey: no two letters share a key and a nonce, over the
// starts of a replica too, even when its clock went back in between. Such a
// replica is heard all the same.
func TestNoNonceRepeatsUnderAKey(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		var back time.Duration
		d.tweak = func(r *replica, cfg *Config) {
			if r.id == "b" {
				cfg.Clock = behind{d.clk, back}
			}
		}
		d.countServed()
		d.start("a")
		b := d.start("b")
		processes := []string{b.process}
		for range 3 {
			b.stop()
			back += time.Hour
			b.open()
			b.joined()
			if _, err := b.echo("heard"); err != nil {
				t.Errorf("the leader does not hear a replica whose clock is %s behind: %v", back, err)
			}
			if last := processes[len(processes)-1]; b.process <= last {
				t.Errorf("the process ID %s follows %s", b.process, last)
			}
			processes = append(processes, b.process)
		}
		seen := map[string]bool{}
		letters := d.letters()
		for _, l := range letters {
			key, err := testKEK("the key of the deployment").Derive(letterPurpose, joined(string(l.Sender), l.From))
			if err != nil {
				t.Fatal(err)
			}
			pair := fmt.Sprintf("%x %d", key, l.Number)
			if seen[pair] {
				t.Errorf("replica %s, process %s: letter %d repeats a nonce", l.Sender, l.From, l.Number)
			}
			seen[pair] = true
		}
		for _, p := range processes {
			if !slices.ContainsFunc(letters, func(l letter) bool { return l.From == p && l.Number == 1 }) {
				t.Errorf("process %s does not count its letters from one on", p)
			}
		}
	})
}

// TestDroppedLettersAreCounted: the log says at once that a letter was dropped,
// then once a minute at most, each time how many were. Whoever sends such
// letters neither fills the log nor ends the store.
func TestDroppedLettersAreCounted(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		n := d.countServed()
		a, b := d.start("a"), d.start("b")
		s := d.stranger()
		drop := func(n int) {
			for range n {
				l := s.seal(a, "b", envelope{Type: letterAsk, ID: "q"}, `{}`)
				l.Sender, l.Body = "no server ID\n", nil
				s.post(l)
			}
		}
		want := func(when string, counts ...string) {
			t.Helper()
			var got []string
			for _, m := range regexp.MustCompile(`dropped letters to this replica".* count=(\d+)`).FindAllStringSubmatch(a.logs.text(), -1) {
				got = append(got, m[1])
			}
			if !slices.Equal(got, counts) {
				t.Errorf("%s the log counts %v dropped letters, want %v", when, got, counts)
			}
		}
		drop(1)
		want("after the first letter", "1")
		drop(7)
		d.pass(dropInterval - time.Second)
		want("within a minute", "1")
		d.pass(time.Second + pollInterval)
		want("after a minute", "1", "7")
		d.pass(time.Hour)
		want("after a quiet hour", "1", "7")
		drop(300)
		want("after many more", "1", "7", "1")
		if a.logs.count("no server ID") != 0 {
			t.Error("the log repeats what a stranger wrote")
		}
		if _, err := b.sendStatus("acks", `1`); err != nil || n.asks != 1 || a.LeaderInfo() != 1 {
			t.Errorf("SendStatus after the dropped letters = %v", err)
		}
	})
}

// TestHeardReplicasAreBounded: an opener forgets the replicas that are no
// members once it knows too many, and never a member, whose letters stay
// counted.
func TestHeardReplicasAreBounded(t *testing.T) {
	keys := keyring{testKEK("key")}
	o := &opener{
		keys: keys, store: "store", process: "reader", heard: map[controlstore.ServerID]*writer{},
		members: func() []controlstore.Member { return []controlstore.Member{{ServerID: "member"}} },
	}
	write := func(id controlstore.ServerID) letter {
		s, err := newSealer(keys, id, "writer")
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.seal("store", 0, "reader", envelope{Type: letterPing}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	of := write("member")
	if _, err := o.open(of); err != nil {
		t.Fatal(err)
	}
	for i := range 2 * heardReplicas {
		if _, err := o.open(write(controlstore.ServerID(fmt.Sprintf("stranger-%d", i)))); err != nil {
			t.Fatal(err)
		}
		if len(o.heard) > heardReplicas {
			t.Fatalf("the opener remembers %d replicas", len(o.heard))
		}
	}
	if _, err := o.open(of); !errors.Is(err, errRepeated) {
		t.Errorf("a letter of a member that came before = %v, want errRepeated", err)
	}
}

// TestLetterLayout: a letter opens by the steps that the documents name, so
// the replicas of two releases read each other's during an upgrade.
func TestLetterLayout(t *testing.T) {
	kek := testKEK("key")
	s, err := newSealer(keyring{kek}, "server", "PROCESS")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.seal("store", 0, "TO", envelope{}, nil); err != nil {
		t.Fatal(err)
	}
	l, err := s.seal("store", 0, "TO", envelope{Type: letterCredit, ID: "stream", Seq: 5, Credit: 9, Detail: "why"}, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	number := func(n uint64) string { return string(binary.BigEndian.AppendUint64(nil, n)) }
	field := func(s string) string { return number(uint64(len(s))) + s }
	key, err := hkdf.Key(sha256.New, []byte(kek), []byte(field("server")+field("PROCESS")), "letter", 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	envelope := field("ruralz.letter.v1") + field("store") + field("TO") + field("PROCESS") + field("server") + field(kek.ID()) +
		field("credit") + field("stream") + number(2) + number(5)
	plain, err := gcm.Open(nil, []byte("\x00\x00\x00\x00"+number(2)), l.Body, []byte(envelope))
	if want := "\x00\x00\x00\x1b" + `{"credit":9,"detail":"why"}` + "payload"; err != nil || string(plain) != want {
		t.Errorf("the letter holds %q, %v, want %q", plain, err, want)
	}
}
