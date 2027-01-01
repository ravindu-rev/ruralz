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
	"strings"
	"testing"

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
	one := kmsg.NewCreateACLsRequestCreation()
	one.ResourceType, one.ResourceName, one.ResourcePatternType = kmsg.ACLResourceTypeTopic, topic, kmsg.ACLResourcePatternTypeLiteral
	one.Principal, one.Host, one.Operation, one.PermissionType = "User:"+user, "*", op, kmsg.ACLPermissionTypeAllow
	req := kmsg.NewPtrCreateACLsRequest()
	req.Creations = append(req.Creations, one)
	for _, a := range c.ask(t, req).(*kmsg.CreateACLsResponse).Results {
		check(t, "allow "+user, a.ErrorCode, a.ErrorMessage)
	}
	c.allowed(t, user, op, topic, true)
}

// forbid takes back what allow gave.
func (c *cluster) forbid(t *testing.T, user string, op kmsg.ACLOperation, topic string) {
	t.Helper()
	one := kmsg.NewDeleteACLsRequestFilter()
	one.ResourceType, one.ResourceName, one.ResourcePatternType = kmsg.ACLResourceTypeTopic, &topic, kmsg.ACLResourcePatternTypeLiteral
	one.Principal, one.Operation, one.PermissionType = kmsg.StringPtr("User:"+user), op, kmsg.ACLPermissionTypeAllow
	req := kmsg.NewPtrDeleteACLsRequest()
	req.Filters = append(req.Filters, one)
	for _, a := range c.ask(t, req).(*kmsg.DeleteACLsResponse).Results {
		check(t, "forbid "+user, a.ErrorCode, a.ErrorMessage)
	}
	c.allowed(t, user, op, topic, false)
}

// allowed waits until every broker has the permission, or has it no more.
func (c *cluster) allowed(t *testing.T, user string, op kmsg.ACLOperation, topic string, want bool) {
	t.Helper()
	c.agree(t, "the permission of "+user, func() kmsg.Request {
		req := kmsg.NewPtrDescribeACLsRequest()
		req.ResourceType, req.ResourceName, req.ResourcePatternType = kmsg.ACLResourceTypeTopic, &topic, kmsg.ACLResourcePatternTypeLiteral
		req.Principal, req.Operation, req.PermissionType = kmsg.StringPtr("User:"+user), op, kmsg.ACLPermissionTypeAllow
		return req
	}, func(resp kmsg.Response) bool {
		return len(resp.(*kmsg.DescribeACLsResponse).Resources) > 0 == want
	})
}

// quota bounds the bytes that each broker takes from user in a second.
func (c *cluster) quota(t *testing.T, user string, bytes float64) {
	t.Helper()
	who := kmsg.NewAlterClientQuotasRequestEntryEntity()
	who.Type, who.Name = "user", &user
	op := kmsg.NewAlterClientQuotasRequestEntryOp()
	op.Key, op.Value = "producer_byte_rate", bytes
	one := kmsg.NewAlterClientQuotasRequestEntry()
	one.Entity, one.Ops = append(one.Entity, who), append(one.Ops, op)
	req := kmsg.NewPtrAlterClientQuotasRequest()
	req.Entries = append(req.Entries, one)
	for _, a := range c.ask(t, req).(*kmsg.AlterClientQuotasResponse).Entries {
		check(t, "quota of "+user, a.ErrorCode, a.ErrorMessage)
	}
}

// stored returns the records of topic, those of each partition in order.
func (c *cluster) stored(t *testing.T, topic string) []*kgo.Record {
	t.Helper()
	of := kmsg.NewListOffsetsRequestTopic()
	of.Topic = topic
	starts := map[int32]kgo.Offset{}
	for part := range c.leaders(t, topic) {
		one := kmsg.NewListOffsetsRequestTopicPartition()
		one.Partition, one.Timestamp = part, -1
		of.Partitions = append(of.Partitions, one)
		starts[part] = kgo.NewOffset().AtStart()
	}
	req := kmsg.NewPtrListOffsetsRequest()
	req.ReplicaID = -1
	req.Topics = append(req.Topics, of)
	var want int64
	for _, a := range c.ask(t, req).(*kmsg.ListOffsetsResponse).Topics[0].Partitions {
		check(t, "end of "+topic, a.ErrorCode, nil)
		want += a.Offset
	}
	if want == 0 {
		return nil
	}
	cl := c.client(t, kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: starts}))
	defer cl.Close()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	var all []*kgo.Record
	for int64(len(all)) < want {
		fetches := cl.PollFetches(ctx)
		if err := fetches.Err(); err != nil {
			t.Fatalf("read %s after %d of %d records: %v", topic, len(all), want, err)
		}
		all = append(all, fetches.Records()...)
	}
	return all
}
