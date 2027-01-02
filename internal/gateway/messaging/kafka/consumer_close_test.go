// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// hang has no broker answer anything from now on, while the connections stay, until the
// function that it returns is called.
func (r *rig) hang() func() {
	over := make(chan struct{})
	r.cluster.Control(func(kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		if isClosed(over) {
			return nil, nil, false
		}
		r.cluster.SleepControl(func() { <-over })
		return nil, errors.New("gone"), true
	})
	return func() { close(over) }
}

// left closes the writer of the test, and checks that nothing of the consumer is there any
// more, neither a goroutine nor a connection.
func (r *rig) left(n *node, when string) {
	r.t.Helper()
	if r.write != nil {
		r.write.Close()
		r.write = nil
	}
	r.settled()
	if g, c := mine(), len(n.net.open("")); g != 0 || c != 0 {
		r.t.Errorf("%s the consumer has %d goroutines and %d connections, want none", when, g, c)
	}
}

// TestConsumerClosesInTime checks that a consumer which closes has ended within
// ingress.LeaveTime after its context, whatever it is about at that moment and whatever
// its brokers do. It leaves nothing behind, and another Node gets every record that the
// group has not confirmed.
func TestConsumerClosesInTime(t *testing.T) {
	const parts, each = 3, 20
	for _, tc := range []struct {
		name string
		// fail has the brokers not answer, until the function that it returns is called;
		// nil has them go on.
		fail func(r *rig, n *node) func()
	}{
		{name: "the brokers answer"},
		{name: "the brokers are away", fail: func(_ *rig, n *node) func() {
			n.net.cut("", true)
			return func() { n.net.cut("", false) }
		}},
		{name: "nobody answers a dial", fail: func(_ *rig, n *node) func() {
			n.net.change(func() { n.net.silent[""] = true })
			n.net.drop("")
			return func() { n.net.change(func() { n.net.silent[""] = false }) }
		}},
		{name: "no broker answers a request", fail: func(r *rig, _ *node) func() { return r.hang() }},
	} {
		for _, before := range []bool{true, false} {
			if before && tc.fail == nil {
				continue
			}
			for _, after := range []time.Duration{
				0, 100 * time.Microsecond, time.Millisecond, 10 * time.Millisecond, 250 * time.Millisecond, time.Second,
				3 * time.Second, 3300 * time.Millisecond, 20 * time.Second, 70 * time.Second,
			} {
				name := fmt.Sprintf("%s, %v after it opened", tc.name, after)
				if before {
					name = fmt.Sprintf("%s before it opens, %v later", tc.name, after)
				}
				t.Run(name, func(t *testing.T) {
					bubble(t, 2, topics(parts, "orders"), func(t *testing.T, r *rig) {
						r.lead(0, 1, 0)
						for i := range each {
							for part := range int32(parts) {
								r.put("orders", part, strconv.Itoa(i))
							}
						}
						done := 0
						n := r.node(func(s *ingress.Subscription) {
							s.Work = func(ctx context.Context, _ *ingress.Delivery) bool {
								late := time.NewTimer(300 * time.Millisecond)
								defer late.Stop()
								select {
								case <-late.C:
									r.mu.Lock()
									defer r.mu.Unlock()
									done++
									return true
								case <-ctx.Done():
									return false
								}
							}
						})
						back := func() {}
						if before {
							back = tc.fail(r, n)
						}
						c, err := OpenConsumer(n.set)
						if err != nil {
							t.Fatal(err)
						}
						time.Sleep(after)
						if !before && tc.fail != nil {
							back = tc.fail(r, n)
						}
						ended, cancel := context.WithCancel(t.Context())
						cancel()
						began := time.Now()
						c.Close(ended)
						if took := time.Since(began); took > ingress.LeaveTime {
							t.Errorf("it closes after %v, want %v at most", took, ingress.LeaveTime)
						}
						r.left(n, "closed")
						states := len(n.told())
						back()

						var confirmed int64
						for part := range int32(parts) {
							confirmed += max(0, r.committed(part))
						}
						if tc.fail == nil && confirmed != int64(done) || confirmed > int64(done) {
							t.Errorf("the group has %d records confirmed, and Work was done with %d", confirmed, done)
						}
						m := r.join()
						r.through("orders")
						if got, want := len(m.got()), parts*each-int(confirmed); got != want {
							t.Errorf("the next Node got %d records, want the %d others", got, want)
						}
						if got := len(n.told()); got != states {
							t.Errorf("the closed consumer has told %d states more", got-states)
						}
					})
				})
			}
		}
	}
}

// TestConsumerClosesAfterWork checks that a consumer waits for the records at Work, takes
// no other one meanwhile, confirms them, and leaves its group, so that another Node has
// the partitions at once.
func TestConsumerClosesAfterWork(t *testing.T) {
	const parts = 3
	bubble(t, 2, topics(parts, "orders"), func(t *testing.T, r *rig) {
		for part := range int32(parts) {
			r.put("orders", part, "0", "1", "2")
		}
		n := r.node()
		n.holds(all)
		n.open()
		jobs := n.has(parts)
		m := r.node()
		m.holds(all)
		m.open()
		time.Sleep(time.Second) // It has not got any of them yet.
		began := time.Now()
		for i, j := range jobs {
			time.AfterFunc(time.Duration(i+1)*time.Second, func() { j.end(true) })
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		n.c.Close(ctx)
		if took := time.Since(began); took < parts*time.Second || took > parts*time.Second+100*time.Millisecond {
			t.Errorf("it closes after %v, want that it waits %v for Work and no longer", took, parts*time.Second)
		}
		for _, j := range jobs {
			if j.wanted() || j.ctx.Err() == nil && !j.ended {
				t.Errorf("Work shall go on with %s", j.Position)
			}
		}
		for part := range int32(parts) {
			if got := r.committed(part); got != 1 {
				t.Errorf("the group is at %d in partition %d, want the record behind that of Work", got, part)
			}
		}
		left := time.Now()
		r.until("given to the other Node", func() bool { return len(m.parts()) == parts })
		if took := time.Since(left); took > beatEvery+100*time.Millisecond {
			t.Errorf("the other Node got the partitions after %v, want at once", took)
		}
		m.frees()
		r.through("orders")
		for part := range parts {
			if got := texts(m.of("orders", part)); !slices.Equal(got, []string{"1", "2"}) {
				t.Errorf("the other Node got %q of partition %d, want what was left", got, part)
			}
		}
		if got := len(n.got()); got != parts {
			t.Errorf("Work got %d records, want none once the consumer closes", got)
		}
	})
}

// TestConsumerClosesAfterAPanic checks that a consumer which waits to begin anew closes
// without that.
func TestConsumerClosesAfterAPanic(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.falls = true
		n := r.join()
		n.connected()
		n.c.with(func() { n.c.room = nil }) // for who beats time
		n.fallen()
		began := time.Now()
		n.close(0)
		if took := time.Since(began); took >= messaging.Reconnect().Least {
			t.Errorf("it closes after %v, want at once", took)
		}
		if got := n.panics.Count(); got != 1 {
			t.Errorf("the consumer told of %d panics, want 1", got)
		}
	})
}

// TestConsumerClosesWithoutWork checks a Work that does not heed the end of its context:
// the consumer does not wait for it, and what it returns later changes nothing.
func TestConsumerClosesWithoutWork(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "0", "1")
		n := r.node()
		n.holds(all)
		c, err := OpenConsumer(n.set)
		if err != nil {
			t.Fatal(err)
		}
		n.c = c.(*consumer)
		j := n.has(1)[0]
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began := time.Now()
		c.Close(ctx)
		if took := time.Since(began); took < time.Second || took > time.Second+ingress.LeaveTime {
			t.Errorf("it closes after %v, want %v and %v at most", took, time.Second, ingress.LeaveTime)
		}
		if j.wanted() || j.ctx.Err() == nil {
			t.Error("nobody tells Work to end")
		}
		m := r.join()
		r.through("orders")
		if got := texts(m.got()); !slices.Equal(got, []string{"0", "1"}) {
			t.Errorf("the next Node got %q, want the record that Work did not give back too", got)
		}
		m.close(time.Minute)
		j.end(true)
		r.left(n, "once Work has returned")
		if got := r.committed(0); got != 2 {
			t.Errorf("the group is at %d", got)
		}
	})
}

// TestConsumerClosesWhenTheGroupIsBack checks that the last commit goes out at once even
// though the coordinator did not answer until a moment before, so that the clerk waits
// for some time until it tries again.
func TestConsumerClosesWhenTheGroupIsBack(t *testing.T) {
	for _, away := range []time.Duration{10 * time.Second, 30 * time.Second, 40 * time.Second} {
		t.Run(fmt.Sprint("after ", away), func(t *testing.T) {
			bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "0", "1")
				r.lead(0)
				for r.cluster.CoordinatorFor(group) != 1 {
					r.cluster.RehashCoordinators()
				}
				n := r.node()
				n.holds(all)
				n.open()
				j := n.has(1)[0]
				r.settled()
				n.net.cut(brokerAt(1), true)
				j.end(true)
				n.has(2)
				time.Sleep(away)
				if got := r.committed(0); got > 0 {
					t.Fatalf("the group is at %d although its coordinator is away", got)
				}
				n.net.cut(brokerAt(1), false)
				began := time.Now()
				n.close(0)
				if took := time.Since(began); took > ingress.LeaveTime {
					t.Errorf("it closes after %v", took)
				}
				if got := r.committed(0); got != 1 {
					t.Errorf("the group is at %d, want the last commit", got)
				}
			})
		})
	}
}

// TestConsumerBounds holds the numbers that the package documentation gives for the
// goroutines and the connections of a consumer.
func TestConsumerBounds(t *testing.T) {
	const parts = 8
	for leaders := 1; leaders <= 4; leaders++ {
		t.Run(fmt.Sprint(leaders, " leaders"), func(t *testing.T) {
			bubble(t, leaders, topics(parts, "orders"), func(t *testing.T, r *rig) {
				var lead []int32
				for part := range int32(parts) {
					lead = append(lead, part%int32(leaders)) //nolint:gosec // G115: a few.
					r.put("orders", part, "1")
				}
				r.lead(lead...)
				r.write.Close()
				r.write = nil
				n := r.node()
				n.holds(all)
				n.open()
				n.has(parts)
				// The brokers have answered every request but the fetches, which they hold.
				count := func(when string, goroutines, connections int) {
					t.Helper()
					r.settled()
					if g, c := mine(), len(n.net.open("")); g > goroutines || c > connections {
						t.Errorf("%s the consumer has %d goroutines and %d connections, want %d and %d at most", when, g, c, goroutines, connections)
					}
				}
				count("with records at Work", 10+4*leaders+parts, 2*leaders+2)
				// Nobody fetches what Work has had for a while, so the consumer asks how much waits.
				over, asked := make(chan struct{}), 0
				r.cluster.ControlKey(int16(kmsg.ListOffsets), func(kmsg.Request) (kmsg.Response, error, bool) {
					r.cluster.KeepControl()
					asked++
					r.cluster.SleepControl(func() { <-over })
					return nil, nil, false
				})
				time.Sleep(2 * ingress.LagPace)
				count("while it asks how many records wait", 10+5*leaders+parts, 2*leaders+2)
				if asked != leaders {
					t.Errorf("%d leaders were asked how many records wait, want %d", asked, leaders)
				}
				close(over)
				m := r.join()
				r.spread(parts, n, m)
				m.close(0)
				r.until("given the partitions back", func() bool { return len(n.parts()) == parts })
				count("after another Node came and went", 10+4*leaders+parts+1, 2*leaders+3)
				n.frees()
				time.Sleep(2*idleTimeout + time.Second)
				count("three minutes later", 10+4*leaders, leaders+2)
				n.close(time.Second)
				r.left(n, "closed")
			})
		})
	}
}
