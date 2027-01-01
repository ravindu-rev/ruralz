// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import "github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"

// noSubscriptions is what a device is told that subscribes.
const noSubscriptions = "this server takes messages and sends none"

// subscribe refuses every filter of a SUBSCRIBE: a device publishes, and gets nothing. The
// connection stays, so one that subscribes all the same goes on to publish.
func (c *Conn) subscribe(p *packet.Subscribe) {
	identified := p.Properties.Has(packet.SubscriptionIdentifier)
	codes := make([]packet.ReasonCode, 0, p.Filters.Len())
	for filter := range p.Filters.All() {
		codes = append(codes, c.noSubscription(filter, identified))
	}
	if c.s.hooks.Subscribe != nil {
		c.s.hooks.Subscribe(c.version, codes[0])
	}
	// MQTT-3.8.4-1, MQTT-3.8.4-2, MQTT-3.8.4-6.
	c.reply(noSubscriptions, func(q packet.Properties) packet.Packet {
		return &packet.Suback{ID: p.ID, Properties: q, Codes: codes}
	})
}

// noSubscription returns the reason code that refuses filter, with which the SUBSCRIBE has
// a Subscription Identifier if identified is set. 3.1.1 has one for all.
func (c *Conn) noSubscription(filter string, identified bool) packet.ReasonCode {
	switch {
	case c.version != packet.V5:
		return packet.UnspecifiedError
	case identified:
		return packet.SubscriptionIdentifiersNotSupported
	case packet.Shared(filter):
		return packet.SharedSubscriptionsNotSupported
	case packet.Wildcard(filter):
		return packet.WildcardSubscriptionsNotSupported
	default:
		return packet.ImplementationSpecificError
	}
}

// unsubscribe answers an UNSUBSCRIBE: there is no subscription to end (MQTT-3.10.4-4,
// MQTT-3.10.4-5).
func (c *Conn) unsubscribe(p *packet.Unsubscribe) {
	codes := make([]packet.ReasonCode, p.Filters.Len())
	for i := range codes {
		codes[i] = packet.NoSubscriptionExisted
	}
	c.reply("", func(q packet.Properties) packet.Packet {
		return &packet.Unsuback{ID: p.ID, Properties: q, Codes: codes}
	})
}
