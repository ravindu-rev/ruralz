// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// explosive panics once after somebody armed it: as a compressor, which a sender
// calls, and as a source of randomness, which the session calls too.
type explosive struct{ armed atomic.Bool }

func (e *explosive) explode() {
	if e.armed.CompareAndSwap(true, false) {
		var none []int
		_ = none[3] //nolint:gosec // G602: the fault that the test wants.
	}
}

func (e *explosive) Compress(_ *bytes.Buffer, src []byte, _ ...kgo.CompressFlag) ([]byte, kgo.CompressionCodecType) {
	e.explode()
	return src, kgo.CodecNone
}

func (e *explosive) Uint64() uint64 {
	e.explode()
	return 0
}

// TestPanics checks that a panic on a goroutine of the client ends the messages
// that are under way and not the process, and that the client begins anew.
func TestPanics(t *testing.T) {
	for _, tc := range []struct {
		name string
		// topic and key are those of the message that makes the client panic.
		topic, key string
		where      string
	}{
		{name: "a sender", topic: "orders", key: keyOf(0, 2), where: "kafka.(*batch).encode:"},
		{name: "the session", topic: "others", where: "kafka.(*publisher).draw:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders", "others"), func(t *testing.T, r *rig) {
				bomb := &explosive{}
				r.set.Rand = bomb
				r.lead(0, 1)
				r.open()
				r.pub.pack = bomb
				r.must("orders", keyOf(0, 2), "before")
				r.must("orders", keyOf(1, 2), "before")

				r.net.hush(true)
				away := r.publish(t.Context(), message("orders", keyOf(1, 2), "under way"))
				r.settled()
				behind := r.publish(t.Context(), message("orders", keyOf(1, 2), "behind it"))
				r.settled()
				bomb.armed.Store(true)
				first := r.publish(t.Context(), message(tc.topic, tc.key, "first"))
				for name, s := range map[string]*sent{"under way": away, "behind it": behind, "first": first} {
					<-s.ended
					r.failed(s, resilience.KindReset, messaging.ReasonNone)
					if s.took > time.Millisecond {
						t.Errorf("the message %q waited %v, want an end at once", name, s.took)
					}
					if text := fmt.Sprint(s.err); !strings.Contains(text, "index out of range [3]") || !strings.Contains(text, tc.where) {
						t.Errorf("Publish = %q, want the panic and where it came from, %s", text, tc.where)
					}
				}
				r.settled()
				for name, s := range map[string]*sent{"behind it": behind, "first": first} {
					select {
					case <-s.released:
					default:
						t.Errorf("the message %q is not released", name)
					}
				}
				select {
				case <-away.released:
					t.Error("a message was released whose request is under way")
				default:
				}
				r.net.hush(false)
				<-away.released

				r.must("orders", keyOf(0, 2), "after")
				r.must("orders", keyOf(1, 2), "after")
				r.must("others", "", "after")
				var all []string
				for _, s := range r.told() {
					if s.Connected {
						all = append(all, "connected")
						continue
					}
					all = append(all, s.Err.Kind.String())
				}
				if want := []string{"connected", "reset", "connected"}; !slices.Equal(all, want) {
					t.Errorf("the states are %q, want %q", all, want)
				}
				got := values(r.stored())
				slices.Sort(got)
				if want := []string{"after", "after", "before", "before", "under way"}; !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
				r.pub.mu.Lock()
				defer r.pub.mu.Unlock()
				if r.pub.under != 0 || len(r.pub.all) != 0 {
					t.Errorf("%d messages are still under way", len(r.pub.all))
				}
			})
		})
	}
}

// TestPanicText checks that the error of a panic has no value that could be a part
// of a message.
func TestPanicText(t *testing.T) {
	text := func(f func()) (err error) {
		defer func() { err = fault(recover()) }()
		f()
		return nil
	}
	for name, v := range map[string]any{"string": "the secret of a client", "*errors.errorString": fmt.Errorf("bad key %q", "secret")} {
		got := text(func() { panic(v) }).Error()
		if strings.Contains(got, "secret") || !strings.Contains(got, "kafka.TestPanicText") {
			t.Errorf("fault(%s) = %q, want the type and the place alone", name, got)
		}
	}
}
