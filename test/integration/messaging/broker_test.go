// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"context"
	"crypto/tls"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/exec"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

const (
	// startTimeout bounds the start of a container, the pull of its image
	// included; like patience it only ends a broken test.
	startTimeout = 10 * time.Minute
	// patience bounds everything else that a test waits for.
	patience = time.Minute
	// pollEvery is between two looks at something that a test waits for.
	pollEvery = 20 * time.Millisecond
	// host is where the brokers are for the Nodes.
	host = "127.0.0.1"
)

// The users of a broker: the Nodes sign in as nodeUser, with the password of the
// test, and its operator as adminUser.
const (
	nodeUser      = "node"
	adminUser     = "admin"
	adminPassword = "p"
	// nobody is the password of nodeUser before the first test.
	nobody = "nobody knows this one"
)

// idHeader has the ID of a message at Kafka and MQTT.
const idHeader = "ruralz-message-id"

// message is a message that came to a broker.
type message struct {
	topic, key, value, id string
	// headers are the others by their names in lower case.
	headers map[string]string
}

// header notes a header of m, or the ID of m where that is the header id.
func (m *message) header(name, value, id string) {
	if strings.EqualFold(name, id) {
		m.id = value
		return
	}
	m.headers[strings.ToLower(name)] = value
}

// read returns what from gives until t ends.
func read(t *testing.T, from func(ctx context.Context, give func(message))) <-chan message {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	got, done := make(chan message), make(chan struct{})
	go func() {
		defer close(done)
		from(ctx, func(m message) {
			select {
			case got <- m:
			case <-ctx.Done():
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return got
}

// operator is what the operator of a broker does.
type operator interface {
	// password gives nodeUser this password in the place of any other one, and
	// returns once the broker takes it.
	password(t *testing.T, value string)
	// topic has the broker take messages for name and returns those that come, in
	// order, until t ends.
	topic(t *testing.T, name string) <-chan message
}

// kind is a protocol of broker Upstreams and a broker for it.
type kind struct {
	protocol string
	// mechanism is messaging.credentials.basic.mechanism.
	mechanism string
	// refused is a topic that the broker takes no message for.
	refused string
	// again says that a message whose confirmation is lost is there twice.
	again bool
	// start runs the broker until t ends and returns its operator and where
	// nodeUser signs in. front is where the Nodes reach it.
	start func(t *testing.T, leaf *pki.Leaf, roots *tls.Config, front string) (operator, string)
}

func kinds() []kind {
	return []kind{
		{protocol: "kafka", mechanism: "scram-sha-512", refused: "absent", start: startKafka},
		{protocol: "nats", refused: "absent", start: startNATS},
		{protocol: "mqtt", refused: forbidden, again: true, start: startMosquitto},
	}
}

// broker is a broker in a container behind a proxy of the test.
type broker struct {
	kind
	operator
	front *faultproxy.Proxy
	ca    *pki.CA
	// deaf holds back what the broker answers, until its connections are cut.
	deaf atomic.Bool
}

// startBroker runs a broker of k until t ends.
func startBroker(t *testing.T, k kind) *broker {
	t.Helper()
	redisserver.NeedContainers(t)
	b := &broker{kind: k}
	var err error
	if b.ca, err = pki.NewCA(pki.CAOptions{CommonName: "messaging suite CA"}); err != nil {
		t.Fatal(err)
	}
	leaf, err := b.ca.Server(host)
	if err != nil {
		t.Fatal(err)
	}
	b.front, err = faultproxy.Start(context.Background(), faultproxy.Config{
		Listen: host + ":0", Upstream: host + ":1",
		ConnTap: func(faultproxy.ConnInfo) faultproxy.ConnHooks {
			return faultproxy.ConnHooks{Hold: func(dir faultproxy.Direction, _ []byte, _ func()) bool {
				return dir == faultproxy.Down && b.deaf.Load()
			}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.front.Close() })
	var address string
	b.operator, address = k.start(t, leaf, &tls.Config{RootCAs: b.ca.Pool(), ServerName: host, MinVersion: tls.VersionTLS12}, b.front.Addr())
	b.front.SetUpstream(address)
	return b
}

// mode has the proxy pass everything on, nothing, or refuse every connection.
func (b *broker) mode(t *testing.T, m faultproxy.Mode) {
	t.Helper()
	if err := b.front.SetMode(m); err != nil {
		t.Fatal(err)
	}
}

// contain runs image until t ends, with files by their paths, and publishes ports.
func contain(t *testing.T, image string, files map[string]string, ports []string, opts ...testcontainers.ContainerCustomizer) testcontainers.Container {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	var put []testcontainers.ContainerFile
	for path, text := range files {
		put = append(put, testcontainers.ContainerFile{Reader: strings.NewReader(text), ContainerFilePath: path, FileMode: 0o644})
	}
	ctr, err := testcontainers.Run(ctx, image, append(opts,
		testcontainers.WithLogger(redisserver.NewTestLog(t)), testcontainers.WithFiles(put...), testcontainers.WithExposedPorts(ports...))...)
	if ctr != nil {
		t.Cleanup(func() {
			if t.Failed() {
				if from, err := ctr.Logs(context.Background()); err == nil {
					said, _ := io.ReadAll(from)
					_ = from.Close()
					t.Logf("the broker said:\n%s", said)
				}
			}
			if err := testcontainers.TerminateContainer(ctr, testcontainers.StopTimeout(0)); err != nil {
				t.Errorf("terminate the broker: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("run %s: %v", image, err)
	}
	return ctr
}

// endpoint returns where port of ctr is.
func endpoint(t *testing.T, ctr testcontainers.Container, port string) string {
	t.Helper()
	address, err := ctr.PortEndpoint(t.Context(), port, "")
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// replace writes text to the file at path in ctr and runs command there, which
// has the broker read it.
func replace(t *testing.T, ctr testcontainers.Container, path, text string, command ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := ctr.CopyToContainer(ctx, []byte(text), path, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	code, out, err := ctr.Exec(ctx, command, exec.Multiplexed())
	if err != nil {
		t.Fatalf("%v: %v", command, err)
	}
	if code != 0 {
		said, _ := io.ReadAll(out)
		t.Fatalf("%v: exit code %d: %s", command, code, said)
	}
}

// until waits until ok holds.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !ok(); time.Sleep(pollEvery) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", patience, what)
		}
	}
}

// receive returns the next message of got.
func receive(t *testing.T, got <-chan message) message {
	t.Helper()
	select {
	case m := <-got:
		return m
	case <-time.After(patience):
		t.Fatalf("no message within %v", patience)
		return message{}
	}
}
