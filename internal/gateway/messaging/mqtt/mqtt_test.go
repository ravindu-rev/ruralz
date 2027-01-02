// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// A client of MQTT keeps the rules of every client of a broker.
func TestPublisher(t *testing.T) {
	t.Parallel()
	messagingtest.Run(t, func(t *testing.T) *messagingtest.Bench {
		s, b := wiretest.NewStage(t), newBroker()
		s.Play("a:1", b.serve)
		p := s.Producer("a:1")
		// The tests let the clock go on while the client connects.
		p.ConnectTimeout = time.Hour
		return &messagingtest.Bench{
			Open:         Open,
			Producer:     p,
			Clock:        s.Clock,
			Topic:        "orders/created",
			Received:     b.messages,
			Stop:         func() { s.Play("a:1", nil); s.Leave() },
			Start:        func() { s.Play("a:1", b.serve) },
			Mute:         b.setMute,
			RefuseSignIn: b.setRefuse,
		}
	})
}

// What no broker could take is an error of the configuration. It tells nobody
// the password.
func TestOpenRefusesWhatNoBrokerCouldTake(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("s3cret", 65536/6)
	for _, tc := range []struct {
		name   string
		change func(p *messaging.Producer)
		ok     bool
	}{
		{"no address", func(p *messaging.Producer) { p.Addresses = nil }, false},
		{"acks that MQTT does not have", func(p *messaging.Producer) { p.Acks = "leader" }, false},
		{"a user name that is no UTF-8", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic("\xff", "p") }, false},
		{"a user name with a NUL", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic("a\x00", "p") }, false},
		{"the longest user name", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic(strings.Repeat("u", 65535), "p") }, true},
		{"a longer user name", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic(strings.Repeat("u", 65536), "p") }, false},
		{"the longest password", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic("u", (long + "secret")[:65535]) }, true},
		{"a longer password", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic("u", (long + "secret")[:65536]) }, false},
		{"no password", func(p *messaging.Producer) { p.SignIn.Basic = wiretest.Basic("u", "") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p := wiretest.NewStage(t).Producer("a:1")
				tc.change(&p)
				c, err := Open(p)
				if err == nil {
					c.Close(wiretest.Canceled())
				}
				if (err == nil) != tc.ok {
					t.Errorf("Open = %v", err)
				}
				if err != nil && strings.Contains(err.Error(), "s3cret") {
					t.Errorf("Open = %v, which tells the password", err)
				}
			})
		})
	}
}
