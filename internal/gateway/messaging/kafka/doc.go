// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package kafka publishes the messages of a Node to Apache Kafka 0.11 and newer, and
// reads the topics of its event sources there (docs/architecture/07-multi-protocol.md
// "Kafka, NATS JetStream and MQTT" and "Topic ingress"). It alone imports franz-go.
//
// # What the library does
//
// franz-go connects and signs in, signs in again where a broker bounds how long
// a sign-in holds, speaks the protocol in the newest version that the broker
// knows, and sends nothing while a broker throttles the client. It repeats
// nothing but a request of which it has not written a byte, once and on a new
// connection. All of that is in the type client, which a source has one of as well.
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
// broker may have ends as its last request did, whatever it waits for since then,
// and a refusal says that the broker may have it (messaging.Error.Kept).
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
// # When a publisher is connected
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
// # Bounds of a publisher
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
//
// # How a source reads
//
// A consumer reads from each broker that leads partitions of the Node on a goroutine
// of its own. It has one fetch at a time there, for all of those partitions that need
// records. Work has one record of each partition at a time, for as long as it takes.
// Meanwhile the fetches and the commits of the others go on, and so do the signs of
// life for the group and the moves of partitions to other Nodes.
//
// Of the library a consumer has the connections, the format of all requests, and the
// balancer that shares out the partitions of a group. It joins the group, keeps the
// positions and fetches the records with requests of its own, since the library's
// consumer does not do what a source has to:
//
//   - It bounds one answer and one batch, but not what all of them take together. It
//     makes room for a whole answer by the size that the broker tells, and unpacks
//     every batch in it before anybody can say that there is no room.
//   - A group that begins at the latest record gets a position with its first commit.
//     A Node that dies before that has skipped what came until then.
//   - It tries again in silence while a broker, the group or a topic is away, and the
//     state of a source has to say why no records come.
//
// The answer to a fetch never reaches the library. The client reads it from the
// connection itself, batch by batch, and the library gets one without content.
//
// A record comes to Work as the producer sent it, from every format of the log since
// Kafka 0.8, but with no more than its first 4,096 headers. Those of an open transaction
// come once it is committed, and those of one that was rolled back never do.
//
// # What a consumer holds
//
// All records that a consumer has, as they came, unpacked, in a queue and at Work, stay
// within Subscription.MaxFetchBytes, whatever the brokers send:
//
//   - An eighth is for the queues of the partitions, with the same share for each. So
//     no partition with small records waits for another one.
//   - An eighth is for the batches on their way, which take it in turn.
//   - The rest is for larger records and batches, and for reading ahead. A batch fits
//     if it takes no more than these three quarters, as it came and unpacked together.
//
// The consumer takes a batch from the connection, and unpacks it, only once it has the
// room for that. No number in an answer makes it allocate anything before. Gzip and zstd
// do not always tell what a batch becomes. Then the consumer tries it in more room each
// time, and in all that ever fits beside the batch as it came before it says that it does
// not fit. A batch that never fits stops its partition, however small the next record in
// it is. One for which there is no room now gets in line: its partition is fetched alone
// once there is.
//
// A partition that stands still, since Work has paused or has had its record for more
// than 5 seconds, gives up what is in its queue as soon as others need that room. The
// consumer reads it again later. The record at Work has bytes of its own, however large
// the batch was, or those of the batch where it is at least half of that. If there is no
// room for it beside its batch, its copy takes a turn in the part for batches, and then
// the room that the batch had. Only a record that is larger than that part, and does not
// fit beside its batch, keeps all of the batch: six times its own size at most.
//
// Beside that room a consumer has 4 KiB for each connection and for each broker that it
// fetches from, up to 1 MiB for the decompressor, and for each record at Work about 1
// KiB and a goroutine.
//
// # How a source is in its group
//
// The Node is a member by the protocol of groups that every Kafka has (classic), with
// the balancer cooperative-sticky, a session of 45 seconds, a sign of life every 3
// seconds, and a minute for the members to join again.
//
// Since Kafka 4.0 a broker also has the newer protocol of KIP-848. The classic one stays
// beside it in all versions of Kafka 4, and no setting switches it off. A broker takes
// the Node into a group whose other members use the newer protocol, unless its setting
// group.consumer.migration.policy forbids that. A service that has the newer protocol
// alone is one that the Node cannot read from (ReasonUnsupported).
//
// A partition that goes to another Node is given back first, and then shared out again.
// Work has 10 seconds for the record that it has. Then its context ends, and a second
// later the consumer waits no longer. It commits what is done before it gives the
// partition back.
//
// A group that has not heard from the Node for 45 seconds, or does not know it any more,
// may have given its partitions to others already. The consumer commits nothing of them
// then, says so in the log, and joins again.
//
// # Where a source reads from
//
// The consumer commits once a second what has changed, and at once when a partition
// goes and when it closes. It commits every position once an hour, since brokers before
// Kafka 2.1 forget one that is a day old. It has one of these requests at a time, and
// commits all again 10 seconds after one without an answer: the broker may have taken
// that one later than the next.
//
// With each position in a topic the group has a note (its metadata): what the group began
// with, how many partitions the topic had then, when that was, and the ID of the topic.
//
// A group without any position in a topic begins there. At earliest that is the first
// record that the log has. At latest the Node that has partition 0 reads the ends of all
// partitions, looks once more whether the group still has no position, and commits them
// in one request. Nobody gets a record of the topic before that. So two Nodes that begin
// at once do not take each other's beginning, and a Node that dies skips nothing. A
// partition without a position is one that came later from then on, and every Node reads
// it from its first record. Where the Node with partition 0 does not begin within 20
// seconds, the others begin with their own partitions. Where the leader of a partition
// does not tell its end, the group reads the records there since a minute before its
// beginning.
//
// A topic that comes after the group began is read from its first record. So is one that
// somebody deletes and creates again. Before Kafka 2.8 topics have no ID, and the consumer
// knows the new one only if it has seen the cluster without the topic, or by a log that is
// shorter than the position. A broker forgets the positions of a group that has had no
// member for a week (offsets.retention.minutes). The group begins again then.
//
// Where the log does not have the position, the group goes on at the nearest place, and
// the log of the Node has a warning with both offsets:
//
//   - at the first record that there is, where the records before that were removed;
//   - behind the last one that the log still has of what was read, where a new leader
//     lacks records. It tells where its log differs (offset for leader epoch);
//   - and where that does not help since the log ends before the position, at the first
//     record since a minute before the last one that came, or at the first record that
//     there is where none has come yet.
//
// # What the group may answer
//
// These are the error codes of the broker that keeps the group (its coordinator), in the
// answers to find coordinator, join, sync, heartbeat, offset fetch and offset commit,
// and what the state of the source has because of them. ReasonBusy comes once something
// has lasted for 15 seconds, longer than an election takes, and the others come at once.
// The consumer goes on trying: 100 milliseconds to a second after ReasonBusy, and at the
// pace of messaging.SignInAgain after the others.
//
//	REBALANCE_IN_PROGRESS         the state stays; joins again. ReasonBusy for a
//	                              Node that has got no partitions for 2 minutes
//	MEMBER_ID_REQUIRED            ReasonBusy; joins again with the ID that it got
//
//	ILLEGAL_GENERATION            ReasonBusy where the group does not keep the Node
//	UNKNOWN_MEMBER_ID             the next time either; has lost its partitions and
//	FENCED_INSTANCE_ID            joins again
//
//	NOT_COORDINATOR               ReasonBusy; asks which broker keeps the group
//	COORDINATOR_NOT_AVAILABLE
//	COORDINATOR_LOAD_IN_PROGRESS  ReasonBusy
//	UNSTABLE_OFFSET_COMMIT
//	any other code
//
//	GROUP_AUTHORIZATION_FAILED    ReasonNotReadable
//	TOPIC_AUTHORIZATION_FAILED
//	CLUSTER_AUTHORIZATION_FAILED
//
//	INCONSISTENT_GROUP_PROTOCOL   ReasonConsumer
//	INVALID_GROUP_ID
//	INVALID_SESSION_TIMEOUT
//	GROUP_MAX_SIZE_REACHED
//	GROUP_ID_NOT_FOUND
//
//	UNSUPPORTED_VERSION           ReasonUnsupported
//
// In an answer about positions the codes for the Node itself (ILLEGAL_GENERATION and the
// two after it) have the consumer send a sign of life at once, whose answer counts. There
// TOPIC_AUTHORIZATION_FAILED stops its topic alone, and so do UNKNOWN_TOPIC_OR_PARTITION,
// UNKNOWN_TOPIC_ID and INVALID_COMMIT_OFFSET_SIZE, with ReasonBusy. After
// OFFSET_METADATA_TOO_LARGE the consumer commits without notes.
//
// # What a leader may answer
//
// These are the error codes of the broker that leads a partition, in the answers to
// fetch, list offsets and offset for leader epoch. They stop that partition alone, and
// the reasons come as they do in the table before.
//
//	OFFSET_OUT_OF_RANGE             goes on at the nearest place; ReasonBusy where
//	                                the log has the position after all
//
//	TOPIC_AUTHORIZATION_FAILED      ReasonNotReadable
//	CLUSTER_AUTHORIZATION_FAILED
//
//	CORRUPT_MESSAGE                 ReasonDamaged
//
//	UNSUPPORTED_VERSION             ReasonUnsupported
//	UNSUPPORTED_COMPRESSION_TYPE
//	UNSUPPORTED_FOR_MESSAGE_FORMAT  the same; from list offsets, that no record
//	                                has a time
//
//	UNKNOWN_TOPIC_OR_PARTITION      ReasonBusy; asks who leads the partition
//	UNKNOWN_TOPIC_ID
//	INCONSISTENT_TOPIC_ID
//	LEADER_NOT_AVAILABLE
//	NOT_LEADER_FOR_PARTITION
//	REPLICA_NOT_AVAILABLE
//	BROKER_NOT_AVAILABLE
//	LISTENER_NOT_FOUND
//	FENCED_LEADER_EPOCH
//	UNKNOWN_LEADER_EPOCH
//	KAFKA_STORAGE_ERROR
//	any other code                  ReasonBusy
//
// # What a broker may say of a topic
//
// These are the error codes for a topic in the answers about the cluster (metadata). The
// other topics of the source go on.
//
//	UNKNOWN_TOPIC_OR_PARTITION             ReasonUnknownTopic, after three answers
//	                                       in a row
//	INVALID_TOPIC_EXCEPTION                ReasonUnknownTopic
//
//	TOPIC_AUTHORIZATION_FAILED             ReasonNotReadable
//	CLUSTER_AUTHORIZATION_FAILED
//	TRANSACTIONAL_ID_AUTHORIZATION_FAILED
//
//	any other code                         ReasonBusy
//
// # Why else a source gets no records
//
//	a partition has no leader, or the     ReasonBusy
//	topic no partitions
//	another program of the group gives    ReasonConsumer, after 15 seconds
//	the Node a partition that the topic
//	does not have
//	what another program of the group     ReasonConsumer
//	says cannot be read, or has a
//	partition with a number below zero
//	a batch does not fit, or there are    ReasonBatch
//	more transactions that were rolled
//	back than there is room for
//	a batch does not have its checksum,   ReasonDamaged
//	or does not follow its format
//	the brokers are older than 0.11       ReasonUnsupported
//	the broker refuses the sign-in, or    ReasonSignIn
//	does not show that it has the
//	password
//	no answer to a request in time, or    timeout
//	to one before it over the same
//	connection
//	the connection ended                  reset
//	an answer leaves out a topic or a     ReasonBusy, for that one alone
//	partition that the request was about
//	there is no connection, or the Node   connect or tls
//	has no credentials
//	a panic on a goroutine of the         reset, and the consumer begins anew
//	consumer
//
// The answer to a fetch may leave out partitions for which it has no room, but not the
// first one that the fetch was for. A broker that holds the Node back, as by a quota,
// leaves out all of them and says for how long. It gets no other fetch until then, and the
// state stays as it is.
//
// A broker has 5 seconds for an answer, 10 seconds for the first one over a connection,
// and the group a minute more for the requests on which its members wait for each other.
// A leader or a coordinator that does not answer is in the state after 15 seconds, and a
// cluster of which no broker answers as soon as the consumer has asked them, as with a
// publisher. The consumer tries again at the pace of messaging.Reconnect. A panic in Work
// gives the record back, and it comes again at the same pace.
//
// The state names the topic or the partition that is in the way, as in orders/3, and where
// somebody has to look at the log also the offset. Without a name it is about the group or
// the cluster. Where more than one thing is in the way, the state has one that only somebody
// who runs the brokers can end, and it keeps the one that it has for as long as that lasts.
// What may pass by itself has its 15 seconds from the time on when a broker of the cluster
// answers again, since nobody could ask anything before that.
//
// # When a source is connected
//
// A source is connected once the group has given the Node its partitions, none included,
// every topic is there, the position of each partition is known, and its leader has let
// the Node read there, which it says at once. It stays connected while the group shares out
// its partitions again, and until something of the above is in the way. Every 10 seconds the
// consumer asks for its topics, so that it finds a new one, or a new partition, within that
// time.
//
// # How many records wait
//
// Lag is the sum over the partitions of the Node of what Kafka's own tools say: where the
// log ends (the high watermark), less the offset that the group goes on from once it has
// committed what is done. So it counts the record at Work, the records of an open
// transaction, and offsets that have no record, as in a compacted log.
//
// Every answer to a fetch has where the log ends. For partitions that nobody fetches from,
// such as one whose record Work has had for more than 5 seconds, or one at a batch that does
// not fit, the consumer asks their leaders every ingress.LagPace, with one question for all
// partitions of a leader and one at a time. That happens beside the fetches, and what a
// leader makes of the question is no news of the source.
//
// The consumer says no number while one of them lacks: when no broker answers, when a topic
// is not there, until the group has given the Node its partitions and told their positions,
// and when a leader has not said for ingress.LagAge where a log ends. A partition counts
// until the Node has given it back, and the Node that has it next gets it only after that,
// so the numbers of two Nodes never have the same record.
//
// # How a source closes
//
// A consumer that closes takes no further record and waits for Work until the end of its
// context. Then it has ingress.LeaveTime: half a second for Work, whose contexts have
// ended, 700 milliseconds for the last commit, and half a second to say goodbye to the
// group, which shares out the partitions at once. All goroutines and connections have
// ended then, but for those of a Work that does not heed the end of its context.
//
// # Bounds of a source
//
// A consumer has one connection for the fetches from each broker that leads partitions
// of the Node, one to the broker that it asks for its topics, and one to the coordinator.
// For up to three minutes after their last use there are another one to each of those
// leaders, which stays as long as the consumer asks the leader where a log ends, to the
// coordinator and to a bootstrap address. It has 10 goroutines and up to four for each of
// those leaders, one for each record at Work, and up to two for each other request under
// way.
//
// A broker holds a fetch for up to half a second where it has no records. After an answer
// without any that comes sooner the consumer waits for the rest of that time. What the
// consumer does not need of an answer it reads to the end where that is up to 1 MiB, and
// else it ends the connection.
//
// Each partition in trouble has its own pace, and one request has the next tries of all
// that are due within 50 milliseconds. So however many they are, a broker gets no more than
// 20 requests a second for them, and the coordinator no more than one commit. A leader gets
// one question about the ends of its logs every 10 seconds at most.
package kafka
