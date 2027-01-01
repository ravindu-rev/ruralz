// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package kafka publishes messages to Apache Kafka 0.11 and newer
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT").
// It alone imports franz-go.
//
// # What the library does
//
// franz-go connects and signs in, signs in again where a broker bounds how long
// a sign-in holds, speaks the protocol in the newest version that the broker
// knows, and sends nothing while a broker throttles the client. It repeats
// nothing but a request of which it has not written a byte, once and on a new
// connection. What a consumer would share with the producer is the type client.
//
// The library reads from a connection only while it waits for an answer. The
// client always does, so it knows at once when a broker has ended a connection.
// No request goes out over that one then: nobody could tell whether the broker got
// it. So a broker that starts again between two messages costs neither of them
// anything.
//
// Batches, repeats and numbers are those of this package. The messages of an
// Upstream come from clients that know nothing of each other, so what a broker
// says about one message must not end another one, and every message that fails
// needs its own reason and its own time. The producer of franz-go is made for one
// application: where a broker refuses one record for good it fails all those that
// wait for the same partition.
//
// # How a message goes out
//
// A message waits for nothing but what it needs: its topic, the leader of its
// partition, a connection to that broker, and the end of the request that the
// broker has before it. Those that come during a request go out together with the
// next one. So each broker has one request at a time, with one batch for each
// partition, and the messages of a partition arrive in the order of their
// Publish.
//
// With acks all every batch has the numbers of an idempotent producer. A broker
// that gets a batch a second time then does not store it again. A batch that the
// broker may have keeps its messages and its numbers until the answer is known or
// nobody waits for it any more, and then the partition begins anew in the next
// epoch of the producer. Messages that the broker surely does not have go out in
// another batch, and to another partition where any will do.
//
// A batch may be there although the broker says that it does not lead the
// partition: a leader says so too when it has stored the batch and loses the
// partition before the replicas have confirmed it. One of them is the next
// leader, and has the batch or not. So with acks all the batch goes there as it
// is.
//
// The client asks about the topics alone that it publishes to, and so that no
// broker creates one. A message whose partition does not matter goes to a broker
// that takes messages, as long as there is one.
//
// After a connection to a broker that did not last, or that did not come about,
// the client waits before the next one, at the pace of messaging.Reconnect.
// Meanwhile it asks whether another broker leads the partitions by now.
//
// # How a message ends
//
// These are the error codes in the answer to a batch, how its messages end, and
// what the client does before that. Repeats are bounded by Producer.Repeats for
// each message, with a pause of 100 milliseconds to a second between two. To wait
// means up to Connection.ConnectTimeout, and uses up no repeat. A message that a
// broker may have ends as its last request did, whatever it waits for since then.
//
//	DUPLICATE_SEQUENCE_NUMBER             stored, and nobody knows where
//
//	MESSAGE_TOO_LARGE                     refused, ReasonTooLarge; halves the
//	RECORD_LIST_TOO_LARGE                 batch until the message is alone
//
//	INVALID_RECORD                        refused, ReasonInvalid; takes the
//	INVALID_TIMESTAMP                     message out of its batch
//	CORRUPT_MESSAGE                       the same, and repeats it alone
//
//	INVALID_REQUEST                       refused, ReasonInvalid
//	INVALID_REQUIRED_ACKS
//	POLICY_VIOLATION
//
//	UNSUPPORTED_VERSION                   refused, ReasonUnsupported
//	UNSUPPORTED_COMPRESSION_TYPE
//	UNSUPPORTED_FOR_MESSAGE_FORMAT
//
//	TOPIC_AUTHORIZATION_FAILED            refused, ReasonNotAllowed, and the
//	CLUSTER_AUTHORIZATION_FAILED          client itself refuses the topic for
//	TRANSACTIONAL_ID_AUTHORIZATION_FAILED the next 5 seconds
//	INVALID_TOPIC_EXCEPTION
//
//	UNKNOWN_TOPIC_OR_PARTITION            refused, ReasonBusy; asks who leads
//	UNKNOWN_TOPIC_ID                      the partition and waits for that
//	INCONSISTENT_TOPIC_ID                 broker
//	LEADER_NOT_AVAILABLE
//	NOT_LEADER_FOR_PARTITION
//	BROKER_NOT_AVAILABLE
//	REPLICA_NOT_AVAILABLE
//	LISTENER_NOT_FOUND
//	FENCED_LEADER_EPOCH
//	UNKNOWN_LEADER_EPOCH
//	PREFERRED_LEADER_NOT_AVAILABLE
//	ELIGIBLE_LEADERS_NOT_AVAILABLE
//
//	OUT_OF_ORDER_SEQUENCE_NUMBER          refused, ReasonBusy; begins the
//	UNKNOWN_PRODUCER_ID                   partition anew, twice without using
//	INVALID_PRODUCER_EPOCH                up a repeat, and then repeats
//	PRODUCER_FENCED
//	INVALID_PRODUCER_ID_MAPPING
//	INVALID_TXN_STATE
//
//	NOT_ENOUGH_REPLICAS                   refused, ReasonReplicas; repeats
//	NOT_ENOUGH_REPLICAS_AFTER_APPEND
//	THROTTLING_QUOTA_EXCEEDED             refused, ReasonQuota; repeats
//	REQUEST_TIMED_OUT                     timeout; repeats
//	NETWORK_EXCEPTION                     reset; repeats
//	any other code                        refused, ReasonBusy; repeats
//
// And these are the other ways in which a message fails.
//
//	the brokers know no such topic        refused, ReasonUnknownTopic, after
//	                                      three answers that say so, and then
//	                                      at once for 5 seconds
//	the name is none for a topic          the same after one answer
//	the Node may not see the topic, or    refused, ReasonNotAllowed, and then
//	may not publish at all                at once for 5 seconds
//	the broker is older than 0.11, or     refused, ReasonUnsupported
//	than 2.1 with compression zstd
//	the partition has no leader           refused, ReasonBusy; waits
//	the broker throttles the client       refused, ReasonQuota; waits
//	no answer to the request in time      timeout; repeats on a new connection
//	the connection ended after a part     reset; repeats on a new connection
//	of the request went out
//	the connection ended before that,     connect or tls; waits
//	or there is none
//	the broker refuses the sign-in, or    refused, ReasonSignIn; waits
//	does not show that it has the
//	password
//	the Node has no credentials           connect; waits
//	a panic on a goroutine of the client  reset, and the client begins anew
//
// # When the client is connected
//
// The client is connected while one broker of the cluster answers it. It asks
// one broker after another for the brokers of the cluster, those that it knows
// and the bootstrap addresses, until one answers, and keeps the connection to
// that one, which it asks again at least every 10 seconds, and within a second
// after any broker has ended a connection. When that one fails the next one takes
// its place. Only when none answers of as many as the cluster
// has and one more, 8 at most, the client is not connected any more, and begins
// this search again at the pace of messaging.Reconnect. So a broker that is away
// alone changes nothing but the partitions that it leads. A refused sign-in ends
// the search, since the others would refuse the same password, and the next one
// follows at the pace of messaging.SignInAgain.
//
// A cluster that refuses connections is away at once. One that says nothing at
// all is away after 15 seconds and, for each broker that the client tries, the
// connect timeout, the handshake timeout and 15 seconds at most.
//
// # Bounds
//
// A client without messages has one connection and four goroutines: its own, the
// one that reads from the connection, and two of franz-go. They take about 90 KiB
// (measured). For each broker that it has messages for there are a second
// connection and up to five more goroutines, and none of them is left three
// minutes after the last message. Each bootstrap address may have one more
// connection for as long.
//
// A request has up to 1 MiB of records, or one larger record. Beside the messages
// themselves its memory is that of the batches and of the request made of them. An
// answer has up to 32 MiB.
//
// The client remembers 1,000 topics, and 1,000 names without a topic, for five
// minutes after the last message, and those that a message waits for. A partition
// takes 256 bytes. It sends ten questions about topics at once and then ten in a
// second, each about up to 250 topics, however many names the messages have.
package kafka
