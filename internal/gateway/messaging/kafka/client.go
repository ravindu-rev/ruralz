// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

const (
	// clientID is the client.id of every Node, so that one quota can hold for
	// all of them.
	clientID = "ruralz"
	// idleTimeout is how long a connection stays open that nothing uses; the
	// library closes it between that and twice as long.
	idleTimeout = 90 * time.Second
	// answerTimeout is how long a broker has to answer a question about the
	// cluster (target).
	answerTimeout = 5 * time.Second
	// maxAnswerBytes is the largest answer that the client reads (target).
	maxAnswerBytes = 32 << 20
	// maxTries is how many brokers the client asks in a row before it says that
	// none answers (target). The next try goes on with the others.
	maxTries = 8
	// namedTopics is the newest version of a produce request that names its
	// topics. The next one has their IDs instead, which a topic loses when
	// somebody deletes it and creates it again.
	namedTopics = 12
)

var (
	// errSlow is the cause of a request that no broker answered in time.
	errSlow = errors.New("the broker did not answer in time")
	// errNoBrokers is the cause of an answer without any broker, as from one that
	// has only just started.
	errNoBrokers = errors.New("the broker lists no broker of its cluster")
)

// client is the library's client for the brokers of one Upstream with what
// every use of Kafka shares: how it dials and signs in, and how it finds a
// broker that answers. The library knows the protocol and its versions; it
// repeats nothing by itself.
type client struct {
	conn  *messaging.Connection
	lib   *kgo.Client
	lines *lines

	// brokers is the cluster as the library knows it. One goroutine alone calls
	// find and moved.
	brokers []kmsg.MetadataResponseBroker
}

// newClient returns a client that has no connection yet, or an error for
// settings that no broker could take. It tells w about its connections.
func newClient(conn *messaging.Connection, w watch, opts ...kgo.Opt) (*client, error) {
	c := &client{conn: conn, lines: newLines(conn, w)}
	newest := kversion.Stable()
	newest.SetMaxKeyVersion(int16(kmsg.Produce), namedTopics)
	all := []kgo.Opt{
		kgo.SeedBrokers(conn.Addresses...),
		kgo.ClientID(clientID),
		kgo.Dialer(c.dial),
		kgo.WithHooks(w),
		kgo.MaxVersions(newest),
		kgo.MinVersions(kversion.V0_11_0()),
		kgo.RequestRetries(0),
		// The client bounds every request by its own clock, so this is for the
		// writes, and for the steps of a sign-in.
		kgo.RequestTimeoutOverhead(signInTimeout),
		kgo.ConnIdleTimeout(idleTimeout),
		// The client asks for the brokers itself, when it has to know.
		kgo.MetadataMaxAge(time.Hour),
		kgo.MetadataMinAge(time.Hour),
		kgo.BrokerMaxReadBytes(maxAnswerBytes),
		// The library never fetches by itself. It wants this below the other one.
		kgo.FetchMaxBytes(maxAnswerBytes / 2),
		kgo.DisableClientMetrics(),
	}
	m, err := c.mechanism()
	if err != nil {
		return nil, err
	}
	if m != nil {
		all = append(all, kgo.SASL(m))
	}
	lib, err := kgo.NewClient(append(all, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("kafka client: %w", err)
	}
	c.lib = lib
	return c, nil
}

// close ends the library and returns once nothing of it reaches the network or
// a secret any more.
func (c *client) close() {
	c.lib.Close()
	c.lines.close()
}

// dialError is why a dial failed. It hides the cause from the library, which
// dials a second time at once after some of them.
type dialError struct{ why error }

func (e *dialError) Error() string { return e.why.Error() }

// dial opens a connection, on a goroutine of the library.
func (c *client) dial(ctx context.Context, _, address string) (net.Conn, error) {
	if !c.lines.begin() {
		return nil, &dialError{why: messaging.ErrClosed}
	}
	defer c.lines.end()
	var conn net.Conn
	err := c.conn.Try(func() (err error) {
		conn, err = c.conn.Connect(ctx, address)
		return err
	})
	if err != nil {
		return nil, &dialError{why: err}
	}
	return c.lines.add(conn), nil
}

// patience is how long one broker may take from the dial to its first answer.
func (c *client) patience() time.Duration {
	return c.conn.ConnectTimeout + c.conn.HandshakeTimeout + signInTimeout + answerTimeout
}

// within returns ctx with an end after d by the clock, and what to call once it
// is used no more. The cause of that end is errSlow.
func (c *client) within(ctx context.Context, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	t := c.conn.Clock.AfterFunc(d, func() { cancel(errSlow) })
	return ctx, func() {
		t.Stop()
		cancel(nil)
	}
}

// find asks one broker after another which brokers the cluster has until one
// answers, and returns that one. So the library knows the cluster as it is now.
// Without an answer the error is the one that says most.
func (c *client) find(ctx context.Context) (int32, error) {
	var worst *messaging.Error
	for range min(maxTries, max(len(c.brokers)+1, len(c.conn.Addresses))) {
		node, brokers, err := c.any(ctx)
		if err == nil {
			c.brokers = brokers
			return node, nil
		}
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		why := connectFailure(ctx, err)
		if why.Reason == messaging.ReasonSignIn {
			// The others would refuse the same password, each a time more.
			return 0, why
		}
		if worst == nil || telling(why) > telling(worst) {
			worst = why
		}
	}
	return 0, worst
}

// any asks the next broker in turn, one of the cluster or a bootstrap address,
// for the brokers.
func (c *client) any(ctx context.Context) (int32, []kmsg.MetadataResponseBroker, error) {
	ctx, done := c.within(ctx, c.patience())
	defer done()
	shard := c.lib.RequestSharded(ctx, aboutBrokers())[0]
	if shard.Err != nil {
		return 0, nil, late(ctx, shard.Err)
	}
	// The answer is always of the request's own kind.
	switch m := shard.Resp.(*kmsg.MetadataResponse); {
	case m.ErrorCode != 0:
		return 0, nil, brokerError(m.ErrorCode, nil)
	case len(m.Brokers) == 0:
		return 0, nil, errNoBrokers
	default:
		return shard.Meta.NodeID, byNode(m.Brokers), nil
	}
}

// ask sends req to a broker of the cluster and returns its answer. It is safe for
// concurrent use.
func (c *client) ask(ctx context.Context, node int32, req kmsg.Request) (kmsg.Response, error) {
	return c.askFor(ctx, node, req, answerTimeout)
}

// askFor is ask for an answer that may take as long as most.
func (c *client) askFor(ctx context.Context, node int32, req kmsg.Request, most time.Duration) (kmsg.Response, error) {
	ctx, done := c.within(ctx, most)
	defer done()
	resp, err := c.send(ctx, node, req)
	return resp, late(ctx, err)
}

// send sends req to a broker of the cluster and returns its answer. The library ends a
// connection over which an answer does not come in time, and with it the requests behind
// that one: the broker has not answered them in time either.
func (c *client) send(ctx context.Context, node int32, req kmsg.Request) (kmsg.Response, error) {
	cuts := c.lines.cutBy(node)
	resp, err := c.lib.Broker(int(node)).Request(ctx, req)
	if behindAnother(err) && c.lines.cutBy(node) == cuts {
		err = errSlow
	}
	return resp, err
}

// moved reports whether the library knows other brokers, or other addresses of
// them, than m tells.
func (c *client) moved(m *kmsg.MetadataResponse) bool {
	return !slices.EqualFunc(c.brokers, byNode(m.Brokers), func(a, b kmsg.MetadataResponseBroker) bool {
		return a.NodeID == b.NodeID && a.Host == b.Host && a.Port == b.Port
	})
}

func byNode(brokers []kmsg.MetadataResponseBroker) []kmsg.MetadataResponseBroker {
	return slices.SortedFunc(slices.Values(brokers), func(a, b kmsg.MetadataResponseBroker) int {
		return int(a.NodeID) - int(b.NodeID)
	})
}

// late returns errSlow where that ended ctx, else err.
func late(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errSlow) {
		return errSlow
	}
	return err
}

// aboutBrokers asks for the brokers and for no topic.
func aboutBrokers() *kmsg.MetadataRequest {
	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{}
	return req
}

// aboutTopics asks for these topics, and that the broker creates none of them.
func aboutTopics(names []string) *kmsg.MetadataRequest {
	req := kmsg.NewPtrMetadataRequest()
	req.AllowAutoTopicCreation = false
	for _, name := range names {
		t := kmsg.NewMetadataRequestTopic()
		t.Topic = kmsg.StringPtr(name)
		req.Topics = append(req.Topics, t)
	}
	return req
}

// watch is told what becomes of the connections, on their goroutines and those of
// the library, and until a moment after the client has closed. Nobody notices a panic
// there, so none of these functions lets one out.
type watch struct {
	// wrote is told that a part of a produce request went out to a broker.
	wrote func(node int32)
	// lost is told that a connection to a broker has ended, other than by the
	// client.
	lost func(node int32)
	// answers reads the answer to a fetch of that version to its end, all that
	// follows its number, while the library waits for it. An error ends the
	// connection. It is nil for a client that fetches nothing.
	answers func(node int32, version int16, from *io.LimitedReader) error
}

// OnBrokerConnect implements kgo.HookBrokerConnect.
func (watch) OnBrokerConnect(b kgo.BrokerMetadata, _ time.Duration, conn net.Conn, err error) {
	if l, ok := conn.(*line); ok && err == nil {
		l.ready(b.NodeID)
	}
}

// OnBrokerWrite implements kgo.HookBrokerWrite.
func (w watch) OnBrokerWrite(b kgo.BrokerMetadata, key int16, n int, _, _ time.Duration, _ error) {
	if key == int16(kmsg.Produce) && n > 0 {
		w.wrote(b.NodeID)
	}
}
