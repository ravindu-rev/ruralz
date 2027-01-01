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
	} {
		if err == nil || strings.Contains(err.Error(), text) {
			t.Errorf("error = %v, want a rule without the text", err)
		}
	}
}
