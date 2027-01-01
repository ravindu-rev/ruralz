// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestCloseWaitsForEveryMessage checks that a closing client still sends what it
// has taken, wherever the message waits.
func TestCloseWaitsForEveryMessage(t *testing.T) {
	bubble(t, 2, topics(4, "orders", "others"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "v")
		r.net.hush(true)
		fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Metadata}, Topic: "others", Err: kerr.LeaderNotAvailable, Count: -1})
		var all []*sent
		for i := range 30 {
			all = append(all, r.publish(t.Context(), message("orders", fmt.Sprint(i), fmt.Sprint(i))), r.publish(t.Context(), message("others", "", fmt.Sprint(i))))
		}
		time.Sleep(time.Millisecond)
		time.AfterFunc(time.Second, func() {
			fault.Remove()
			r.net.hush(false)
		})
		begun := time.Now()
		r.pub.Close(t.Context())
		if d := time.Since(begun); d < time.Second || d > 3*time.Second {
			t.Errorf("Close took %v, want as long as the messages", d)
		}
		for i, s := range all {
			if err := s.end(); err != nil {
				t.Errorf("message %d: %v", i, err)
			}
		}
		late := r.send("orders", "", "late")
		r.failed(late, resilience.KindConnect, messaging.ReasonNone)
		if !errors.Is(late.err, messaging.ErrClosed) || late.took != 0 {
			t.Errorf("Publish = %v after %v, want ErrClosed at once", late.err, late.took)
		}
	})
}

// TestCloseGivesUp checks how the messages end that a closing client may no
// longer wait for.
func TestCloseGivesUp(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "before")
		r.net.hush(true)
		under := r.publish(t.Context(), message("orders", "", "under way"))
		time.Sleep(time.Millisecond)
		waits := r.publish(t.Context(), message("orders", "", "waits"))
		asks := r.publish(t.Context(), message("absent", "", "asks"))
		time.Sleep(time.Millisecond)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		// Two callers may close a client, and both return when it has closed.
		var both sync.WaitGroup
		for range 2 {
			both.Go(func() {
				r.pub.Close(ctx)
				for name, s := range map[string]*sent{"under way": under, "waiting": waits, "asking": asks} {
					select {
					case <-s.released:
					default:
						t.Errorf("the message that was %s is not released yet", name)
					}
				}
			})
		}
		both.Wait()
		_, _, _ = under.end(), waits.end(), asks.end()
		r.failed(under, resilience.KindReset, messaging.ReasonNone)
		for _, s := range []*sent{waits, asks} {
			r.failed(s, resilience.KindConnect, messaging.ReasonNone)
			if !errors.Is(s.err, messaging.ErrClosed) {
				t.Errorf("Publish = %v, want ErrClosed", s.err)
			}
		}
		r.net.hush(false)
		if got, want := values(r.stored()), []string{"before", "under way"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
	})
}

// mine returns how many goroutines the client has, with those of its library.
func mine() int {
	buf := make([]byte, 16<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		i := strings.LastIndex(g, "created by ")
		if i < 0 {
			continue
		}
		by, _, _ := strings.Cut(g[i:], "\n")
		if strings.Contains(by, "pkg/kgo.") || strings.Contains(by, "sync.(*WaitGroup).Go") || strings.Contains(by, "kafka.(*line)") {
			n++
		}
	}
	return n
}

// TestBounds holds the numbers that the package documentation gives for the
// goroutines, the connections and the memory of a client.
func TestBounds(t *testing.T) {
	const brokers = 3
	for _, acks := range []v1alpha1.MessagingAcks{v1alpha1.MessagingAcksAll, v1alpha1.MessagingAcksLeader, v1alpha1.MessagingAcksNone} {
		t.Run(string(acks), func(t *testing.T) {
			bubble(t, brokers, topics(brokers, "orders"), func(t *testing.T, r *rig) {
				r.set.Acks = acks
				r.lead(0, 1, 2)
				r.open()
				idle := func(when string) {
					r.settled()
					if g, c := mine(), len(r.net.open("")); g != 4 || c != 1 {
						t.Errorf("%s the client has %d goroutines and %d connections, want 4 and 1", when, g, c)
					}
				}
				idle("before the first message")
				r.net.hush(true)
				var all []*sent
				for i := range 300 {
					all = append(all, r.publish(t.Context(), message("orders", fmt.Sprint(i), "v")))
				}
				r.settled()
				if g, c := mine(), len(r.net.open("")); g > 4+5*brokers || c > 1+brokers {
					t.Errorf("with %d messages under way the client has %d goroutines and %d connections, want %d and %d at most", len(all), g, c, 4+5*brokers, 1+brokers)
				}
				r.net.hush(false)
				for _, s := range all {
					if err := s.end(); err != nil {
						t.Error(err)
					}
				}
				time.Sleep(2*idleTimeout + time.Second)
				idle("three minutes after the last message")
			})
		})
	}
	if n := reflect.TypeFor[partition]().Size() + reflect.TypeFor[*partition]().Size(); n > 256 {
		t.Errorf("a partition takes %d bytes, want 256 at most", n)
	}
}
