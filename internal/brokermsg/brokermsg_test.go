// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package brokermsg

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	kafka = v1alpha1.UpstreamProtocolKafka
	nats  = v1alpha1.UpstreamProtocolNATS
	mqtt  = v1alpha1.UpstreamProtocolMQTT
)

func TestIsBroker(t *testing.T) {
	t.Parallel()
	for protocol, want := range map[v1alpha1.UpstreamProtocol]bool{
		kafka: true, nats: true, mqtt: true, "": false,
		v1alpha1.UpstreamProtocolHTTP: false, v1alpha1.UpstreamProtocolGRPC: false, v1alpha1.UpstreamProtocolAI: false,
		v1alpha1.UpstreamProtocolGraphQL: false, v1alpha1.UpstreamProtocolWebSocket: false,
	} {
		if got := IsBroker(protocol); got != want {
			t.Errorf("IsBroker(%q) = %t, want %t", protocol, got, want)
		}
	}
}

func TestCheckTopic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		topic    string
		want     error
	}{
		{"every character of Kafka", kafka, "Orders.created_v1-EU", nil},
		{"the longest topic of Kafka", kafka, strings.Repeat("a", 249), nil},
		{"a longer topic of Kafka", kafka, strings.Repeat("a", 250), errKafkaLong},
		{"an empty topic of Kafka", kafka, "", errEmpty},
		{"one dot in Kafka", kafka, ".", errKafkaDots},
		{"two dots in Kafka", kafka, "..", errKafkaDots},
		{"three dots in Kafka", kafka, "...", nil},
		{"a slash in Kafka", kafka, "orders/created", errKafkaChar},
		{"a letter of Kafka beyond ASCII", kafka, "bestellung-ö", errKafkaChar},
		{"a wildcard in Kafka", kafka, "orders.*", errKafkaChar},

		{"a subject of NATS", nats, "orders.created.EU-1", nil},
		{"a letter of NATS beyond ASCII", nats, "bestellung.ö", nil},
		{"a subject of the server", nats, "$JS.API.INFO", nil},
		{"the longest subject of NATS", nats, strings.Repeat("a", 2048), nil},
		{"a longer subject of NATS", nats, strings.Repeat("a", 2049), errNATSLong},
		{"an empty subject of NATS", nats, "", errEmpty},
		{"a subject with an empty first token", nats, ".orders", errNATSToken},
		{"a subject with an empty last token", nats, "orders.", errNATSToken},
		{"a subject with an empty token within", nats, "orders..created", errNATSToken},
		{"a space in a subject", nats, "orders. created", errNATSChar},
		{"a line break in a subject", nats, "orders\r\ncreated", errNATSChar},
		{"a space beyond ASCII in a subject", nats, "orders\u00a0created", errNATSChar},
		{"a control character in a subject", nats, "orders\x00", errNATSChar},
		{"a subject that is no UTF-8", nats, "orders\xff", errNATSChar},
		{"a wildcard token of NATS", nats, "orders.*", errNATSWild},
		{"a wildcard within a token of NATS", nats, "orders.a*", errNATSWild},
		{"a tail wildcard of NATS", nats, "orders.>", errNATSWild},

		{"a topic of MQTT", mqtt, "devices/7/state", nil},
		{"empty levels of MQTT", mqtt, "/devices//state/", nil},
		{"a space in MQTT", mqtt, "devices/hall 7", nil},
		{"a topic of the broker", mqtt, "$SYS/uptime", nil},
		{"the longest topic of MQTT", mqtt, strings.Repeat("a", 65535), nil},
		{"a longer topic of MQTT", mqtt, strings.Repeat("a", 65536), errMQTTLong},
		{"an empty topic of MQTT", mqtt, "", errEmpty},
		{"a topic of MQTT with U+0000", mqtt, "devices\x00", errMQTTChar},
		{"a control character in MQTT", mqtt, "devices\u0085", errMQTTChar},
		{"a noncharacter in MQTT", mqtt, "devices\ufdd0", errMQTTChar},
		{"a noncharacter of the last plane in MQTT", mqtt, "devices\U0010ffff", errMQTTChar},
		{"a topic of MQTT that is no UTF-8", mqtt, "devices\xff", errMQTTChar},
		{"a level wildcard of MQTT", mqtt, "devices/+/state", errMQTTWild},
		{"a tail wildcard of MQTT", mqtt, "devices/#", errMQTTWild},

		{"a protocol without topics", v1alpha1.UpstreamProtocolHTTP, "orders", errProtocol},
	} {
		if got := CheckTopic(tc.protocol, tc.topic); !errors.Is(got, tc.want) {
			t.Errorf("%s: CheckTopic = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestComputedTopicIsNoneOfTheBroker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		protocol v1alpha1.UpstreamProtocol
		topic    string
		want     error
	}{
		{nats, "$JS.API.INFO", errDollar},
		{mqtt, "$share/group/orders", errDollar},
		{mqtt, "$", errDollar},
		{nats, "orders.$JS", nil},
		{mqtt, "devices/$7", nil},
		{kafka, "orders.created", nil},
		{nats, "orders.*", errNATSWild},
		{mqtt, "", errEmpty},
	} {
		if got := CheckComputedTopic(tc.protocol, tc.topic); !errors.Is(got, tc.want) {
			t.Errorf("CheckComputedTopic(%s, %q) = %v, want %v", tc.protocol, tc.topic, got, tc.want)
		}
	}
}

func TestCheckHeaderName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want error
	}{
		{"content-type", nil},
		{"Nats-TTL", nil},
		{"X_y.z!#$%&'*+-^`|~0", nil},
		{strings.Repeat("a", 256), nil},
		{strings.Repeat("a", 257), errNameLong},
		{"", errToken},
		{"a b", errToken},
		{"a:b", errToken},
		{"ä", errToken},
		{"traceparent", errReserved},
		{"TraceState", errReserved},
		{"Ruralz-Message-Id", errReserved},
		{"Nats-Msg-Id", errReserved},
		{"nats-expected-stream", errReserved},
	} {
		if got := CheckHeaderName(tc.name); !errors.Is(got, tc.want) {
			t.Errorf("CheckHeaderName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCheckText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		text     string
		want     error
	}{
		{"nothing", kafka, "", nil},
		{"a tab in a header of Kafka", kafka, "a\tb", nil},
		{"bytes that are no UTF-8 in Kafka", kafka, "a\xff", nil},
		{"a long value of NATS", nats, strings.Repeat("a", 65536), nil},
		{"CR", kafka, "a\rb", errLines},
		{"LF", nats, "a\nb", errLines},
		{"U+0000", mqtt, "a\x00b", errLines},
		{"letters beyond ASCII in MQTT", mqtt, "a ö 語", nil},
		{"the longest text of MQTT", mqtt, strings.Repeat("a", 65535), nil},
		{"a longer text of MQTT", mqtt, strings.Repeat("a", 65536), errMQTTLong},
		{"a tab in a text of MQTT", mqtt, "a\tb", errMQTTChar},
		{"a noncharacter in a text of MQTT", mqtt, "a\ufffe", errMQTTChar},
		{"bytes that are no UTF-8 in MQTT", mqtt, "a\xff", errMQTTChar},
	} {
		if got := CheckText(tc.protocol, tc.text); !errors.Is(got, tc.want) {
			t.Errorf("%s: CheckText = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCarries checks which headers of a message go on to another broker.
func TestCarries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		header, value     string
		kafka, nats, mqtt bool
	}{
		{"a header that all have", "Partner", "Zoë, a=b", true, true, true},
		{"no value", "x-empty", "", true, true, true},
		{"no name", "", "v", true, false, true},
		{"every sign of a name", "a!#$%&'()*+,-./09;<=>?@AZ[\\]^_`az{|}~", "v", true, true, true},
		{"a colon in the name", "a:b", "v", true, false, true},
		{"a space in the name", "a b", "v", true, false, true},
		{"a letter beyond ASCII in the name", "größe", "v", true, false, true},
		{"a tab in the value", "a", "x\ty", true, true, false},
		{"two lines", "a", "x\r\nNats-Rollup: all", true, false, false},
		{"LF alone", "a", "x\ny", true, false, false},
		{"bytes that are no UTF-8", "a", "x\xff\x00", true, true, false},
		{"a name that is no UTF-8", "a\xff", "v", true, false, false},
		{"a long value", "a", strings.Repeat("v", 65536), true, true, false},
		{"an order to a NATS server", "Nats-Rollup", "all", true, false, true},
		{"one in other letters", "nats-expected-stream", "ORDERS", true, false, true},
		{"a name that only begins like one", "Nats", "v", true, true, true},
		{"another name that does", "NatsServer", "v", true, true, true},
	} {
		for protocol, want := range map[v1alpha1.UpstreamProtocol]bool{kafka: tc.kafka, nats: tc.nats, mqtt: tc.mqtt, v1alpha1.UpstreamProtocolHTTP: false} {
			if got := Carries(protocol, tc.header, tc.value); got != want {
				t.Errorf("%s: Carries(%s) = %t, want %t", tc.name, protocol, got, want)
			}
		}
	}
}

// TestCheckHeader checks which rule a header breaks that somebody publishes. An order to a NATS
// server is one that a publisher may give.
func TestCheckHeader(t *testing.T) {
	t.Parallel()
	const http = v1alpha1.UpstreamProtocolHTTP
	for _, tc := range []struct {
		name          string
		protocol      v1alpha1.UpstreamProtocol
		header, value string
		want          error
	}{
		{"any bytes of Kafka", kafka, "a\xff", "\r\n\x00", nil},
		{"no name of Kafka", kafka, "", "", nil},
		{"a header of NATS", nats, "a!b~", "x\ty\xff", nil},
		{"an order to a NATS server", nats, "Nats-Expected-Stream", "ORDERS", nil},
		{"no name of NATS", nats, "", "v", errNATSName},
		{"a colon in a name of NATS", nats, "a:b", "v", errNATSName},
		{"a space in a name of NATS", nats, "a b", "v", errNATSName},
		{"a letter beyond ASCII in a name of NATS", nats, "größe", "v", errNATSName},
		{"CR in a value of NATS", nats, "a", "x\ry", errNATSValue},
		{"LF in a value of NATS", nats, "a", "x\ny", errNATSValue},
		{"a user property of MQTT", mqtt, "größe in mm", "7", nil},
		{"no name of MQTT", mqtt, "", "v", nil},
		{"a tab in a name of MQTT", mqtt, "a\tb", "v", errMQTTChar},
		{"a tab in a value of MQTT", mqtt, "a", "x\ty", errMQTTChar},
		{"a long value of MQTT", mqtt, "a", strings.Repeat("v", 65536), errMQTTLong},
		{"a protocol without messages", http, "a", "v", errProtocol},
	} {
		if got := CheckHeader(tc.protocol, tc.header, tc.value); !errors.Is(got, tc.want) {
			t.Errorf("%s: CheckHeader = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIDHeader(t *testing.T) {
	t.Parallel()
	for protocol, want := range map[v1alpha1.UpstreamProtocol]string{kafka: "ruralz-message-id", nats: "Nats-Msg-Id", mqtt: "ruralz-message-id"} {
		if got := IDHeader(protocol); got != want {
			t.Errorf("IDHeader(%s) = %q, want %q", protocol, got, want)
		}
	}
}

func TestErrorsNeverQuoteTheText(t *testing.T) {
	t.Parallel()
	const text = "orders-of-alice"
	for _, err := range []error{
		CheckComputedTopic(kafka, text+"/"),
		CheckComputedTopic(nats, text+".*"),
		CheckComputedTopic(mqtt, text+"/#"),
		CheckComputedTopic(mqtt, "$"+text),
		CheckHeaderName(text + " "),
		CheckText(kafka, text+"\n"),
		CheckText(mqtt, text+"\t"),
		CheckHeader(nats, text+":", ""),
		CheckHeader(nats, "a", text+"\n"),
		CheckHeader(mqtt, text+"\t", ""),
	} {
		if err == nil || strings.Contains(err.Error(), text) {
			t.Errorf("error = %v, want a rule without the text", err)
		}
	}
}
