// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pipe returns one line, the broker's end of it, and a function that gives the
// brokers that the client heard to have ended a connection.
func pipe(t *testing.T) (l *line, far net.Conn, lost func() []int32) {
	t.Helper()
	var all []int32
	ls := newLines(clock.Real(), func(node int32) { all = append(all, node) })
	near, far := net.Pipe()
	l = ls.add(near)
	t.Cleanup(func() {
		_ = l.Close()
		_ = far.Close()
		ls.close()
	})
	return l, far, func() []int32 {
		synctest.Wait()
		return all
	}
}

// TestLineReads checks that the library gets everything that a broker sent before
// it ended the connection, once and in order, however much it reads at a time.
func TestLineReads(t *testing.T) {
	sent := make([]byte, 3*aheadBytes+100)
	for i := range sent {
		sent[i] = byte(i % 251)
	}
	for _, size := range []int{1, 7, aheadBytes - 1, aheadBytes, 2 * aheadBytes} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, far, _ := pipe(t)
				go func() {
					_, _ = far.Write(sent)
					_ = far.Close()
				}()
				var got []byte
				for {
					p := make([]byte, size)
					n, err := l.Read(p)
					got = append(got, p[:n]...)
					if err != nil {
						if !errors.Is(err, io.EOF) {
							t.Errorf("Read = %v, want the end", err)
						}
						break
					}
				}
				if !bytes.Equal(got, sent) {
					t.Errorf("the library got %d bytes, want the %d that the broker sent", len(got), len(sent))
				}
			})
		})
	}
}

// TestLineEnds checks that nothing goes out over a connection that has ended, and
// that the client learns which broker ended it, once, and nothing where the end is
// its own.
func TestLineEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(l *line, far net.Conn)
		lost []int32
	}{
		{"by the broker", func(l *line, far net.Conn) {
			l.ready(7)
			_ = far.Close()
		}, []int32{7}},
		{"by the broker at the end of the sign-in", func(l *line, far net.Conn) {
			_ = far.Close()
			synctest.Wait()
			l.ready(7)
		}, []int32{7}},
		{"by the broker before the sign-in", func(_ *line, far net.Conn) { _ = far.Close() }, nil},
		{"in the middle of a write", func(l *line, far net.Conn) {
			l.ready(7)
			go func() {
				_, _ = io.ReadFull(far, make([]byte, 3))
				_ = far.Close()
			}()
			if n, err := l.Write([]byte("request")); n != 3 || err == nil {
				t.Errorf("Write = %d, %v, want the 3 bytes that the broker read and an error", n, err)
			}
		}, []int32{7}},
		{"by the client", func(l *line, _ net.Conn) {
			l.ready(7)
			_ = l.Close()
		}, nil},
		{"by the time that the library gives an answer", func(l *line, _ net.Conn) {
			l.ready(7)
			_ = l.SetReadDeadline(time.Now())
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, far, lost := pipe(t)
				tc.end(l, far)
				if got := lost(); !slices.Equal(got, tc.lost) {
					t.Errorf("the client heard of the end from the brokers %v, want %v", got, tc.lost)
				}
				if n, err := l.Write([]byte("request")); n != 0 || err == nil {
					t.Errorf("Write = %d, %v, want nothing written and an error", n, err)
				}
			})
		})
	}
}

// TestDeadlineEndsNoWrite checks that a request goes out whole although the
// library stops waiting for an answer meanwhile, as it does after a day on a
// connection without answers.
func TestDeadlineEndsNoWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, far, _ := pipe(t)
		l.ready(7)
		wrote := make(chan error, 1)
		go func() {
			_, err := l.Write([]byte("request"))
			wrote <- err
		}()
		synctest.Wait()
		_ = l.SetReadDeadline(time.Now())
		synctest.Wait()
		got := make([]byte, len("request"))
		if _, err := io.ReadFull(far, got); err != nil || string(got) != "request" {
			t.Errorf("the broker got %q, %v, want the whole request", got, err)
		}
		if err := <-wrote; err != nil {
			t.Errorf("Write = %v", err)
		}
		if _, err := l.Read(got); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("Read = %v, want the end of the time", err)
		}
	})
}

// TestEndedWhileIdle checks that a broker that ends the connections while nothing
// is under way costs no message, though the client may not repeat any.
func TestEndedWhileIdle(t *testing.T) {
	ca := newCA(t)
	for _, tc := range []struct {
		name string
		acks v1alpha1.MessagingAcks
		tls  bool
		// most is how long a message may take. Without answers the client asks first
		// who leads the partition, maybe a second time.
		most time.Duration
	}{
		{"acks all", v1alpha1.MessagingAcksAll, false, 0},
		{"acks leader", v1alpha1.MessagingAcksLeader, false, 0},
		{"acks none", v1alpha1.MessagingAcksNone, false, 2 * askAgain().Least},
		{"TLS", v1alpha1.MessagingAcksAll, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := topics(1, "orders")
			if tc.tls {
				opts = append(opts, kfake.TLS(brokerTLS(t, ca)))
			}
			bubble(t, 1, opts, func(t *testing.T, r *rig) {
				r.set.Acks, r.set.Repeats = tc.acks, 0
				if tc.tls {
					r.set.TLS = trusts(ca)
				}
				r.open()
				for i := range 10 {
					if s := r.must("orders", "", "v"); s.took > tc.most {
						t.Errorf("message %d took %v, want %v at most", i, s.took, tc.most)
					}
					r.settled()
					if n := r.cluster.PartitionInfo("orders", 0).HighWatermark; n != int64(i+1) {
						t.Errorf("the topic has %d records after %d messages", n, i+1)
					}
					time.Sleep(time.Second)
					r.net.drop("")
					r.settled()
				}
				r.wantStates("connected")
			})
		})
	}
}

// TestSilentAfterTheEnd checks that a message waits for a connection no longer
// than the connectTimeout where the broker has ended the one that was there and
// says nothing on the next one.
func TestSilentAfterTheEnd(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "before")
		r.cluster.Control(func(kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			return nil, nil, true
		})
		r.net.drop("")
		r.settled()
		s := r.send("orders", "", "waits")
		r.failed(s, resilience.KindConnect, messaging.ReasonNone)
		if s.took != r.set.ConnectTimeout {
			t.Errorf("the message waited %v, want the connectTimeout of %v", s.took, r.set.ConnectTimeout)
		}
	})
}

// TestBrokerGoesForGood checks how the messages end for a partition whose only
// broker goes away and does not come back: the broker may have the one that was
// under way, and the cluster has nobody for the next one.
func TestBrokerGoesForGood(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1)
		r.open()
		key := keyOf(1, 2)
		r.must("orders", key, "before")
		r.leaders("orders", 2, func(part int32) int32 {
			if part == 1 {
				return noNode
			}
			return 0
		})
		r.net.hush(true)
		under := r.publish(t.Context(), message("orders", key, "under way"))
		r.settled()
		r.net.cut(brokerAt(1), true)
		r.settled()
		r.net.hush(false)
		next := r.send("orders", key, "next")
		_ = under.end()
		r.failed(under, resilience.KindReset, messaging.ReasonNone)
		r.failed(next, resilience.KindRefused, messaging.ReasonBusy)
		for range 10 {
			r.failed(r.send("orders", key, "later"), resilience.KindRefused, messaging.ReasonBusy)
			r.must("orders", keyOf(0, 2), "elsewhere")
		}
		r.wantStates("connected")
	})
}

// brittle is a connection that panics after a read once its bomb is armed.
type brittle struct {
	net.Conn
	bomb *explosive
}

func (c brittle) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.bomb.explode()
	return n, err
}

// TestPanicWhileReading checks that a panic while the client reads from a
// connection ends that connection alone, and not the process.
func TestPanicWhileReading(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		bomb := &explosive{}
		dial := r.set.Dial
		r.set.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return brittle{Conn: conn, bomb: bomb}, nil
		}
		r.set.Repeats = 0
		r.open()
		r.must("orders", "", "before")
		bomb.armed.Store(true)
		s := r.send("orders", "", "under way")
		r.failed(s, resilience.KindReset, messaging.ReasonNone)
		if text := fmt.Sprint(s.err); !strings.Contains(text, "index out of range [3]") || !strings.Contains(text, "kafka.brittle.Read:") {
			t.Errorf("Publish = %q, want the panic and where it came from", text)
		}
		r.must("orders", "", "after")
		if got, want := values(r.stored()), []string{"before", "under way", "after"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
		r.wantStates("connected")
	})
}
