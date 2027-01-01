// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testConsume runs the tests of an event source for which every broker stays. They
// run all at once, since most of what they do is wait.
func testConsume(t *testing.T, c *cluster) {
	type test struct {
		name string
		run  func(t *testing.T, c *cluster)
	}
	tests := []test{
		{"records", testRecords},
		{"compacted", testCompacted},
		{"transactions", testTransactions},
		{"too large", testTooLarge},
		{"positions", testPositions},
		{"removed records", testRemovedRecords},
		{"topic later", testTopicLater},
		{"nodes come and go", testNodesComeAndGo},
		{"long work", testLongWork},
		{"work that does not end", testWorkWithoutEnd},
		{"node cut off", testNodeCutOff},
		{"node thrown out", testNodeThrownOut},
		{"read permissions", testReadPermissions},
		{"read and sign in again", testReadAndSignInAgain},
		{"read quota", testReadQuota},
	}
	if c.kinds {
		tests = append(tests, test{"other kinds of group", testOtherGroups})
	}
	var all sync.WaitGroup
	for _, tc := range tests {
		all.Go(func() { t.Run(tc.name, func(t *testing.T) { tc.run(t, c) }) })
	}
	all.Wait()
}

// written is a record in words, to compare what came with what was sent.
func written(at string, when time.Time, key, value []byte, headers []string) string {
	text := func(b []byte) string {
		if b == nil {
			return "none"
		}
		return strconv.Quote(string(b))
	}
	return fmt.Sprintf("%s of %s: key %s, value %s, headers %q", at, when.UTC().Format(time.RFC3339Nano), text(key), text(value), headers)
}

// came returns the records of a topic that came to Work, as written has them.
func came(jobs []*job, topic string) []string {
	var all []string
	for _, j := range jobs {
		if j.Topic != topic {
			continue
		}
		var headers []string
		for _, h := range j.Headers {
			headers = append(headers, h.Name+": "+h.Value)
		}
		all = append(all, written(j.Position, j.Time, j.Key, j.Value, headers))
	}
	return all
}

// there returns records of a topic that the library has read, in the same words.
func there(records []*kgo.Record) []string {
	var all []string
	for _, r := range records {
		var headers []string
		for _, h := range r.Headers {
			headers = append(headers, h.Key+": "+string(h.Value))
		}
		all = append(all, written(fmt.Sprintf("%s/%d/%d", r.Topic, r.Partition, r.Offset), r.Timestamp, r.Key, r.Value, headers))
	}
	return all
}

// differ reports the first difference between what came and what was sent.
func differ(t *testing.T, what string, got, want []string) {
	t.Helper()
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Errorf("%s: record %d is %.500s\nwant %.500s", what, i, got[i], want[i])
			return
		}
	}
	if len(got) != len(want) {
		t.Errorf("%s: %d records came, want %d", what, len(got), len(want))
	}
}

// testRecords checks that the records of Kafka's own producer come as it was told to
// send them, from batches of each of its codecs.
func testRecords(t *testing.T, c *cluster) {
	const count, path = 3000, "/tmp/records"
	codecs := []string{"none", "gzip", "snappy", "lz4", "zstd"}
	type record struct {
		key, value []byte
		headers    []string
	}
	var (
		sent  []record
		lines strings.Builder
	)
	for i := range count {
		r := record{
			key:     []byte("key-" + strconv.Itoa(i%7)),
			value:   []byte(strings.Repeat("words that repeat ", i%60) + strconv.Itoa(i)),
			headers: []string{"n: " + strconv.Itoa(i), "x: 1", "x: ", "n: é" + strconv.Itoa(i), "none: "},
		}
		switch i % 11 {
		case 3:
			r.key = nil
		case 5:
			r.key = []byte{}
		case 7:
			r.value = nil
		case 9:
			r.value = []byte{}
		}
		sent = append(sent, r)
		text := func(b []byte) string {
			if b == nil {
				return "NIL"
			}
			return string(b)
		}
		fmt.Fprintf(&lines, "n:%d,x:1,x:,n:é%d,none:NIL\t%s\t%s\n", i, i, text(r.key), text(r.value))
	}
	if err := c.brokers[0].CopyToContainer(t.Context(), []byte(lines.String()), path, 0o644); err != nil {
		t.Fatal(err)
	}
	var topics []string
	for _, codec := range codecs {
		topic := "records-" + codec
		topics = append(topics, topic)
		c.topic(t, topic, 1, 3)
		c.run(t, "/opt/kafka/bin/kafka-console-producer.sh --bootstrap-server "+addresses(openPort)[0]+" --topic "+topic+
			" --compression-codec "+codec+" --batch-size 300000"+
			" --property parse.headers=true --property parse.key=true --property null.marker=NIL < "+path)
	}
	r := (&reader{name: "node-1", book: &book{}}).read(t, c.source("records", topics...))
	got := r.book.has(t, count*len(codecs))
	for i, codec := range codecs {
		t.Run(codec, func(t *testing.T) {
			stored := c.stored(t, topics[i])
			if len(stored) != count {
				t.Fatalf("the topic has %d records, want %d", len(stored), count)
			}
			var want []string
			for j, r := range stored {
				if used := r.Attrs.CompressionType(); int(used) != i {
					t.Fatalf("a batch has the codec %d, want %d", used, i)
				}
				want = append(want, written(fmt.Sprintf("%s/0/%d", topics[i], j), r.Timestamp, sent[j].key, sent[j].value, sent[j].headers))
			}
			differ(t, "Kafka's own producer", came(got, topics[i]), want)
			c.through(t, "records", topics[i])
		})
	}
	r.steady(t)
}

// testCompacted checks that a source reads over the gaps that compaction leaves, and
// over the batches that it leaves without a record.
func testCompacted(t *testing.T, c *cluster) {
	const topic = "compacted-away"
	c.topic(t, topic, 1, 3, "cleanup.policy=compact", "min.cleanable.dirty.ratio=0.01", "segment.ms=2000")
	batch := func(round string) []*kgo.Record {
		var all []*kgo.Record
		for i := range 10 {
			all = append(all, &kgo.Record{Topic: topic, Key: []byte(strconv.Itoa(i)), Value: []byte(round)})
		}
		return all
	}
	// The last batch of each producer stays, be it without records.
	store(t, c.writer(t), batch("of a producer that wrote nothing else")...)
	w := c.writer(t)
	for i := range 20 {
		store(t, w, batch(strconv.Itoa(i))[i%3:]...)
	}
	time.Sleep(3 * time.Second)
	store(t, w, &kgo.Record{Topic: topic, Key: []byte("the last one"), Value: []byte("in a segment of its own")})
	var stored []*kgo.Record
	until(t, "the records compacted", func() bool {
		stored = c.stored(t, topic)
		return len(stored) <= 20
	})
	t.Logf("%d records are left at %d offsets", len(stored), c.offsets(t, topic, last)[0])
	r := (&reader{name: "node-1", book: &book{}}).read(t, c.source(topic, topic))
	c.through(t, topic, topic)
	differ(t, "a compacted topic", came(r.book.got(), topic), there(stored))
	r.steady(t)
}

// testTransactions checks that the records of a transaction come once it is committed,
// and never where it is not, and that the position of the group is behind it then.
func testTransactions(t *testing.T, c *cluster) {
	const topic = "transactions"
	c.topic(t, topic, 1, 3)
	r := (&reader{name: "node-1", book: &book{}}).read(t, c.source(topic, topic))
	r.connected(t)
	plain, in := c.writer(t), c.writer(t, kgo.TransactionalID("suite"))
	begin := func() {
		t.Helper()
		if err := in.BeginTransaction(); err != nil {
			t.Fatal(err)
		}
	}
	end := func(how kgo.TransactionEndTry) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		if err := in.EndTransaction(ctx, how); err != nil {
			t.Fatal(err)
		}
	}
	begin()
	put(t, in, topic, 0, "a1")
	put(t, plain, topic, 0, "between")
	put(t, in, topic, 0, "a2", "a3")
	time.Sleep(3 * time.Second)
	if got := values(r.book.got()); len(got) > 0 {
		t.Errorf("Work got %q of an open transaction", got)
	}
	end(kgo.TryCommit)
	r.book.has(t, 4)
	begin()
	put(t, in, topic, 0, "b1", "b2")
	put(t, plain, topic, 0, "beside one that is rolled back")
	put(t, in, topic, 0, "b3")
	end(kgo.TryAbort)
	r.book.has(t, 5)
	begin()
	put(t, in, topic, 0, "c")
	end(kgo.TryCommit)
	begin()
	put(t, in, topic, 0, "d")
	end(kgo.TryAbort)
	c.through(t, topic, topic)
	if got, want := values(r.book.got()), []string{"a1", "between", "a2", "a3", "beside one that is rolled back", "c"}; !slices.Equal(got, want) {
		t.Errorf("Work got %q, want %q", got, want)
	}
	r.steady(t)

	// Another group finds all of it in the log at once.
	other := (&reader{name: "node-1", book: &book{}}).read(t, c.source(topic+"-again", topic))
	c.through(t, topic+"-again", topic)
	differ(t, "the log with its transactions", came(other.book.got(), topic), there(c.stored(t, topic)))
}

// testTooLarge checks that a batch that does not fit stops its partition alone, at its
// place, until somebody removes it.
func testTooLarge(t *testing.T, c *cluster) {
	const topic = "too-large"
	c.topic(t, topic, 2, 3)
	w := c.writer(t, kgo.ProducerBatchMaxBytes(16<<20), kgo.ProducerBatchCompression(kgo.ZstdCompression()))
	put(t, w, topic, 0, "before")
	put(t, w, topic, 0, strings.Repeat("a large value ", 400_000))
	put(t, w, topic, 0, "behind")
	set := c.source(topic, topic)
	set.MaxFetchBytes = 4 << 20
	r := (&reader{name: "node-1", book: &book{}}).read(t, set)
	r.away(t, resilience.KindRefused, messaging.ReasonBatch)
	put(t, w, topic, 1, "elsewhere")
	if got := values(r.book.has(t, 2)); !slices.Equal(got, []string{"before", "elsewhere"}) {
		t.Errorf("Work got %.100q, want all but the large record and the one behind it", got)
	}
	until(t, "the group is at the large record", func() bool { return maps.Equal(c.positions(t, topic, topic), map[int32]int64{0: 1, 1: 1}) })
	c.shorten(t, topic, 0, 2)
	if got := values(r.book.has(t, 3)); got[2] != "behind" {
		t.Errorf("Work got %.100q then, want the record behind the large one", got[2])
	}
	r.connected(t)
	c.through(t, topic, topic)
}

// testPositions checks where a group begins, that it goes on there when nobody was in
// it for a while, and that Kafka's own tool may move it.
func testPositions(t *testing.T, c *cluster) {
	const topic = "positions"
	c.topic(t, topic, 2, 3)
	w := c.writer(t)
	put(t, w, topic, 0, "0", "1")
	put(t, w, topic, 1, "0")
	set := c.source(topic, topic)
	set.Start = v1alpha1.EventStartLatest
	b := &book{}
	one := (&reader{name: "node-1", book: b}).read(t, set)
	one.connected(t)
	put(t, w, topic, 0, "2")
	b.has(t, 1)
	put(t, w, topic, 1, "1")
	if got := values(b.has(t, 2)); !slices.Equal(got, []string{"2", "1"}) {
		t.Errorf("Work got %q, want what came after the group began", got)
	}
	one.leave(t)
	if got, want := c.positions(t, topic, topic), map[int32]int64{0: 3, 1: 2}; !maps.Equal(got, want) {
		t.Errorf("the group is at %v, want %v", got, want)
	}
	if got := c.members(t, topic); len(got) != 0 {
		t.Errorf("the group has the members %q after the only one has closed", got)
	}
	one.steady(t)

	put(t, w, topic, 0, "3")
	two := (&reader{name: "node-2", book: b}).read(t, set)
	if got := values(b.has(t, 3)); got[2] != "3" {
		t.Errorf("Work got %q, want what came while the group had no members", got)
	}
	two.leave(t)

	c.run(t, "/opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server "+addresses(openPort)[0]+
		" --group "+topic+" --topic "+topic+":0 --reset-offsets --to-offset 1 --execute")
	three := (&reader{name: "node-3", book: b}).read(t, set)
	if got := values(b.has(t, 6)[3:]); !slices.Equal(got, []string{"1", "2", "3"}) {
		t.Errorf("Work got %q, want the records from the position on that the tool set", got)
	}
	c.through(t, topic, topic)
	three.steady(t)
}

// testRemovedRecords checks that a group goes on at the first record that there is,
// and says so, where the topic has dropped those that it has not read.
func testRemovedRecords(t *testing.T, c *cluster) {
	const topic = "removed"
	c.topic(t, topic, 1, 3)
	w, b := c.writer(t), &book{}
	put(t, w, topic, 0, "0", "1", "2")
	one := (&reader{name: "node-1", book: b}).read(t, c.source(topic, topic))
	b.has(t, 3)
	one.leave(t)
	put(t, w, topic, 0, "3", "4", "5")
	c.set(t, topic, "retention.ms", "1000")
	until(t, "the records removed", func() bool { return c.offsets(t, topic, first)[0] == 6 })
	c.set(t, topic, "retention.ms", "-1")
	put(t, w, topic, 0, "6", "7")
	two := (&reader{name: "node-2", book: b}).read(t, c.source(topic, topic))
	if got := values(b.has(t, 5)[3:]); !slices.Equal(got, []string{"6", "7"}) {
		t.Errorf("Work got %q, want the records that are left", got)
	}
	c.through(t, topic, topic)
	said := two.said("")
	if len(said) != 1 || said[0]["level"] != "WARN" || said[0]["topic"] != topic || said[0]["partition"] != 0.0 || said[0]["offset"] != 3.0 || said[0]["next_offset"] != 6.0 {
		t.Errorf("the log has %v, want one warning that partition 0 goes on at 6 instead of 3", said)
	}
	two.steady(t)

	// The first record that is left may be in the middle of a batch.
	const halved = "halved"
	c.topic(t, halved, 1, 3)
	put(t, w, halved, 0, "0", "1", "2", "3", "4", "5", "6", "7", "8", "9")
	c.shorten(t, halved, 0, 4)
	r := (&reader{name: "node-1", book: &book{}}).read(t, c.source(halved, halved))
	if got := values(r.book.has(t, 6)); !slices.Equal(got, []string{"4", "5", "6", "7", "8", "9"}) {
		t.Errorf("Work got %q of a batch whose first four records were removed", got)
	}
	c.through(t, halved, halved)
	r.steady(t)
}

// testTopicLater checks that a source finds a topic that comes later, its new
// partitions and another topic of the same name, that it reads each from its first
// record on, and that it makes no broker create one.
func testTopicLater(t *testing.T, c *cluster) {
	const here, later, group = "here", "later", "topics"
	c.topic(t, here, 1, 3)
	r := (&reader{name: "node-1", book: &book{}}).read(t, c.source(group, here, later))
	r.away(t, resilience.KindRefused, messaging.ReasonUnknownTopic)
	put(t, c.writer(t), here, 0, "elsewhere")
	r.book.has(t, 1)
	// The source has asked for the topic again by then.
	time.Sleep(12 * time.Second)
	if c.exists(t, later) {
		t.Error("the source made the broker create the topic")
	}
	step := func(what string, count int, want ...string) {
		t.Helper()
		begun := time.Now()
		got := values(r.book.has(t, count)[count-len(want):])
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s: Work got %q, want %q", what, got, want)
		}
		r.connected(t)
		t.Logf("%s: the source has the records after %v", what, time.Since(begun))
	}
	c.topic(t, later, 1, 3)
	put(t, c.writer(t), later, 0, "a", "b")
	step("a topic that comes later", 3, "a", "b")
	c.grow(t, later, 3)
	w := c.writer(t)
	put(t, w, later, 2, "c")
	put(t, w, later, 1, "d")
	step("more partitions", 5, "c", "d")
	c.remove(t, later)
	r.away(t, resilience.KindRefused, messaging.ReasonUnknownTopic)
	c.topic(t, later, 2, 3)
	w = c.writer(t)
	put(t, w, later, 0, "e", "f", "g")
	put(t, w, later, 1, "h")
	step("another topic of that name", 9, "e", "f", "g", "h")
	until(t, "the group has the new positions", func() bool { return maps.Equal(c.positions(t, group, later), map[int32]int64{0: 3, 1: 1}) })
}

// testNodesComeAndGo checks that the partitions of a group move between its Nodes, as
// these come and go, without a record that comes twice, too late or to two Nodes at
// once.
func testNodesComeAndGo(t *testing.T, c *cluster) {
	const topic, partitions = "come-and-go", 6
	c.topic(t, topic, partitions, 3)
	stop := c.feed(t, topic, partitions)
	b := &book{}
	var all []*reader
	join := func(name string) *reader {
		r := (&reader{name: name, book: b}).read(t, c.source(topic, topic))
		all = append(all, r)
		b.more(t, name, 50)
		return r
	}
	one, two, three := join("node-1"), join("node-2"), join("node-3")
	one.leave(t)
	join("node-4")
	two.leave(t)
	three.leave(t)
	b.more(t, "node-4", 100)
	rounds := stop()
	c.through(t, topic, topic)
	if again := b.complete(t, partitions, rounds); again > 0 || b.twice > 0 {
		t.Errorf("%d records came again, and %d came while Work had the one before", again, b.twice)
	}
	for _, r := range all {
		r.steady(t)
		if said := r.said(""); len(said) > 0 {
			t.Errorf("the log of %s has %v, want nothing", r.name, said)
		}
		t.Logf("%s got %d of %d records", r.name, len(b.by(r.name)), rounds*partitions)
	}
}

// testLongWork checks that Work may have a record for longer than the session of a
// member lasts: the Node keeps its partitions, and the others go on.
func testLongWork(t *testing.T, c *cluster) {
	const topic, long = "long-work", 55 * time.Second
	c.topic(t, topic, 2, 3)
	w := c.writer(t)
	put(t, w, topic, 0, "long", "next")
	r := (&reader{name: "node-1", book: &book{}, holds: func(j *job) bool { return string(j.Value) == "long" }}).read(t, c.source(topic, topic))
	held := r.book.has(t, 1)[0]
	count := 1
	for begun := time.Now(); time.Since(begun) < long; time.Sleep(time.Second) {
		put(t, w, topic, 1, "beside it")
		count++
		r.book.has(t, count)
	}
	if isClosed(held.Stop) || held.ctx.Err() != nil {
		t.Error("the consumer wants the record back that Work has for long")
	}
	if got := c.positions(t, topic, topic)[0]; got > 0 {
		t.Errorf("the group is at %d in the partition of that record", got)
	}
	close(held.over)
	got := r.book.has(t, count+1)
	c.through(t, topic, topic)
	if len(got) != count+1 || string(got[count].Value) != "next" {
		t.Errorf("Work got %q, want each record once and the next one last", values(got))
	}
	r.steady(t)
}

// testWorkWithoutEnd checks what the group makes of a Work that does not end: a Node
// that joins gets a partition although Work still has a record of it, with that record,
// and what Work says of it in the end counts for nothing.
func testWorkWithoutEnd(t *testing.T, c *cluster) {
	const topic = "without-end"
	c.topic(t, topic, 2, 3)
	w, b := c.writer(t), &book{}
	put(t, w, topic, 0, "first", "second")
	put(t, w, topic, 1, "first", "second")
	one := (&reader{name: "node-1", book: b, deaf: true, holds: func(j *job) bool { return string(j.Value) == "first" }}).read(t, c.source(topic, topic))
	held := b.has(t, 2)
	end := sync.OnceFunc(func() {
		for _, j := range held {
			close(j.over)
		}
	})
	defer end()
	begun := time.Now()
	two := (&reader{name: "node-2", book: b}).read(t, c.source(topic, topic))
	moved := b.has(t, 4)[2:]
	t.Logf("the other Node has the partition after %v", time.Since(begun))
	if got := values(moved); !slices.Equal(got, []string{"first", "second"}) || moved[0].node != "node-2" || moved[1].node != "node-2" {
		t.Errorf("the other Node got %q, want both records of a partition", got)
	}
	for _, j := range held {
		if gone := j.part == moved[0].part; isClosed(j.Stop) != gone || (j.ctx.Err() != nil) != gone {
			t.Errorf("%s: Stop is closed: %t, its context has ended: %t, want %t for both", j.Position, isClosed(j.Stop), j.ctx.Err() != nil, gone)
		}
	}
	until(t, "the other Node has committed", func() bool { return c.positions(t, topic, topic)[moved[0].part] == 2 })
	end()
	c.through(t, topic, topic)
	// A commit of the first Node would come within a second.
	time.Sleep(3 * time.Second)
	c.through(t, topic, topic)
	if got := b.got(); len(got) != 5 {
		t.Errorf("Work got %d records, want 5", len(got))
	}
	one.steady(t)
	two.steady(t)
}

// testNodeCutOff checks what becomes of a Node that the group does not hear from for
// longer than a session: the others get its partitions, and what it still does then,
// and says once it is back, counts for nothing.
func testNodeCutOff(t *testing.T, c *cluster) {
	const topic, partitions = "cut-off", 4
	c.topic(t, topic, partitions, 3)
	stop := c.feed(t, topic, partitions)
	var (
		b     = &book{}
		way   = c.way(t)
		mu    sync.Mutex
		hold  bool
		held  *job
		reach = c.source(topic, topic)
	)
	reach.Dial = way.dial
	one := (&reader{name: "node-1", book: b, holds: func(j *job) bool {
		mu.Lock()
		defer mu.Unlock()
		if !hold || held != nil {
			return false
		}
		held = j
		return true
	}}).read(t, reach)
	b.more(t, "node-1", 20)
	two := (&reader{name: "node-2", book: b}).read(t, c.source(topic, topic))
	b.more(t, "node-2", 20)
	b.more(t, "node-1", 20)
	mu.Lock()
	hold = true
	mu.Unlock()
	until(t, "a record at Work", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return held != nil
	})
	begun := time.Now()
	way.cut(t)
	until(t, "the other Node has the partition", func() bool {
		return slices.ContainsFunc(b.by("node-2"), func(j *job) bool { return j.Position == held.Position })
	})
	t.Logf("the other Node has the partition after %v", time.Since(begun))
	until(t, "node-1 not connected", func() bool {
		all := one.told()
		return !all[len(all)-1].Connected
	})
	until(t, "the consumer wants the record back", func() bool { return isClosed(held.Stop) })
	until(t, "the other Node has committed", func() bool { return c.positions(t, topic, topic)[held.part] > held.offset })
	at := c.positions(t, topic, topic)
	way.mend(t)
	close(held.over)
	for range 50 {
		now := c.positions(t, topic, topic)
		for part := range int32(partitions) {
			if now[part] < at[part] {
				t.Errorf("the position in partition %d went from %d back to %d", part, at[part], now[part])
			}
		}
		at = now
		time.Sleep(100 * time.Millisecond)
	}
	one.connected(t)
	b.more(t, "node-1", 20)
	rounds := stop()
	c.through(t, topic, topic)
	t.Logf("%d of %d records came again", b.complete(t, partitions, rounds), rounds*partitions)
	if said := one.said("lost its partitions"); len(said) != 1 {
		t.Errorf("the log of the Node that was cut off has %v, want one line that it has lost its partitions", one.said(""))
	}
	two.steady(t)
}

// testNodeThrownOut checks that a Node joins again when somebody throws it out of its
// group, and that the record which Work has then comes again, since another Node may have
// got it meanwhile.
func testNodeThrownOut(t *testing.T, c *cluster) {
	const topic = "thrown-out"
	c.topic(t, topic, 1, 3)
	w, b := c.writer(t), &book{}
	put(t, w, topic, 0, "first", "second")
	var once atomic.Bool
	one := (&reader{name: "node-1", book: b, holds: func(*job) bool { return once.CompareAndSwap(false, true) }}).read(t, c.source(topic, topic))
	held := b.has(t, 1)[0]
	member := c.members(t, topic)
	if len(member) != 1 {
		t.Fatalf("the group has the members %q, want one", member)
	}
	two := (&reader{name: "node-2", book: b}).read(t, c.source(topic, topic))
	two.connected(t)
	c.expel(t, topic, member[0])
	until(t, "the consumer wants the record back", func() bool { return isClosed(held.Stop) })
	close(held.over)
	if got := values(b.has(t, 3)); !slices.Equal(got, []string{"first", "first", "second"}) {
		t.Errorf("Work got %q, want the first record twice", got)
	}
	until(t, "both are members", func() bool { return len(c.members(t, topic)) == 2 })
	c.through(t, topic, topic)
	two.leave(t)
	put(t, w, topic, 0, "third")
	if got := b.has(t, 4); string(got[3].Value) != "third" || got[3].node != "node-1" {
		t.Errorf("%s got %q, want that node-1 gets the third record", got[3].node, got[3].Value)
	}
	c.through(t, topic, topic)
	if said := one.said("lost its partitions"); len(said) != 1 {
		t.Errorf("the log of the Node that was thrown out has %v, want one line that it has lost its partitions", one.said(""))
	}
	one.steady(t)
	two.steady(t)
}

// testBrokersLeaveAGroup checks that the Nodes of a group read on, each record at least
// once and in order, while the broker that keeps the group and leads some of its
// partitions stops, crashes and comes back.
func testBrokersLeaveAGroup(t *testing.T, c *cluster) {
	const topic, partitions = "left", 6
	c.topic(t, topic, partitions, 3, "min.insync.replicas=2")
	stop := c.feed(t, topic, partitions)
	b := &book{}
	var nodes []*reader
	// heard waits until both Nodes have got some records more.
	heard := func() {
		t.Helper()
		for _, r := range nodes {
			b.more(t, r.name, 50)
		}
	}
	for _, name := range []string{"node-1", "node-2"} {
		r := (&reader{name: name, book: b}).read(t, c.source(topic, topic))
		nodes = append(nodes, r)
		b.more(t, name, 20)
	}
	for _, inOrder := range []bool{true, false} {
		heard()
		id := c.coordinator(t, topic)
		c.stop(t, id, inOrder)
		heard()
		until(t, "another broker keeps the group", func() bool { return c.coordinator(t, topic) != id })
		heard()
		c.start(t, id)
		c.ready(t, topic, partitions)
		c.whole(t)
		heard()
	}
	rounds := stop()
	c.through(t, topic, topic)
	t.Logf("%d of %d records came again", b.complete(t, partitions, rounds), rounds*partitions)
	for _, r := range nodes {
		r.connected(t)
		t.Logf("the states of %s were %v, and its log has %v", r.name, r.told(), r.said(""))
	}
}

// testReadPermissions checks which permissions the user of a Node needs for a source
// (docs/architecture/07-multi-protocol.md "Signing in to brokers").
func testReadPermissions(t *testing.T, c *cluster) {
	const read, describe = kmsg.ACLOperationRead, kmsg.ACLOperationDescribe
	// as returns the source of a user who is in the group of its own name and reads
	// the topic of that name, which has one record.
	as := func(t *testing.T, name string) ingress.Subscription {
		c.user(t, name)
		c.topic(t, name, 1, 1)
		put(t, c.writer(t), name, 0, "a value")
		set := c.source(name, name)
		set.Connection = c.settings(securePort, basic(name, passwordOf(name), v1alpha1.MessagingMechanismSCRAMSHA512)).Connection
		return set
	}
	var all sync.WaitGroup
	for i, tc := range []struct {
		name         string
		topic, group []kmsg.ACLOperation
		ok           bool
	}{
		{"none", nil, nil, false},
		{"Read on the topic", []kmsg.ACLOperation{read}, nil, false},
		{"Read on the group", nil, []kmsg.ACLOperation{read}, false},
		{"Describe on both", []kmsg.ACLOperation{describe}, []kmsg.ACLOperation{describe}, false},
		{"Read on the topic, Describe on the group", []kmsg.ACLOperation{read}, []kmsg.ACLOperation{describe}, false},
		{"Describe on the topic, Read on the group", []kmsg.ACLOperation{describe}, []kmsg.ACLOperation{read}, false},
		{"Read on both", []kmsg.ACLOperation{read}, []kmsg.ACLOperation{read}, true},
	} {
		all.Go(func() {
			t.Run(tc.name, func(t *testing.T) {
				name := fmt.Sprint("may-read-", i)
				set := as(t, name)
				for _, op := range tc.topic {
					c.permit(t, name, op, kmsg.ACLResourceTypeTopic, name)
				}
				for _, op := range tc.group {
					c.permit(t, name, op, kmsg.ACLResourceTypeGroup, name)
				}
				r := (&reader{name: "node-1", book: &book{}}).read(t, set)
				if tc.ok {
					r.book.has(t, 1)
					c.through(t, name, name)
					r.steady(t)
					return
				}
				r.away(t, resilience.KindRefused, messaging.ReasonNotReadable)
				if got := r.book.got(); len(got) != 0 {
					t.Errorf("Work got %q", values(got))
				}
				if states := r.told(); len(states) != 1 {
					t.Errorf("the states are %v, want one", states)
				}
			})
		})
	}
	all.Go(func() {
		t.Run("later", func(t *testing.T) {
			const name = "may-read-later"
			r := (&reader{name: "node-1", book: &book{}}).read(t, as(t, name))
			for i, of := range []kmsg.ACLResourceType{kmsg.ACLResourceTypeTopic, kmsg.ACLResourceTypeGroup} {
				r.away(t, resilience.KindRefused, messaging.ReasonNotReadable)
				c.permit(t, name, read, kmsg.ACLResourceTypeTopic, name)
				c.permit(t, name, read, kmsg.ACLResourceTypeGroup, name)
				r.connected(t)
				r.book.has(t, i+1)
				c.through(t, name, name)
				c.revoke(t, name, read, of, name)
				put(t, c.writer(t), name, 0, "a value")
			}
			r.away(t, resilience.KindRefused, messaging.ReasonNotReadable)
			if got := r.book.got(); len(got) > 3 {
				t.Errorf("Work got %d records, want each of the 3 at most once", len(got))
			}
		})
	})
	all.Wait()
}

// testReadAndSignInAgain checks that a source signs in again on its open connections
// while it reads from them.
func testReadAndSignInAgain(t *testing.T, c *cluster) {
	const topic, partitions = "read-and-sign-in-again", 3
	c.topic(t, topic, partitions, 3)
	c.permit(t, plainUser, kmsg.ACLOperationRead, kmsg.ACLResourceTypeTopic, topic)
	c.permit(t, plainUser, kmsg.ACLOperationRead, kmsg.ACLResourceTypeGroup, topic)
	stop := c.feed(t, topic, partitions)
	set := c.source(topic, topic)
	set.Connection = c.settings(securePort, basic(plainUser, passwordOf(plainUser), v1alpha1.MessagingMechanismPlain)).Connection
	r := (&reader{name: "node-1", book: &book{}}).read(t, set)
	r.book.has(t, 20)
	time.Sleep(4 * plainLifetime)
	if n := r.ended.Load(); n != 0 {
		t.Errorf("%d connections have ended", n)
	}
	rounds := stop()
	c.through(t, topic, topic)
	if again := r.book.complete(t, partitions, rounds); again > 0 {
		t.Errorf("%d records came again", again)
	}
	r.steady(t)
}

// testReadQuota checks that a source waits for a broker that holds it back, and does
// not take that for a fault.
func testReadQuota(t *testing.T, c *cluster) {
	const user, count = "slow-reader", 60
	c.user(t, user)
	c.topic(t, user, 1, 3)
	c.permit(t, user, kmsg.ACLOperationRead, kmsg.ACLResourceTypeTopic, user)
	c.permit(t, user, kmsg.ACLOperationRead, kmsg.ACLResourceTypeGroup, user)
	c.quota(t, user, given, 300_000)
	w := c.writer(t, kgo.ProducerBatchCompression(kgo.NoCompression()))
	for i := range count {
		store(t, w, &kgo.Record{Topic: user, Value: bytes.Repeat([]byte{byte('a' + i%26)}, 100_000)})
	}
	set := c.source(user, user)
	set.Connection = c.settings(securePort, basic(user, passwordOf(user), v1alpha1.MessagingMechanismSCRAMSHA256)).Connection
	begun := time.Now()
	r := (&reader{name: "node-1", book: &book{}}).read(t, set)
	r.book.has(t, count)
	if took := time.Since(begun); took < 5*time.Second {
		t.Errorf("the source had %d records of 100 kB within %v, so that no broker held it back", count, took)
	} else {
		t.Logf("the source had the records after %v", took)
	}
	c.through(t, user, user)
	r.steady(t)
}

// testOtherGroups checks that a source shares a group with programs that use the newer
// protocol of groups, whoever came first, and that it says so where a group is not
// one of consumers.
func testOtherGroups(t *testing.T, c *cluster) {
	const topic, partitions, shared = "other-groups", 4, "shared"
	c.topic(t, topic, partitions, 3)

	t.Run("newer protocol", func(t *testing.T) {
		stop := c.feed(t, topic, partitions)
		b := &book{}
		// join has another program join the group, which reads until the returned
		// function is called.
		join := func(name string) func() {
			cl := c.client(t, kgo.ConsumerGroup(topic), kgo.ConsumeTopics(topic), kgo.ServerSideBalancer(), kgo.Balancers(kgo.RangeBalancer()),
				kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.BlockRebalanceOnPoll(), kgo.DisableAutoCommit())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					fetches := cl.PollFetches(ctx)
					fetches.EachRecord(func(r *kgo.Record) {
						b.enter(&job{Delivery: &ingress.Delivery{Message: &ingress.Message{
							Topic: r.Topic, Value: r.Value, Position: fmt.Sprintf("%s/%d/%d", r.Topic, r.Partition, r.Offset),
						}}, node: name, part: r.Partition, offset: r.Offset})
					})
					// What was read last is committed too.
					if err := cl.CommitRecords(context.WithoutCancel(ctx), fetches.Records()...); err != nil {
						t.Errorf("%s: commit: %v", name, err)
					}
					cl.AllowRebalance()
				}
			}()
			return sync.OnceFunc(func() {
				cancel()
				<-done
				cl.Close()
			})
		}
		theirs := join("newer-1")
		defer theirs()
		b.more(t, "newer-1", 20)
		r := (&reader{name: "node-1", book: b}).read(t, c.source(topic, topic))
		b.more(t, "node-1", 20)
		b.more(t, "newer-1", 20)
		theirs()
		b.more(t, "node-1", 200)
		more := join("newer-2")
		defer more()
		b.more(t, "newer-2", 20)
		b.more(t, "node-1", 20)
		r.leave(t)
		b.more(t, "newer-2", 200)
		rounds := stop()
		until(t, "every record read", func() bool {
			at := map[string]bool{}
			for _, j := range b.got() {
				at[j.Position] = true
			}
			return int64(len(at)) == rounds*partitions
		})
		t.Logf("%d of %d records came again", b.complete(t, partitions, rounds), rounds*partitions)
		r.steady(t)
	})

	t.Run("share group", func(t *testing.T) {
		member := c.client(t, kgo.ShareGroup(shared), kgo.ConsumeTopics(topic))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		polled := make(chan struct{})
		go func() {
			defer close(polled)
			for ctx.Err() == nil {
				member.PollFetches(ctx)
			}
		}()
		until(t, "the share group is there", func() bool {
			for _, g := range c.ask(t, kmsg.NewPtrListGroupsRequest()).(*kmsg.ListGroupsResponse).Groups {
				if g.Group == shared {
					return true
				}
			}
			return false
		})
		r := (&reader{name: "node-1", book: &book{}}).read(t, c.source(shared, topic))
		r.away(t, resilience.KindRefused, messaging.ReasonConsumer)
		cancel()
		<-polled
	})
}
