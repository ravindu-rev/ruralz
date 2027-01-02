// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"maps"
	"net/http"
	"testing"
)

// TestDeadLetters runs Nodes that publish a message which cannot succeed to a broker of
// another protocol (docs/architecture/07-multi-protocol.md "How a message ends").
func TestDeadLetters(t *testing.T) {
	ca := newCA(t)
	var brokers []*broker
	for _, k := range kinds() {
		brokers = append(brokers, startBrokerOf(t, k, ca))
	}
	for i, b := range brokers {
		to := brokers[(i+1)%len(brokers)]
		t.Run("from "+b.protocol+" to "+to.protocol, func(t *testing.T) { testOtherProtocol(t, b, to) })
	}
}

// testOtherProtocol: the dead letter has the value, the ID and the content type of the
// message, and each header that the other protocol can carry.
func testOtherProtocol(t *testing.T, b, to *broker) {
	r := &intake{rig: meet(t, b), s: startService(t, b.kind)}
	password := r.top.Canary()
	r.secrets[otherRef] = []byte(password + "\n")
	to.password(t, password)
	rejected := to.topic(t, "rejected")
	r.opens(source{
		name: "crossed", poison: "{action: dead-letter, upstream: rejected}",
		more: (&rig{t: t, b: to, login: otherRef}).upstream("rejected", []string{"timeout: " + unhurried.String()}, []string{"topic: rejected"}),
	})
	topic := b.of("crossed", "created")
	r.begins(topic)
	earlier, _ := r.s.probed("")

	const id = "event-1"
	goes := map[string]string{"content-type": "application/json", "tenant": "acme"}
	stays := map[string]string{"ruralz-dead-letter-code": "of an earlier life"}
	want := map[string]string{
		"ruralz-dead-letter-source": "orders", "ruralz-dead-letter-topic": topic, "ruralz-dead-letter-status": "422", "ruralz-dead-letter-attempts": "1",
	}
	if at := b.position("crossed", topic, earlier); at != "" {
		want["ruralz-dead-letter-position"] = at
	}
	switch to.protocol {
	case "nats":
		// The first one would have the server empty the stream of what it had.
		stays["nats-rollup"], stays["tenant name"], stays["note"] = "all", "a name with a blank", "two\r\nlines"
		want[idHeader] = id // The ID of a message of NATS has another name.
	case "mqtt":
		stays["note"] = "a\ttab"
		want["nats-msg-id"] = id
	case "kafka":
		goes["tenant name"], goes["note"] = "a name with a blank", "größer"
	}
	maps.Copy(want, goes)
	maps.Copy(stays, goes)
	sent := message{topic: topic, key: "k-1", value: `{"n":1}`, id: id, headers: stays}
	b.publish(t, sent)
	r.wants(sent.value).answers(t, http.StatusUnprocessableEntity)
	letter := comes(r.rig, "the dead letter", rejected)
	if letter.value != sent.value || letter.id != id || letter.key != "" || !maps.Equal(letter.headers, want) {
		t.Errorf("there came %+v, want the value %s, the ID %s and the headers %v", letter, sent.value, id, want)
	}
	r.counted("dead_letter", 1)
}
