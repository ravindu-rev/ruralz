// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package mqtt is the integration suite of the clients of MQTT 5
// (docs/engineering/03-testing-and-quality-strategy.md "Message brokers"). The
// clients publish to Mosquitto in containers and consume from it, and the library
// of MQTT is at the other end.
package mqtt

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mosquitto"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
)

const (
	// startTimeout bounds the start of a container, the pull of its image
	// included; it ends only tests that fail.
	startTimeout = 5 * time.Minute
	// home is where a broker has its configuration and its certificates.
	home = "/mosquitto/config/"
)

// each runs test with the image of each broker.
func each(t *testing.T, test func(t *testing.T, image string)) {
	t.Helper()
	redisserver.NeedContainers(t)
	for name, image := range map[string]string{"2.0": brokerimage.Mosquitto20, "2.1": brokerimage.Mosquitto} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, image)
		})
	}
}

// broker is a Mosquitto in a container.
type broker struct{ *mosquitto.Container }

// start runs image with config, which has listeners on ports, and with files
// beside it, until the test ends.
func start(t *testing.T, image, config string, files map[string]string, ports ...string) *broker {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	put := []testcontainers.ContainerFile{{Reader: strings.NewReader(config), ContainerFilePath: home + "mosquitto.conf", FileMode: 0o644}}
	for name, text := range files {
		put = append(put, testcontainers.ContainerFile{Reader: strings.NewReader(text), ContainerFilePath: home + name, FileMode: 0o644})
	}
	var open []wait.Strategy
	for i, p := range ports {
		ports[i] = p + "/tcp"
		open = append(open, wait.ForListeningPort(ports[i]))
	}
	ctr, err := mosquitto.Run(ctx, image, testcontainers.WithLogger(redisserver.NewTestLog(t)),
		testcontainers.WithFiles(put...), testcontainers.WithExposedPorts(ports...), testcontainers.WithWaitStrategy(open...))
	if ctr != nil {
		t.Cleanup(func() { end(t, ctr) })
	}
	if err != nil {
		t.Fatalf("run %s: %v", image, err)
	}
	return &broker{ctr}
}

// end removes ctr, whose log tells what went wrong in a test that failed.
func end(t *testing.T, ctr *mosquitto.Container) {
	if t.Failed() {
		t.Logf("the broker said:\n%s", said(context.Background(), t, ctr))
	}
	if err := testcontainers.TerminateContainer(ctr); err != nil {
		t.Errorf("terminate the broker: %v", err)
	}
}

// said returns the log of a broker.
func said(ctx context.Context, t *testing.T, ctr testcontainers.Container) string {
	t.Helper()
	from, err := ctr.Logs(ctx)
	if err != nil {
		t.Errorf("the log of the broker: %v", err)
		return ""
	}
	defer func() { _ = from.Close() }()
	all, err := io.ReadAll(from)
	if err != nil {
		t.Errorf("the log of the broker: %v", err)
	}
	return string(all)
}

// address returns where the listener on port is. Docker gives it another port
// each time that the broker starts.
func (b *broker) address(t *testing.T, port string) string {
	t.Helper()
	address, err := b.PortEndpoint(t.Context(), port+"/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// producer returns the settings of a client of the listener on port, with acks
// all.
func (b *broker) producer(t *testing.T, port string) messaging.Producer {
	t.Helper()
	return wiretest.Producer(clock.Real(), new(net.Dialer).DialContext, b.address(t, port))
}

// operator returns a client of the operator of the broker, over the listener
// without TLS, and what comes to it.
func (b *broker) operator(t *testing.T, id string) (*paho.Client, <-chan *paho.Publish) {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", b.address(t, "1883"))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *paho.Publish, 100)
	c := paho.NewClient(paho.ClientConfig{
		Conn:          conn,
		PacketTimeout: wiretest.Patience,
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){func(p paho.PublishReceived) (bool, error) {
			got <- p.Packet
			return true, nil
		}},
	})
	hello := &paho.Connect{ClientID: "operator-" + id, CleanStart: true, KeepAlive: 30}
	hello.UsernameFlag, hello.Username, hello.PasswordFlag, hello.Password = true, "admin", true, []byte("p")
	if _, err := c.Connect(t.Context(), hello); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Disconnect(&paho.Disconnect{}) })
	return c, got
}

// listen returns what comes to filter, as the operator of the broker reads it.
func (b *broker) listen(t *testing.T, filter string) <-chan *paho.Publish {
	t.Helper()
	c, got := b.operator(t, filter)
	if _, err := c.Subscribe(t.Context(), &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: filter, QoS: 1, RetainAsPublished: true}}}); err != nil {
		t.Fatal(err)
	}
	return got
}

// publisher returns what publishes a message with each value to topic, as another
// program does, and waits until the broker has them all.
func (b *broker) publisher(t *testing.T) func(qos byte, topic string, values ...string) {
	t.Helper()
	c, _ := b.operator(t, "publisher")
	send := func(qos byte, topic, value string) {
		t.Helper()
		if _, err := c.Publish(t.Context(), &paho.Publish{QoS: qos, Topic: topic, Payload: []byte(value)}); err != nil {
			t.Fatalf("publish %.20q to %s: %v", value, topic, err)
		}
	}
	return func(qos byte, topic string, values ...string) {
		t.Helper()
		for _, v := range values {
			send(qos, topic, v)
		}
		// A message at QoS 0 has no receipt. The broker takes what comes over one connection
		// in its order, so it has them all once it confirms a later one.
		if qos == 0 {
			send(1, "receipts", "")
		}
	}
}

// logs waits until the log of the broker has text n times, and returns all of it.
func (b *broker) logs(t *testing.T, text string, n int) string {
	t.Helper()
	for until := time.Now().Add(wiretest.Patience); ; time.Sleep(20 * time.Millisecond) {
		all := said(t.Context(), t, b)
		if strings.Count(all, text) >= n {
			return all
		}
		if time.Now().After(until) {
			t.Fatalf("the log of the broker has %q %d times, want %d", text, strings.Count(all, text), n)
		}
	}
}

// client returns the Client ID of the source that was the nth to subscribe to filter.
// The broker has to log all.
func (b *broker) client(t *testing.T, filter string, n int) string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(b.logs(t, " 1 "+filter+"\n", n), "\n") {
		if who, _, found := strings.Cut(line+"\n", " 1 "+filter+"\n"); found {
			ids = append(ids, who[strings.LastIndex(who, " ")+1:])
		}
	}
	return ids[n-1]
}

// passwords returns a password file with the password p for each user.
func passwords(t *testing.T, users ...string) string {
	t.Helper()
	const rounds = 1000
	var all strings.Builder
	for _, u := range users {
		salt := []byte("twelve bytes")
		hash, err := pbkdf2.Key(sha512.New, "p", salt, rounds, sha512.Size)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(&all, "%s:$7$%d$%s$%s\n", u, rounds, base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(hash))
	}
	return all.String()
}
