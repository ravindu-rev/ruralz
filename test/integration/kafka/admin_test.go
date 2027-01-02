// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"hash"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// client returns a client of the library that may do everything. The end of t
// closes it.
func (c *cluster) client(t *testing.T, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	cl, err := kgo.NewClient(append(opts,
		kgo.SeedBrokers(addresses(openPort)...), kgo.Dialer(c.dial), kgo.ClientID("suite"), kgo.DisableClientMetrics(),
		// A question may come before a topic or a broker is there.
		kgo.RetryTimeout(patience), kgo.RequestRetries(1000))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// ask sends req to the cluster.
func (c *cluster) ask(t *testing.T, req kmsg.Request) kmsg.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	resp, err := c.admin.Request(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", kmsg.NameForKey(req.Key()), err)
	}
	return resp
}

// check fails t for an error code in the answer to what.
func check(t *testing.T, what string, code int16, words *string) {
	t.Helper()
	if err := kerr.ErrorForCode(code); err != nil {
		if words != nil {
			err = fmt.Errorf("%w (%s)", err, *words)
		}
		t.Fatalf("%s: %v", what, err)
	}
}

// agree waits until every broker answers req in the way that ok wants, since each
// of them learns of a change in its own time.
func (c *cluster) agree(t *testing.T, what string, req func() kmsg.Request, ok func(kmsg.Response) bool) {
	t.Helper()
	for i := range size {
		until(t, fmt.Sprintf("%s on broker %d", what, i+1), func() bool {
			resp, err := c.admin.Broker(i+1).Request(t.Context(), req())
			return err == nil && ok(resp)
		})
	}
}

// whole waits until every broker knows every other one.
func (c *cluster) whole(t *testing.T) {
	t.Helper()
	c.agree(t, "three brokers", func() kmsg.Request { return about() }, func(resp kmsg.Response) bool {
		return len(resp.(*kmsg.MetadataResponse).Brokers) == size
	})
}

// about asks for topics, and that the broker creates none.
func about(names ...string) *kmsg.MetadataRequest {
	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{}
	req.AllowAutoTopicCreation = false
	for _, name := range names {
		t := kmsg.NewMetadataRequestTopic()
		t.Topic = kmsg.StringPtr(name)
		req.Topics = append(req.Topics, t)
	}
	return req
}

// topic creates a topic with so many partitions and replicas and with settings,
// each name=value, and waits until the brokers agree on it.
func (c *cluster) topic(t *testing.T, name string, partitions int32, replicas int16, settings ...string) {
	t.Helper()
	topic := kmsg.NewCreateTopicsRequestTopic()
	topic.Topic, topic.NumPartitions, topic.ReplicationFactor = name, partitions, replicas
	for _, s := range settings {
		name, value, _ := strings.Cut(s, "=")
		one := kmsg.NewCreateTopicsRequestTopicConfig()
		one.Name, one.Value = name, &value
		topic.Configs = append(topic.Configs, one)
	}
	req := kmsg.NewPtrCreateTopicsRequest()
	req.Topics = append(req.Topics, topic)
	for _, a := range c.ask(t, req).(*kmsg.CreateTopicsResponse).Topics {
		// A request without an answer comes again, and the cluster may have carried
		// out the first one.
		if a.ErrorCode != kerr.TopicAlreadyExists.Code {
			check(t, "create "+name, a.ErrorCode, a.ErrorMessage)
		}
	}
	c.ready(t, name, int(partitions))
}

// ready waits until every broker knows the leaders of the partitions of topic and
// has all of their replicas in sync.
func (c *cluster) ready(t *testing.T, topic string, partitions int) {
	t.Helper()
	c.agree(t, "the leaders of "+topic, func() kmsg.Request { return about(topic) }, func(resp kmsg.Response) bool {
		a := resp.(*kmsg.MetadataResponse).Topics[0]
		if a.ErrorCode != 0 || len(a.Partitions) != partitions {
			return false
		}
		for _, p := range a.Partitions {
			if p.ErrorCode != 0 || p.Leader < 0 || len(p.ISR) != len(p.Replicas) {
				return false
			}
		}
		return true
	})
}

// exists reports whether a broker has topic.
func (c *cluster) exists(t *testing.T, topic string) bool {
	t.Helper()
	a := c.ask(t, about(topic)).(*kmsg.MetadataResponse).Topics[0]
	if a.ErrorCode == kerr.UnknownTopicOrPartition.Code {
		return false
	}
	check(t, "metadata of "+topic, a.ErrorCode, nil)
	return true
}

// remove deletes topic and waits until no broker has it.
func (c *cluster) remove(t *testing.T, topic string) {
	t.Helper()
	one := kmsg.NewDeleteTopicsRequestTopic()
	one.Topic = &topic
	req := kmsg.NewPtrDeleteTopicsRequest()
	req.TopicNames, req.Topics = []string{topic}, []kmsg.DeleteTopicsRequestTopic{one}
	for _, a := range c.ask(t, req).(*kmsg.DeleteTopicsResponse).Topics {
		// As for a topic that is there already.
		if a.ErrorCode != kerr.UnknownTopicOrPartition.Code {
			check(t, "delete "+topic, a.ErrorCode, a.ErrorMessage)
		}
	}
	c.agree(t, "no topic "+topic, func() kmsg.Request { return about(topic) }, func(resp kmsg.Response) bool {
		return resp.(*kmsg.MetadataResponse).Topics[0].ErrorCode == kerr.UnknownTopicOrPartition.Code
	})
}

// leaders returns the brokers that lead the partitions of topic.
func (c *cluster) leaders(t *testing.T, topic string) map[int32]int {
	t.Helper()
	a := c.ask(t, about(topic)).(*kmsg.MetadataResponse).Topics[0]
	check(t, "metadata of "+topic, a.ErrorCode, nil)
	all := map[int32]int{}
	for _, p := range a.Partitions {
		all[p.Partition] = int(p.Leader)
	}
	return all
}

// turn puts the replicas of each partition of topic, which every broker has, in
// another order and has the first ones lead. The order is another one for each of
// size rounds in a row.
func (c *cluster) turn(t *testing.T, topic string, partitions, round int) {
	t.Helper()
	these, lead := kmsg.NewAlterPartitionAssignmentsRequestTopic(), kmsg.NewElectLeadersRequestTopic()
	these.Topic, lead.Topic = topic, topic
	for i := range partitions {
		one := kmsg.NewAlterPartitionAssignmentsRequestTopicPartition()
		one.Partition = int32(i)
		for j := range size {
			one.Replicas = append(one.Replicas, int32((i+j+round)%size+1))
		}
		these.Partitions, lead.Partitions = append(these.Partitions, one), append(lead.Partitions, one.Partition)
	}
	order, elect := kmsg.NewPtrAlterPartitionAssignmentsRequest(), kmsg.NewPtrElectLeadersRequest()
	order.Topics, elect.Topics = append(order.Topics, these), append(elect.Topics, lead)
	ordered := c.ask(t, order).(*kmsg.AlterPartitionAssignmentsResponse)
	check(t, "another order of the replicas of "+topic, ordered.ErrorCode, ordered.ErrorMessage)
	for _, p := range ordered.Topics[0].Partitions {
		check(t, "another order of the replicas of "+topic, p.ErrorCode, p.ErrorMessage)
	}
	elected := c.ask(t, elect).(*kmsg.ElectLeadersResponse)
	check(t, "other leaders of "+topic, elected.ErrorCode, nil)
	for _, p := range elected.Topics[0].Partitions {
		if p.ErrorCode != kerr.ElectionNotNeeded.Code {
			check(t, "other leaders of "+topic, p.ErrorCode, p.ErrorMessage)
		}
	}
}

// user gives user its password for both SCRAM mechanisms.
func (c *cluster) user(t *testing.T, user string) {
	t.Helper()
	const rounds = 4096
	for mechanism, h := range map[int8]func() hash.Hash{1: sha256.New, 2: sha512.New} {
		salt := []byte("the salt of " + user)
		salted, err := pbkdf2.Key(h, passwordOf(user), salt, rounds, h().Size())
		if err != nil {
			t.Fatal(err)
		}
		one := kmsg.NewAlterUserSCRAMCredentialsRequestUpsertion()
		one.Name, one.Mechanism, one.Iterations, one.Salt, one.SaltedPassword = user, mechanism, rounds, salt, salted
		// A request may have a user once.
		req := kmsg.NewPtrAlterUserSCRAMCredentialsRequest()
		req.Upsertions = append(req.Upsertions, one)
		for _, a := range c.ask(t, req).(*kmsg.AlterUserSCRAMCredentialsResponse).Results {
			check(t, "password of "+user, a.ErrorCode, a.ErrorMessage)
		}
	}
	c.agree(t, "the password of "+user, func() kmsg.Request {
		one := kmsg.NewDescribeUserSCRAMCredentialsRequestUser()
		one.Name = user
		req := kmsg.NewPtrDescribeUserSCRAMCredentialsRequest()
		req.Users = append(req.Users, one)
		return req
	}, func(resp kmsg.Response) bool {
		all := resp.(*kmsg.DescribeUserSCRAMCredentialsResponse).Results
		return len(all) == 1 && len(all[0].CredentialInfos) == 2
	})
}

// allow lets user do op with topic.
func (c *cluster) allow(t *testing.T, user string, op kmsg.ACLOperation, topic string) {
	t.Helper()
	c.permit(t, user, op, kmsg.ACLResourceTypeTopic, topic)
}

// forbid takes back what allow gave.
func (c *cluster) forbid(t *testing.T, user string, op kmsg.ACLOperation, topic string) {
	t.Helper()
	c.revoke(t, user, op, kmsg.ACLResourceTypeTopic, topic)
}

// permit lets user do op with the topic or the group of that name.
func (c *cluster) permit(t *testing.T, user string, op kmsg.ACLOperation, kind kmsg.ACLResourceType, name string) {
	t.Helper()
	one := kmsg.NewCreateACLsRequestCreation()
	one.ResourceType, one.ResourceName, one.ResourcePatternType = kind, name, kmsg.ACLResourcePatternTypeLiteral
	one.Principal, one.Host, one.Operation, one.PermissionType = "User:"+user, "*", op, kmsg.ACLPermissionTypeAllow
	req := kmsg.NewPtrCreateACLsRequest()
	req.Creations = append(req.Creations, one)
	for _, a := range c.ask(t, req).(*kmsg.CreateACLsResponse).Results {
		check(t, "allow "+user, a.ErrorCode, a.ErrorMessage)
	}
	c.allowed(t, user, op, kind, name, true)
}

// revoke takes back what permit gave.
func (c *cluster) revoke(t *testing.T, user string, op kmsg.ACLOperation, kind kmsg.ACLResourceType, name string) {
	t.Helper()
	one := kmsg.NewDeleteACLsRequestFilter()
	one.ResourceType, one.ResourceName, one.ResourcePatternType = kind, &name, kmsg.ACLResourcePatternTypeLiteral
	one.Principal, one.Operation, one.PermissionType = kmsg.StringPtr("User:"+user), op, kmsg.ACLPermissionTypeAllow
	req := kmsg.NewPtrDeleteACLsRequest()
	req.Filters = append(req.Filters, one)
	for _, a := range c.ask(t, req).(*kmsg.DeleteACLsResponse).Results {
		check(t, "forbid "+user, a.ErrorCode, a.ErrorMessage)
	}
	c.allowed(t, user, op, kind, name, false)
}

// allowed waits until every broker has the permission, or has it no more.
func (c *cluster) allowed(t *testing.T, user string, op kmsg.ACLOperation, kind kmsg.ACLResourceType, name string, want bool) {
	t.Helper()
	c.agree(t, "the permission of "+user, func() kmsg.Request {
		req := kmsg.NewPtrDescribeACLsRequest()
		req.ResourceType, req.ResourceName, req.ResourcePatternType = kind, &name, kmsg.ACLResourcePatternTypeLiteral
		req.Principal, req.Operation, req.PermissionType = kmsg.StringPtr("User:"+user), op, kmsg.ACLPermissionTypeAllow
		return req
	}, func(resp kmsg.Response) bool {
		return len(resp.(*kmsg.DescribeACLsResponse).Resources) > 0 == want
	})
}

// The names of the quotas for the bytes that each broker takes from a user, or gives
// to one, in a second.
const taken, given = "producer_byte_rate", "consumer_byte_rate"

// quota bounds what is taken from user, or given to it.
func (c *cluster) quota(t *testing.T, user, name string, bytes float64) {
	t.Helper()
	who := kmsg.NewAlterClientQuotasRequestEntryEntity()
	who.Type, who.Name = "user", &user
	op := kmsg.NewAlterClientQuotasRequestEntryOp()
	op.Key, op.Value = name, bytes
	one := kmsg.NewAlterClientQuotasRequestEntry()
	one.Entity, one.Ops = append(one.Entity, who), append(one.Ops, op)
	req := kmsg.NewPtrAlterClientQuotasRequest()
	req.Entries = append(req.Entries, one)
	for _, a := range c.ask(t, req).(*kmsg.AlterClientQuotasResponse).Entries {
		check(t, "quota of "+user, a.ErrorCode, a.ErrorMessage)
	}
}

// The first record that a partition has, and the end of those that a reader gets
// who waits for the end of a transaction.
const first, last = -2, -1

// offsets returns the first or the last offset of each partition of topic.
func (c *cluster) offsets(t *testing.T, topic string, which int64) map[int32]int64 {
	t.Helper()
	of := kmsg.NewListOffsetsRequestTopic()
	of.Topic = topic
	for part := range c.leaders(t, topic) {
		one := kmsg.NewListOffsetsRequestTopicPartition()
		one.Partition, one.Timestamp = part, which
		of.Partitions = append(of.Partitions, one)
	}
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID, req.IsolationLevel = -1, 1
	req.Topics = append(req.Topics, of)
	all := map[int32]int64{}
	for _, a := range c.ask(t, req).(*kmsg.ListOffsetsResponse).Topics[0].Partitions {
		check(t, "offsets of "+topic, a.ErrorCode, nil)
		all[a.Partition] = a.Offset
	}
	return all
}

// stored returns the records of topic as the library reads them, those of each
// partition in order, and none of a transaction that was not committed.
func (c *cluster) stored(t *testing.T, topic string) []*kgo.Record {
	t.Helper()
	// Not every offset is that of a record.
	begin, end := c.offsets(t, topic, first), c.offsets(t, topic, last)
	left := map[int32]kgo.Offset{}
	for part := range end {
		if begin[part] < end[part] {
			left[part] = kgo.NewOffset().AtStart()
		}
	}
	if len(left) == 0 {
		return nil
	}
	cl := c.client(t, kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: maps.Clone(left)}),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()), kgo.KeepControlRecords())
	defer cl.Close()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	var all []*kgo.Record
	for len(left) > 0 {
		fetches := cl.PollFetches(ctx)
		if err := fetches.Err(); err != nil {
			t.Fatalf("read %s after %d records: %v", topic, len(all), err)
		}
		for _, r := range fetches.Records() {
			if r.Offset >= end[r.Partition]-1 {
				delete(left, r.Partition)
			}
			if !r.Attrs.IsControl() {
				all = append(all, r)
			}
		}
	}
	return all
}

// writer returns a client that stores records in the partitions that they name.
func (c *cluster) writer(t *testing.T, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	return c.client(t, append(opts, kgo.RecordPartitioner(kgo.ManualPartitioner()))...)
}

// put stores a record for each value in a partition of topic, all in one batch.
func put(t *testing.T, cl *kgo.Client, topic string, part int32, values ...string) {
	t.Helper()
	all := make([]*kgo.Record, len(values))
	for i, v := range values {
		all[i] = &kgo.Record{Topic: topic, Partition: part, Value: []byte(v)}
	}
	store(t, cl, all...)
}

// store stores the records.
func store(t *testing.T, cl *kgo.Client, records ...*kgo.Record) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := cl.ProduceSync(ctx, records...).FirstErr(); err != nil {
		t.Fatalf("store in %s: %v", records[0].Topic, err)
	}
}

// feed stores records in each partition of topic all the time, whose values are their
// offsets, until the returned function is called, which returns how many each has.
func (c *cluster) feed(t *testing.T, topic string, partitions int32) func() int64 {
	t.Helper()
	var (
		cl     = c.writer(t)
		over   atomic.Bool
		rounds = make(chan int64, 1)
	)
	go func() {
		n := int64(0)
		defer func() { rounds <- n }()
		for ; !over.Load(); n++ {
			var all []*kgo.Record
			for part := range partitions {
				all = append(all, &kgo.Record{Topic: topic, Partition: part, Value: strconv.AppendInt(nil, n, 10)})
			}
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			err := cl.ProduceSync(ctx, all...).FirstErr()
			cancel()
			if err != nil {
				t.Errorf("store record %d in %s: %v", n, topic, err)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	end := sync.OnceValue(func() int64 {
		over.Store(true)
		return <-rounds
	})
	t.Cleanup(func() { end() })
	return end
}

// set gives topic a setting, and waits until every broker has it.
func (c *cluster) set(t *testing.T, topic, name, value string) {
	t.Helper()
	to := kmsg.NewIncrementalAlterConfigsRequestResourceConfig()
	to.Name, to.Value = name, &value
	of := kmsg.NewIncrementalAlterConfigsRequestResource()
	of.ResourceType, of.ResourceName, of.Configs = kmsg.ConfigResourceTypeTopic, topic, append(of.Configs, to)
	req := kmsg.NewPtrIncrementalAlterConfigsRequest()
	req.Resources = append(req.Resources, of)
	for _, a := range c.ask(t, req).(*kmsg.IncrementalAlterConfigsResponse).Resources {
		check(t, "set "+name+" of "+topic, a.ErrorCode, a.ErrorMessage)
	}
	c.agree(t, name+" of "+topic, func() kmsg.Request {
		of := kmsg.NewDescribeConfigsRequestResource()
		of.ResourceType, of.ResourceName, of.ConfigNames = kmsg.ConfigResourceTypeTopic, topic, []string{name}
		req := kmsg.NewPtrDescribeConfigsRequest()
		req.Resources = append(req.Resources, of)
		return req
	}, func(resp kmsg.Response) bool {
		all := resp.(*kmsg.DescribeConfigsResponse).Resources
		return len(all) == 1 && len(all[0].Configs) == 1 && all[0].Configs[0].Value != nil && *all[0].Configs[0].Value == value
	})
}

// shorten removes the records of a partition before an offset.
func (c *cluster) shorten(t *testing.T, topic string, part int32, before int64) {
	t.Helper()
	to := kmsg.NewDeleteRecordsRequestTopicPartition()
	to.Partition, to.Offset = part, before
	of := kmsg.NewDeleteRecordsRequestTopic()
	of.Topic, of.Partitions = topic, append(of.Partitions, to)
	req := kmsg.NewPtrDeleteRecordsRequest()
	req.Topics = append(req.Topics, of)
	for _, a := range c.ask(t, req).(*kmsg.DeleteRecordsResponse).Topics[0].Partitions {
		check(t, "remove records of "+topic, a.ErrorCode, nil)
	}
}

// grow gives topic so many partitions.
func (c *cluster) grow(t *testing.T, topic string, partitions int32) {
	t.Helper()
	of := kmsg.NewCreatePartitionsRequestTopic()
	of.Topic, of.Count = topic, partitions
	req := kmsg.NewPtrCreatePartitionsRequest()
	req.Topics = append(req.Topics, of)
	for _, a := range c.ask(t, req).(*kmsg.CreatePartitionsResponse).Topics {
		check(t, "partitions of "+topic, a.ErrorCode, a.ErrorMessage)
	}
	c.ready(t, topic, int(partitions))
}

// coordinator returns the broker that keeps group.
func (c *cluster) coordinator(t *testing.T, group string) int {
	t.Helper()
	req := kmsg.NewPtrFindCoordinatorRequest()
	req.CoordinatorKey, req.CoordinatorKeys = group, []string{group}
	a := c.ask(t, req).(*kmsg.FindCoordinatorResponse)
	check(t, "the coordinator of "+group, a.ErrorCode, a.ErrorMessage)
	if len(a.Coordinators) == 0 {
		return int(a.NodeID)
	}
	check(t, "the coordinator of "+group, a.Coordinators[0].ErrorCode, a.Coordinators[0].ErrorMessage)
	return int(a.Coordinators[0].NodeID)
}

// members returns the IDs of the members of group.
func (c *cluster) members(t *testing.T, group string) []string {
	t.Helper()
	req := kmsg.NewPtrDescribeGroupsRequest()
	req.Groups = []string{group}
	a := c.ask(t, req).(*kmsg.DescribeGroupsResponse).Groups[0]
	check(t, "describe "+group, a.ErrorCode, nil)
	var all []string
	for _, m := range a.Members {
		all = append(all, m.MemberID)
	}
	return all
}

// expel throws a member out of group, as an operator does.
func (c *cluster) expel(t *testing.T, group, member string) {
	t.Helper()
	one := kmsg.NewLeaveGroupRequestMember()
	one.MemberID = member
	req := kmsg.NewPtrLeaveGroupRequest()
	req.Group, req.MemberID, req.Members = group, member, append(req.Members, one)
	a := c.ask(t, req).(*kmsg.LeaveGroupResponse)
	check(t, "a member of "+group, a.ErrorCode, nil)
	for _, m := range a.Members {
		check(t, "a member of "+group, m.ErrorCode, nil)
	}
}

// positions returns where group is in each partition of topic, -1 for none.
func (c *cluster) positions(t *testing.T, group, topic string) map[int32]int64 {
	t.Helper()
	of := kmsg.NewOffsetFetchRequestGroupTopic()
	of.Topic = topic
	for part := range c.leaders(t, topic) {
		of.Partitions = append(of.Partitions, part)
	}
	one := kmsg.NewOffsetFetchRequestGroup()
	one.Group, one.Topics = group, append(one.Topics, of)
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Groups = append(req.Groups, one)
	all := map[int32]int64{}
	for _, g := range c.ask(t, req).(*kmsg.OffsetFetchResponse).Groups {
		check(t, "positions of "+group, g.ErrorCode, nil)
		for _, of := range g.Topics {
			for _, p := range of.Partitions {
				check(t, "positions of "+group, p.ErrorCode, nil)
				all[p.Partition] = p.Offset
			}
		}
	}
	return all
}

// through waits until group has a position at the end of each partition of topic.
func (c *cluster) through(t *testing.T, group, topic string) {
	t.Helper()
	until(t, group+" through with "+topic, func() bool {
		return maps.Equal(c.positions(t, group, topic), c.offsets(t, topic, last))
	})
}
