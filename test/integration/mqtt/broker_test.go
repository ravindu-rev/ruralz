// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package mqtt is the integration suite of the client of MQTT 5
// (docs/engineering/03-testing-and-quality-strategy.md "Message brokers"). The
// client publishes to Mosquitto in containers, and the library of MQTT reads
// what has come.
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
)

// The brokers of the suite (docs/engineering/01-tech-stack-and-libraries.md "CI
// tooling"): the newest release of each line of Mosquitto that its project
// maintains, each pinned by the digest of its multi-arch index, its version tag
// kept beside it. A bump changes the tag and the digest together.
const (
	older = "eclipse-mosquitto:2.0.23@sha256:6a332cc7a8dbe011cbc076180cbb76b37c6f0f55809682ea08e7980ef0112ad9"
	newer = "eclipse-mosquitto:2.1.4-alpine@sha256:fa12172a051310efe5bcb7a6a11b77bd5faacb82cbacd7742aa758bf024fd8e4"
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
	for name, image := range map[string]string{"2.0": older, "2.1": newer} {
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

// listen returns what comes to filter, as the operator of the broker reads it
// through the listener without TLS.
func (b *broker) listen(t *testing.T, filter string) <-chan *paho.Publish {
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
	hello := &paho.Connect{ClientID: "operator-" + filter, CleanStart: true, KeepAlive: 30}
	hello.UsernameFlag, hello.Username, hello.PasswordFlag, hello.Password = true, "admin", true, []byte("p")
	if _, err := c.Connect(t.Context(), hello); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Disconnect(&paho.Disconnect{}) })
	if _, err := c.Subscribe(t.Context(), &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: filter, QoS: 1, RetainAsPublished: true}}}); err != nil {
		t.Fatal(err)
	}
	return got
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
