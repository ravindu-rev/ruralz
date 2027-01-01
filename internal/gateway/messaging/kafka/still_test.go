// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

// stops has Work hold the first record of a partition that it gets from now on, and
// pause at it where paused is set. The function that it returns waits for that record.
func (n *node) stops(part int, paused bool) func() *job {
	var held *job
	n.holds(func(j *job) bool {
		if held != nil || !strings.HasPrefix(j.Position, "orders/"+strconv.Itoa(part)+"/") {
			return false
		}
		held = j
		if paused {
			go j.Pause(true)
		}
		return true
	})
	return func() *job {
		n.r.t.Helper()
		n.r.until("given the record that it holds", func() bool {
			n.mu.Lock()
			defer n.mu.Unlock()
			return held != nil
		})
		return held
	}
}

// TestWorkTakesAnHour checks that a record which Work has for an hour, or at which it
// pauses for so long, holds up its own partition alone: the others get their records at
// once, the group hears of each of them and of the Node, and the partitions of a Node
// that leaves come to this one. Nothing is lost of the partition and nothing comes
// twice.
func TestWorkTakesAnHour(t *testing.T) {
	const parts, minutes = 6, 60
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("it pauses: %t", paused), func(t *testing.T) {
			bubble(t, 2, topics(parts, "orders"), func(t *testing.T, r *rig) {
				r.lead(0, 1, 0, 1, 0, 1)
				n, m := r.join(), r.join()
				r.spread(parts, n, m)
				n.connected()
				stands, err := strconv.Atoi(strings.TrimPrefix(n.parts()[0], "orders/"))
				if err != nil {
					t.Fatal(err)
				}
				held := n.stops(stands, paused)
				r.put("orders", int32(stands), "1", "2", "3") //nolint:gosec // G115: one of a few.
				j := held()

				beats, fetches := r.counts(kmsg.Heartbeat), r.counts(kmsg.Fetch)
				for i := range minutes {
					if i == minutes/3 {
						m.close(0)
						left := time.Now()
						r.until("given the partitions of the other Node", func() bool { return len(n.parts()) == parts })
						if took := time.Since(left); took > 2*beatEvery {
							t.Errorf("the partitions of the other Node came after %v", took)
						}
					}
					for part := range int32(parts) {
						if int(part) != stands {
							r.put("orders", part, strconv.Itoa(i))
						}
					}
					began := time.Now()
					r.until("through with the others", func() bool {
						at := r.commits()
						for part := range parts {
							if part != stands && at["orders/"+strconv.Itoa(part)] != int64(i)+1 {
								return false
							}
						}
						return true
					})
					if took := time.Since(began); took > commitGap+100*time.Millisecond {
						t.Errorf("the group had the records of minute %d after %v", i, took)
					}
					time.Sleep(time.Minute - time.Since(began))
				}
				if got, least := beats(), minutes*20*9/10; got < least {
					t.Errorf("the group got %d signs of life, want %d at least", got, least)
				}
				// Each broker holds a fetch for half a second where it has nothing. Those of
				// the other Node are beside that.
				if got, most := fetches(), 2*2*60*minutes*3/2; got > most {
					t.Errorf("the brokers got %d fetches, want %d at most", got, most)
				}
				if got := n.of("orders", stands); len(got) != 1 || !j.wanted() || j.ctx.Err() != nil {
					t.Errorf("Work has %q of the partition that stands still, and the record is wanted: %t", places(got), j.wanted())
				}
				if got := r.committed(int32(stands)); got > 0 { //nolint:gosec // G115: see above.
					t.Errorf("the group has the position %d in the partition that stands still", got)
				}
				j.Pause(false)
				j.end(true)
				r.through("orders")
				if got := texts(n.of("orders", stands)); !slices.Equal(got, []string{"1", "2", "3"}) {
					t.Errorf("Work got %q of the partition that stood still, want each record once", got)
				}
				if got, want := len(n.got())+len(m.got()), 3+(parts-1)*minutes; got != want {
					t.Errorf("Work got %d records, want %d", got, want)
				}
				if states, all := n.told(), n.logged(); len(states) != 1 || len(all) > 0 {
					t.Errorf("the states are %+v and the log says %+v, want that the Node is connected, and nothing", states, all)
				}
			})
		})
	}
}

// TestStandsStillBesideFifty checks that a partition that stands still does not keep the
// room from fifty others, of which a batch fits neither beside what it has in its queue
// nor beside a batch of its own: the consumer drops that and reads it again later, and the
// record that Work has takes no more than itself.
func TestStandsStillBesideFifty(t *testing.T) {
	const parts, each, size = 51, 16, 40 << 10
	for _, tc := range []struct {
		name           string
		stands, paused bool
		// within is how long the fifty may take.
		within time.Duration
	}{
		{name: "all run", within: 10 * time.Second},
		{name: "one pauses", stands: true, paused: true, within: 10 * time.Second},
		// For a while nobody can know that it takes long.
		{name: "one takes long", stands: true, within: standTime + 10*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 3, topics(parts, "orders"), func(t *testing.T, r *rig) {
				cl := r.writer(kgo.ProducerBatchMaxBytes(each * (size + 100)))
				var all []*kgo.Record
				for part := range int32(parts) {
					for i := range each {
						all = append(all, &kgo.Record{Topic: "orders", Partition: part, Value: []byte(strings.Repeat(strconv.Itoa(i), size)[:size])})
					}
				}
				if err := cl.ProduceSync(t.Context(), all...).FirstErr(); err != nil {
					t.Fatal(err)
				}
				n := r.node(func(s *ingress.Subscription) { s.MaxFetchBytes = 1 << 20 })
				var held func() *job
				if tc.stands {
					held = n.stops(0, tc.paused)
				}
				began := time.Now()
				n.open()
				r.until("through with the others", func() bool {
					at := r.commits()
					for part := 1; part < parts; part++ {
						if at["orders/"+strconv.Itoa(part)] != each {
							return false
						}
					}
					return true
				})
				if took := time.Since(began); took > tc.within {
					t.Errorf("the others took %v, want %v at most", took, tc.within)
				}
				if tc.stands {
					var held, queued int64
					n.c.with(func() {
						l := n.c.lanes[spot{topic: "orders"}]
						held, queued = l.held, l.queued
					})
					if held > 2*size {
						t.Errorf("the partition that stands still has %d bytes of the room, %d of them in its queue", held, queued)
					}
					if got := len(n.of("orders", 0)); got != 1 {
						t.Errorf("Work got %d records of the partition that stands still", got)
					}
				}
				if held != nil {
					j := held()
					j.Pause(false)
					j.end(true)
				}
				r.through("orders")
				for part := range parts {
					for i, j := range n.of("orders", part) {
						if want := fmt.Sprintf("orders/%d/%d", part, i); j.Position != want || len(j.Value) != size || !strings.HasPrefix(string(j.Value), strconv.Itoa(i)) {
							t.Errorf("Work got %s with %d bytes, want %s", j.Position, len(j.Value), want)
						}
					}
				}
				if got := len(n.got()); got != parts*each {
					t.Errorf("Work got %d records, want %d", got, parts*each)
				}
			})
		})
	}
}
