// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBrokersTellNoEpochs checks that a source goes on with a new leader on brokers that
// do not tell a client where an epoch ends.
func TestBrokersTellNoEpochs(t *testing.T) {
	some := kversion.Stable()
	some.SetMaxKeyVersion(int16(kmsg.OffsetForLeaderEpoch), -1)
	bubble(t, 2, append(topics(1, "orders"), kfake.MaxVersions(some)), func(t *testing.T, r *rig) {
		r.lead(0)
		n := r.join()
		n.connected()
		for i, v := range []string{"a", "b", "c", "d"} {
			r.put("orders", 0, v)
			n.has(i + 1)
			r.lead(int32(1 - i%2))
		}
		r.put("orders", 0, "e")
		n.has(5)
		r.through("orders")
		if got, want := texts(n.got()), []string{"a", "b", "c", "d", "e"}; !slices.Equal(got, want) {
			t.Errorf("Work got %q, want %q", got, want)
		}
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
		for _, l := range n.logged() {
			t.Errorf("the log says %+v", l)
		}
	})
}

// TestConnectedOnceItMayRead checks that a source is connected only once the leaders of
// its partitions have let it read there, and that they say so at once, also where there is
// no record yet.
func TestConnectedOnceItMayRead(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		var (
			waits []int32
			began time.Duration
		)
		r.watchRequests(kmsg.Fetch, func(req kmsg.Request) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(waits) == 0 {
				began = time.Since(r.begun)
			}
			waits = append(waits, req.(*kmsg.FetchRequest).MaxWaitMillis)
		})
		refused := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Fetch}, Topic: "orders", Partitions: []int32{1}, Err: kerr.TopicAuthorizationFailed, Count: -1})
		n := r.join()
		n.down(resilience.KindRefused, messaging.ReasonNotReadable)
		r.put("orders", 0, "a")
		n.has(1)
		time.Sleep(time.Minute)
		refused.Remove()
		n.connected()
		if states := n.told(); len(states) != 2 {
			t.Errorf("the states are %+v, want that the Node may not read, and then that it is connected", states)
		}

		n.close(time.Second)
		r.with(func() { waits = nil })
		n = r.join()
		n.connected()
		time.Sleep(2 * time.Second)
		r.with(func() {
			if took := n.told()[0].at - began; took > 100*time.Millisecond {
				t.Errorf("the source was connected %v after its first fetch", took)
			}
			if len(waits) < 3 || waits[0] != 0 || waits[1] != 500 || waits[2] != 500 {
				t.Errorf("the broker was to wait %v milliseconds for records, want that only the first answer comes at once", waits)
			}
		})
	})
}

// TestThrottledFetch checks that a broker which throttles the Node gets no fetch until the
// time is over that it has told, and that the other one and the state do not notice. The
// answer has none of the partitions then.
func TestThrottledFetch(t *testing.T) {
	const throttle = 20 * time.Second
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1)
		n := r.join()
		n.connected()
		var at []time.Duration
		fetches := func() (all []time.Duration) {
			r.with(func() { all = slices.Clone(at) })
			return all
		}
		r.cluster.ControlKey(int16(kmsg.Fetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if r.cluster.CurrentNode() != 0 {
				return nil, nil, false
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			at = append(at, time.Since(r.begun))
			if len(at) > 2 {
				return nil, nil, false
			}
			resp := req.ResponseKind().(*kmsg.FetchResponse)
			resp.ThrottleMillis = int32(throttle / time.Millisecond)
			return resp, nil, true
		})
		r.until("throttled", func() bool { return len(fetches()) == 1 })
		r.put("orders", 0, "a")
		r.put("orders", 1, "b")
		began := time.Now()
		n.has(1)
		if got, took := texts(n.got()), time.Since(began); !slices.Equal(got, []string{"b"}) || took > time.Second {
			t.Errorf("Work got %q after %v, want the record that the other broker has, at once", got, took)
		}
		n.has(2)
		r.through("orders")
		times := fetches()
		for i := range 2 {
			if got := times[i+1] - times[i]; got < throttle || got > throttle+time.Second {
				t.Errorf("the broker got the next fetch after %v, want %v", got, throttle)
			}
		}
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
	})
}

// TestOneBrokerRefusesTheSignIn checks what becomes of a source when one broker of the
// cluster does not know the password that the others take.
func TestOneBrokerRefusesTheSignIn(t *testing.T) {
	opts := append(topics(2, "orders"), kfake.EnableSASL(), kfake.Superuser("PLAIN", signInUser, "the password"))
	bubble(t, 2, opts, func(t *testing.T, r *rig) {
		// The broker that keeps the group is the other one.
		good := r.cluster.CoordinatorFor(group)
		r.lead(good, 1-good)
		asked := r.counts(kmsg.SASLAuthenticate)
		fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.SASLAuthenticate}, Nodes: []int32{1 - good}, TopLevel: true, Err: kerr.SaslAuthenticationFailed, Count: -1})
		n := r.join(func(s *ingress.Subscription) {
			s.Addresses = []string{brokerAt(int(good))}
			s.SignIn.Basic = basicSignIn(v1alpha1.MessagingMechanismPlain, "the password")
		})
		n.down(resilience.KindRefused, messaging.ReasonSignIn)
		if at := n.told()[0].at; at > 2*time.Second {
			t.Errorf("the state has it after %v, want it at once", at)
		}
		n.c.with(func() {
			if f := n.c.fetchers[good]; f == nil || f.trouble.why != nil {
				t.Errorf("the broker that takes the password has the trouble %+v", f)
			}
		})
		before := asked()
		time.Sleep(10 * time.Minute)
		if got := asked() - before; got < 10 || got > 40 {
			t.Errorf("the Node has signed in %d times within 10 minutes, want about 13", got)
		}
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
		fault.Remove()
		n.connected()
	})
}

// TestAnswerForNobody checks that the client reads no answer to a fetch which nobody waits
// for any more: it ends the connection.
func TestAnswerForNobody(t *testing.T) {
	b := newBare(t, 1<<20, 1, "orders")
	from := &io.LimitedReader{R: bytes.NewReader(make([]byte, 100)), N: 100}
	for _, node := range []int32{1, 2} { // one without a fetch, and one that leads nothing
		if err := b.consumer.answers(node, 18, from); !errors.Is(err, errFrame) || from.N != 100 {
			t.Errorf("answers of broker %d = %v with %d bytes left, want %v and nothing read", node, err, from.N, errFrame)
		}
	}
}
