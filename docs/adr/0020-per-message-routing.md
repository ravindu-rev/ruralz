---
id: ADR-0020
title: "Per-message routing: a message of a broker or a device is a request of its own"
status: accepted
---

# ADR-0020: Per-message routing: a message of a broker or a device is a request of its own

## Context and problem statement

Principle P7 maps every protocol onto one model: a session maps to the request Phases, and each message in it to `onChunk` ([Vision and positioning](../vision/01-vision-and-positioning.md#principles)). That fits a WebSocket or a gRPC stream, whose client opens the session to one Route and has one Consumer for all of it.

Messages that a Node takes from a topic of Kafka, NATS JetStream or an MQTT broker, and those that a device publishes on an MQTT connection, are different, both Planned (M4: Event ingress) ([Topic ingress](../architecture/07-multi-protocol.md#topic-ingress), [MQTT listeners](../architecture/07-multi-protocol.md#mqtt-listeners)). A topic has no client and no session. A device does have a connection, but publishes to many topics on it, each with rules and an Upstream of its own.

How do these messages meet Routes, Policies and Upstreams, and which Filter Chain decides on a connection that has no Route yet?

## Decision drivers

- **One model** (P7): the same `Route`, `Policy` and Filter Chain, with a documented Phase mapping.
- **Governance of each message**: authorization, validation, Rate Limits and telemetry hold for each message, not only for the first one of a connection.
- **An answer for each message**: a topic's offset and a device's PUBACK depend on what became of that one message.
- **One Route per decision**: a Route is fixed before `onRequestHeaders` ([pack section 4](../_meta/foundation-pack.md#4-filter-chain-phases-fixed)).
- **No credential twice**: a device proves who it is when it connects, and not with each message.

## Considered options

1. **A request for each message**: every message is matched by its topic and runs the request Phases of its Route; one auth Policy of the listener decides on an MQTT connection, outside any Route.
2. **A session Route at CONNECT**: a connection is matched to a Route once, and each PUBLISH is a chunk of it.
3. **No Routes for messages**: a mapping from topics to Upstreams beside the Filter Chain.
4. **A credential for each message**: `auth.*` Policies run on every message, on a credential that it carries.

## Decision outcome

Chosen option: "a request for each message", because a message then has everything that a request has: a Route of its own by topic, the Policies of that Route, an Upstream with retries and a circuit breaker, limits, an access record and a result that can be told to the broker or the device. It is an exception to P7's rule that a message maps to `onChunk`, and holds for `match.topic` Routes alone.

| Subject | Rule |
|---|---|
| Matching | `match.topic`, with `headers` and `when`, fixes the Route of each message before `onRequestHeaders` |
| Phases | The request Phases and `onLog` run for each attempt of a message; `onChunk` never. Response-Phase operations at Gateway and Route scope are skipped, since no client gets a response ([Filter Chain applicability](../architecture/07-multi-protocol.md#filter-chain-applicability-per-protocol)) |
| Messages of a topic | They have no credential, so an effective `auth`-slot, `quota`, `cors` or `cache` Policy is RZ-CFG-064, and an author excludes inherited ones by name |
| Messages of a device | The one Policy that `mqtt.authentication` of the listener names runs in `onRequestHeaders` at CONNECT, outside any Route's Filter Chain. Each message has the Consumer that it found, and skips that Policy in its own Route |
| One kind of traffic for a Route | A Route takes messages from event sources or from listeners, never both |

### Consequences

- Good, because `authz.*`, `validation.json-schema`, `ratelimit`, `transform.request` and Plugins work on a message as they do on an HTTP request, with the same configuration and the same telemetry.
- Good, because devices and topics share Upstreams, among them brokers, with HTTP Routes.
- Good, because a message counts against the in-flight units and the buffer budget of a Node one by one, so none bypasses a limit.
- Bad, because a message costs what a request costs, not what a chunk costs: a stream of tiny messages is cheaper in a broker's own tools.
- Bad, because a Gateway Policy of slot `auth` has to be excluded on each Route that takes messages of a topic, and one with `overridable: false` keeps such Routes out of its Gateway.
- Bad, because one Policy runs without a Route, at CONNECT, which nothing else in the model does.

### Confirmation

- **Configuration conformance suite**: a negative fixture for each Policy type and field that a `match.topic` Route refuses, by code and path.
- **Integration tests**: the messaging suite runs every Phase of a Route on messages of each broker and of devices, and checks what the broker or the device is told.
- **Amendment trigger**: a pull request that gives a message a session, a chunk or a credential of its own MUST amend this ADR.

## Pros and cons of the options

### A request for each message

- Good, because each message has a Route, a result and a record.
- Bad, because it is an exception to P7.

### A session Route at CONNECT

- Good, because it conforms to P7: a connection has one Route, and `onChunk` sees each message.
- Bad, because topics of one device could not have Upstreams or Policies of their own, `onChunk` never reads the State Store ([pack section 8.7](../_meta/foundation-pack.md#87-state-store-round-trips)), so no Rate Limit or Quota would hold for a message, and a chunk has no result that a PUBACK could tell.
- Bad, because it has no meaning for the messages of a topic, which come on no connection of a client.

### No Routes for messages

- Good, because it is the least work per message.
- Bad, because it is a second model beside Routes, without Policies, and a product within the product, which P7 rules out.

### A credential for each message

- Good, because a message of a topic could have a Consumer.
- Bad, because publishers do not send credentials in messages, a stored credential could be read by everybody who reads the topic, and a device would prove itself with every message.

## More information

- Owning document: [Multi-protocol](../architecture/07-multi-protocol.md#kafka-nats-jetstream-and-mqtt); the exception stands in the foundation pack, sections [4](../_meta/foundation-pack.md#4-filter-chain-phases-fixed) and [8.12](../_meta/foundation-pack.md#812-policy-precedence).
- Related: [ADR-0013](0013-messaging-client-libraries.md), the libraries behind the brokers.
