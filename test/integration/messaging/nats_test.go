// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// natsConfig is where the server has its configuration.
const natsConfig = "/etc/nats/nats.conf"

// natsOperator signs in to the server as adminUser.
type natsOperator struct {
	ctr     testcontainers.Container
	address string
	roots   *tls.Config
	js      jetstream.JetStream
}

// startNATS runs one server with JetStream.
func startNATS(t *testing.T, leaf *pki.Leaf, roots *tls.Config, _ string) (operator, string) {
	t.Helper()
	n := &natsOperator{roots: roots}
	n.ctr = contain(t, brokerimage.NATS, map[string]string{
		natsConfig: natsSettings(nobody), "/etc/nats/server.crt": string(leaf.ChainPEM), "/etc/nats/server.key": string(leaf.KeyPEM),
	}, []string{"4222/tcp"},
		testcontainers.WithCmd("--config", natsConfig),
		testcontainers.WithWaitStrategyAndDeadline(startTimeout, wait.ForLog("Server is ready").WithStartupTimeout(startTimeout)))
	n.address = endpoint(t, n.ctr, "4222/tcp")
	nc, err := n.connect(adminUser, adminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	if n.js, err = jetstream.New(nc); err != nil {
		t.Fatal(err)
	}
	return n, n.address
}

// natsSettings returns the configuration of the server, with what
// docs/architecture/07-multi-protocol.md "Signing in to brokers" says that the user
// of a Node needs.
func natsSettings(password string) string {
	return fmt.Sprintf(`
jetstream { store_dir: "/data" }
tls {
  cert_file: "/etc/nats/server.crt"
  key_file: "/etc/nats/server.key"
  timeout: 30
}
authorization {
  timeout: 30
  users: [
    { user: %q, password: %q, permissions: { publish: ">", subscribe: "_INBOX.ruralz.>" } }
    { user: %q, password: %q }
  ]
}
`, nodeUser, password, adminUser, adminPassword)
}

// connect signs in to the server.
func (n *natsOperator) connect(user, password string) (*natsgo.Conn, error) {
	return natsgo.Connect("tls://"+n.address, natsgo.UserInfo(user, password), natsgo.Secure(n.roots), natsgo.Timeout(patience))
}

func (n *natsOperator) password(t *testing.T, value string) {
	t.Helper()
	replace(t, n.ctr, natsConfig, natsSettings(value), "/nats-server", "--signal", "reload=1")
	until(t, "another password", func() bool {
		nc, err := n.connect(nodeUser, value)
		if err == nil {
			nc.Close()
		}
		return err == nil
	})
}

func (n *natsOperator) create(t *testing.T, stream string, _ int, topics ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if _, err := n.js.CreateStream(ctx, jetstream.StreamConfig{Name: stream, Subjects: topics, Storage: jetstream.MemoryStorage}); err != nil {
		t.Fatalf("create the stream %s: %v", stream, err)
	}
}

func (n *natsOperator) publish(t *testing.T, m message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	of := natsgo.NewMsg(m.topic)
	of.Data = []byte(m.value)
	for name, value := range m.headers {
		of.Header[name] = []string{value}
	}
	if m.id != "" {
		of.Header.Set(natsgo.MsgIdHdr, m.id)
	}
	if _, err := n.js.PublishMsg(ctx, of); err != nil {
		t.Fatalf("publish to %s: %v", m.topic, err)
	}
}

func (n *natsOperator) read(t *testing.T, name string) <-chan message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	from, err := n.js.OrderedConsumer(ctx, name, jetstream.OrderedConsumerConfig{})
	if err != nil {
		t.Fatalf("read the stream %s: %v", name, err)
	}
	all, err := from.Messages()
	if err != nil {
		t.Fatalf("read the stream %s: %v", name, err)
	}
	return reading(t, func(ctx context.Context, give func(message)) {
		defer all.Stop()
		for {
			got, err := all.Next(jetstream.NextContext(ctx))
			if err != nil {
				return
			}
			m := message{topic: got.Subject(), value: string(got.Data()), headers: map[string]string{}}
			for name, values := range got.Headers() {
				m.header(name, values[0], natsgo.MsgIdHdr)
			}
			give(m)
		}
	})
}
