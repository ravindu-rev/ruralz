// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package brokerimage names the images of the message brokers that the
// integration suites run in containers
// (docs/engineering/01-tech-stack-and-libraries.md "CI tooling"). Each is pinned by
// the digest of its multi-arch index, its version tag kept beside it: a bump
// changes the tag and the digest together.
package brokerimage

// The images of the project of each broker.
const (
	// Kafka is the newest release of Kafka, and Kafka3 the newest before 4.0.
	Kafka  = "apache/kafka:4.4.0@sha256:833b867a9585a141da455dc2b57431c65cbccb27f11c91f694444cca9f777e0f"
	Kafka3 = "apache/kafka:3.9.2@sha256:05b4616e0702ef2729327705d54ad6b50ea70b271c4b730fabd2320789fb7b02"

	// NATS is the newest release of the server of NATS, and OldestNATS the last
	// release of the oldest line that a Node publishes to.
	NATS       = "nats:2.15.4@sha256:a12897667ebef56d372cf2d3cc18bdea3491c1af362e641e28668f71e83fe23d"
	OldestNATS = "nats:2.9.25@sha256:00e8be056a52303b8462161e443d5dca02115cbbed7562da42943857a33bf385"

	// Mosquitto and Mosquitto20 are the newest release of each line of Mosquitto
	// that its project maintains.
	Mosquitto   = "eclipse-mosquitto:2.1.4-alpine@sha256:fa12172a051310efe5bcb7a6a11b77bd5faacb82cbacd7742aa758bf024fd8e4"
	Mosquitto20 = "eclipse-mosquitto:2.0.23@sha256:6a332cc7a8dbe011cbc076180cbb76b37c6f0f55809682ea08e7980ef0112ad9"
)
