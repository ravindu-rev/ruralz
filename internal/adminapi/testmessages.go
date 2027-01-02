// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package adminapi

import "time"

// TestMessage is the body of POST /test/messages: a message for the event source Source,
// which takes it in the place of one that its broker has
// (docs/architecture/03-data-plane.md "Messages of a test run"). Key, Value and the values of the
// headers are bytes, so JSON has them in base64.
type TestMessage struct {
	Source string `json:"source"`
	// Topic is the topic of Kafka or MQTT, or the subject of NATS.
	Topic string `json:"topic"`
	// Key is the key of a Kafka record; null is a record without one.
	Key []byte `json:"key"`
	// Value is the content; null is a Kafka record without a value.
	Value   []byte       `json:"value"`
	Headers []TestHeader `json:"headers,omitempty"`
	// ContentType is the property of that name of MQTT 5.
	ContentType string `json:"contentType,omitempty"`
	// Time is the time that Kafka or JetStream has for the message.
	Time time.Time `json:"time,omitzero"`
}

// TestHeader is one header of a message or of a dead letter.
type TestHeader struct {
	Name  string `json:"name"`
	Value []byte `json:"value"`
}

// What becomes of a message of /test/messages. All but TestBack are the results that a
// case of ruralz test run can expect.
const (
	// TestDone is a message whose request has succeeded.
	TestDone = "done"
	// TestDeadLetter, TestSkip and TestPause are what onPoison.action of the source does
	// with a message that cannot succeed.
	TestDeadLetter = "dead-letter"
	TestSkip       = "skip"
	TestPause      = "pause"
	// TestBack is a message that the source gave back without an end, since it closes.
	TestBack = "back"
)

// TestOutcome is one NDJSON line of the answer to /test/messages: one each time that the
// message has to wait, for its next attempt or for what it needs, and the last one with what
// became of it.
type TestOutcome struct {
	// Attempts is how many attempts the message has had.
	Attempts int `json:"attempts"`
	// Status and Code are how the last attempt ended, or what holds the message back.
	Status int    `json:"status,omitempty"`
	Code   string `json:"code,omitempty"`
	// Held says that the message waits for something that has no room or is away. That
	// was no attempt.
	Held bool `json:"held,omitempty"`
	// LetterCode and LetterDetail say why the message is no dead letter yet, where that is
	// what it waits for, or why it cannot be one, where its source pauses at it for that.
	// The detail names the field of the Upstream that no letter could be made with, and
	// the rule that broke.
	LetterCode   string `json:"letterCode,omitempty"`
	LetterDetail string `json:"letterDetail,omitempty"`
	// Result is what became of the message; only the last line has it.
	Result string `json:"result,omitempty"`
	// DeadLetter stands beside the result dead-letter.
	DeadLetter *TestLetter `json:"deadLetter,omitempty"`
}

// TestLetter is a dead letter as its Upstream would have published it. The property Content
// Type of MQTT 5 is the header content-type.
type TestLetter struct {
	Upstream string `json:"upstream"`
	Topic    string `json:"topic"`
	// Key is null for a letter without a key, and Value for a Kafka record without a
	// value.
	Key     []byte       `json:"key"`
	Value   []byte       `json:"value"`
	Headers []TestHeader `json:"headers,omitempty"`
}
