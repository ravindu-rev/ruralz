// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// Tests for the /debug/event-sources body (docs/architecture/03-data-plane.md "Admin
// endpoints"): its golden with the member order the document lists, null for what nobody
// knows, and [] for empty lists.

func number(n int32) *int32 { return &n }

func status(n int) *int { return &n }

// sampleEventSources is the value of testdata/eventsources.json: a source of Kafka that
// stands still in three partitions for three causes, one of MQTT that is paused at a
// message, one of NATS that the broker refuses, and one that a Hot Reload has left out.
func sampleEventSources() EventSources {
	return EventSources{EventSources: []EventSourceInfo{
		{
			Name: "orders", Upstream: "events", Protocol: "kafka", Group: "shop", Since: ptr("2027-01-01T12:00:00Z"),
			ErrorKind: ptr("refused"), Reason: ptr("a batch of records does not fit maxFetchBytes"), Lag: count(1290),
			AtWork: 4, Held: []HeldInfo{{Code: ptr("RZ-RL-001"), Messages: 1}, {Code: ptr("RZ-UP-004"), Messages: 1}}, Paused: 2,
			Partitions: []PartitionInfo{
				{
					Topic: ptr("orders.created"), Partition: number(1), NextOffset: count(41), EndOffset: count(1241),
					Stopped: &StoppedInfo{
						Since: ptr("2027-01-01T11:58:20.5Z"), Cause: StoppedPoison, Position: ptr("orders.created/1/41"), Code: ptr("RZ-RT-001"),
						Status: status(404), Attempts: 1,
					},
				},
				{
					Topic: ptr("orders.created"), Partition: number(4), NextOffset: count(7), EndOffset: count(8),
					Stopped: &StoppedInfo{
						Since: ptr("2027-01-01T11:59:00Z"), Cause: StoppedDeadLetter, ErrorKind: ptr("refused"),
						Reason: ptr("the message is larger than the broker takes"), Position: ptr("orders.created/4/7"), Status: status(503), Attempts: 5,
					},
				},
				{
					Topic: ptr("orders.created"), Partition: number(5), NextOffset: count(12),
					Stopped: &StoppedInfo{
						Since: ptr("2027-01-01T12:00:00Z"), Cause: StoppedUnreadable, ErrorKind: ptr("refused"),
						Reason: ptr("a batch of records does not fit maxFetchBytes"), Position: ptr("orders.created/5/12"),
					},
				},
				{Topic: ptr("orders.created"), Partition: number(0), NextOffset: count(90), EndOffset: count(90)},
			},
			PartitionsOmitted: 2,
		},
		{
			Name: "readings", Upstream: "devices", Protocol: "mqtt", Group: "plant", Reading: true, Since: ptr("2027-01-01T08:00:00Z"),
			AtWork: 1, Held: []HeldInfo{}, Paused: 1,
			Partitions: []PartitionInfo{{
				Topic: ptr("plant/7/temperature"),
				Stopped: &StoppedInfo{
					Since: ptr("2027-01-01T11:00:00Z"), Cause: StoppedPoison, Code: ptr("RZ-RT-002"), Status: status(431),
				},
			}},
		},
		{
			Name: "refunds", Upstream: "ledger", Protocol: "nats", Group: "shop", Since: ptr("2027-01-01T12:00:00Z"),
			ErrorKind: ptr("refused"), Reason: ptr("the broker refused the sign-in of the Node"), Held: []HeldInfo{}, Partitions: []PartitionInfo{{}},
		},
		{
			Name: "returns", Upstream: "events", Protocol: "kafka", Group: "shop", Since: ptr("2027-01-01T12:00:10Z"), Ending: true,
			AtWork: 1, Held: []HeldInfo{}, Partitions: []PartitionInfo{},
		},
	}}
}

func TestEventSourcesGoldens(t *testing.T) {
	for _, tt := range []struct {
		file string
		v    EventSources
	}{
		{"eventsources.json", sampleEventSources()},
		{"eventsources-empty.json", EventSources{EventSources: []EventSourceInfo{}}},
	} {
		t.Run(tt.file, func(t *testing.T) {
			got, err := json.Marshal(tt.v)
			if err != nil {
				t.Fatal(err)
			}
			want := golden(t, tt.file)
			if !bytes.Equal(got, want) {
				t.Fatalf("json.Marshal =\n%s\nwant\n%s", got, want)
			}
			var back EventSources
			if err := json.Unmarshal(want, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tt.v) {
				t.Fatalf("round trip = %+v, want %+v", back, tt.v)
			}
		})
	}
}

// TestEventSourcesMemberOrder holds every object of the body to the members and the order
// that the document lists, each always present.
func TestEventSourcesMemberOrder(t *testing.T) {
	doc := json.RawMessage(golden(t, "eventsources.json"))
	sources := member(t, doc, "eventSources")
	source := []string{
		"name", "upstream", "protocol", "group", "reading", "since", "errorKind", "reason", "ending", "lag", "atWork", "held", "paused", "partitions",
		"partitionsOmitted",
	}
	kafka := first(t, sources)
	part := first(t, member(t, kafka, "partitions"))
	for _, tt := range []struct {
		name string
		obj  json.RawMessage
		want []string
	}{
		{"body", doc, []string{"eventSources"}},
		{"source", kafka, source},
		{"source that ends", item(t, sources, 3), source},
		{"held", first(t, member(t, kafka, "held")), []string{"code", "messages"}},
		{"partition", part, []string{"topic", "partition", "nextOffset", "endOffset", "stopped"}},
		{"partition of a source without any", first(t, member(t, item(t, sources, 2), "partitions")), []string{"topic", "partition", "nextOffset", "endOffset", "stopped"}},
		{"stopped", member(t, part, "stopped"), []string{"since", "cause", "errorKind", "reason", "position", "code", "status", "attempts"}},
	} {
		if got := keys(t, tt.obj); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s members = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestEventSourcesNulls checks that what nobody knows of a source is null, never left out
// or 0.
func TestEventSourcesNulls(t *testing.T) {
	b, err := json.Marshal(EventSourceInfo{Name: "orders", Held: []HeldInfo{{Messages: 1}}, Partitions: []PartitionInfo{{Stopped: &StoppedInfo{}}}})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"name":"orders","upstream":"","protocol":"","group":"","reading":false,"since":null,"errorKind":null,"reason":null,"ending":false,` +
		`"lag":null,"atWork":0,"held":[{"code":null,"messages":1}],"paused":0,"partitions":[{"topic":null,"partition":null,"nextOffset":null,"endOffset":null,` +
		`"stopped":{"since":null,"cause":"","errorKind":null,"reason":null,"position":null,"code":null,"status":null,"attempts":0}}],"partitionsOmitted":0}`
	if got := string(b); got != want {
		t.Errorf("json.Marshal =\n%s\nwant\n%s", got, want)
	}
}
