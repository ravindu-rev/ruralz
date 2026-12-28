// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// inlet is an intake over the stream of a shared connection, whose
// reservations it watches.
type inlet struct {
	*intake
	*stream.Stream
	t      *testing.T
	budget *body.Budget
	// peak is the most that was reserved while a message was read, and charged
	// what is for the text that is held.
	peak    int64
	charged int
	// texts are the buffers that the texts were in which take more than an idle
	// connection holds.
	texts []weak.Pointer[byte]
}

// Reserve implements holder.
func (in *inlet) Reserve(n int) bool {
	if !in.Stream.Reserve(n) {
		return false
	}
	in.charged += n
	return true
}

// Release implements holder: by then nothing refers to what the bytes were for.
func (in *inlet) Release(n int) {
	if in.buf != nil || in.codec.index.Data() != nil {
		in.t.Errorf("%d bytes go back to the budget while the text is in use", n)
	}
	in.charged -= n
	in.Stream.Release(n)
}

// wantIdle fails unless the connection holds what an idle one does, and has
// that reserved and no more, and unless it let go of everything else.
func (in *inlet) wantIdle(after string) {
	in.t.Helper()
	if got := in.budget.Used(); cap(in.buf) > idleText || in.charged != cap(in.buf) || got != stream.Reservation {
		in.t.Errorf("after %s %d bytes are held, %d charged and %d KiB reserved", after, cap(in.buf), in.charged, got/kib)
	}
	if in.codec.index.Data() != nil {
		in.t.Errorf("after %s the index refers to its text", after)
	}
	runtime.GC()
	for i, p := range in.texts {
		if p.Value() != nil {
			in.t.Errorf("after %s something refers to the buffer %d of %d", after, i+1, len(in.texts))
		}
	}
	in.texts = nil
}

// newInlet returns an intake for messages of most bytes at most, with a budget
// of total bytes.
func newInlet(t *testing.T, most, total int64) *inlet {
	t.Helper()
	b := body.NewBudget(total, nil)
	s, err := stream.Open(stream.Config{Budget: b, MaxChunk: most})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		if b.Used() != 0 {
			t.Errorf("%d bytes are reserved after the last envelope", b.Used())
		}
	})
	in := &inlet{Stream: s, t: t, budget: b}
	in.intake = NewEngine(clocktest.New(epoch())).newIntake(most, in)
	return in
}

// read returns the envelope that arrives as r.
func (in *inlet) read(r io.Reader) (envelope, error) {
	return in.next(&Message{Text: true, src: watched{r, in}})
}

// watched is a reader that notes what is reserved at each read.
type watched struct {
	io.Reader
	in *inlet
}

func (w watched) Read(p []byte) (int, error) {
	in := w.in
	in.peak = max(in.peak, in.budget.Used())
	if in.charged != cap(in.buf) {
		in.t.Errorf("%d bytes are charged while %d are held", in.charged, cap(in.buf))
	}
	if cap(in.buf) > idleText {
		if text := weak.Make(&in.buf[:1][0]); !slices.Contains(in.texts, text) {
			in.texts = append(in.texts, text)
		}
	}
	return w.Reader.Read(p)
}

// message returns the message envelope of a session with the text data, whose
// session stands behind it when it is last.
func message(session, data string, last bool) string {
	if last {
		return `{"type":"message","data":"` + data + `","session":"` + session + `"}`
	}
	return `{"type":"message","session":"` + session + `","data":"` + data + `"}`
}

// ways are those in which an envelope arrives: at once, and in fragments.
func ways() map[string]func(io.Reader) io.Reader {
	return map[string]func(io.Reader) io.Reader{
		"in one piece":         func(r io.Reader) io.Reader { return r },
		"in pieces":            iotest.HalfReader,
		"with its end at once": iotest.DataErrReader,
	}
}

// TestIntakeReserves checks that an envelope takes the increments its text needs
// while it is held, and none beside those of an idle connection afterwards: the
// budget has no more than that.
func TestIntakeReserves(t *testing.T) {
	for _, tt := range []struct{ size, held int64 }{
		{100, 32 * kib},
		{4 * kib, 32 * kib},
		{32 * kib, 32 * kib},
		{32*kib + 1, 64 * kib},
		{200 * kib, 256 * kib},
		{6176 * kib, 6176 * kib},
	} {
		in := newInlet(t, 1<<20, tt.held)
		data := strings.Repeat("a", int(tt.size)-len(message(sessionID, "", false)))
		for range 2 {
			e, err := in.read(strings.NewReader(message(sessionID, data, false)))
			if err != nil || e.lost != 0 || string(e.session) != sessionID || string(e.data.raw) != data {
				t.Fatalf("an envelope of %d bytes = %d bytes for %q, loss %d, %v", tt.size, len(e.data.raw), e.session, e.lost, err)
			}
			if got := in.budget.Used(); got != tt.held {
				t.Errorf("an envelope of %d bytes takes %d KiB, want %d", tt.size, got/kib, tt.held/kib)
			}
			in.done()
			if got := in.budget.Used(); got != 32*kib {
				t.Errorf("after an envelope of %d bytes the connection holds %d KiB", tt.size, got/kib)
			}
		}
	}
}

// TestIntakeReservesTheCopy checks that the buffer that a text outgrows stays reserved
// beside the larger one until the text is in that.
func TestIntakeReservesTheCopy(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	g := &allocs.Gauge[emit.Stripe]{}
	b := body.NewBudget(8<<20, g)
	text := message(sessionID, strings.Repeat("a", 1000*kib), false)
	e := NewEngine(clocktest.New(epoch()))
	g.Watch()
	s, err := stream.Open(stream.Config{Budget: b, MaxChunk: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	in := e.newIntake(1<<20, s)
	if got, err := in.next(&Message{Text: true, src: strings.NewReader(text)}); err != nil || len(got.data.raw) != 1000*kib {
		t.Fatalf("an envelope of %d bytes = %d bytes, %v", len(text), len(got.data.raw), err)
	}
	if g.Peak != 1536*kib || b.Used() != 1024*kib {
		t.Errorf("%d KiB are reserved at most and %d at the end, want 1536 and 1024", g.Peak/kib, b.Used()/kib)
	}
	if g.Heap.Over > 2*kib {
		t.Errorf("the heap was %d bytes above what was reserved", g.Heap.Over)
	}
	in.done()
}

// TestIntakeOverTheLimit checks that an envelope over the read limit costs only
// the session that it names its message: whose it is is known wherever its
// session stands, however it arrives and however long it is, and nothing past
// the limit is ever held of it. The envelope behind it is read as any other.
func TestIntakeOverTheLimit(t *testing.T) {
	const most = 32 * kib
	limit := envelopeLimit(most)
	for way, arrive := range ways() {
		for _, over := range []int{1, 32 * kib, 3 << 20} {
			for _, last := range []bool{false, true} {
				in := newInlet(t, most, 1<<20)
				text := message(sessionID, strings.Repeat("a", limit+over-len(message(sessionID, "", last))), last)
				e, err := in.read(arrive(strings.NewReader(text)))
				if err != nil || e.kind != kindMessage || string(e.session) != sessionID || e.lost != lossLimit || e.data.raw != nil {
					t.Errorf("%d bytes over the limit %s, session last %t: type %d for %q, loss %d, %v", over, way, last, e.kind, e.session, e.lost, err)
				}
				if in.peak > int64(limit) || in.peak != 224*kib {
					t.Errorf("%d bytes over the limit %s take %d KiB, want the %d of the limit", over, way, in.peak/kib, limit/kib)
				}
				if got := in.budget.Used(); got != 32*kib {
					t.Errorf("%d bytes over the limit %s leave %d KiB reserved", over, way, got/kib)
				}
				in.done()
				if e, err := in.read(arrive(strings.NewReader(message("b", "next", false)))); err != nil || string(e.session) != "b" || string(e.data.raw) != "next" || e.lost != 0 {
					t.Errorf("the envelope behind it = %q for %q, loss %d, %v", e.data.raw, e.session, e.lost, err)
				}
				in.done()
			}
		}
	}
}

// TestIntakeLetsGoOfTheText checks that nothing of a connection refers to the
// text of an envelope once it is done with, whatever became of the envelope: an
// idle connection holds no memory that its budget does not count.
func TestIntakeLetsGoOfTheText(t *testing.T) {
	const most = 32 * kib
	limit := envelopeLimit(most)
	for _, tt := range []struct {
		name, text string
		budget     int64
		buffers    int
	}{
		{"a short envelope", message("a", "hello", false), kib << 10, 0},
		{"one as long as an idle connection holds", message("a", strings.Repeat("a", idleText-len(message("a", "", false))), false), kib << 10, 0},
		{"a long one", message("a", strings.Repeat("a", 100*kib), false), kib << 10, 2},
		{"a long one with escape sequences", message("a", strings.Repeat(`\u0061`, 20*kib), false), kib << 10, 2},
		{"a long one with base64", `{"type":"message","session":"a","binary":true,"data":"` + strings.Repeat("AAEC", 25*kib) + `"}`, kib << 10, 2},
		{"a long end of a session", `{"type":"close","session":"a","code":1000,"reason":"` + strings.Repeat("a", 100*kib) + `"}`, kib << 10, 2},
		{"a long text that is no envelope", "[" + strings.Repeat("0,", 50*kib) + "0]", kib << 10, 2},
		{"a long text that is no JSON", strings.Repeat("a", 100*kib), kib << 10, 2},
		{"one over the read limit", message("a", strings.Repeat("a", limit), false), kib << 10, 3},
		{"one over the read limit that is no envelope", strings.Repeat("a", 2*limit), kib << 10, 3},
		{"one without bytes for it", message("a", strings.Repeat("a", 100*kib), false), 64 * kib, 1},
	} {
		in := newInlet(t, most, tt.budget)
		for range 2 {
			func() {
				e, _ := in.read(strings.NewReader(tt.text))
				if got := in.codec.index.Data(); e.kind != 0 && len(got) > 0 {
					// What a skimmer kept goes too.
					in.texts = append(in.texts, weak.Make(&got[0]))
				}
			}()
			if tt.buffers > len(in.texts) {
				t.Errorf("%s was in %d buffers, want %d", tt.name, len(in.texts), tt.buffers)
			}
			in.done()
			if cap(in.buf) > 0 {
				// The buffer of an idle connection stays, and is reserved.
				keep := weak.Make(&in.buf[:1][0])
				in.texts = slices.DeleteFunc(in.texts, func(p weak.Pointer[byte]) bool { return p == keep })
			}
			in.wantIdle(tt.name)
		}
	}
}

// TestIntakeAtTheLimit checks that an envelope as long as the read limit is
// whole, and so is one that ends where a buffer does.
func TestIntakeAtTheLimit(t *testing.T) {
	const most = 32 * kib
	for way, arrive := range ways() {
		for _, size := range []int{4 * kib, 8 * kib, 32 * kib, envelopeLimit(most)} {
			in := newInlet(t, most, int64(max(size, 32*kib)))
			data := strings.Repeat("a", size-len(message("a", "", false)))
			if e, err := in.read(arrive(strings.NewReader(message("a", data, false)))); err != nil || e.lost != 0 || string(e.data.raw) != data {
				t.Errorf("an envelope of %d bytes %s has %d of its %d bytes, loss %d, %v", size, way, len(e.data.raw), len(data), e.lost, err)
			}
			in.done()
		}
	}
}

// TestIntakeLongEnvelopeOfNobody checks which envelopes over the read limit are
// none of a session's messages: they end the connection, as shorter ones do.
func TestIntakeLongEnvelopeOfNobody(t *testing.T) {
	const most = 32 * kib
	long := strings.Repeat("a", envelopeLimit(most))
	session := `"session":"` + sessionID + `"`
	for _, tt := range []struct {
		name, text string
		want       error
	}{
		{"no session", `{"type":"message","data":"` + long + `"}`, errAbsent},
		{"two sessions", `{"type":"message",` + session + `,"data":"` + long + `","session":"b"}`, errEnvelope},
		{"the same one twice", `{"type":"message",` + session + `,"data":"` + long + `","sessi\u006fn":"` + sessionID + `"}`, errEnvelope},
		{"a session that is no string", `{"type":"message","session":7,"data":"` + long + `"}`, errValue},
		{"no type", `{` + session + `,"data":"` + long + `"}`, errKind},
		{"an unknown type", `{"type":"ping",` + session + `,"data":"` + long + `"}`, errKind},
		{"a session the Upstream opens", `{"type":"open",` + session + `,"path":"/` + long + `"}`, errOpen},
		{"the end of a session", `{"type":"close",` + session + `,"code":1000,"reason":"` + long + `"}`, errLimit},
		{"no object", `["` + long + `"]`, errEnvelope},
		{"no JSON", long, errEnvelope},
		{"a text that breaks off", `{"type":"message",` + session + `,"data":"` + long, errEnvelope},
		{"a text that breaks off behind a backslash", `{"type":"message",` + session + `,"data":"` + long + `\`, errEnvelope},
		{"two envelopes", message(sessionID, long, false) + message(sessionID, "b", false), errEnvelope},
		{"a member of its own", `{"type":"message",` + session + `,"data":"` + long + `","sent":"now"}`, errMember},
		{"more members than any envelope has", `{` + strings.Repeat(`"a":0,`, envelopeLimit(most)/6) + `"type":"message",` + session + `,"data":"a"}`, errMember},
		{"data that is no string", `{"type":"message",` + session + `,"data":[` + strings.Repeat("0,", envelopeLimit(most)/2) + `0]}`, errMember},
	} {
		in := newInlet(t, most, 1<<20)
		if e, err := in.read(strings.NewReader(tt.text)); !errors.Is(err, tt.want) || !errors.Is(err, errEnvelope) && !errors.Is(tt.want, errOpen) {
			t.Errorf("%s: type %d for %q, %v, want %v", tt.name, e.kind, e.session, err, tt.want)
		}
	}
}

// TestIntakeSkimsAnyJSON checks that the session of an envelope over the read
// limit is found in every spelling of it.
func TestIntakeSkimsAnyJSON(t *testing.T) {
	const most = 32 * kib
	limit := envelopeLimit(most)
	for _, tt := range []struct{ name, text string }{
		{"escape sequences in the data", message(sessionID, strings.Repeat(`\"\\`, limit/4), true)},
		{"a quote at every place a piece may end", message(sessionID, strings.Repeat(`a\"`, limit/3), true)},
		{"characters escaped as they need not be", message(sessionID, strings.Repeat(`\u0061`, limit/6), true)},
		{"escape sequences in the names, the type and the session", `{"typ\u0065":"messag\u0065","dat\u0061":"` + strings.Repeat("a", limit) + `","sess\u0069on":"\u00301K5ZQ8M2V3T9B7C4D6E8F0G1H"}`},
		{"a session of nothing but escape sequences", message(escaped(sessionID), strings.Repeat("a", limit), true)},
		{"whitespace between the members", `{"type" : "message", ` + strings.Repeat(" \r\n\t", limit/4) + `"data": "", "session" :` + strings.Repeat(" ", limit) + `"` + sessionID + `" }` + strings.Repeat("\n", limit)},
		{"base64", `{"type":"message","binary":true,"data":"` + strings.Repeat("AAEC", limit/4) + `","session":"` + sessionID + `"}`},
	} {
		for way, arrive := range ways() {
			in := newInlet(t, most, 1<<20)
			if e, err := in.read(arrive(strings.NewReader(tt.text))); err != nil || string(e.session) != sessionID || e.lost != lossLimit {
				t.Errorf("%s %s: type %d for %q, loss %d, %v", tt.name, way, e.kind, e.session, e.lost, err)
			}
		}
	}
}

// escaped returns s as a JSON string with an escape sequence for every byte.
func escaped(s string) string {
	const digits = "0123456789abcdef"
	var b strings.Builder
	for _, c := range []byte(s) {
		b.WriteString(`\u00`)
		b.WriteByte(digits[c>>4])
		b.WriteByte(digits[c&15])
	}
	return b.String()
}

// TestIntakeWithoutBudget checks that an envelope for which the Node has no
// bytes costs the session that it names its message and nobody else anything,
// and that the end of a session is read all the same, with its reason when a
// close frame has room for it.
func TestIntakeWithoutBudget(t *testing.T) {
	long := strings.Repeat("a", 100*kib)
	for _, last := range []bool{false, true} {
		in := newInlet(t, 1<<20, 64*kib)
		e, err := in.read(strings.NewReader(message(sessionID, long, last)))
		if err != nil || string(e.session) != sessionID || e.lost != lossBudget || e.data.raw != nil {
			t.Errorf("session last %t: type %d for %q, loss %d, %v", last, e.kind, e.session, e.lost, err)
		}
		if got := in.budget.Used(); got != 32*kib || in.peak > 64*kib {
			t.Errorf("%d KiB are reserved behind the envelope, and %d at most", got/kib, in.peak/kib)
		}
		in.done()
		if e, err := in.read(strings.NewReader(message("b", "next", false))); err != nil || string(e.data.raw) != "next" {
			t.Errorf("the envelope behind it = %q, %v", e.data.raw, err)
		}
		in.done()
	}
	reason := strings.Repeat("é", 61)
	for _, tt := range []struct {
		name, text string
		want       Close
	}{
		{"whitespace", `{"type":"close",` + strings.Repeat(" ", 100*kib) + `"session":"a","code":4001,"reason":"` + escaped("bye") + `"}`, Close{Code: 4001, Reason: "bye"}},
		{"a reason in escape sequences", `{"type":"close",` + strings.Repeat(" ", 100*kib) + `"session":"a","code":4001,"reason":"` + strings.ReplaceAll(reason, "é", `\u00e9`) + `"}`, Close{Code: 4001, Reason: reason}},
		{"a reason nobody has room for", `{"type":"close","reason":"` + long + `","session":"a","code":4001}`, Close{Code: 4001}},
	} {
		in := newInlet(t, 1<<20, 64*kib)
		if e, err := in.read(strings.NewReader(tt.text)); err != nil || e.kind != kindClose || string(e.session) != "a" || e.close != tt.want || e.lost != 0 {
			t.Errorf("the end of a session with %s: type %d for %q, %v, loss %d, %v", tt.name, e.kind, e.session, e.close, e.lost, err)
		}
	}
}

// TestIntakeFails checks that what ends the connection inside an envelope is
// returned as it is, wherever it does, and that an envelope is text.
func TestIntakeFails(t *testing.T) {
	const most = 32 * kib
	gone := errors.New("gone")
	for _, n := range []int{0, 10, 4 * kib, 5 * kib, envelopeLimit(most), envelopeLimit(most) + 1, 1 << 20} {
		in := newInlet(t, most, 1<<20)
		text := message("a", strings.Repeat("a", n), false)
		if _, err := in.read(io.MultiReader(strings.NewReader(text[:n]), iotest.ErrReader(gone))); !errors.Is(err, gone) {
			t.Errorf("a connection that ends behind %d bytes = %v", n, err)
		}
		in.done()
	}
	in := newInlet(t, most, 1<<20)
	if _, err := in.next(&Message{src: strings.NewReader(message("a", "b", false))}); !errors.Is(err, errBinary) {
		t.Errorf("a binary message = %v", err)
	}
	if _, err := in.read(strings.NewReader("")); !errors.Is(err, errEnvelope) {
		t.Errorf("an empty message = %v", err)
	}
}
