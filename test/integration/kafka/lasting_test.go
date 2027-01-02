// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testSignInAgain checks that the client signs in again on its open connections
// before a sign-in ends, with a new token and the same SASL extensions where it uses
// those, and that this costs no message: none of them goes out twice.
func testSignInAgain(t *testing.T, c *cluster) {
	const topic, bearerUser = "sign-in-again", "bearer-again"
	c.topic(t, topic, 1, 3)
	c.allow(t, plainUser, kmsg.ACLOperationWrite, topic)
	c.allow(t, bearerUser, kmsg.ACLOperationWrite, topic)
	var (
		tokens atomic.Int64
		both   sync.WaitGroup
	)
	for name, in := range map[string]messaging.SignIn{
		"PLAIN":       basic(plainUser, passwordOf(plainUser), v1alpha1.MessagingMechanismPlain),
		"OAUTHBEARER": extended(bearer(bearerUser, plainLifetime, &tokens), map[string]string{"logicalCluster": "lkc-1a2b3c"}),
	} {
		both.Go(func() {
			set := c.settings(securePort, in)
			set.Repeats = 0
			n := open(t, set)
			send := func() bool {
				_, err := n.send(t.Context(), message(topic, name, "a value"))
				if err != nil {
					t.Errorf("%s: Publish = %v", name, err)
				}
				return err == nil
			}
			if !send() {
				return
			}
			dials := n.dials.Load()
			for end := time.Now().Add(3 * plainLifetime); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if !send() {
					return
				}
			}
			if more := n.dials.Load() - dials; more != 0 {
				t.Errorf("%s: the client connected %d times more", name, more)
			}
			if all := n.told(); len(all) != 1 || !all[0].Connected {
				t.Errorf("%s: the states are %v, want connected alone", name, all)
			}
		})
	}
	both.Wait()
	if n := tokens.Load(); n < 3 {
		t.Errorf("the client asked for %d access tokens, want one for each sign-in", n)
	}
}

// speaker publishes numbered messages with its own key, each once the one before
// has ended.
type speaker struct {
	key string
	// hasty ones give each message so little time that many end before the answer
	// of the broker.
	hasty bool
	// told are the receipts of the messages that arrived, by their value, and
	// ended counts all.
	told  map[string]messaging.Receipt
	ended atomic.Int64
}

func (s *speaker) speak(t *testing.T, n *node, topic string, over *atomic.Bool) {
	for i := 1; !over.Load(); i++ {
		ctx, cancel := t.Context(), func() {}
		if s.hasty {
			ctx, cancel = context.WithTimeout(ctx, time.Duration(1+rand.IntN(20))*time.Millisecond) //nolint:gosec // G404: any time does.
		}
		value := fmt.Sprintf("%s/%d", s.key, i)
		at, err := n.send(ctx, message(topic, s.key, value))
		cancel()
		switch {
		case err == nil:
			s.told[value] = at
		case !s.hasty || !errors.Is(err, context.DeadlineExceeded):
			t.Errorf("Publish(%s) = %v", value, err)
		}
		s.ended.Add(1)
		time.Sleep(20 * time.Millisecond)
	}
}

// speak has n publish the messages of count speakers to topic, every other one
// hasty, until the returned function is called.
func speak(t *testing.T, n *node, topic string, count int) ([]*speaker, func()) {
	var (
		over  atomic.Bool
		under sync.WaitGroup
	)
	all := make([]*speaker, count)
	for i := range all {
		s := &speaker{key: "speaker-" + strconv.Itoa(i), hasty: i%2 == 1, told: map[string]messaging.Receipt{}}
		all[i] = s
		under.Go(func() { s.speak(t, n, topic, &over) })
	}
	return all, func() {
		over.Store(true)
		under.Wait()
	}
}

// heard waits until each of the speakers has ended some messages more.
func heard(t *testing.T, speakers []*speaker) {
	t.Helper()
	for _, s := range speakers {
		from := s.ended.Load()
		until(t, "messages of "+s.key, func() bool { return s.ended.Load() >= from+20 })
	}
}

// testLeadersMove checks that every message arrives once, in order and where its
// receipt says while the partitions get other leaders all the time. A leader has
// often stored a batch by then that the replicas have not confirmed, and says
// nothing but that it leads no more. A source gets all of them meanwhile, each once.
func testLeadersMove(t *testing.T, c *cluster) {
	const topic, partitions = "moves", 3
	c.topic(t, topic, partitions, size)
	n := open(t, c.settings(openPort, messaging.SignIn{}))
	r := (&reader{name: "node-2", book: &book{}}).read(t, c.source(topic, topic))
	speakers, end := speak(t, n, topic, 12)
	defer end()
	heard(t, speakers)
	for round := range 60 {
		c.turn(t, topic, partitions, round)
		c.ready(t, topic, partitions)
	}
	heard(t, speakers)
	end()
	if all := n.told(); len(all) != 1 || !all[0].Connected {
		t.Errorf("the states are %v, want connected alone", all)
	}
	c.account(t, topic, speakers)

	c.through(t, topic, topic)
	stored, got := c.stored(t, topic), r.book.got()
	for part := range int32(partitions) {
		differ(t, "partition "+strconv.Itoa(int(part)),
			came(slices.DeleteFunc(slices.Clone(got), func(j *job) bool { return j.part != part }), topic),
			there(slices.DeleteFunc(slices.Clone(stored), func(r *kgo.Record) bool { return r.Partition != part })))
	}
	r.steady(t)
}

// testBrokersAway checks what becomes of the messages while brokers go and come
// back. As long as one is away alone, every message arrives once, in order and
// where its receipt says, though a broker crashes with requests under way. Only
// where no replica of a partition is left, or too few are, its messages fail, and
// the client stays connected. Once no broker is left the client says so, and so does
// a source, and both connect by themselves again.
func testBrokersAway(t *testing.T, c *cluster) {
	const topic, alone, strict, partitions = "away", "alone", "strict", 6
	c.topic(t, topic, partitions, 3, "min.insync.replicas=2")
	c.topic(t, alone, 3, 1)
	c.topic(t, strict, 1, 3, "min.insync.replicas=3")
	set := c.settings(openPort, messaging.SignIn{})
	set.ConnectTimeout, set.Repeats, set.Timeout = 30*time.Second, 20, 2*time.Minute
	n := open(t, set)
	speakers, end := speak(t, n, topic, 8)
	defer end()

	impatient := c.settings(openPort, messaging.SignIn{})
	impatient.ConnectTimeout = 2 * time.Second
	to := open(t, impatient)
	impatient.Acks = v1alpha1.MessagingAcksLeader
	leader := open(t, impatient)
	keys := map[int32]string{}
	for i := 0; len(keys) < 3; i++ {
		key := strconv.Itoa(i)
		keys[to.must(t, message(alone, key, "before")).Partition] = key
	}
	for _, away := range []struct {
		id      int
		inOrder bool
	}{{2, true}, {3, false}} {
		heard(t, speakers)
		var gone int32
		for part, leader := range c.leaders(t, alone) {
			if leader == away.id {
				gone = part
			}
		}
		c.stop(t, away.id, away.inOrder)
		heard(t, speakers)
		until(t, "the brokers miss it", func() bool { return c.leaders(t, alone)[gone] < 0 })
		if _, err := to.send(t.Context(), message(alone, keys[gone], "during")); err == nil {
			t.Error("a message arrived at a partition without a broker")
		} else {
			failed(t, err, resilience.KindRefused, messaging.ReasonBusy)
		}
		for range 5 {
			if at := to.must(t, message(alone, "", "during")); at.Partition == gone {
				t.Errorf("a message for any partition went to %d, which has no broker", gone)
			}
		}
		_, err := to.send(t.Context(), message(strict, "key", "during"))
		failed(t, err, resilience.KindRefused, messaging.ReasonReplicas)
		leader.must(t, message(strict, "key", "during"))
		c.start(t, away.id)
		c.ready(t, topic, partitions)
		c.ready(t, alone, 3)
		c.ready(t, strict, 1)
		to.must(t, message(alone, keys[gone], "after"))
		to.must(t, message(strict, "key", "after"))
	}
	heard(t, speakers)
	end()
	for _, n := range []*node{n, to, leader} {
		if all := n.told(); len(all) != 1 || !all[0].Connected {
			t.Errorf("the states are %v, want connected alone", all)
		}
	}
	c.account(t, topic, speakers)

	t.Run("all", func(t *testing.T) {
		r := (&reader{name: "node-2", book: &book{}}).read(t, c.source(strict, strict))
		c.through(t, strict, strict)
		r.steady(t)
		before := len(r.book.got())
		var all sync.WaitGroup
		for id := range size {
			all.Go(func() { c.stop(t, id+1, false) })
		}
		all.Wait()
		_, err := to.send(t.Context(), message(topic, "key", "nowhere"))
		failed(t, err, resilience.KindConnect, messaging.ReasonNone)
		until(t, "the client says that it is not connected", func() bool {
			all := to.told()
			last := all[len(all)-1]
			return !last.Connected && last.Err.Kind == resilience.KindConnect
		})
		r.away(t, resilience.KindConnect, messaging.ReasonNone)
		for id := range size {
			all.Go(func() { c.start(t, id+1) })
		}
		all.Wait()
		until(t, "a message arrives", func() bool {
			_, err := to.send(t.Context(), message(topic, "key", "again"))
			return err == nil
		})
		states := to.told()
		if len(states) != 3 || !states[2].Connected {
			t.Errorf("the states are %v, want connected, not connected and connected", states)
		}
		r.connected(t)
		c.ready(t, strict, 1)
		to.must(t, message(strict, "key", "again"))
		if got := values(r.book.has(t, before+1)[before:]); !slices.Equal(got, []string{"again"}) {
			t.Errorf("the source got %q once the brokers were back, want the message that came then", got)
		}
		t.Logf("the states of the source are %v", r.told())
	})
}

// account checks the topic against what its speakers know.
func (c *cluster) account(t *testing.T, topic string, speakers []*speaker) {
	t.Helper()
	type found struct {
		at    messaging.Receipt
		times int
	}
	all := map[string]*found{}
	last := map[string]int{}
	for _, r := range c.stored(t, topic) {
		value := string(r.Value)
		f := all[value]
		if f == nil {
			f = &found{at: messaging.Receipt{Stored: true, Partition: r.Partition, Offset: r.Offset}}
			all[value] = f
		}
		if f.times++; f.times > 1 {
			t.Errorf("%s is there %d times", value, f.times)
		}
		key, number, _ := strings.Cut(value, "/")
		i, err := strconv.Atoi(number)
		if err != nil {
			t.Fatal(err)
		}
		if i <= last[key] {
			t.Errorf("%s comes after %d", value, last[key])
		}
		last[key] = i
	}
	arrived := 0
	for _, s := range speakers {
		arrived += len(s.told)
		for value, at := range s.told {
			switch f := all[value]; {
			case f == nil:
				t.Errorf("%s is missing", value)
			case at.Stored && at != f.at:
				t.Errorf("%s is at %+v, and its receipt says %+v", value, f.at, at)
			}
		}
		t.Logf("%s: %d of %d messages arrived in time", s.key, len(s.told), s.ended.Load())
	}
	t.Logf("the topic has %d records, %d of them with a receipt", len(all), arrived)
}
