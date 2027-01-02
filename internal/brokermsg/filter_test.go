// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package brokermsg

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

func TestCheckFilter(t *testing.T) {
	t.Parallel()
	const group = "ruralz"
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		filter   string
		want     error
	}{
		{"a topic of Kafka", kafka, "orders.created", nil},
		{"a wildcard of Kafka", kafka, "orders.*", errKafkaChar},
		{"a pattern of Kafka", kafka, "^orders-", errKafkaChar},
		{"an empty topic of Kafka", kafka, "", errEmpty},

		{"a subject of NATS", nats, "orders.created", nil},
		{"a wildcard of NATS", nats, "orders.*.created", nil},
		{"wildcards alone", nats, "*.*", nil},
		{"a tail of NATS", nats, "orders.>", nil},
		{"every subject", nats, ">", nil},
		{"a wildcard before a tail", nats, "*.>", nil},
		{"a subject of a key-value bucket", nats, "$KV.stock.>", nil},
		{"the longest subject with a wildcard", nats, "*." + strings.Repeat("a", 2046), nil},
		{"a longer subject with a wildcard", nats, "*." + strings.Repeat("a", 2047), errNATSLong},
		{"a wildcard of NATS within a token", nats, "orders.a*", errNATSFilter},
		{"two wildcards of NATS in a token", nats, "orders.**", errNATSFilter},
		{"a tail of NATS within a token", nats, "orders.a>", errNATSFilter},
		{"a tail of NATS before the end", nats, "orders.>.created", errNATSFilter},
		{"an empty token before a wildcard", nats, "orders..*", errNATSToken},
		{"an empty token after a wildcard", nats, "*.", errNATSToken},
		{"white space beside a wildcard", nats, "* .orders", errNATSFilter},
		{"white space in a token", nats, "or ders.*", errNATSChar},
		{"an empty subject", nats, "", errEmpty},
		{"a wildcard of MQTT in NATS", nats, "orders/+", nil},

		{"a topic of MQTT", mqtt, "devices/7/state", nil},
		{"a wildcard of MQTT", mqtt, "devices/+/state", nil},
		{"every level", mqtt, "+/+", nil},
		{"a tail of MQTT", mqtt, "devices/#", nil},
		{"every topic", mqtt, "#", nil},
		{"empty levels beside a wildcard", mqtt, "/+//#", nil},
		{"a topic of the broker", mqtt, "$SYS/#", nil},
		{"a wildcard of MQTT within a level", mqtt, "devices/a+", errMQTTFilter},
		{"a tail of MQTT within a level", mqtt, "devices/a#", errMQTTFilter},
		{"a tail of MQTT before the end", mqtt, "devices/#/state", errMQTTFilter},
		{"a tail of MQTT before an empty level", mqtt, "devices/#/", errMQTTFilter},
		{"a shared subscription", mqtt, "$share/other/devices/#", errMQTTShared},
		{"a control character of MQTT", mqtt, "devices/+/\x00", errMQTTChar},
		{"the longest filter with its group", mqtt, strings.Repeat("a", 65535-len("$share/ruralz/")), nil},
		{"a longer filter with its group", mqtt, strings.Repeat("a", 65536-len("$share/ruralz/")), errMQTTLong},
		{"an empty filter", mqtt, "", errEmpty},

		{"a protocol without topics", v1alpha1.UpstreamProtocolHTTP, "orders", errProtocol},
	} {
		if got := CheckFilter(tc.protocol, group, tc.filter); !errors.Is(got, tc.want) {
			t.Errorf("%s: CheckFilter = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCheckGroup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		protocol v1alpha1.UpstreamProtocol
		group    string
		want     error
	}{
		{kafka, "ruralz.orders/EU", nil},
		{kafka, "", errEmpty},
		{nats, "ruralz-orders_7", nil},
		{nats, "ruralz.orders", errNATSGroup},
		{nats, "ruralz orders", errNATSGroup},
		{nats, "ruralz*", errNATSGroup},
		{nats, "bestellungen-ö", errNATSGroup},
		{nats, "", errEmpty},
		{mqtt, "ruralz.orders ö", nil},
		{mqtt, "ruralz/orders", errMQTTGroup},
		{mqtt, "ruralz+", errMQTTGroup},
		{mqtt, "ruralz#", errMQTTGroup},
		{mqtt, "ruralz\t", errMQTTChar},
		{mqtt, "", errEmpty},
	} {
		if got := CheckGroup(tc.protocol, tc.group); !errors.Is(got, tc.want) {
			t.Errorf("CheckGroup(%s, %q) = %v, want %v", tc.protocol, tc.group, got, tc.want)
		}
	}
}

func TestCheckStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stream string
		want   error
	}{
		{"ORDERS", nil},
		{"KV_stock-7", nil},
		{"bestellungen-ö", nil},
		{strings.Repeat("a", 255), nil},
		{strings.Repeat("a", 256), errStreamLong},
		{"", errEmpty},
		{"ORDERS EU", errStreamChar},
		{"ORDERS\n", errStreamChar},
		{"ORDERS.EU", errStreamChar},
		{"ORDERS*", errStreamChar},
		{">", errStreamChar},
		{"a/b", errStreamChar},
		{`a\b`, errStreamChar},
	} {
		if got := CheckStream(tc.stream); !errors.Is(got, tc.want) {
			t.Errorf("CheckStream(%q) = %v, want %v", tc.stream, got, tc.want)
		}
	}
}

func TestOverlap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		protocol v1alpha1.UpstreamProtocol
		a, b     string
		want     bool
	}{
		{kafka, "orders.created", "orders.created", true},
		{kafka, "orders.created", "orders.Created", false},

		{nats, "orders.created", "orders.created", true},
		{nats, "orders.created", "orders.returned", false},
		{nats, "orders.created", "orders.*", true},
		{nats, "orders.created.eu", "orders.*", false},
		{nats, "orders", "orders.*", false},
		{nats, "orders.created", "orders.>", true},
		{nats, "orders", "orders.>", false},
		{nats, "orders.*.eu", "orders.created.*", true},
		{nats, "orders.*.eu", "orders.created.us", false},
		{nats, "*.created", "orders.>", true},
		{nats, "*", "orders.>", false},
		{nats, "$KV.stock", ">", true},

		{mqtt, "devices/7", "devices/7", true},
		{mqtt, "devices/7", "devices/+", true},
		{mqtt, "devices/", "devices/+", true},
		{mqtt, "devices", "devices/+", false},
		{mqtt, "devices", "devices/#", true},
		{mqtt, "devices/7/state", "devices/#", true},
		{mqtt, "devices/+/state", "devices/7/+", true},
		{mqtt, "devices/+/state", "devices/7/alarm", false},
		{mqtt, "+", "devices/#", true},
		{mqtt, "+", "devices/+", false},
		{mqtt, "#", "/", true},
		{mqtt, "#", "$SYS/uptime", false},
		{mqtt, "+/uptime", "$SYS/uptime", false},
		{mqtt, "$SYS/#", "$SYS/uptime", true},
	} {
		if got := Overlap(tc.protocol, tc.a, tc.b); got != tc.want {
			t.Errorf("Overlap(%s, %q, %q) = %t, want %t", tc.protocol, tc.a, tc.b, got, tc.want)
		}
		if got := Overlap(tc.protocol, tc.b, tc.a); got != tc.want {
			t.Errorf("Overlap(%s, %q, %q) = %t, want %t as the other way round", tc.protocol, tc.b, tc.a, got, tc.want)
		}
	}
}

// TestOverlapIsACommonTopic: of all filters of up to three tokens, two overlap exactly
// when one topic of up to five tokens is for both.
func TestOverlapIsACommonTopic(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		protocol       v1alpha1.UpstreamProtocol
		sep, one, rest string
		parent         bool
	}{
		{nats, ".", "*", ">", false},
		{mqtt, "/", "+", "#", true},
	} {
		takes := func(filter, topic string) bool {
			want, have := strings.Split(filter, p.sep), strings.Split(topic, p.sep)
			if p.protocol == mqtt && strings.HasPrefix(topic, "$") && !strings.HasPrefix(filter, "$") {
				return false
			}
			for i, token := range want {
				switch {
				case token == p.rest:
					return len(have) > i || p.parent && len(have) == i
				case i >= len(have), token != p.one && token != have[i]:
					return false
				}
			}
			return len(want) == len(have)
		}
		topics := sequences(5, p.sep, "a", "$b")
		filters := make([]string, 0, 64)
		for _, f := range sequences(3, p.sep, "a", "$b", p.one, p.rest) {
			if CheckFilter(p.protocol, "g", f) == nil {
				filters = append(filters, f)
			}
		}
		if len(filters) < 30 {
			t.Fatalf("%d filters of %s", len(filters), p.protocol)
		}
		for _, a := range filters {
			for _, b := range filters {
				common := false
				for _, topic := range topics {
					common = common || takes(a, topic) && takes(b, topic)
				}
				if got := Overlap(p.protocol, a, b); got != common {
					t.Errorf("Overlap(%s, %q, %q) = %t, and a common topic there is %t", p.protocol, a, b, got, common)
				}
			}
		}
	}
}

// sequences returns every sequence of up to n of the tokens, joined by sep.
func sequences(n int, sep string, tokens ...string) []string {
	var all []string
	last := []string{""}
	for range n {
		var next []string
		for _, head := range last {
			for _, token := range tokens {
				if head == "" {
					next = append(next, token)
				} else {
					next = append(next, head+sep+token)
				}
			}
		}
		all, last = append(all, next...), next
	}
	return all
}

func TestErrorsOfASourceNeverQuoteTheText(t *testing.T) {
	t.Parallel()
	const text = "orders-of-alice"
	for _, err := range []error{
		CheckFilter(kafka, "g", text+"/"),
		CheckFilter(nats, "g", text+"*"),
		CheckFilter(mqtt, "g", text+"#"),
		CheckFilter(mqtt, "g", "$share/"+text+"/x"),
		CheckGroup(nats, text+"."),
		CheckGroup(mqtt, text+"/"),
		CheckStream(text + "."),
	} {
		if err == nil || strings.Contains(err.Error(), text) {
			t.Errorf("error = %v, want a rule without the text", err)
		}
	}
}
