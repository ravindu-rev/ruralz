// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// returning has the Work of a Node give the record with the value "bad" back each time
// that it gets it, or panic, until cure is called. times returns when it did so.
func (r *rig) returning(n *node, panics bool) (times func() []time.Time, cure func()) {
	var (
		all  []time.Time
		well bool
	)
	next := n.set.Work
	n.set.Work = func(ctx context.Context, d *ingress.Delivery) bool {
		if string(d.Value) != "bad" {
			return next(ctx, d)
		}
		r.mu.Lock()
		good := well
		if !good {
			all = append(all, time.Now())
		}
		r.mu.Unlock()
		switch {
		case good:
			return next(ctx, d)
		case panics:
			panic("a fault of Work")
		}
		return false
	}
	return func() []time.Time {
			r.settled()
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Clone(all)
		}, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			well = true
		}
}

// TestWorkGivesBack checks what becomes of a record that Work gives back although nobody
// wants it, or with which it panics: Work gets it again, each time later, nothing of it is
// committed until then, and the other partition goes on.
func TestWorkGivesBack(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(fmt.Sprintf("it panics: %t", panics), func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "good", "bad", "behind it")
				n := r.node()
				times, cure := r.returning(n, panics)
				n.open()
				n.connected()
				time.Sleep(20 * time.Minute)
				r.put("orders", 1, "of the other one")
				n.has(2)
				tries := times()
				if len(tries) < 20 {
					t.Errorf("Work got the record %d times within 20 minutes", len(tries))
				}
				paced(t, tries, messaging.Reconnect())
				if got := r.committed(0); got != 1 {
					t.Errorf("the group is at %d, want 1", got)
				}
				cure()
				if got, want := texts(n.has(4)), []string{"good", "of the other one", "bad", "behind it"}; !slices.Equal(got, want) {
					t.Errorf("Work is done with %q, want %q", got, want)
				}
				r.through("orders")
				if got := n.told(); len(got) != 1 || !got[0].Connected {
					t.Errorf("the states are %+v, want that the Node is connected, once", got)
				}
				want := 0
				if panics {
					want = len(times())
				}
				if got := n.logged(); len(got) != want {
					t.Errorf("the log has %d lines, want %d", len(got), want)
				}
				for _, l := range n.logged() {
					if l.level != slog.LevelError || l.attrs["error"] == "" {
						t.Errorf("the log says %+v, want the panic", l)
					}
				}
			})
		})
	}
}

// TestWorkGivesBackUntilTheEnd checks that a record which waits for its next try holds up
// neither the end of the consumer nor another Node that gets its partition.
func TestWorkGivesBackUntilTheEnd(t *testing.T) {
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("the consumer closes: %t", closes), func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "bad")
				r.put("orders", 1, "bad")
				n := r.node()
				times, _ := r.returning(n, false)
				n.open()
				n.connected()
				time.Sleep(20 * time.Minute)
				began := time.Now()
				if closes {
					n.close(time.Hour)
					if took := time.Since(began); took > 100*time.Millisecond {
						t.Errorf("Close took %v, want that it does not wait for the next try", took)
					}
					before := len(times())
					time.Sleep(time.Hour)
					if got := len(times()) - before; got > 0 {
						t.Errorf("Work got the record %d times more after that", got)
					}
					n = r.join()
					n.has(2)
				} else {
					n = r.join()
					n.has(1)
					// The members hear of each other, and then of the partition that is free.
					if took := time.Since(began); took > 2*beatEvery+time.Second {
						t.Errorf("the partition came to the other Node after %v, want %v at most", took, 2*beatEvery)
					}
				}
			})
		})
	}
}

// TestPanicWithRecordsAtWork checks a consumer that begins anew while Work has records:
// they are wanted back, nothing of them is committed, their partitions wait for them, and
// the room counts them until then.
func TestPanicWithRecordsAtWork(t *testing.T) {
	bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
		for part := range int32(3) {
			r.put("orders", part, "1", "2")
		}
		n := r.node()
		n.holds(all)
		n.open()
		n.connected()
		before := n.has(3)
		n.c.with(func() { n.c.room = nil })
		r.until("fallen", func() bool { return len(n.logged()) > 0 })
		r.settled()
		for _, j := range before {
			if j.wanted() {
				t.Errorf("Work may keep %s, which the consumer does not know any more", j.Position)
			}
		}
		n.connected()
		time.Sleep(time.Minute)
		if got := n.got(); len(got) != 3 {
			t.Errorf("Work got %q, and has the record of each partition still", places(got[3:]))
		}
		n.c.with(func() {
			var want int64
			for _, l := range n.c.busy {
				want += l.work.cost
				if l.held != l.work.cost {
					t.Errorf("%s/%d holds %d bytes, want the %d of its record", l.topic, l.part, l.held, l.work.cost)
				}
			}
			for _, l := range n.c.lanes {
				want += l.queued
			}
			if n.c.room.held != want {
				t.Errorf("the records take %d bytes, want %d", n.c.room.held, want)
			}
		})
		n.frees()
		n.has(9)
		r.through("orders")
		if got, want := texts(n.of("orders", 1)), []string{"1", "1", "2"}; !slices.Equal(got, want) {
			t.Errorf("Work got %q of a partition, want %q: the group did not hear of the first one", got, want)
		}
		n.c.with(func() {
			if m := n.c.room; m.held != 0 || m.over != 0 || len(m.lanes) != 3 {
				t.Errorf("the room has %d bytes of records and %d partitions, want none and 3", m.held, len(m.lanes))
			}
		})
	})
}
