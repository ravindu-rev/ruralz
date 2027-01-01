// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// TestNoConnection checks the state of a source that cannot connect to any broker, when
// it tries again, and that it begins once it can.
func TestNoConnection(t *testing.T) {
	ca, other := newCA(t), newCA(t)
	for _, tc := range []struct {
		name string
		opts []kfake.Opt
		// prepare makes the Node one that cannot connect until well is set.
		prepare func(r *rig, n *node, well *atomic.Bool)
		cure    func(n *node)
		kind    resilience.Kind
		reason  messaging.Reason
		pace    messaging.Pace
		// slow is how long each try takes.
		slow time.Duration
	}{
		{
			name: "nobody listens", kind: resilience.KindConnect, pace: messaging.Reconnect(),
			prepare: func(_ *rig, n *node, _ *atomic.Bool) { n.net.cut("", true) },
			cure:    func(n *node) { n.net.cut("", false) },
		},
		{
			name: "nobody answers a dial", kind: resilience.KindConnect, pace: messaging.Reconnect(), slow: dialTimeout,
			prepare: func(_ *rig, n *node, _ *atomic.Bool) { n.net.silent[""] = true },
			cure:    func(n *node) { n.net.change(func() { n.net.silent[""] = false }) },
		},
		{
			name: "the Node does not trust the brokers", kind: resilience.KindTLS, pace: messaging.Reconnect(),
			opts: []kfake.Opt{kfake.TLS(brokerTLS(t, ca))},
			prepare: func(_ *rig, n *node, well *atomic.Bool) {
				n.set.TLS = func(host string) *tls.Config {
					if well.Load() {
						return trusts(ca)(host)
					}
					return trusts(other)(host)
				}
			},
		},
		{
			name: "the brokers refuse the sign-in", kind: resilience.KindRefused, reason: messaging.ReasonSignIn, pace: messaging.SignInAgain(),
			prepare: func(r *rig, n *node, well *atomic.Bool) {
				r.takes("OAUTHBEARER", 0, func(string) (string, *kerr.Error) {
					if well.Load() {
						return "", nil
					}
					return "not this one", kerr.SaslAuthenticationFailed
				})
				n.set.SignIn.AccessToken = func(context.Context) (string, error) { return "a-token", nil }
			},
		},
		{
			name: "the Node has no credentials", kind: resilience.KindConnect, pace: messaging.Reconnect(),
			prepare: func(r *rig, n *node, well *atomic.Bool) {
				r.takes("OAUTHBEARER", 0, func(string) (string, *kerr.Error) { return "", nil })
				n.set.SignIn.AccessToken = func(context.Context) (string, error) {
					if well.Load() {
						return "a-token", nil
					}
					return "", errors.New("the token endpoint is away")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, append(topics(1, "orders"), tc.opts...), func(t *testing.T, r *rig) {
				var well atomic.Bool
				n := r.node(func(s *ingress.Subscription) { s.Addresses = s.Addresses[:1] })
				tc.prepare(r, n, &well)
				n.open()
				n.down(tc.kind, tc.reason)
				if at := n.told()[0].at; at != tc.slow {
					t.Errorf("the state has it after %v, want %v", at, tc.slow)
				}
				time.Sleep(20 * time.Minute)
				if got := n.told(); len(got) != 1 {
					t.Errorf("the states are %+v, want one", got)
				}
				at := n.net.dialed(brokerAt(0))
				for i := range at {
					at[i] = at[i].Add(-time.Duration(i) * tc.slow)
				}
				if len(at) < 20 {
					t.Errorf("%d dials in 20 minutes", len(at))
				}
				paced(t, at, tc.pace)
				well.Store(true)
				if tc.cure != nil {
					tc.cure(n)
				}
				n.connected()
				if got := n.told(); len(got) != 2 {
					t.Errorf("the states are %+v, want two", got)
				}
			})
		})
	}
}

// TestConnectedWithoutPartitions checks that a Node is connected although the others
// of its group have all partitions.
func TestConnectedWithoutPartitions(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		m := r.join()
		m.connected()
		r.settled()
		if got := len(n.parts()) + len(m.parts()); got != 1 {
			t.Errorf("the Nodes have %d partitions", got)
		}
		time.Sleep(time.Hour)
		for _, x := range []*node{n, m} {
			if states := x.told(); len(states) != 1 {
				t.Errorf("the states are %+v, want one", states)
			}
		}
	})
}

// TestLeaderGoes checks when the state has that a broker is away which leads a
// partition: not while another one may still take over, and then until it is back. The
// other partitions go on.
func TestLeaderGoes(t *testing.T) {
	for _, tc := range []struct {
		name string
		away func(n *network, address string, away bool)
		kind resilience.Kind
	}{
		{"it refuses connections", func(n *network, at string, away bool) { n.cut(at, away) }, resilience.KindConnect},
		{"it says nothing", func(n *network, at string, away bool) {
			n.change(func() { n.silent[at] = away })
			if away {
				n.drop(at)
			}
		}, resilience.KindConnect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
				r.lead(0, 1, 2)
				keeps := r.cluster.CoordinatorFor(group)
				gone := (keeps + 1) % 3
				n := r.join()
				n.connected()
				time.Sleep(time.Minute)
				for i, d := range []time.Duration{electionTime / 2, time.Minute} {
					began := time.Since(r.begun)
					tc.away(n.net, brokerAt(int(gone)), true)
					r.put("orders", gone, "a")
					r.put("orders", keeps, "b")
					n.has(2*i + 1)
					time.Sleep(d)
					states := n.told()
					if d < electionTime {
						if len(states) != 1 {
							t.Errorf("the states are %+v, want that nobody hears of it within %v", states, d)
						}
					} else if last := states[len(states)-1]; last.Connected || last.Err.Kind != tc.kind || last.at-began < electionTime || last.at-began > electionTime+dialTimeout+3*time.Second {
						t.Errorf("the last state is %+v, want that the broker is away after about %v", last, electionTime)
					}
					tc.away(n.net, brokerAt(int(gone)), false)
					n.has(2*i + 2)
					n.connected()
					r.through("orders")
				}
				if states := n.told(); len(states) != 3 {
					t.Errorf("the states are %+v, want three", states)
				}
			})
		})
	}
}

// TestStateSaysWhere checks that the state names the topic or the partition that is in the
// way, and the offset where that is what somebody has to look at.
func TestStateSaysWhere(t *testing.T) {
	refused := func(key kmsg.Key, parts ...int32) func(r *rig) {
		return func(r *rig) {
			r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{key}, Topic: "orders", Partitions: parts, Err: kerr.TopicAuthorizationFailed, Count: -1})
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(r *rig)
		reason  messaging.Reason
		want    string
	}{
		{"a topic is missing", func(r *rig) {
			if err := r.cluster.DeleteTopic("bills"); err != nil {
				r.t.Fatal(err)
			}
		}, messaging.ReasonUnknownTopic, ": bills: UNKNOWN_TOPIC_OR_PARTITION"},
		{"the user may not see a topic", refused(kmsg.Metadata), messaging.ReasonNotReadable, ": orders: TOPIC_AUTHORIZATION_FAILED"},
		{"the user may not read a partition", refused(kmsg.Fetch, 1), messaging.ReasonNotReadable, ": orders/1: TOPIC_AUTHORIZATION_FAILED"},
		{"the group does not take a position", refused(kmsg.OffsetCommit, 0), messaging.ReasonNotReadable, ": orders/0: TOPIC_AUTHORIZATION_FAILED"},
		{"a batch does not fit", func(r *rig) { r.put("orders", 1, "a", string(make([]byte, 900<<10))) }, messaging.ReasonBatch, ": orders/1: offset 1: the batch does not fit in 786432 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "bills", "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "b")
				tc.prepare(r)
				n := r.join(func(s *ingress.Subscription) { s.Topics = []string{"bills", "orders"} })
				n.down(resilience.KindRefused, tc.reason)
				if got := n.state().Err.Error(); !strings.Contains(got, tc.want) {
					t.Errorf("the state is %q, want it with %q", got, tc.want)
				}
			})
		})
	}
}

// TestConsumerFollowsTheLeader checks that a partition which another broker leads from now on goes
// on there, and that nobody hears of it.
func TestConsumerFollowsTheLeader(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1, 2)
		n := r.join()
		n.connected()
		for i := range int32(9) {
			r.lead(i%3, (i+1)%3, 0)
			for part := range int32(3) {
				r.put("orders", part, "a")
			}
			n.has(3*int(i) + 3)
			time.Sleep(time.Duration(i) * 100 * time.Millisecond)
		}
		r.through("orders")
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
		if all := n.logged(); len(all) > 0 {
			t.Errorf("the log says %+v", all)
		}
		if got := len(n.got()); got != 27 {
			t.Errorf("Work got %d records, want 27", got)
		}
	})
}

// TestClusterGoes checks the states of a Node whose brokers are all away for a while,
// and when it dials them.
func TestClusterGoes(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		time.Sleep(time.Minute)
		for i, d := range []time.Duration{time.Second, time.Hour} {
			n.net.cut("", true)
			n.down(resilience.KindConnect, messaging.ReasonNone)
			time.Sleep(d)
			if got := len(n.told()); got != 2*i+2 {
				t.Errorf("there are %d states while the brokers are away: %+v", got, n.told())
			}
			n.net.cut("", false)
			r.put("orders", 0, "a")
			began := time.Now()
			n.connected()
			if took := time.Since(began); took > messaging.Reconnect().Most+2*time.Second {
				t.Errorf("the Node was back after %v", took)
			}
			n.has(i + 1)
			r.through("orders")
		}
		if states := n.told(); len(states) != 5 {
			t.Errorf("the states are %+v, want five", states)
		}
		// Within an hour each broker is dialed twice a minute or so.
		if got := len(n.net.dialed(brokerAt(0))); got > 400 {
			t.Errorf("the Node dialed a broker %d times", got)
		}
	})
}

// TestClusterGoesAtWork checks that the state has one reason for brokers that go away
// while a Node waits for an answer, and none of its own for the question that got none:
// nobody can ask it again before a broker is back.
func TestClusterGoesAtWork(t *testing.T) {
	for name, key := range map[string]kmsg.Key{
		"heartbeat": kmsg.Heartbeat, "commit": kmsg.OffsetCommit, "fetch": kmsg.Fetch, "topics": kmsg.Metadata,
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
				n := r.join()
				n.connected()
				var asked atomic.Bool
				r.cluster.ControlKey(int16(key), func(kmsg.Request) (kmsg.Response, error, bool) {
					asked.Store(true)
					return nil, nil, true
				})
				r.put("orders", 0, "a")
				r.until("asked", asked.Load)
				n.net.cut("", true)
				n.down(resilience.KindConnect, messaging.ReasonNone)
				time.Sleep(time.Hour)
				n.net.cut("", false)
				n.connected()
				r.put("orders", 1, "b")
				n.has(2)
				r.through("orders")
				if states := n.told(); len(states) != 3 {
					t.Errorf("the states are %+v, want three", states)
				}
			})
		})
	}
}

// TestConsumeFromOldBrokers checks that a Node reads from every version of Kafka since
// 0.11, and what the state has for an older one.
func TestConsumeFromOldBrokers(t *testing.T) {
	for _, v := range []*kversion.Versions{
		kversion.V0_11_0(), kversion.V1_0_0(), kversion.V1_1_0(), kversion.V2_0_0(), kversion.V2_1_0(), kversion.V2_2_0(), kversion.V2_3_0(), kversion.V2_4_0(),
		kversion.V2_5_0(), kversion.V2_7_0(), kversion.V2_8_0(), kversion.V3_0_0(), kversion.V3_1_0(), kversion.V3_9_0(), kversion.V4_0_0(), kversion.Stable(),
	} {
		t.Run(v.VersionGuess(), func(t *testing.T) {
			bubble(t, 2, append(topics(3, "orders"), kfake.MaxVersions(v)), func(t *testing.T, r *rig) {
				r.lead(0, 1, 0)
				r.put("orders", 0, "old")
				n := r.join(latest)
				n.connected()
				m := r.join(latest)
				r.spread(3, n, m)
				r.put("orders", 0, "a")
				r.put("orders", 1, "b")
				r.lead(1, 0, 1)
				r.put("orders", 1, "c")
				r.put("orders", 2, "d")
				r.through("orders")
				if got := texts(append(n.got(), m.got()...)); !same(got, []string{"a", "b", "c", "d"}) {
					t.Errorf("Work got %q", got)
				}
				m.close(0)
				r.until("given all partitions", func() bool { return len(n.parts()) == 3 })
				r.put("orders", 2, "e")
				r.through("orders")
				for _, x := range []*node{n, m} {
					if states := x.told(); len(states) != 1 || !states[0].Connected {
						t.Errorf("the states are %+v, want one", states)
					}
					if all := x.logged(); len(all) > 0 {
						t.Errorf("the log says %+v", all)
					}
				}
			})
		})
	}
	t.Run("before 0.11", func(t *testing.T) {
		bubble(t, 1, append(topics(1, "orders"), kfake.MaxVersions(kversion.V0_10_2())), func(t *testing.T, r *rig) {
			n := r.join()
			n.down(resilience.KindRefused, messaging.ReasonUnsupported)
			time.Sleep(10 * time.Minute)
			if states := n.told(); len(states) != 1 {
				t.Errorf("the states are %+v, want one", states)
			}
		})
	})
}
