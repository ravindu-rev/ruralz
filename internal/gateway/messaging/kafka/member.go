// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

const (
	// sessionTime is how long the group waits for a sign of life before it gives the
	// partitions of a Node to others, rebalanceTime how long it waits for its members
	// to join again, and beatEvery the time between two signs of life (targets). They
	// lie within the bounds that a broker has by default.
	sessionTime   = 45 * time.Second
	rebalanceTime = time.Minute
	beatEvery     = 3 * time.Second
	// shareTime is how long the group may take to give the Node its partitions,
	// without another reason, before the state says so (target): longer than it waits
	// for a member that has died, and then for the others to join again.
	shareTime = 2 * time.Minute

	// handBack is how long Work has for the record of a partition that goes to another
	// Node, before its context ends, returnTime how long the consumer waits for it
	// then, and partTime how long it goes on trying to commit what is done (targets).
	// Together they are shorter than rebalanceTime.
	handBack   = 10 * time.Second
	returnTime = time.Second
	partTime   = 5 * time.Second

	// protocolType is that of a group of consumers.
	protocolType = "consumer"
)

var (
	errNoGroup  = errors.New("no broker has said yet which one keeps the group")
	errStranger = errors.New("the brokers name one of their cluster that they do not list")
	errProtocol = errors.New("the group shares its partitions by another protocol")
	// errNumber and errNoPartition are the errors of a group whose partitions another
	// program shares out.
	errNumber      = errors.New("the group has given the Node a partition with a number less than zero")
	errNoPartition = errors.New("the group has given the Node a partition that the topic does not have")
	errUnheard     = errors.New("the group did not hear from the Node in time")
	errNotShared   = errors.New("the group has not shared out its partitions")
)

// membership is the place of the Node in its group. The mutex of the consumer guards
// it.
type membership struct {
	// node is the broker that keeps the group, its coordinator; noNode while nobody
	// has said which one does. warm is when it last answered over a connection that
	// is there still.
	node int32
	warm time.Time
	// id is the name of the member, and gen the generation of the group that it is a
	// member of; -1 for none. owned is the one in which it got its partitions.
	id         string
	gen, owned int32
	// in says that it has its partitions, and syncing that the group is about to
	// share them out. again says that the member has to join once more, and doubted
	// that the group has thrown it out or has not taken its last sign of life, until
	// the next one shows that it is kept.
	in, syncing, again, doubted bool
	// heard is when the coordinator last counted it among the members, and beat when
	// the next sign of life is due.
	heard, beat time.Time
	// waits is since when it waits for its partitions with nothing else in the way;
	// zero while it does not.
	waits time.Time
	// trouble is why the member has no place.
	trouble trouble
}

// outsider returns the membership of a Node that is in no group.
func outsider() membership { return membership{node: noNode, gen: -1, owned: -1} }

// attend keeps the Node a member of its group.
func (c *consumer) attend(ctx context.Context) { c.toil(ctx, c.sits, c.duty) }

func (c *consumer) duty() (func(context.Context), time.Time) {
	c.mu.Lock()
	defer c.unlock()
	now, g := c.clk.Now(), &c.group
	next := now.Add(time.Hour)
	sooner := func(at time.Time) {
		if at.After(now) && at.Before(next) {
			next = at
		}
	}
	if len(c.lanes) > 0 {
		if end := g.heard.Add(sessionTime); end.After(now) {
			sooner(end)
		} else {
			c.expelled(0)
		}
	}
	left := c.partWith(now, sooner)
	if g.trouble.next.After(now) {
		sooner(g.trouble.next)
		return nil, next
	}
	switch {
	case c.node == noNode: // The session wakes the member.
	case g.node == noNode:
		return c.seekGroup(), time.Time{}
	case g.in && !g.beat.After(now):
		return c.giveSign(), time.Time{}
	case !left && (!g.in || g.again) && !c.closing:
		return c.join(), time.Time{}
	case g.in:
		sooner(g.beat)
	}
	return nil, next
}

// partWith lets go of the partitions that leave, once what is done of them is
// committed or nobody waits for that any more, and returns whether some are left.
func (c *consumer) partWith(now time.Time, sooner func(time.Time)) bool {
	left := false
	for _, l := range c.sorted() {
		if !l.leaving {
			continue
		}
		over := l.due.Add(partTime)
		switch {
		case (l.work == nil || !l.due.After(now)) && !l.unsaved(), !over.After(now):
			c.drop(l)
			continue
		case l.due.After(now):
			sooner(l.due)
		}
		sooner(over)
		left = true
	}
	return left
}

// dismiss hands the partition of l back to the group.
func (c *consumer) dismiss(l *lane, now time.Time) {
	l.leaving, l.due = true, now.Add(handBack+returnTime)
	c.halt(l)
	poke(c.files)
}

// halt wants the record of l back, whose Work has handBack for it.
func (c *consumer) halt(l *lane) {
	c.recall(l)
	if l.work != nil && l.late == nil {
		l.late = c.clk.AfterFunc(handBack, l.end)
	}
}

// recall has Work begin nothing more with the record of l, and drops the others.
func (c *consumer) recall(l *lane) {
	if !l.halted {
		l.halted = true
		close(l.stop)
	}
	c.room.shed(l, l.queued)
	c.room.forgo(l)
}

// drop forgets l, which the Node does not have any more. Work may still have its
// record, of which nothing is committed then.
func (c *consumer) drop(l *lane) {
	l.gone = true
	delete(c.lanes, l.spot)
	c.room.settle()
	c.room.advance(c.clk.Now())
	c.changed = true
}

// expelled says that the Node is no member of the group any more, by the error code
// of its coordinator or, for zero, since that has not answered for so long.
func (c *consumer) expelled(code int16) {
	why := errUnheard
	if code != 0 {
		why = brokerError(code, nil)
	}
	g := &c.group
	if code == kerr.UnknownMemberID.Code {
		g.id = ""
	}
	c.forfeit(why)
	if code != 0 && g.doubted {
		// Nor did the group keep it the last time.
		c.meet(&g.trouble, messaging.Refused(messaging.ReasonBusy, why))
		return
	}
	g.doubted = g.doubted || code != 0
	g.trouble.next = c.clk.Now().Add(askAgain().Pause(1, c.rand.Uint64()))
}

// forfeit says that the Node has no partition of the group any more because of why.
// Others may have them already, so nothing of them is committed.
func (c *consumer) forfeit(why error) {
	if n := len(c.lanes); n > 0 {
		c.log.Warn("the Node has lost its partitions of a group; others may repeat what it works on", catalog.KeyCount, n, catalog.KeyError, why.Error())
	}
	for _, l := range c.sorted() {
		c.halt(l)
		c.drop(l)
	}
	g := &c.group
	g.gen, g.owned, g.in, g.syncing, g.again = -1, -1, false, false, false
}

// misled says that the Node cannot use what the group has told it about its
// partitions. Those that it had may be another member's by now.
func (c *consumer) misled(why error) {
	c.forfeit(why)
	c.meet(&c.group.trouble, messaging.Refused(messaging.ReasonConsumer, why))
}

// consult asks the coordinator of the group.
func (c *consumer) consult(ctx context.Context, req kmsg.Request) (kmsg.Response, error) {
	node, most := noNode, answerTimeout
	c.with(func() {
		node = c.group.node
		if c.clk.Since(c.group.warm) > idleTimeout {
			most = c.net.patience() // There may be no connection.
		}
	})
	if node == noNode {
		return nil, errNoGroup
	}
	resp, err := c.net.askFor(ctx, node, req, most)
	c.with(func() {
		if node == c.group.node {
			c.group.warm = time.Time{}
			if err == nil {
				c.group.warm = c.clk.Now()
			}
		}
	})
	return resp, err
}

// seekGroup asks which broker keeps the group.
func (c *consumer) seekGroup() func(context.Context) {
	node, gen := c.node, c.group.gen
	req := kmsg.NewPtrFindCoordinatorRequest()
	// An older version asks for one group, and the newer ones for some.
	req.CoordinatorKey, req.CoordinatorKeys = c.set.Group, []string{c.set.Group}
	return func(ctx context.Context) {
		resp, err := c.net.ask(ctx, node, req)
		c.mu.Lock()
		defer c.unlock()
		g := &c.group
		if err != nil {
			c.astray(ctx, &g.trouble, err)
			return
		}
		m := resp.(*kmsg.FindCoordinatorResponse) // The answer is always of the request's own kind.
		at, code := m.NodeID, m.ErrorCode
		if len(m.Coordinators) > 0 {
			at, code = m.Coordinators[0].NodeID, m.Coordinators[0].ErrorCode
		}
		switch {
		case code != 0:
			c.turnedAway(&g.trouble, code, gen)
		case !c.known[at]:
			c.meet(&g.trouble, messaging.Refused(messaging.ReasonBusy, errStranger))
			c.lookSoon(c.clk.Now())
		default:
			now := c.clk.Now()
			g.node, g.warm, g.beat = at, time.Time{}, now
			g.trouble.next = time.Time{}
			poke(c.files)
		}
	}
}

// giveSign tells the group that the Node is there.
func (c *consumer) giveSign() func(context.Context) {
	req := kmsg.NewPtrHeartbeatRequest()
	req.Group, req.MemberID, req.Generation = c.set.Group, c.group.id, c.group.gen
	return func(ctx context.Context) {
		resp, err := c.consult(ctx, req)
		c.mu.Lock()
		defer c.unlock()
		now, g := c.clk.Now(), &c.group
		g.beat = now.Add(beatEvery)
		if err != nil {
			g.doubted = true
			c.astray(ctx, &g.trouble, err)
			return
		}
		switch code := resp.(*kmsg.HeartbeatResponse).ErrorCode; code {
		case 0, kerr.RebalanceInProgress.Code:
			g.heard, g.doubted, g.again = now, false, g.again || code != 0
			c.kept()
		case kerr.UnknownMemberID.Code, kerr.IllegalGeneration.Code, kerr.FencedInstanceID.Code:
			c.expelled(code)
		default:
			g.doubted = true
			c.turnedAway(&g.trouble, code, req.Generation)
		}
	}
}

// join makes the Node a member of the group, or takes it into the next generation,
// and gets its partitions. Those that it has go on meanwhile.
func (c *consumer) join() func(context.Context) {
	g := &c.group
	g.again = false
	node := g.node
	balancer := kgo.CooperativeStickyBalancer()
	owned := map[string][]int32{}
	for _, l := range c.sorted() {
		owned[l.topic] = append(owned[l.topic], l.part)
	}
	how := kmsg.NewJoinGroupRequestProtocol()
	how.Name = balancer.ProtocolName()
	how.Metadata = balancer.JoinGroupMetadata(slices.Clone(c.names), owned, g.owned)
	req := kmsg.NewPtrJoinGroupRequest()
	req.Group, req.MemberID, req.ProtocolType = c.set.Group, g.id, protocolType
	req.SessionTimeoutMillis, req.RebalanceTimeoutMillis = int32(sessionTime/time.Millisecond), int32(rebalanceTime/time.Millisecond)
	req.Protocols = append(req.Protocols, how)
	return func(ctx context.Context) {
		resp, err := c.net.askFor(ctx, node, req, rebalanceTime+c.net.patience())
		m := c.joined(ctx, resp, err)
		if m == nil {
			return
		}
		sync := kmsg.NewPtrSyncGroupRequest()
		sync.Group, sync.MemberID, sync.Generation = c.set.Group, m.MemberID, m.Generation
		sync.ProtocolType, sync.Protocol = kmsg.StringPtr(protocolType), kmsg.StringPtr(how.Name)
		if m.LeaderID == m.MemberID && len(m.Members) > 0 && !m.SkipAssignment {
			var why *messaging.Error
			if sync.GroupAssignment, why = c.shareOut(ctx, node, balancer, m.Members); why != nil {
				c.unshared(why)
				return
			}
		}
		resp, err = c.net.askFor(ctx, node, sync, rebalanceTime+c.net.patience())
		c.synced(ctx, sync, resp, err)
	}
}

// joined takes the answer to the request to join, and returns it where the Node is a
// member then.
func (c *consumer) joined(ctx context.Context, resp kmsg.Response, err error) *kmsg.JoinGroupResponse {
	c.mu.Lock()
	defer c.unlock()
	now, g := c.clk.Now(), &c.group
	if err != nil {
		c.broke(ctx, err, now)
		return nil
	}
	m := resp.(*kmsg.JoinGroupResponse) // See seekGroup.
	switch m.ErrorCode {
	case 0:
		if m.Protocol != nil && *m.Protocol != "" && *m.Protocol != kgo.CooperativeStickyBalancer().ProtocolName() {
			c.misled(errProtocol)
			return nil
		}
		g.id, g.gen, g.syncing, g.heard = m.MemberID, m.Generation, true, now
		if m.LeaderID != m.MemberID {
			c.plan = nil
		}
		return m
	case kerr.MemberIDRequired.Code:
		if g.in = false; g.id != "" || m.MemberID == "" {
			g.id = "" // It had one already, or gets none.
			c.turnedAway(&g.trouble, m.ErrorCode, g.gen)
			return nil
		}
		g.id = m.MemberID
	case kerr.UnknownMemberID.Code, kerr.IllegalGeneration.Code, kerr.FencedInstanceID.Code:
		c.expelled(m.ErrorCode)
	default:
		g.in = false
		c.turnedAway(&g.trouble, m.ErrorCode, g.gen)
	}
	return nil
}

// broke says that the coordinator has not answered a request on which it lets the
// members wait for each other.
func (c *consumer) broke(ctx context.Context, err error, now time.Time) {
	g := &c.group
	if !errors.Is(err, errSlow) && !g.heard.IsZero() {
		g.heard = now // Until now it was waiting with the others.
	}
	g.in, g.syncing = false, false
	c.astray(ctx, &g.trouble, err)
	poke(c.files)
}

// unshared says that the Node has not shared out the partitions of the group because of
// why. The other members wait for that.
func (c *consumer) unshared(why *messaging.Error) {
	c.mu.Lock()
	defer c.unlock()
	g := &c.group
	g.in, g.syncing = false, false
	c.meet(&g.trouble, why)
	poke(c.files)
}

// shareOut divides the partitions of the topics of all members among them, as their
// balancer does.
func (c *consumer) shareOut(ctx context.Context, node int32, balancer kgo.GroupBalancer, members []kmsg.JoinGroupResponseMember) ([]kmsg.SyncGroupRequestGroupAssignment, *messaging.Error) {
	refused := func(err error) *messaging.Error {
		return messaging.Refused(messaging.ReasonConsumer, fmt.Errorf("share out the partitions of the group: %w", err))
	}
	how, ok := balancer.(kgo.ConsumerBalancerBalance)
	if !ok {
		return nil, refused(errProtocol)
	}
	slices.SortFunc(members, func(a, b kmsg.JoinGroupResponseMember) int { return strings.Compare(a.MemberID, b.MemberID) })
	all, err := kgo.NewConsumerBalancer(how, members)
	if err != nil {
		return nil, refused(err)
	}
	plan := map[string]int32{}
	for some := range slices.Chunk(slices.Sorted(maps.Keys(all.MemberTopics())), maxNames) {
		// Until now there may be a connection for the joining alone.
		resp, err := c.net.askFor(ctx, node, aboutTopics(some), c.net.patience())
		if err != nil {
			return nil, c.failure(ctx, err)
		}
		told := byName(resp.(*kmsg.MetadataResponse).Topics) // See seekGroup.
		c.with(func() {
			for _, name := range some {
				plan[name] = c.counts(name, told[name])
			}
		})
	}
	got, err := all.BalanceOrError(maps.Clone(plan))
	if err != nil {
		return nil, refused(err)
	}
	c.mu.Lock()
	defer c.unlock()
	c.plan = plan
	return got.IntoSyncAssignment(), nil
}

// synced takes the partitions that the group has given the Node.
func (c *consumer) synced(ctx context.Context, req *kmsg.SyncGroupRequest, resp kmsg.Response, err error) {
	c.mu.Lock()
	defer c.unlock()
	now, g := c.clk.Now(), &c.group
	if err != nil {
		c.broke(ctx, err, now)
		return
	}
	g.in, g.syncing = false, false
	m := resp.(*kmsg.SyncGroupResponse) // See seekGroup.
	switch m.ErrorCode {
	case 0:
	case kerr.RebalanceInProgress.Code:
		// Somebody else has joined meanwhile.
		g.heard = now
		g.trouble.wait(now, c.rand.Uint64())
		return
	case kerr.UnknownMemberID.Code, kerr.IllegalGeneration.Code, kerr.FencedInstanceID.Code:
		c.expelled(m.ErrorCode)
		return
	default:
		c.turnedAway(&g.trouble, m.ErrorCode, req.Generation)
		return
	}
	got, err := assigned(m.MemberAssignment)
	if err != nil {
		c.misled(err)
		return
	}
	g.in, g.heard, g.beat, g.owned = true, now, now.Add(beatEvery), g.gen
	if g.trouble.next = (time.Time{}); g.doubted {
		g.beat = now
	} else {
		c.kept()
	}
	c.given(got, now)
}

// assigned returns the partitions in the answer of a group, which has them from the
// member that shares them out, maybe another program. None are given by no bytes.
func assigned(p []byte) (map[string][]int32, error) {
	if len(p) == 0 {
		return nil, nil
	}
	got, err := kgo.ParseConsumerSyncAssignment(p)
	if err != nil {
		return nil, fmt.Errorf("the partitions that the group has given the Node: %w", err)
	}
	for _, topic := range slices.Sorted(maps.Keys(got)) {
		for _, part := range got[topic] {
			if part < 0 {
				return nil, fmt.Errorf("%w: %s/%d", errNumber, topic, part)
			}
		}
	}
	return got, nil
}

// given makes the lanes those of the partitions in got. The others go back to the
// group, which shares them out again once they are free.
func (c *consumer) given(got map[string][]int32, now time.Time) {
	mine := map[spot]bool{}
	for _, topic := range slices.Sorted(maps.Keys(got)) {
		f := c.feeds[topic]
		if f == nil {
			continue
		}
		for _, part := range got[topic] {
			at := spot{topic: topic, part: part}
			if mine[at] = true; c.lanes[at] != nil {
				continue
			}
			if len(c.open(f)) == 0 {
				f.none = time.Time{}
			}
			f.due = now
			l := newLane(f, part)
			l.told = now
			c.lanes[at] = l
			c.room.add(l)
			if l.absent() {
				// The one that shared them out may have heard of it first.
				c.lookSoon(now)
			}
		}
	}
	for _, l := range c.sorted() {
		if !mine[l.spot] {
			c.dismiss(l, now)
			c.group.again = true
		}
	}
	c.room.settle()
	c.room.advance(now)
	c.changed = true
	c.man()
	poke(c.files)
}

// farewell tells the group that the Node leaves it.
func (c *consumer) farewell(ctx context.Context) {
	var (
		id   string
		node int32
	)
	c.with(func() { id, node = c.group.id, c.group.node })
	if id == "" || node == noNode {
		return
	}
	req := kmsg.NewPtrLeaveGroupRequest()
	// An older version has one member, and the newer ones some.
	req.Group, req.MemberID = c.set.Group, id
	member := kmsg.NewLeaveGroupRequestMember()
	member.MemberID = id
	req.Members = append(req.Members, member)
	// Without an answer the group hears nothing of the Node for a while instead.
	_, _ = c.net.askFor(ctx, node, req, farewellTime)
}

// meet says that t is in the way because of why.
func (c *consumer) meet(t *trouble, why *messaging.Error) {
	t.meet(why, c.clk.Now(), c.rand.Uint64())
	c.changed = true
}

// settled ends t.
func (c *consumer) settled(t *trouble) {
	if t.why != nil {
		c.changed = true
	}
	*t = trouble{}
}

// kept says that the group has the Node as a member, so that what it could not commit
// has no reason to wait long any more.
func (c *consumer) kept() {
	if c.group.trouble.why != nil {
		c.filing.hasten(c.clk.Now(), c.rand.Uint64())
		poke(c.files)
	}
	c.settled(&c.group.trouble)
}

// astray says that the coordinator has not answered, so that the consumer asks again
// which broker keeps the group.
func (c *consumer) astray(ctx context.Context, t *trouble, err error) {
	if ctx.Err() != nil {
		return
	}
	c.group.node = noNode
	c.meet(t, c.failure(ctx, err))
	c.lookSoon(c.clk.Now())
	poke(c.sits)
}

// turnedAway takes an error code of the coordinator that holds for a whole request,
// which went out in the generation gen.
func (c *consumer) turnedAway(t *trouble, code int16, gen int32) {
	now, g := c.clk.Now(), &c.group
	switch code {
	case kerr.RebalanceInProgress.Code:
		// The members share out the partitions, and then it goes on.
		t.wait(now, c.rand.Uint64())
		return
	case kerr.IllegalGeneration.Code, kerr.UnknownMemberID.Code, kerr.FencedInstanceID.Code:
		if gen == g.gen && g.in {
			g.beat = now // Its sign of life shows whether the Node is a member still.
			poke(c.sits)
		}
	case kerr.NotCoordinator.Code, kerr.CoordinatorNotAvailable.Code:
		g.node = noNode
		poke(c.sits)
	}
	c.meet(t, groupFailure(code))
}

// groupFailure returns what the error code of a coordinator means for the source.
func groupFailure(code int16) *messaging.Error {
	said := brokerError(code, nil)
	switch code {
	case kerr.GroupAuthorizationFailed.Code, kerr.TopicAuthorizationFailed.Code, kerr.ClusterAuthorizationFailed.Code:
		return messaging.Refused(messaging.ReasonNotReadable, said)
	case kerr.InconsistentGroupProtocol.Code, kerr.InvalidGroupID.Code, kerr.InvalidSessionTimeout.Code,
		kerr.GroupMaxSizeReached.Code, kerr.GroupIDNotFound.Code:
		return messaging.Refused(messaging.ReasonConsumer, said)
	case kerr.UnsupportedVersion.Code:
		return messaging.Refused(messaging.ReasonUnsupported, said)
	}
	return messaging.Refused(messaging.ReasonBusy, said)
}

// failure says why a request has no answer: why there is no connection to the broker, or
// what has become of the one that there was.
func (c *consumer) failure(ctx context.Context, err error) *messaging.Error {
	var (
		dial  *dialError
		known *messaging.Error
	)
	why := connectFailure(ctx, err)
	switch {
	case errors.As(err, &dial), errors.As(err, &known):
		return why
	case errors.Is(err, errSlow), errors.Is(err, os.ErrDeadlineExceeded):
		// By the clock of the consumer or by that of the library.
		return &messaging.Error{Kind: resilience.KindTimeout, Err: err}
	case why.Kind == resilience.KindConnect:
		return &messaging.Error{Kind: resilience.KindReset, Err: err}
	}
	return why
}
