// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/testcontainers/testcontainers-go/network"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/nats"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
)

// cluster is three servers that know each other, each with a name that it tells
// to its clients and a certificate for that name.
type cluster struct {
	wiretest.Names
	trust   *wiretest.Trust
	servers map[string]*server
}

func startCluster(t *testing.T) *cluster {
	t.Helper()
	between, err := network.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := between.Remove(context.Background()); err != nil {
			t.Errorf("remove the network: %v", err)
		}
	})
	names := []string{"n1", "n2", "n3"}
	c := &cluster{trust: wiretest.NewTrust(t, "localhost", "127.0.0.1", "n1.test", "n2.test", "n3.test"), servers: map[string]*server{}}
	c.Where = func(ctx context.Context, name string) (string, error) {
		return c.servers[name].PortEndpoint(ctx, port, "")
	}
	for _, name := range names {
		c.servers[name] = start(t, brokerimage.NATS, fmt.Sprintf(`
server_name: %[1]s
client_advertise: "%[1]s.test:4222"
jetstream { store_dir: "/data" }
cluster { name: "ruralz", port: 6222, routes: [ "nats://n1:6222", "nats://n2:6222", "nats://n3:6222" ] }
lame_duck_grace_period: "2s"
lame_duck_duration: "30s"
authorization {
  users: [
    { user: "node", password: "p", permissions: { publish: "orders.>", subscribe: "_INBOX.ruralz.>" } }
    { user: "admin", password: "p" }
    %[2]s
  ]
}
`, name, user("reader", "billing", `"_INBOX.ruralz.>"`, asks, pulls, confirms, creates))+mutual, c.trust.Files(), network.WithNetwork([]string{name}, between))
	}
	return c
}

// streams returns what the operator manages streams with at the server with this
// name.
func (c *cluster) streams(ctx context.Context, t *testing.T, name string) jetstream.JetStream {
	t.Helper()
	return streams(t, c.servers[name].admin(ctx, t, asAdmin(), natsgo.Secure(c.trust.Client(true)("localhost")), natsgo.IgnoreDiscoveredServers()))
}

// orders returns the stream as the server with this name has it.
func (c *cluster) orders(ctx context.Context, t *testing.T, name string) jetstream.Stream {
	t.Helper()
	js := c.streams(ctx, t, name)
	return ask(ctx, t, func(ctx context.Context) (jetstream.Stream, error) {
		return js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}, Replicas: 3})
	})
}

// inSync waits until every replica of st has all that its leader has.
func inSync(ctx context.Context, t *testing.T, st jetstream.Stream) {
	t.Helper()
	for {
		of := info(ctx, t, st).Cluster
		if of != nil && of.Leader != "" && len(of.Replicas) == 2 &&
			!slices.ContainsFunc(of.Replicas, func(r *jetstream.PeerInfo) bool { return !r.Current || r.Offline }) {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("the stream has %+v, want two replicas that have everything", of)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// flow is the messages that a Node publishes one after the other. It sends each
// until the stream has it, as the Upstream layer does.
type flow struct {
	published uint64
	failed    []error
}

// run sends messages until more says that it is enough.
func (f *flow) run(ctx context.Context, t *testing.T, c messaging.Publisher, more func() bool) {
	t.Helper()
	for more() {
		f.published++
		m := &messaging.Message{Topic: "orders.created", ID: fmt.Sprintf("id-%d", f.published)}
		for {
			try, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err := c.Publish(try, m, func() {})
			cancel()
			if err == nil {
				break
			}
			f.failed = append(f.failed, err)
			var known *messaging.Error
			if errors.As(err, &known) && known.Final() || ctx.Err() != nil {
				t.Fatalf("Publish = %v of message %d", err, f.published)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAClusterThatLosesAServer: a server that shuts down tells its clients, and
// one that dies does not. The client goes on at a server that the cluster told
// it of, and the stream has every message once.
func TestAClusterThatLosesAServer(t *testing.T) {
	redisserver.NeedContainers(t)
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	c := startCluster(t)
	st := c.orders(ctx, t, "n2")
	inSync(ctx, t, st)

	p := wiretest.Producer(clock.Real(), c.Dial, "n1.test:4222")
	p.TLS, p.SignIn.Basic, p.Stream = c.trust.Client(true), wiretest.Basic("node", "p"), "ORDERS"
	pub, states := wiretest.Open(t, nats.Open, p)
	states.Connected(t)
	flow := &flow{}

	// The first one leaves as its operator tells it to.
	if code, _, err := c.servers["n1"].Exec(ctx, []string{"/nats-server", "--signal", "ldm=1"}); code != 0 || err != nil {
		t.Fatalf("the signal to the server ends with %d, %v", code, err)
	}
	flow.run(ctx, t, pub, func() bool {
		state, err := c.servers["n1"].State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return state.Running
	})
	if all := states.All(); len(all) != 1 || c.Last() == "n1" {
		t.Errorf("the client told %v and is at %s, want that nobody hears of a server that says that it leaves", all, c.Last())
	}
	for _, err := range flow.failed {
		// The stream may elect another leader meanwhile.
		if wiretest.Of(err, resilience.KindReset) || wiretest.Of(err, resilience.KindConnect) {
			t.Errorf("Publish = %v, want that no message fails with the connection", err)
		}
	}

	// It comes back, and the one that the client went to dies.
	if err := c.servers["n1"].Start(ctx); err != nil {
		t.Fatal(err)
	}
	inSync(ctx, t, st)
	dead, now := c.Last(), time.Duration(0)
	if err := c.servers[dead].Stop(ctx, &now); err != nil {
		t.Fatal(err)
	}
	for until := flow.published + 20; flow.published < until; {
		flow.run(ctx, t, pub, func() bool { return flow.published < until })
	}
	states.Connected(t)
	if c.Last() == dead {
		t.Errorf("the client is at %s, which is dead", dead)
	}
	arrived(t, c.orders(ctx, t, c.Last()), flow.published)
}
