// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestProduceCodes checks how a message ends, and after how many requests, when
// every broker answers it with the same error code, and whether a refusal says that the
// broker may have the message.
func TestProduceCodes(t *testing.T) {
	const repeats = 2
	type end struct {
		kind   resilience.Kind
		reason messaging.Reason
		// requests is how many go out; 0 is as many as the connectTimeout allows.
		requests int
		// kept says that the broker may have the message all the same.
		kept bool
	}
	refused := func(reason messaging.Reason, requests int) end {
		return end{resilience.KindRefused, reason, requests, false}
	}
	stored := func(reason messaging.Reason, requests int) end {
		return end{resilience.KindRefused, reason, requests, true}
	}
	want := map[*kerr.Error]end{
		kerr.DuplicateSequenceNumber: {resilience.KindNone, messaging.ReasonNone, 1, false},

		kerr.MessageTooLarge:    refused(messaging.ReasonTooLarge, 1),
		kerr.RecordListTooLarge: refused(messaging.ReasonTooLarge, 1),

		kerr.InvalidRecord:       refused(messaging.ReasonInvalid, 1),
		kerr.InvalidTimestamp:    refused(messaging.ReasonInvalid, 1),
		kerr.InvalidRequest:      refused(messaging.ReasonInvalid, 1),
		kerr.InvalidRequiredAcks: refused(messaging.ReasonInvalid, 1),
		kerr.PolicyViolation:     refused(messaging.ReasonInvalid, 1),
		kerr.CorruptMessage:      refused(messaging.ReasonInvalid, 1+repeats),

		kerr.UnsupportedVersion:          refused(messaging.ReasonUnsupported, 1),
		kerr.UnsupportedCompressionType:  refused(messaging.ReasonUnsupported, 1),
		kerr.UnsupportedForMessageFormat: refused(messaging.ReasonUnsupported, 1),

		kerr.TopicAuthorizationFailed:           refused(messaging.ReasonNotAllowed, 1),
		kerr.ClusterAuthorizationFailed:         refused(messaging.ReasonNotAllowed, 1),
		kerr.TransactionalIDAuthorizationFailed: refused(messaging.ReasonNotAllowed, 1),
		kerr.InvalidTopicException:              refused(messaging.ReasonNotAllowed, 1),

		kerr.NotEnoughReplicas:            refused(messaging.ReasonReplicas, 1+repeats),
		kerr.NotEnoughReplicasAfterAppend: stored(messaging.ReasonReplicas, 1+repeats),
		kerr.ThrottlingQuotaExceeded:      refused(messaging.ReasonQuota, 1+repeats),
		kerr.RequestTimedOut:              {resilience.KindTimeout, messaging.ReasonNone, 1 + repeats, false},
		kerr.NetworkException:             {resilience.KindReset, messaging.ReasonNone, 1 + repeats, false},

		kerr.UnknownTopicOrPartition:     stored(messaging.ReasonBusy, 0),
		kerr.UnknownTopicID:              stored(messaging.ReasonBusy, 0),
		kerr.InconsistentTopicID:         stored(messaging.ReasonBusy, 0),
		kerr.LeaderNotAvailable:          stored(messaging.ReasonBusy, 0),
		kerr.NotLeaderForPartition:       stored(messaging.ReasonBusy, 0),
		kerr.BrokerNotAvailable:          stored(messaging.ReasonBusy, 0),
		kerr.ReplicaNotAvailable:         stored(messaging.ReasonBusy, 0),
		kerr.ListenerNotFound:            stored(messaging.ReasonBusy, 0),
		kerr.FencedLeaderEpoch:           stored(messaging.ReasonBusy, 0),
		kerr.UnknownLeaderEpoch:          stored(messaging.ReasonBusy, 0),
		kerr.PreferredLeaderNotAvailable: stored(messaging.ReasonBusy, 0),
		kerr.EligibleLeadersNotAvailable: stored(messaging.ReasonBusy, 0),

		kerr.OutOfOrderSequenceNumber: refused(messaging.ReasonBusy, freeRestarts+1+repeats),
		kerr.UnknownProducerID:        refused(messaging.ReasonBusy, freeRestarts+1+repeats),
		kerr.InvalidProducerEpoch:     refused(messaging.ReasonBusy, freeRestarts+1+repeats),
		kerr.ProducerFenced:           refused(messaging.ReasonBusy, freeRestarts+1+repeats),
		kerr.InvalidProducerIDMapping: refused(messaging.ReasonBusy, freeRestarts+1+repeats),
		kerr.InvalidTxnState:          refused(messaging.ReasonBusy, freeRestarts+1+repeats),
	}
	// A code that this table does not name is one that a broker does not give for
	// a produce request, or one of a later Kafka.
	codes := []*kerr.Error{{Message: "OF_A_LATER_KAFKA", Code: 999}}
	for code := int16(-1); code < 200; code++ {
		if err, ok := errors.AsType[*kerr.Error](kerr.ErrorForCode(code)); ok && err.Code == code {
			codes = append(codes, err)
		}
	}
	named := codesIn(section(t, "How a message ends"))
	for _, code := range codes {
		t.Run(code.Message, func(t *testing.T) {
			w, ok := want[code]
			if !ok {
				w = stored(messaging.ReasonBusy, 1+repeats)
			}
			if named := slices.Contains(named, code.Message); named != ok {
				t.Errorf("the package documentation names the code: %v, want %v", named, ok)
			}
			bubble(t, 1, topics(1, "orders", "others"), func(t *testing.T, r *rig) {
				r.set.Repeats = repeats
				fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Topic: "orders", Err: code, Count: -1})
				r.open()
				s := r.send("orders", "", "v")
				if w.kind == resilience.KindNone {
					if s.err != nil || s.receipt.Stored {
						t.Errorf("Publish = %+v, %v, want no error and no place", s.receipt, s.err)
					}
				} else {
					r.failed(s, w.kind, w.reason)
					if known := (*messaging.Error)(nil); errors.As(s.err, &known) && known.Kept != w.kept {
						t.Errorf("Publish = %v, where the broker may have the message: %t, want %t", s.err, known.Kept, w.kept)
					}
				}
				n := fault.Hits()
				switch {
				case w.requests > 0 && (n != w.requests || s.took > time.Second):
					t.Errorf("%d requests in %v, want %d within a second", n, s.took, w.requests)
				case w.requests == 0 && (s.took != r.set.ConnectTimeout || n < 5 || n > 20):
					t.Errorf("%d requests in %v, want some for the connectTimeout of %v", n, s.took, r.set.ConnectTimeout)
				}
				r.must("others", "", "v")
				fault.Remove()
				time.Sleep(refusalAge)
				r.must("orders", "", "v")
			})
		})
	}
}

// TestWordsOfTheBroker checks that an error has what the broker says about it.
func TestWordsOfTheBroker(t *testing.T) {
	words := "the stock is empty"
	for _, tc := range []struct {
		code  int16
		words *string
		want  string
	}{
		{kerr.InvalidRecord.Code, &words, kerr.InvalidRecord.Error() + " (the stock is empty)"},
		{kerr.InvalidRecord.Code, new(string), kerr.InvalidRecord.Error()},
		{kerr.InvalidRecord.Code, nil, kerr.InvalidRecord.Error()},
		{999, nil, "error code 999: " + kerr.UnknownServerError.Error()},
	} {
		if got := brokerError(tc.code, tc.words); got.Error() != tc.want {
			t.Errorf("brokerError(%d) = %q, want %q", tc.code, got, tc.want)
		}
	}
	if err := brokerError(0, nil); err != nil {
		t.Errorf("brokerError(0) = %v", err)
	}
}

// TestPartitionLeftOut checks a message whose partition the broker's answer does
// not have: it may have the message.
func TestPartitionLeftOut(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		n := 0
		r.cluster.ControlKey(int16(kmsg.Produce), func(req kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			n++
			return req.ResponseKind(), nil, true
		})
		r.open()
		r.failed(r.send("orders", "", "v"), resilience.KindReset, messaging.ReasonNone)
		if n != 1+r.set.Repeats {
			t.Errorf("%d requests, want %d", n, 1+r.set.Repeats)
		}
	})
}

// TestLostConnections checks how a message ends whose connection ends each time
// after its request went out, and that it is there once where only the answer is
// lost.
func TestLostConnections(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "first")
		n := 0
		var gone atomic.Bool
		gone.Store(true)
		r.cluster.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if !gone.Load() {
				return nil, nil, false
			}
			n++
			return nil, errors.New("gone"), true
		})
		r.failed(r.send("orders", "", "lost"), resilience.KindReset, messaging.ReasonNone)
		if n != 1+r.set.Repeats {
			t.Errorf("%d requests, want %d", n, 1+r.set.Repeats)
		}
		gone.Store(false)
		// Now the broker stores the message, and its answer is lost.
		r.net.hush(true)
		s := r.publish(t.Context(), message("orders", "", "second"))
		r.settled()
		r.net.drop("")
		r.settled()
		r.net.hush(false)
		if err := s.end(); err != nil || s.receipt != (messaging.Receipt{Stored: true, Offset: 1}) {
			t.Errorf("Publish = %+v, %v, want the place where the first request put it", s.receipt, err)
		}
		r.must("orders", "", "third")
		if got, want := values(r.stored()), []string{"first", "second", "third"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
		r.wantStates("connected")
	})
}

// TestRefusedAfterALostRequest checks a message whose first request got no answer and
// whose next ones the broker refuses, because too few replicas are in sync. That refusal
// says nothing of the first request, with which the broker may have stored the message.
func TestRefusedAfterALostRequest(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprintf("lost=%t", lost), func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				n := 0
				r.cluster.ControlKey(int16(kmsg.Produce), func(req kmsg.Request) (kmsg.Response, error, bool) {
					r.cluster.KeepControl()
					if n++; n == 1 && lost {
						return nil, errors.New("gone"), true
					}
					asked, resp := req.(*kmsg.ProduceRequest), req.ResponseKind().(*kmsg.ProduceResponse)
					for _, topic := range asked.Topics {
						said := kmsg.ProduceResponseTopic{Topic: topic.Topic, TopicID: topic.TopicID}
						for _, part := range topic.Partitions {
							said.Partitions = append(said.Partitions, kmsg.ProduceResponseTopicPartition{Partition: part.Partition, ErrorCode: kerr.NotEnoughReplicas.Code, BaseOffset: -1})
						}
						resp.Topics = append(resp.Topics, said)
					}
					return resp, nil, true
				})
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, messaging.ReasonReplicas)
				if n != 1+r.set.Repeats {
					t.Errorf("%d requests, want %d", n, 1+r.set.Repeats)
				}
				if messaging.Taken(s.err) != lost {
					t.Errorf("Publish = %v, and the broker may have the message: %t, want %t", s.err, messaging.Taken(s.err), lost)
				}
			})
		})
	}
}

// TestTimeouts checks how long a message waits for a broker that does not answer
// its request, and that the request ends, and with it the hold on the message and
// on those behind it, as soon as nobody waits for the answer.
func TestTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		request, all time.Duration
		repeats      int
		requests     int
		least, most  time.Duration
		released     time.Duration
	}{
		{name: "each request", request: 2 * time.Second, repeats: 2, requests: 3, least: 6 * time.Second, most: 8 * time.Second, released: 8 * time.Second},
		{name: "the message", request: 10 * time.Second, all: 3 * time.Second, repeats: 2, requests: 1, least: 3 * time.Second, most: 3 * time.Second, released: 3 * time.Second},
		{name: "the message while it goes again", request: 2 * time.Second, all: 3 * time.Second, repeats: 2, requests: 2, least: 3 * time.Second, most: 3 * time.Second, released: 5 * time.Second},
		{name: "the message alone", all: 3 * time.Second, repeats: 2, requests: 1, least: 3 * time.Second, most: 3 * time.Second, released: 3 * time.Second},
		{name: "no time set", repeats: 0, requests: 1, least: requestTimeout, most: requestTimeout, released: requestTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.set.RequestTimeout, r.set.Timeout, r.set.Repeats = tc.request, tc.all, tc.repeats
				r.open()
				r.must("orders", "", "first")
				n := 0
				r.watchRequests(kmsg.Produce, func(kmsg.Request) { n++ })
				r.net.hush(true)
				s := r.publish(t.Context(), message("orders", "", "second"))
				<-s.ended
				r.failed(s, resilience.KindTimeout, messaging.ReasonNone)
				r.settled()
				if s.took < tc.least || s.took > tc.most || n != tc.requests {
					t.Errorf("the message ended after %v and %d requests, want %v to %v and %d", s.took, n, tc.least, tc.most, tc.requests)
				}
				<-s.released
				if s.held > tc.released {
					t.Errorf("the message was released after %v, want %v at most", s.held, tc.released)
				}
				r.net.hush(false)
				r.must("orders", "", "third")
				if got, want := values(r.stored()), []string{"first", "second", "third"}; !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
			})
		})
	}
}

// TestNeverSent checks that a message for a broker that is away fails as one that
// never went out, and does not follow later.
func TestNeverSent(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "first")
		r.net.cut("", true)
		r.settled()
		for range 20 {
			s := r.send("orders", "", "lost")
			r.failed(s, resilience.KindConnect, messaging.ReasonNone)
			if s.took != r.set.ConnectTimeout {
				t.Errorf("the message waited %v, want the connectTimeout of %v", s.took, r.set.ConnectTimeout)
			}
		}
		r.net.cut("", false)
		time.Sleep(time.Minute)
		r.must("orders", "", "second")
		if got, want := values(r.stored()), []string{"first", "second"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
	})
}

// TestWaitsBehindALostRequest checks that a message that waits behind a request
// fails as one that never went out, however that request ended.
func TestWaitsBehindALostRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(r *rig)
		kind resilience.Kind
	}{
		{"the connection ends", func(r *rig) { r.net.drop("") }, resilience.KindReset},
		{"no answer in time", func(r *rig) { time.Sleep(r.set.RequestTimeout) }, resilience.KindTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				// No time is left for the next connection, which waits for a moment after
				// one that did not last.
				r.set.Repeats, r.set.RequestTimeout, r.set.ConnectTimeout = 0, 200*time.Millisecond, 100*time.Millisecond
				r.open()
				r.connected()
				r.net.hush(true)
				lost := r.publish(t.Context(), message("orders", "", "lost"))
				r.settled()
				behind := r.publish(t.Context(), message("orders", "", "behind"))
				r.settled()
				tc.lose(r)
				_, _ = lost.end(), behind.end()
				r.failed(lost, tc.kind, messaging.ReasonNone)
				r.failed(behind, resilience.KindConnect, messaging.ReasonNone)
				r.net.hush(false)
				time.Sleep(time.Minute)
				r.must("orders", "", "next")
				if got, want := values(r.stored()), []string{"lost", "next"}; !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
			})
		})
	}
}

// TestBackWithinConnectTimeout checks that a message waits for a broker that is
// away for a moment.
func TestBackWithinConnectTimeout(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "v")
		for range 10 {
			r.net.cut("", true)
			s := r.publish(t.Context(), message("orders", "", "v"))
			time.Sleep(time.Second)
			r.net.cut("", false)
			if err := s.end(); err != nil {
				t.Errorf("Publish = %v", err)
			}
			time.Sleep(time.Minute)
		}
	})
}

// throttled answers every produce request to node that the broker took its
// batches and how long it throttles the client, and counts them.
func (r *rig) throttled(node int32, throttle time.Duration) *int {
	n := new(int)
	r.cluster.ControlKey(int16(kmsg.Produce), func(req kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		if r.cluster.CurrentNode() != node {
			return nil, nil, false
		}
		*n++
		resp := req.ResponseKind().(*kmsg.ProduceResponse)
		resp.ThrottleMillis = int32(throttle / time.Millisecond) //nolint:gosec // G115: a minute at most.
		for _, t := range req.(*kmsg.ProduceRequest).Topics {
			topic := kmsg.NewProduceResponseTopic()
			topic.Topic = t.Topic
			for _, p := range t.Partitions {
				part := kmsg.NewProduceResponseTopicPartition()
				part.Partition = p.Partition
				topic.Partitions = append(topic.Partitions, part)
			}
			resp.Topics = append(resp.Topics, topic)
		}
		return resp, nil, true
	})
	return n
}

// TestThrottle checks that a client whose quota is used up sends nothing until
// the broker lets it, and how its messages end.
func TestThrottle(t *testing.T) {
	t.Run("for a moment", func(t *testing.T) {
		bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
			r.throttled(0, 3*time.Second)
			r.open()
			if s := r.must("orders", "k", "v"); s.took != 0 {
				t.Errorf("the message that used up the quota took %v", s.took)
			}
			if s := r.must("orders", "k", "v"); s.took != 3*time.Second {
				t.Errorf("the next message took %v, want the 3s of the broker", s.took)
			}
		})
	})
	t.Run("for longer", func(t *testing.T) {
		bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
			n := r.throttled(0, time.Minute)
			r.open()
			r.must("orders", "k", "v")
			s := r.send("orders", "k", "v")
			r.failed(s, resilience.KindRefused, messaging.ReasonQuota)
			if s.took != r.set.ConnectTimeout || *n != 1 || messaging.Reached(s.err) {
				t.Errorf("the message waited %v and the client sent %d requests, want %v and 1, and %v to say that no broker has it", s.took, *n, r.set.ConnectTimeout, s.err)
			}
			time.Sleep(time.Minute)
			r.must("orders", "k", "v")
		})
	})
	t.Run("one broker of two", func(t *testing.T) {
		bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
			r.lead(0, 1)
			n := r.throttled(0, time.Minute)
			r.open()
			for range 50 {
				if s := r.must("orders", "", "v"); s.took != 0 {
					t.Errorf("a message that could go elsewhere took %v", s.took)
				}
			}
			r.settled()
			if *n != 1 {
				t.Errorf("the broker that throttles got %d requests, want 1", *n)
			}
		})
	})
}

// TestTooOldBroker checks the state of a client, and how a message ends, with a
// broker that has no headers and no way to ask without creating a topic.
func TestTooOldBroker(t *testing.T) {
	opts := append(topics(1, "orders"), kfake.MaxVersions(kversion.V0_10_2()))
	bubble(t, 1, opts, func(_ *testing.T, r *rig) {
		r.open()
		r.failed(r.send("orders", "", "v"), resilience.KindRefused, messaging.ReasonUnsupported)
		r.wantStates(messaging.ReasonUnsupported.String())
	})
}

// TestOldBrokers checks that a client publishes to every release that it is for.
func TestOldBrokers(t *testing.T) {
	for _, v := range []*kversion.Versions{kversion.V0_11_0(), kversion.V1_1_0(), kversion.V2_0_0(), kversion.V2_8_0(), kversion.V3_9_0(), kversion.Stable()} {
		t.Run(v.VersionGuess(), func(t *testing.T) {
			bubble(t, 2, append(topics(3, "orders"), kfake.MaxVersions(v)), func(t *testing.T, r *rig) {
				r.set.Compression = v1alpha1.MessagingCompressionGzip
				r.open()
				for i := range 20 {
					if s := r.must("orders", fmt.Sprint(i), "v"); !s.receipt.Stored {
						t.Errorf("message %d has no receipt", i)
					}
				}
				r.failed(r.send("absent", "", "v"), resilience.KindRefused, messaging.ReasonUnknownTopic)
			})
		})
	}
}

// TestZstdOnAnOldBroker checks that a client does not send a broker batches that
// it cannot read.
func TestZstdOnAnOldBroker(t *testing.T) {
	bubble(t, 1, append(topics(1, "orders"), kfake.MaxVersions(kversion.V2_0_0())), func(t *testing.T, r *rig) {
		r.set.Compression = v1alpha1.MessagingCompressionZstd
		n := 0
		r.watchRequests(kmsg.Produce, func(kmsg.Request) { n++ })
		r.open()
		for range 10 {
			s := r.send("orders", "", "v")
			r.failed(s, resilience.KindRefused, messaging.ReasonUnsupported)
			if s.took != 0 {
				t.Errorf("the message took %v, want an answer at once", s.took)
			}
		}
		if n != 0 {
			t.Errorf("%d requests went out, want none", n)
		}
		r.wantStates("connected")
	})
}
