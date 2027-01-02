// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package adminapi

// Causes of /debug/event-sources for which a source stands still.
const (
	// StoppedPoison is a message that cannot succeed, at which onPoison.action has
	// the source pause.
	StoppedPoison = "poison"
	// StoppedDeadLetter is one whose dead letter is refused for good.
	StoppedDeadLetter = "dead_letter"
	// StoppedUnreadable is a partition of Kafka whose next records the Node cannot
	// get, for the reason that stands beside it.
	StoppedUnreadable = "unreadable"
	// StoppedFault is a message of Kafka with which the Node has a fault that leaves it
	// nothing to do but to keep the partition until another Node gets it.
	StoppedFault = "fault"
)

// EventSources is the /debug/event-sources body: one entry per event source of the
// active Revision, and one per source that is not in it any more and still has messages
// at work, in name order, so [] before the first activation. Times are RFC 3339 UTC.
// What nobody knows, or what does not apply, is null; lists are [] when empty, never
// null. Nothing in it is a value, a key or a header of a message.
type EventSources struct {
	EventSources []EventSourceInfo `json:"eventSources"`
}

// EventSourceInfo is one event source on the Node.
type EventSourceInfo struct {
	// Name is the name of the source, and Upstream the one that it reads from, whose
	// protocol is Protocol. Group is what the Nodes share its messages by.
	Name     string `json:"name"`
	Upstream string `json:"upstream"`
	Protocol string `json:"protocol"`
	Group    string `json:"group"`
	// Reading reports that the source takes messages, and Since when that began or
	// ended.
	Reading bool    `json:"reading"`
	Since   *string `json:"since"`
	// ErrorKind is the error kind of what keeps the source from reading, such as
	// connect or refused, and Reason says it in fixed words; each is null where there
	// is none, as while the source reads and before its first try to connect has ended.
	ErrorKind *string `json:"errorKind"`
	Reason    *string `json:"reason"`
	// Ending reports a source that takes no further message and that is gone once those
	// at work are: a Hot Reload has left it out, or the Node drains.
	Ending bool `json:"ending"`
	// Lag is how many messages wait at the broker that no Node is done with, as
	// ruralz_ingress_lag_messages has it.
	Lag *int64 `json:"lag"`
	// AtWork counts the messages that the Node works on. Held are those of them that
	// wait for room, by the code of what they wait for, and Paused counts those that the
	// source is paused at.
	AtWork int64      `json:"atWork"`
	Held   []HeldInfo `json:"held"`
	Paused int        `json:"paused"`
	// Partitions are those of Kafka that the Node has: first the ones that stand still,
	// each by topic and number. A source of another protocol has one entry, for all of
	// it. PartitionsOmitted counts those that the list leaves out.
	Partitions        []PartitionInfo `json:"partitions"`
	PartitionsOmitted int             `json:"partitionsOmitted"`
}

// HeldInfo counts the messages that wait for one thing.
type HeldInfo struct {
	// Code is the RZ code of an attempt that lacks it.
	Code     *string `json:"code"`
	Messages int     `json:"messages"`
}

// PartitionInfo is how far the group is in one partition.
type PartitionInfo struct {
	// Topic and Partition name the partition. For a source of another protocol Topic is
	// that of the message at which it stands still.
	Topic     *string `json:"topic"`
	Partition *int32  `json:"partition"`
	// NextOffset is the offset at which the group goes on, and EndOffset the one behind
	// the last record of the partition.
	NextOffset *int64 `json:"nextOffset"`
	EndOffset  *int64 `json:"endOffset"`
	// Stopped says why the partition stands still; null while it does not.
	Stopped *StoppedInfo `json:"stopped"`
}

// StoppedInfo is why a partition, or a source that has none, stands still.
type StoppedInfo struct {
	// Since is when that began, and Cause one of StoppedPoison, StoppedDeadLetter,
	// StoppedUnreadable and StoppedFault.
	Since *string `json:"since"`
	Cause string  `json:"cause"`
	// ErrorKind and Reason say why a dead letter was refused, or why the Node cannot
	// read on.
	ErrorKind *string `json:"errorKind"`
	Reason    *string `json:"reason"`
	// Position is where the message is at its broker: <topic>/<partition>/<offset> in
	// Kafka and <stream>/<sequence> in JetStream. MQTT has none.
	Position *string `json:"position"`
	// Code and Status are those that the last attempt of the message ended with, and
	// Attempts is how many it had.
	Code     *string `json:"code"`
	Status   *int    `json:"status"`
	Attempts int     `json:"attempts"`
}
