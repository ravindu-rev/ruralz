// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// fitting is a durable consumer as a Node creates it.
const fitting = `{"durable_name":"billing","deliver_policy":"all","filter_subject":"orders.>","ack_policy":"explicit","ack_wait":30000000000,"max_deliver":-1,"replay_policy":"instant"}`

// jet is a server with one durable consumer that the test plays, for what no real
// one does on demand.
type jet struct {
	t  *testing.T
	st *stage
	b  *ingresstest.Bench
	// greeting is what the server says first.
	greeting string

	mu sync.Mutex
	// config is the durable consumer, empty while there is none, and created says
	// since when. counts is what the server says of its messages (countsOf). info and
	// creates, when not nil, answer instead when the Node asks about it or creates it.
	config        string
	counts        string
	created       time.Time
	info, creates func(h *host, line string)
	// probes says that the test itself answers the first request of each look, and
	// deaf that nobody listens to what the Node says of a message.
	probes, deaf bool

	hosts chan *host
	asked chan ask
	told  chan told
	// open is the last request that the test has looked at, and since when it is
	// open.
	open  ask
	since time.Time
}

// host is the server's end of one connection of the Node.
type host struct {
	*peer
	j *jet

	mu sync.Mutex
	// subs has the ID of each subscription by its subject, and left gets those that
	// end.
	subs map[string]string
	left chan string
	// held keeps the answers to the pings of the Node back, and owed counts those.
	held bool
	owed int
	// gone is closed when the Node has closed the connection.
	gone chan struct{}
}

// ask is a request for messages.
type ask struct {
	*host
	reply string
	pull
}

// told is a word about a delivery of the message with the sequence seq, and when
// the Node said it.
type told struct {
	*host
	seq, delivery int
	word, reply   string
	at            time.Time
}

// newJet plays a server at each address, which has the durable consumer already.
func newJet(t *testing.T, address ...string) *jet {
	t.Helper()
	j := &jet{
		t: t, st: newStage(t), greeting: greeting, config: fitting, created: wiretest.Epoch(),
		hosts: make(chan *host, 16), asked: make(chan ask, 64), told: make(chan told, 4096),
	}
	for _, a := range address {
		j.st.play(a, j.play)
	}
	return j
}

// bench returns a consumer of the stage, whose time the test moves.
func (j *jet) bench(address ...string) *ingresstest.Bench {
	s := subscription(j.st.Clock, nil, address...)
	s.Dial = j.st.Dial
	s.Rand = wiretest.Fixed(0)
	s.ConnectTimeout = 10 * time.Second
	j.b = &ingresstest.Bench{Kind: ingresstest.JetStream, Open: OpenConsumer, Subscription: s, Clock: j.st.Clock, Still: true}
	return j.b
}

// back waits until r is connected again, and lets the time go on meanwhile.
func (j *jet) back(r *ingresstest.Reader) {
	j.t.Helper()
	j.b.Still = false
	r.Connected(j.t)
	j.b.Still = true
}

func (j *jet) set(f func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f()
}

// play is the script of one connection.
func (j *jet) play(p *peer) {
	h := &host{peer: p, j: j, subs: map[string]string{}, left: make(chan string, 64), gone: make(chan struct{})}
	defer close(h.gone)
	p.say(j.greeting)
	for {
		line, payload, ok := p.next()
		if !ok {
			return
		}
		f := strings.Fields(line)
		switch f[0] {
		case "CONNECT":
			j.hosts <- h
		case "PING":
			h.pinged()
		case "SUB":
			h.mu.Lock()
			h.subs[f[1]] = f[len(f)-1]
			h.mu.Unlock()
		case "UNSUB":
			h.left <- f[1]
		case "PUB":
			h.published(line, f[1], payload)
		}
	}
}

func (h *host) pinged() {
	h.mu.Lock()
	held := h.held
	if held {
		h.owed++
	}
	h.mu.Unlock()
	if !held {
		h.say("PONG")
	}
}

// hold keeps the answers to pings back from now on, until pong or release.
func (h *host) hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = true
}

// pong gives the next answer that hold keeps back, once the Node waits for one.
func (h *host) pong() {
	h.j.t.Helper()
	h.until("a ping", func() bool { return h.owed > 0 })
	h.mu.Lock()
	h.owed--
	h.mu.Unlock()
	h.say("PONG")
}

// release gives all the answers and keeps none back any more.
func (h *host) release() {
	h.mu.Lock()
	due := h.owed
	h.held, h.owed = false, 0
	h.mu.Unlock()
	for range due {
		h.say("PONG")
	}
}

// until waits until ok, which has the lock.
func (h *host) until(what string, ok func() bool) {
	h.j.t.Helper()
	for deadline := time.Now().Add(wiretest.Patience); ; time.Sleep(time.Millisecond) {
		h.mu.Lock()
		fine := ok()
		h.mu.Unlock()
		if fine {
			return
		}
		if time.Now().After(deadline) {
			h.j.t.Fatalf("the Node never sent %s", what)
		}
	}
}

func (h *host) published(line, subject, payload string) {
	j := h.j
	j.mu.Lock()
	config, counts, created, info, creates, probes, deaf := j.config, j.counts, j.created, j.info, j.creates, j.probes, j.deaf
	j.mu.Unlock()
	switch {
	case strings.HasPrefix(subject, "$JS.API.CONSUMER.INFO."):
		switch {
		case info != nil:
			info(h, line)
		case config == "":
			h.reply(line, `{"error":{"code":404,"err_code":10014,"description":"consumer not found"}}`)
		default:
			h.reply(line, `{"created":"`+created.Format(time.RFC3339Nano)+`"`+counts+`,"config":`+config+`}`)
		}
	case strings.HasPrefix(subject, "$JS.API.CONSUMER.CREATE.") && creates != nil:
		creates(h, line)
	case strings.HasPrefix(subject, "$JS.API.CONSUMER.CREATE."):
		var c struct{ Config json.RawMessage }
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			j.t.Errorf("the Node creates %s: %v", payload, err)
		}
		j.set(func() { j.config, j.created = string(c.Config), j.created.Add(time.Hour); created = j.created })
		h.reply(line, `{"created":"`+created.Format(time.RFC3339Nano)+`"`+counts+`,"config":`+string(c.Config)+`}`)
	case strings.HasPrefix(subject, "$JS.API.CONSUMER.MSG.NEXT."):
		a := ask{host: h, reply: replyTo(line)}
		if err := json.Unmarshal([]byte(payload), &a.pull); err != nil {
			j.t.Errorf("the Node asks %s: %v", payload, err)
		}
		if a.NoWait && !probes {
			a.status("404 No Messages")
			return
		}
		j.asked <- a
	case strings.HasPrefix(subject, "$JS.ACK.") && deaf:
		h.reply(line, "NATS/1.0 503\r\n\r\n")
	case strings.HasPrefix(subject, "$JS.ACK."):
		f := strings.Split(subject, ".")
		delivery, _ := strconv.Atoi(f[4])
		if seq, _ := strconv.Atoi(f[5]); seq > 0 {
			j.told <- told{h, seq, delivery, payload, replyTo(line), j.st.Clock.Now()}
		}
	default:
		j.t.Errorf("the Node publishes %s", line)
	}
}

// reply answers the message of line with body, at the subscription that it is
// for.
func (h *host) reply(line, body string) { h.send(replyTo(line), "", "", body) }

// send gives the Node a message that came to subject for the subscription that
// has it or at.
func (h *host) send(at, subject, reply, body string) {
	h.mu.Lock()
	sid := ""
	for pattern, id := range h.subs {
		if token, ok := strings.CutPrefix(at, strings.TrimSuffix(pattern, "*")); ok && !strings.Contains(token, ".") {
			sid = id
		}
	}
	h.mu.Unlock()
	if subject == "" {
		subject = at
	}
	if reply != "" {
		reply = " " + reply
	}
	if head, rest, ok := strings.Cut(body, "\r\n\r\n"); ok && strings.HasPrefix(body, "NATS/1.0") {
		h.say(fmt.Sprintf("HMSG %s %s%s %d %d\r\n%s\r\n\r\n%s", subject, sid, reply, len(head)+4, len(body), head, rest))
		return
	}
	h.say(fmt.Sprintf("MSG %s %s%s %d\r\n%s", subject, sid, reply, len(body), body))
}

// status ends the request with what a server says.
func (a ask) status(text string) { a.send(a.reply, "", "", "NATS/1.0 "+text+"\r\n\r\n") }

// over ends the request as a server does at the end of its time.
func (a ask) over() { a.status("408 Request Timeout") }

// long reports whether the request is one of an idle source.
func (a ask) long() bool { return a.Batch == 1 && a.Expires == lastsIdle }

// give answers the request with the message that has the sequence seq.
func (a ask) give(seq int, body string) { a.again(seq, 1, body) }

// again is give for a message that was delivered before.
func (a ask) again(seq, delivery int, body string) { a.counted(seq, delivery, seq, 0, body) }

// counted is again with the number of this delivery among those of all messages, and with
// how many messages the server has still to deliver.
func (a ask) counted(seq, delivery, nth, pending int, body string) {
	a.send(a.reply, "orders.created", fmt.Sprintf("$JS.ACK.ORDERS.billing.%d.%d.%d.%d.%d", delivery, seq, nth, wiretest.Epoch().UnixNano(), pending), body)
}

// countsOf is what a server says of the messages of a durable consumer: how many
// deliveries there have been, how many messages it has still to deliver, and how many are
// out there without an acknowledgment.
func countsOf(deliveries, pending, out uint64) string {
	return fmt.Sprintf(`,"delivered":{"consumer_seq":%d,"stream_seq":1},"num_pending":%d,"num_ack_pending":%d`, deliveries, pending, out)
}

// confirm answers a word: it has arrived.
func (w told) confirm() { w.send(w.reply, "", "", "") }

// renew confirms a renewal, and waits until the Node knows that it has the message
// for the next 6 seconds after it said so: one more timer is due then. Another one may
// be already, such as that of the next question about how many messages wait.
func (w told) renew() {
	w.j.t.Helper()
	clk, until, due := w.j.st.Clock, w.at.Add(6*time.Second), 1
	for clk.BlockUntilAllDue(wiretest.Canceled(), until, due) == nil {
		due++
	}
	w.confirm()
	ctx, cancel := context.WithTimeout(w.j.t.Context(), wiretest.Patience)
	defer cancel()
	if err := clk.BlockUntilAllDue(ctx, until, due); err != nil {
		w.j.t.Fatalf("the Node does not know that it has message %d until %v", w.seq, until)
	}
}

// nobody says that no durable consumer hears the word.
func (w told) nobody() { w.send(w.reply, "", "", "NATS/1.0 503\r\n\r\n") }

// host returns the next connection of the Node.
func (j *jet) host() *host {
	j.t.Helper()
	return wiretest.Soon(j.t, j.hosts, "a connection")
}

// next returns the next request for messages.
func (j *jet) next() ask {
	j.t.Helper()
	j.open = wiretest.Soon(j.t, j.asked, "a request for messages")
	j.since = j.st.Clock.Now()
	return j.open
}

// calm waits until the Node has nothing to do before the end of its request, as
// once it has read the answer to all that it said.
func (j *jet) calm() {
	j.t.Helper()
	wiretest.Armed(j.t, j.st.Clock, j.since.Add(j.open.Expires+overdue).Sub(j.st.Clock.Now()))
}

// passes lets d pass, in which the server ends each request of the Node at its time.
func (j *jet) passes(d time.Duration) {
	j.t.Helper()
	clk := j.st.Clock
	for end := clk.Now().Add(d); ; j.next() {
		over := j.since.Add(j.open.Expires)
		if over.After(end) {
			clk.Pass(end.Sub(clk.Now()))
			return
		}
		clk.Pass(over.Sub(clk.Now()))
		j.open.over()
	}
}

// idles lets so much time pass without a message that the Node waits for a single one.
func (j *jet) idles() {
	j.t.Helper()
	j.next()
	j.passes(barren * lasts)
	if !j.open.long() {
		j.t.Fatalf("the Node asks for %+v after %d requests without a message, want a long request", j.open.pull, barren)
	}
}

// closes closes r while its next request is open, and then ends that.
func (j *jet) closes(r *ingresstest.Reader) {
	j.t.Helper()
	j.next()
	closed := r.Closing(j.t.Context())
	synctest.Wait()
	j.open.over()
	wiretest.Soon(j.t, closed, "the end of Close")
}

// word returns what the Node says next, which has to be want of the message with
// the sequence seq.
func (j *jet) word(seq int, want string) told {
	j.t.Helper()
	w := wiretest.Soon(j.t, j.told, fmt.Sprintf("the word %s of message %d", want, seq))
	if w.seq != seq || w.word != want {
		j.t.Fatalf("the Node says %s of message %d, want %s of message %d", w.word, w.seq, want, seq)
	}
	return w
}

// words waits until the Node has said word of the messages with the sequences, in
// any order, and answers each. It returns who heard the last one.
func (j *jet) words(word string, seqs ...int) (h *host) {
	j.t.Helper()
	left := slices.Clone(seqs)
	for len(left) > 0 {
		w := wiretest.Soon(j.t, j.told, fmt.Sprintf("the word %s of the messages %v", word, left))
		i := slices.Index(left, w.seq)
		if i < 0 || w.word != word {
			j.t.Fatalf("the Node says %s of message %d, want %s of the messages %v", w.word, w.seq, word, left)
		}
		left = slices.Delete(left, i, i+1)
		w.confirm()
		h = w.host
	}
	return h
}

// confirmed waits until the Node has confirmed the messages with the sequences.
func (j *jet) confirmed(seqs ...int) {
	j.t.Helper()
	j.words("+ACK", seqs...)
}

// silent fails the test if the Node asks or says anything.
func (j *jet) silent(when string) {
	j.t.Helper()
	select {
	case a := <-j.asked:
		j.t.Errorf("the Node asks for %+v %s", a.pull, when)
	case w := <-j.told:
		j.t.Errorf("the Node says %s of message %d %s", w.word, w.seq, when)
	case <-time.After(30 * time.Millisecond):
	}
}

// armed waits until the Node has something to do in d, and due lets d pass then.
func (j *jet) armed(d time.Duration) {
	j.t.Helper()
	wiretest.Armed(j.t, j.st.Clock, d)
}

func (j *jet) due(d time.Duration) {
	j.t.Helper()
	wiretest.Due(j.t, j.st.Clock, d)
}
