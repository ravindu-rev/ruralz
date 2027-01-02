// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// short is a durable consumer that waits for an acknowledgment for 6 seconds, so
// a Node renews a message every 2 seconds.
func short() string { return strings.Replace(fitting, "30000000000", "6000000000", 1) }

// third is how often a Node renews a message of short.
const third = 2 * time.Second

// inWork returns a consumer that takes n messages at a time from a durable
// consumer like short, and the first message, which Work has. The request that
// brought it is open for the others.
func inWork(t *testing.T, n int) (*jet, *ingresstest.Reader, *ingresstest.Item) {
	t.Helper()
	j := newJet(t, "a:1")
	j.config = short()
	b := j.bench("a:1")
	b.Subscription.MaxInFlight = n
	r := ingresstest.Read(t, b)
	r.Connected(t)
	j.host()
	j.next().give(1, "1")
	return j, r, r.Next(t)
}

// stops lets d pass, at the end of which the consumer has to want i back, and not
// before.
func (j *jet) stops(i *ingresstest.Item, d time.Duration) {
	j.t.Helper()
	j.st.Clock.Pass(d - 1)
	if i.Stopped() {
		j.t.Fatalf("the consumer wants the message back before %v", d)
	}
	j.st.Clock.Pass(1)
	if !i.Stopped() {
		j.t.Fatalf("the consumer does not want the message back after %v", d)
	}
}

// Work may have a message for as long as it takes, also when it waits between two
// tries or the source is paused at it.
func TestAMessageInWorkIsRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, i := inWork(t, 1)
		for range 5 {
			j.due(third)
			j.word(1, "+WPI").renew()
		}
		i.Pause(true)
		for range 5 {
			j.due(third)
			j.word(1, "+WPI").renew()
		}
		if i.Stopped() {
			t.Error("the consumer wants a message back that no other Node can have")
		}
		i.Pause(false)
		i.End(true)
		j.word(1, "+ACK").confirm()
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
	})
}

// The server gives a message to another Node when it has not heard of it for an
// AckWait, which begins when it hears a renewal. The Node counts from when it
// sent one that arrived.
func TestARenewalThatTheServerNeverGets(t *testing.T) {
	for name, tc := range map[string]struct {
		// answers says which renewals the server answers.
		answers []bool
		left    time.Duration
	}{
		"none arrives":           {[]bool{false, false}, third},
		"the first one arrives":  {[]bool{true, false, false}, third},
		"the second one arrives": {[]bool{false, true, false, false}, third},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j, _, i := inWork(t, 1)
				for _, answers := range tc.answers {
					j.due(third)
					w := j.word(1, "+WPI")
					if answers {
						w.renew()
					}
				}
				j.stops(i, tc.left)
				j.silent("of a message that another Node may have")
				i.End(false)
				j.next()
				j.silent("of a message that another Node may have")
			})
		})
	}
}

// An answer counts from when the Node asked, however late it comes.
func TestALateAnswerToARenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, i := inWork(t, 1)
		j.due(third)
		first := j.word(1, "+WPI")
		j.due(third)
		j.word(1, "+WPI")
		first.renew()
		// The next renewal, and then the end of the 6 seconds after the first one.
		j.due(third)
		j.word(1, "+WPI")
		j.stops(i, third)
	})
}

// Work is done with a message that another Node may have by then: the server
// hears of it all the same, and gives it to nobody once more.
func TestAMessageConfirmedTooLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, i := inWork(t, 1)
		for range 2 {
			j.due(third)
			j.word(1, "+WPI")
		}
		j.stops(i, third)
		i.End(true)
		j.word(1, "+ACK").confirm()
	})
}

// A message that Work is not done with goes to another Node without a wait.
func TestAMessageGoesBackAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, i := inWork(t, 1)
		i.End(false)
		j.word(1, "-NAK")
		// Once: a second one would take it away from the Node that has it by now.
		j.next()
		for range 3 {
			j.passes(third)
			j.silent("of a message that it gave back")
		}
	})
}

// Done is an acknowledgment that arrives.
func TestAConfirmationIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, i := inWork(t, 1)
		i.End(true)
		j.word(1, "+ACK")
		j.next()
		for range 2 {
			j.passes(third - 1)
			j.silent("before its time")
			j.passes(1)
			j.word(1, "+ACK")
		}
		j.passes(third)
		j.silent("of a message after an AckWait without an answer")
	})
}

// A durable consumer that changes its leader hears nothing for a moment.
func TestNobodyHearsTheConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, i := inWork(t, 1)
		i.End(true)
		w := j.word(1, "+ACK")
		j.next()
		for _, pause := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
			w.nobody()
			j.due(pause)
			w = j.word(1, "+ACK")
			j.next() // The Node has looked at the consumer, which has a leader again.
		}
		w.confirm()
		j.calm()
		j.st.Clock.Pass(third)
		j.silent("of a message that is confirmed")
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
	})
}

// A renewal that nobody hears is sent again sooner than the next one is due.
func TestNobodyHearsTheRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _, i := inWork(t, 1)
		j.due(third)
		j.word(1, "+WPI").nobody()
		j.due(250 * time.Millisecond)
		j.word(1, "+WPI").renew()
		j.due(third)
		j.word(1, "+WPI")
		j.due(third)
		j.word(1, "+WPI")
		j.stops(i, third)
	})
}

// A Node that asks for nothing, since Work has all that it can do or waits, learns
// from its renewals that the durable consumer is gone. It creates another one at
// once, or the messages until then would not be read from the latest one on.
func TestARenewalMissesTheConsumer(t *testing.T) {
	for name, n := range map[string]int{"Work is full": 1, "the source is paused": 2} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j, r, i := inWork(t, n)
				if n > 1 {
					i.Pause(true)
				}
				j.due(third)
				created := make(chan struct{})
				j.set(func() {
					j.config = ""
					j.creates = func(h *host, line string) {
						h.reply(line, `{"created":"2027-02-01T00:00:00Z","config":`+short()+`}`)
						close(created)
					}
				})
				j.word(1, "+WPI").nobody()
				j.due(250 * time.Millisecond)
				j.word(1, "+WPI")
				wiretest.Soon(t, created, "another consumer")
				wiretest.Soon(t, i.Stop, "the end of a message that nobody asks for")
				i.End(true)
				j.next()
				j.silent("though the consumer of its message is gone")
				if got := r.States(); len(got) != 1 {
					t.Errorf("the source said %v, want that it is connected", got)
				}
			})
		})
	}
}

// A Node that nobody hears takes no message, which would come again and again. So
// it is where an account imports a stream without the subjects of its
// acknowledgments.
func TestNobodyWouldHearTheNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.deaf = true
		r := ingresstest.Read(t, j.bench("a:1"))
		j.due(250 * time.Millisecond)
		why := r.Away(t)
		if !wiretest.Refused(why, messaging.ReasonBusy) || !strings.Contains(why.Error(), "$JS.ACK.ORDERS.billing.>") {
			t.Errorf("state = %v, want that nobody hears the Node", why)
		}
		j.silent("though nobody hears it")
		j.set(func() { j.deaf = false })
		j.back(r)
		j.next()
	})
}

// A durable consumer that another Node has just created may hear nothing yet.
func TestTheConsumerIsThereForAMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := newJet(t, "a:1")
		j.deaf = true
		r := ingresstest.Read(t, j.bench("a:1"))
		j.armed(250 * time.Millisecond)
		j.set(func() { j.deaf = false })
		j.due(250 * time.Millisecond)
		j.next()
		r.Connected(t)
		if got := r.States(); len(got) != 1 {
			t.Errorf("the source said %v, want that it is connected", got)
		}
	})
}

// A message outlives the connection that brought it.
func TestAMessageOverTwoConnections(t *testing.T) {
	for name, tc := range map[string]struct {
		// away is how long there is no server, and ends what Work says meanwhile.
		away time.Duration
		ends *bool
		want string
	}{
		"Work still has it":                     {time.Second, nil, "+WPI"},
		"Work is done with it":                  {time.Second, new(true), "+ACK"},
		"Work is done with it too late":         {7 * time.Second, new(true), "+ACK"},
		"Work has given it back":                {time.Second, new(false), "-NAK"},
		"Work has given it back too late":       {7 * time.Second, new(false), ""},
		"Work has it too long without a server": {7 * time.Second, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j, r, i := inWork(t, 1)
				j.st.play("a:1", nil)
				j.st.Leave()
				if why := r.Away(t); why.Kind != resilience.KindReset {
					t.Errorf("state = %v, want a reset", why)
				}
				for passed := time.Duration(0); passed < tc.away; passed += 250 * time.Millisecond {
					j.st.Clock.Pass(250 * time.Millisecond)
				}
				if want := tc.away > 6*time.Second; i.Stopped() != want {
					t.Errorf("the consumer wants the message back: %t, want %t", i.Stopped(), want)
				}
				if tc.ends != nil {
					i.End(*tc.ends)
				}
				j.st.play("a:1", j.play)
				j.back(r)
				if tc.want != "" {
					j.word(1, tc.want).confirm()
				}
				if tc.ends == nil {
					i.End(false)
					if tc.want != "" {
						j.word(1, "-NAK").confirm()
					}
				}
				j.next()
				j.silent("though the message has ended")
			})
		})
	}
}

// The server gives a message again when it has not heard the Node in time. Work
// does it once.
func TestAMessageComesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, i := inWork(t, 2)
		j.open.again(1, 2, "1")
		r.None(t, "that it has already")
		j.due(third)
		if w := j.word(1, "+WPI"); w.delivery != 2 {
			t.Errorf("the Node renews delivery %d, want the last one", w.delivery)
		} else {
			w.confirm()
		}
		i.End(true)
		if w := j.word(1, "+ACK"); w.delivery != 2 {
			t.Errorf("the Node confirms delivery %d, want the last one", w.delivery)
		}
		// The answer does not come, but the message once more.
		j.next().again(1, 3, "1")
		if w := j.word(1, "+ACK"); w.delivery != 3 {
			t.Errorf("the Node confirms delivery %d, want the last one", w.delivery)
		} else {
			w.confirm()
		}
		r.None(t, "that it is done with")
	})
}

// What comes again after the Node gave it back is for Work.
func TestAMessageComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, i := inWork(t, 1)
		i.End(false)
		j.word(1, "-NAK")
		j.next().again(1, 2, "1")
		r.Next(t).End(true)
		if w := j.word(1, "+ACK"); w.delivery != 2 {
			t.Errorf("the Node confirms delivery %d, want the last one", w.delivery)
		}
	})
}

// A durable consumer that is deleted takes what it knew of its messages with it.
// Another one with its name gives them out again, and a stream that is created
// anew has other messages under their sequences.
func TestTheMessagesOfAConsumerThatIsGone(t *testing.T) {
	for name, gone := range map[string]func(j *jet, r *ingresstest.Reader){
		"while it runs": func(j *jet, _ *ingresstest.Reader) {
			j.set(func() { j.config = "" })
			j.open.status("409 Consumer Deleted")
			j.due(250 * time.Millisecond)
		},
		"while there is no connection": func(j *jet, r *ingresstest.Reader) {
			j.set(func() { j.created = j.created.Add(time.Hour) })
			j.st.Leave()
			_ = r.Away(t)
			j.due(250 * time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				j, r, i := inWork(t, 2)
				gone(j, r)
				r.Connected(t)
				// One place is free.
				j.next().give(1, "another 1")
				<-i.Stop
				other := r.Next(t)
				if string(other.Value) != "another 1" {
					t.Errorf("Work got %q", other.Value)
				}
				i.End(true)
				other.End(false)
				j.word(1, "-NAK").confirm()
				j.next()
				j.silent("though the consumer of its message is gone")
			})
		})
	}
}

// The server may answer nothing of what the Node says. The Node then asks for no
// more messages at some point.
func TestConfirmationsWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, r, i := inWork(t, 1)
		for seq := 1; ; seq++ {
			i.End(true)
			j.word(seq, "+ACK")
			if seq == mostTold {
				break
			}
			j.next().give(seq+1, "1")
			i = r.Next(t)
		}
		j.silent("though the server answers nothing")
	})
}
