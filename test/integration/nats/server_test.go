// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package nats is the integration suite of the client of NATS
// (docs/engineering/03-testing-and-quality-strategy.md "Message brokers"). The
// client publishes to real servers in containers, and the library of NATS
// manages their streams and reads what has come.
package nats

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/testcontainers/testcontainers-go"
	tcnats "github.com/testcontainers/testcontainers-go/modules/nats"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
)

// The servers of the suite (docs/engineering/01-tech-stack-and-libraries.md "CI
// tooling"): the last release of the oldest line that a Node publishes to, and
// the newest release, each pinned by the digest of its multi-arch index, its
// version tag kept beside it. A bump changes the tag and the digest together.
const (
	oldest = "nats:2.9.25@sha256:00e8be056a52303b8462161e443d5dca02115cbbed7562da42943857a33bf385"
	newest = "nats:2.15.4@sha256:a12897667ebef56d372cf2d3cc18bdea3491c1af362e641e28668f71e83fe23d"
)

const (
	// startTimeout bounds the start of a container, the pull of its image
	// included; it ends only tests that fail.
	startTimeout = 5 * time.Minute
	port         = "4222/tcp"
	// home is where a server has its configuration and its certificates.
	home = "/etc/nats/"
)

// each runs test with the image of each server.
func each(t *testing.T, test func(t *testing.T, image string)) {
	t.Helper()
	redisserver.NeedContainers(t)
	for name, image := range map[string]string{"oldest": oldest, "newest": newest} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, image)
		})
	}
}

// server is a NATS server in a container.
type server struct{ *tcnats.NATSContainer }

// start runs image with config, and with files beside it, until the test ends.
func start(t *testing.T, image, config string, files map[string]string, opts ...testcontainers.ContainerCustomizer) *server {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	put := []testcontainers.ContainerFile{{Reader: strings.NewReader(config), ContainerFilePath: home + "nats.conf", FileMode: 0o644}}
	for name, text := range files {
		put = append(put, testcontainers.ContainerFile{Reader: strings.NewReader(text), ContainerFilePath: home + name, FileMode: 0o644})
	}
	ctr, err := tcnats.Run(ctx, image, append([]testcontainers.ContainerCustomizer{
		testcontainers.WithLogger(redisserver.NewTestLog(t)), testcontainers.WithFiles(put...), testcontainers.WithCmd("--config", home+"nats.conf"),
	}, opts...)...)
	if ctr != nil {
		t.Cleanup(func() { end(t, ctr) })
	}
	if err != nil {
		t.Fatalf("run %s: %v", image, err)
	}
	return &server{ctr}
}

// end removes ctr, whose log tells what went wrong in a test that failed.
func end(t *testing.T, ctr testcontainers.Container) {
	if t.Failed() {
		if from, err := ctr.Logs(context.Background()); err == nil {
			said, _ := io.ReadAll(from)
			_ = from.Close()
			t.Logf("the server said:\n%s", said)
		}
	}
	if err := testcontainers.TerminateContainer(ctr); err != nil {
		t.Errorf("terminate the server: %v", err)
	}
}

// mutual is the configuration of a server with the files of a wiretest.Trust
// that asks for a client certificate.
const mutual = `
tls {
  cert_file: "/etc/nats/server.crt"
  key_file: "/etc/nats/server.key"
  ca_file: "/etc/nats/ca.crt"
  verify: true
  timeout: 30
}
`

// address returns where the server is. Docker gives it another port each time
// that it starts.
func (s *server) address(ctx context.Context, t *testing.T) string {
	t.Helper()
	address, err := s.PortEndpoint(ctx, port, "")
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// producer returns the settings of a client of s, with acks all.
func (s *server) producer(t *testing.T) messaging.Producer {
	t.Helper()
	return wiretest.Producer(clock.Real(), new(net.Dialer).DialContext, s.address(t.Context(), t))
}

// admin returns a connection of the operator of s.
func (s *server) admin(ctx context.Context, t *testing.T, opts ...natsgo.Option) *natsgo.Conn {
	t.Helper()
	nc, err := natsgo.Connect("nats://"+s.address(ctx, t), append(opts, natsgo.Timeout(wiretest.Patience))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// asAdmin signs in as the operator where a server has users.
func asAdmin() natsgo.Option { return natsgo.UserInfo("admin", "p") }

// streams returns what the operator manages streams with.
func streams(t *testing.T, nc *natsgo.Conn) jetstream.JetStream {
	t.Helper()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

// stream makes a stream with c.
func stream(t *testing.T, js jetstream.JetStream, c jetstream.StreamConfig) jetstream.Stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wiretest.Patience)
	defer cancel()
	st, err := js.CreateStream(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// ask makes request until the server answers it. While a cluster has no leader
// nobody does, so each request has a time of its own, and ctx bounds them all.
func ask[T any](ctx context.Context, t *testing.T, request func(ctx context.Context) (T, error)) T {
	t.Helper()
	for {
		try, cancel := context.WithTimeout(ctx, 2*time.Second)
		answer, err := request(try)
		cancel()
		if err == nil {
			return answer
		}
		if ctx.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// info returns what the server says about st.
func info(ctx context.Context, t *testing.T, st jetstream.Stream) *jetstream.StreamInfo {
	t.Helper()
	return ask(ctx, t, func(ctx context.Context) (*jetstream.StreamInfo, error) { return st.Info(ctx) })
}

// arrived waits until st has want messages.
func arrived(t *testing.T, st jetstream.Stream, want uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wiretest.Patience)
	defer cancel()
	for {
		got := info(ctx, t, st).State.Msgs
		if got == want {
			return
		}
		if got > want || ctx.Err() != nil {
			t.Fatalf("the stream has %d messages, want %d", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
