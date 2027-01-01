---
id: ADR-0013
title: "Messaging clients: franz-go, nats.go JetStream and paho.golang, with Ruralz's own MQTT server"
status: accepted
---

# ADR-0013: Messaging clients: franz-go, nats.go JetStream and paho.golang, with Ruralz's own MQTT server

## Context and problem statement

Ruralz Gateway (`ruralzd`) carries messages in three ways ([Multi-protocol](../architecture/07-multi-protocol.md#kafka-nats-jetstream-and-mqtt)). An HTTP Route publishes to a `kafka`, `nats` or `mqtt` Upstream. An event source consumes the topics of such an Upstream, and devices publish to an MQTT listener of the Node itself, both Planned (M4: Event ingress). Each message stays inside the Route, Policy and Filter Chain model, and Ruralz stores no events (product non-goal 5, [Vision](../vision/01-vision-and-positioning.md#product-non-goals)).

Which Go libraries speak Kafka, NATS JetStream and MQTT inside a `CGO_ENABLED=0` binary, what serves the devices, and should Ruralz Gateway also proxy broker wire protocols?

## Decision drivers

- **Gates G1 to G3** and criteria S1 to S7 ([Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)): pure Go, a G2 license, maintenance.
- **Protocol completeness (S5)**: current Kafka releases and KIPs, JetStream pull consumers, MQTT 5.
- **Confirmed publishing**: the Node answers 202 only once the broker confirmed the message, so a client MUST report that and MUST bound what it buffers.
- **Disposable Nodes (P3, P4)**: rebalancing through the broker, never Node-to-Node traffic, and no session or queue state that outlives a connection.
- **A request for each message** (the exception to P7 of [ADR-0020](0020-per-message-routing.md)): a message that is consumed or that a device publishes runs the request Phases of its Route, and is confirmed only after its request has ended.
- **Untrusted devices**: what a device sends is untrusted before its sign-in and after it, so its server MUST bound memory and time for each connection as the Node does for HTTP clients ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)).

## Considered options

1. **franz-go, nats.go `jetstream`, paho.golang and Ruralz's own MQTT server, mediation only**: franz-go ([source](https://github.com/twmb/franz-go)), nats.go ([source](https://github.com/nats-io/nats.go/blob/main/jetstream/README.md)), paho.golang ([source](https://github.com/eclipse-paho/paho.golang)), and Ruralz code that serves the devices.
2. **mochi-mqtt as the embedded MQTT server** ([source](https://github.com/mochi-mqtt/server)).
3. **External MQTT brokers only**: devices connect to a broker beside Ruralz, and an event source consumes from it.
4. **IBM/sarama for Kafka** ([source](https://github.com/IBM/sarama)).
5. **segmentio/kafka-go for Kafka** ([source](https://github.com/segmentio/kafka-go)).
6. **Legacy JetStream API in the `nats` package** ([source](https://github.com/nats-io/nats.go)).
7. **paho.mqtt.golang as the MQTT client** ([source](https://github.com/eclipse-paho/paho.mqtt.golang)).
8. **Native Kafka wire-protocol proxying**: `ruralzd` speaks the Kafka protocol to clients and forwards to brokers ([source](https://kafka.apache.org/protocol)).

## Decision outcome

Chosen option: "franz-go, nats.go `jetstream`, paho.golang and Ruralz's own MQTT server, mediation only", because each library covers its protocol most completely among the researched Go libraries and passes G2, because the part of an MQTT server that Ruralz needs is small and has to keep the bounds of the Node, and because mediation keeps every message on a Route. It is the Messaging row of [pack section 7](../_meta/foundation-pack.md#7-technology-decisions-fixed-details-in-docsengineering01-tech-stack-and-librariesmd-and-adrs).

| Concern | Library, floor | Rules | License | Planned |
|---|---|---|---|---|
| Kafka | `github.com/twmb/franz-go` v1.22.x with its module `pkg/kmsg` v1.15.x | The library connects, signs in and speaks the newest version of the protocol that a broker knows. The Node makes the batches, repeats and numbers them itself on the library's plain produce requests: one request per broker at a time, nothing lingers, and each message has its own repeats, time and reason. The library's producer ends every record that waits for a partition with one that the broker refuses for good, splits no batch over `max.message.bytes`, and holds a batch of unknown outcome without end ([source](https://github.com/twmb/franz-go/blob/v1.22.5/pkg/kgo/sink.go)). With `acks: all` the producer is idempotent. A record keeps its `limits.maxBufferedBytes` reservation until its batch has ended, even after its request has. The Nodes of an event source are a consumer group of the classic protocol with the library's cooperative-sticky balancer, and an offset is committed after the request of its record. For them too the Node sends plain requests: it joins the group, commits and fetches itself, and it reads an answer from the connection batch by batch and unpacks each one only within `maxFetchBytes`. The library's consumer reads and unpacks a whole answer before anybody can say that there is no room for it ([source](https://github.com/twmb/franz-go/blob/v1.22.5/pkg/kgo/source.go)) ([Reading a Kafka topic](../architecture/07-multi-protocol.md#reading-a-kafka-topic)) | BSD-3-Clause | Consuming Planned (M4: Event ingress) |
| NATS | `github.com/nats-io/nats.go` v1.56.x with `nats-io/nkeys` v0.5.x; of its `jetstream` package the error type of the API alone | The library signs in to a server and reads the connection. The Node writes each message beneath it, within its deadline, and awaits the `PubAck` of the stream at `_INBOX.ruralz.>`, or with `acks: none` that the message is written. The Node alone repeats it, chooses the server and connects again, so nothing waits in a buffer of the library. Event sources are durable pull consumers with explicit acknowledgment. For them the Node speaks the JetStream API itself over the connection of the library: it asks for a message alone that it has no room for beside others, goes on at the next server before one shuts down, and knows which confirmation has arrived ([Reading a JetStream stream](../architecture/07-multi-protocol.md#reading-a-jetstream-stream)). Needs nats-server 2.9.0 or newer ([source](https://github.com/nats-io/nats.go/blob/main/jetstream/README.md)) | Apache-2.0 | Consuming Planned (M4: Event ingress) |
| MQTT client | Repository `eclipse-paho/paho.golang`, module `github.com/eclipse/paho.golang` v0.24.x, package `paho` without `autopaho` | `mqtt` Upstreams and event sources, toward MQTT 5 brokers alone. The library signs in to a broker and reads the connection; the Node writes its messages beneath it, keeps the Receive Maximum, Maximum QoS, Maximum Packet Size and Retain Available of the broker, and awaits the PUBACK of a publish of QoS 1. Each connection has a Client Identifier of its own, a clean start and Session Expiry Interval 0, so nothing of it outlives it (P4). The Node itself connects again and queues nothing meanwhile, so it has no use for `autopaho`. Event sources take shared subscriptions at QoS 1. For them the Node reads the messages itself, each once it has room for it, and holds the broker to its own Receive Maximum, since the library reads on however many come ([Reading an MQTT broker](../architecture/07-multi-protocol.md#reading-an-mqtt-broker)) | EPL-2.0 or EDL-1.0; Ruralz elects EDL-1.0 in `NOTICE` | Consuming Planned (M4: Event ingress) |
| MQTT server for devices | Ruralz code without a library: `internal/gateway/mqtt/packet` reads and writes packets, `internal/gateway/mqtt` serves connections | MQTT 5.0 and 3.1.1, for devices that publish with QoS 0 or 1. There are no subscriptions, retained messages, stored sessions or QoS 2. A PUBACK follows the request of its message. Bounds, times and the departures from the standards are those of [Embedded MQTT broker mode](../architecture/07-multi-protocol.md#embedded-mqtt-broker-mode) | Apache-2.0 | Planned (M4: Event ingress) |
| Wire protocols | None | No Node proxies the wire protocol of Kafka, produce-only proxying included, of NATS or of MQTT ([Native wire-proxy stance](../architecture/07-multi-protocol.md#native-wire-proxy-stance)) | Not applicable | Not planned |

*Figure 1: messaging libraries in a Node; dashed edges are ingress paths.*

```mermaid
flowchart LR
  hc["HTTP clients"]
  dev["MQTT 5 and 3.1.1 devices"]
  subgraph gw["Ruralz Gateway (ruralzd)"]
    rt["publish Route and Filter Chain"]
    fz["franz-go"]
    nj["nats.go jetstream"]
    ph["paho.golang"]
    ms["MQTT server (Ruralz code)"]
    ti["match.topic Route and Filter Chain"]
  end
  k["Kafka brokers"]
  n["nats-server 2.9.0 or newer"]
  m["External MQTT 5 broker"]
  up["http, kafka, nats or mqtt Upstream"]
  hc --> rt
  rt --> fz --> k
  rt --> nj --> n
  rt --> ph --> m
  m -.-> ph
  ph -.-> ti
  k -.-> fz
  n -.-> nj
  fz -.-> ti
  nj -.-> ti
  dev -.-> ms -.-> ti
  ti -.-> up
```

### Consequences

- Good, because franz-go covers Kafka 0.8.0 to 4.4, KIP-848 and KIP-932 in pure Go ([source](https://github.com/twmb/franz-go)) ([source](https://raw.githubusercontent.com/twmb/franz-go/master/CHANGELOG.md)), so Nodes join or leave groups without peer coordination (P4).
- Good, because nats.go's `jetstream` package replaces the legacy API and recommends pull consumers ([source](https://github.com/nats-io/nats.go/blob/main/jetstream/README.md)).
- Good, because a Node that speaks the JetStream API itself keeps its own limits and times toward a stream, and its tests run on a clock of their own.
- Good, because a Node that fetches from Kafka itself holds all records of an event source within `maxFetchBytes`, however many brokers and partitions there are and however well a batch is compressed, and no record of a topic is skipped where a Node is lost while its group begins.
- Good, because the MQTT server holds each PUBACK until the request of its message has ended and still reads on, so `mqtt.receiveMaximum` messages of a device run at a time and a keep alive never waits for an Upstream.
- Good, because the MQTT server grants memory before it reads a payload and ends a connection by the times of an HTTP client, and links nothing that Ruralz does not use.
- Good, because every library ships in the single Apache-2.0 build (P1).
- Bad, because Ruralz alone keeps its MQTT server to two standards: no other project finds or repairs its faults, so the tests under [Confirmation](#confirmation) have to.
- Bad, because Ruralz alone keeps its event sources to the JetStream API. Unit tests against a nats-server in the test, and integration tests against the oldest and the newest line of it, check them.
- Bad, because Ruralz alone keeps its event sources to the group protocol and the record formats of Kafka. Unit tests against a cluster in memory, and integration tests against the newest release and the newest 3.9, check them.
- Bad, because a device that subscribes gets nothing. Messages to devices need an external broker or OQ-multi-protocol-19.
- Bad, because paho.golang is pre-1.0 and had no tag for more than 13 months before the one of 2026-10-28 ([source](https://pkg.go.dev/github.com/eclipse/paho.golang?tab=versions)); the [Watch list](../engineering/01-tech-stack-and-libraries.md#watch-list) names a fallback. It speaks MQTT 5 alone, so `mqtt` Upstreams need an MQTT 5 broker.
- Bad, because a Kafka record that may have been written cannot be taken back, so in an outage it keeps its memory after its request has failed, for at most 1,024 records of an Upstream (target) ([Connections to brokers](../architecture/07-multi-protocol.md#connections-to-brokers)).
- Bad, because Kafka and NATS wire-protocol clients cannot connect, and AMQP, Google Cloud Pub/Sub and Amazon SQS stay unsupported (OQ-multi-protocol-14).

### Confirmation

- **The MQTT server**, Planned (M4: Event ingress): a test goes through the numbered normative statements of both standards, checks each one that concerns the server and names the reason why each other one has no part. Two [fuzz targets](../engineering/03-testing-and-quality-strategy.md#fuzzing) feed it packets and whole connections. Clients that Ruralz did not write publish to it: paho.golang, and `mosquitto_pub` of Eclipse Mosquitto in both versions ([source](https://mosquitto.org/man/mosquitto_pub-1.html)).
- **Integration tests** in the PR pipeline's `integration` job on testcontainers-go ([Integration tests](../engineering/03-testing-and-quality-strategy.md#integration-tests)): Kafka (KRaft), NATS and Mosquitto modules ([source](https://golang.testcontainers.org/modules/)) assert 202 after the confirmation, and a commit or an acknowledgment after the request of a consumed message. With a broker that has fallen silent, publishes end in 504 or 503 within the Upstream `timeout`, an `http` Route on the same Node keeps answering 200, and the reserved bytes return to zero once every message has ended. Two Nodes that publish to one Mosquitto broker see no session takeover.
- **G1 cross-build and G2 license gate**: [Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog) rows marked Pending CI are removed if they fail `CGO_ENABLED=0`; paho.golang passes only under EDL-1.0 ([License rules](../engineering/01-tech-stack-and-libraries.md#license-rules)).
- **Import rules**: depguard confines each library to the package that wraps it, and paho.golang also to the tests of the MQTT server ([Banned imports](../engineering/02-repository-layout-and-conventions.md#banned-imports)).
- **Quarterly health review** against the [Watch list](../engineering/01-tech-stack-and-libraries.md#watch-list) triggers.
- **`govulncheck`** on every pull request ([Update policy](../engineering/01-tech-stack-and-libraries.md#update-policy)).
- **Amendment trigger**, from M4: a pull request adding a broker library or a wire-protocol listener, or giving the MQTT server subscriptions, retained messages, stored sessions or QoS 2, MUST amend this ADR; one touching `NOTICE` keeps the EDL-1.0 election.

## Pros and cons of the options

### franz-go, nats.go `jetstream`, paho.golang and Ruralz's own MQTT server, mediation only

- Good, because franz-go claims every non-Java-specific client-facing KIP ([source](https://github.com/twmb/franz-go)) and paho.golang covers MQTT 5 ([source](https://github.com/eclipse-paho/paho.golang)).
- Good, because a server without subscriptions, sessions and retained messages keeps no state beyond its connections, which two packages of Ruralz code hold.
- Bad, because paho.golang's `Ack()` after connection loss is unpredictable ([source](https://github.com/eclipse-paho/paho.golang)).
- Bad, because the packets of two protocol versions are Ruralz's to read, write and keep to the standards.

### mochi-mqtt as the embedded MQTT server

- Good, because it is a whole broker in pure Go under MIT, for MQTT 5 and 3.1.1, and passes the Paho interoperability tests ([source](https://pkg.go.dev/github.com/mochi-mqtt/server/v2)).
- Bad, because it fails S1: its last tag is of 2025-03-01 ([source](https://pkg.go.dev/github.com/mochi-mqtt/server/v2?tab=versions)), and reports of deadlocks and protocol faults stay open ([source](https://github.com/mochi-mqtt/server/issues)).
- Bad, because its `OnPublish` hook runs on the goroutine that reads the connection, and the PUBACK follows the hook ([source](https://github.com/mochi-mqtt/server/blob/v2.7.9/server.go)). One slow Upstream would hold back every further message and PINGREQ of the device, and a PUBACK before the request has ended would confirm what may fail.
- Bad, because its module brings storage for Redis, Badger and Pebble ([source](https://github.com/mochi-mqtt/server)) to a Node that stores nothing.

### External MQTT brokers only

- Good, because no Node holds connections of devices, and a broker can send them messages too.
- Bad, because every deployment with devices runs one more component, which signs them in by its own rules: a message that an event source consumes has no credential, so no Consumer, `quota` or `auth.*` Policy holds for the device ([Routes of an event source](../architecture/07-multi-protocol.md#routes-of-an-event-source)).

### IBM/sarama for Kafka

- Good, because it is active, MIT-licensed and added cooperative rebalancing in v1.61.0 ([source](https://github.com/IBM/sarama/releases)).
- Bad, because it supports only the two latest stable Kafka releases ([source](https://github.com/IBM/sarama)) and documents no KIP-932 share groups.

### segmentio/kafka-go for Kafka

- Good, because it is MIT-licensed and exposes a low-level `Conn` API ([source](https://github.com/segmentio/kafka-go)).
- Bad, because it is tested only to Kafka 2.7.1 and lacks `Lag` in group mode ([source](https://github.com/segmentio/kafka-go)).

### Legacy JetStream API in the `nats` package

- Good, because it lives in the same `nats` package.
- Bad, because the `jetstream` package replaces it ([source](https://github.com/nats-io/nats.go)).

### paho.mqtt.golang as the MQTT client

- Good, because it has reached v1, and v1.5.2 is of 2026-11-24 ([source](https://github.com/eclipse-paho/paho.mqtt.golang/releases)).
- Bad, because it implements only MQTT 3.1 and 3.1.1 ([source](https://github.com/eclipse-paho/paho.mqtt.golang)), failing S5.

### Native Kafka wire-protocol proxying

- Good, because existing Kafka clients would connect unchanged.
- Bad, because a proxy rewrites metadata and coordinator responses, and its Phases see record batches with no per-message Route or Consumer, reaching Policies only as `onChunk` (P7), where `authz.*`, `ratelimit` and `quota` do not run.

## More information

- Owning document: [Multi-protocol](../architecture/07-multi-protocol.md); catalog rows in [Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog). Messages to devices are OQ-multi-protocol-19. Revisit on a watch-list trigger.
