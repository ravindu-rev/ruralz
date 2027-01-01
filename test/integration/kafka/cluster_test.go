// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package kafka

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// release is a release of Kafka that the suite runs on, by the official image of
// the project.
type release struct {
	name, image string
	// kinds says that a group may be of another kind than the classic one.
	kinds bool
}

func releases() []release {
	return []release{{"newest", brokerimage.Kafka, true}, {"3.9", brokerimage.Kafka3, false}}
}

const (
	// size is how many brokers a cluster has, each a controller too.
	size = 3
	// startTimeout bounds the start of a cluster, the pull of the image included;
	// like patience it only ends a broken test.
	startTimeout = 10 * time.Minute
	// patience bounds everything else that a test waits for.
	patience = 2 * time.Minute
)

// The ports of a broker for clients, each with another way to sign in.
const (
	// openPort has no TLS and no sign-in. Who comes by it may do everything.
	openPort = 9092
	// securePort has TLS and wants one of the SASL mechanisms.
	securePort = 9095
	// mutualPort has TLS and wants a certificate of the client.
	mutualPort = 9096
)

// plainUser is the user that signs in by PLAIN, for plainLifetime at a time.
const (
	plainUser     = "plain"
	plainLifetime = 4 * time.Second
)

// cluster is a running cluster.
type cluster struct {
	release
	brokers [size]testcontainers.Container
	ca      *pki.CA
	// admin is a client that may do everything.
	admin *kgo.Client
}

// nameOf returns the host name of the broker with that ID, from 1, by which the
// others and the clients know it.
func nameOf(id int) string { return "kafka-" + strconv.Itoa(id) }

// addresses returns the bootstrap addresses for the clients of port.
func addresses(port int) []string {
	all := make([]string, size)
	for i := range all {
		all[i] = net.JoinHostPort(nameOf(i+1), strconv.Itoa(port))
	}
	return all
}

// passwordOf returns the password of user.
func passwordOf(user string) string { return "a long enough one for " + user }

// startCluster starts a cluster of r, which the end of t removes. It skips t
// where redisserver.EnvStateStore leaves the container flavor out.
func startCluster(t *testing.T, r release) *cluster {
	t.Helper()
	f, err := redisserver.ParseFlavor(os.Getenv(redisserver.EnvStateStore))
	if err != nil {
		t.Fatal(err)
	}
	if f&redisserver.FlavorContainer == 0 {
		t.Skipf("%s does not select the container flavor; set it to container (Docker) to run the Kafka suite", redisserver.EnvStateStore)
	}
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	c := &cluster{release: r}
	if c.ca, err = pki.NewCA(pki.CAOptions{CommonName: "kafka suite CA"}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := c.write(dir); err != nil {
		t.Fatal(err)
	}
	nw, err := network.New(ctx)
	testcontainers.CleanupNetwork(t, nw)
	if err != nil {
		t.Fatalf("network of the cluster: %v", err)
	}
	log := testcontainers.WithLogger(redisserver.NewTestLog(t))
	var (
		all  sync.WaitGroup
		errs [size]error
	)
	for i := range size {
		// A broker is ready only once most of them run.
		all.Go(func() {
			ctr, err := testcontainers.Run(ctx, r.image, log,
				network.WithNetwork([]string{nameOf(i + 1)}, nw),
				testcontainers.WithExposedPorts(tcp(openPort), tcp(securePort), tcp(mutualPort)),
				testcontainers.WithEnv(map[string]string{"KAFKA_HEAP_OPTS": "-Xms256m -Xmx256m"}),
				testcontainers.WithFiles(
					file(dir, nameOf(i+1), "/mnt/shared/config/server.properties"),
					file(dir, "broker.pem", "/etc/kafka/secrets/broker.pem"),
					file(dir, "ca.pem", "/etc/kafka/secrets/ca.pem")),
				testcontainers.WithWaitStrategyAndDeadline(startTimeout, wait.ForLog("Kafka Server started").WithStartupTimeout(startTimeout)))
			if ctr != nil {
				c.brokers[i] = ctr
			}
			errs[i] = err
		})
	}
	all.Wait()
	for _, ctr := range c.brokers {
		if ctr != nil {
			// The last ones would wait for a majority in vain.
			testcontainers.CleanupContainer(t, ctr, testcontainers.StopTimeout(0))
		}
	}
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatalf("run %s: %v", r.image, err)
	}
	c.admin = c.client(t)
	c.whole(t)
	return c
}

func tcp(port int) string { return strconv.Itoa(port) + "/tcp" }

// file puts the file of that name in dir to path in a container, where the user
// of the image can read it.
func file(dir, name, path string) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{HostFilePath: filepath.Join(dir, name), ContainerFilePath: path, FileMode: 0o644}
}

// write writes the files of the brokers to dir: the configuration of each by its
// name, and the certificate and the CA that they share.
func (c *cluster) write(dir string) error {
	var hosts []string
	for i := range size {
		hosts = append(hosts, nameOf(i+1))
	}
	leaf, err := c.ca.Server(hosts...)
	if err != nil {
		return err
	}
	files := map[string]string{"broker.pem": string(leaf.KeyPEM) + string(leaf.ChainPEM), "ca.pem": string(c.ca.CertPEM)}
	for i := range size {
		files[nameOf(i+1)] = properties(i + 1)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// properties returns the configuration of the broker with that ID.
func properties(id int) string {
	var voters []string
	for i := range size {
		voters = append(voters, fmt.Sprintf("%d@%s:9093", i+1, nameOf(i+1)))
	}
	const login = "org.apache.kafka.common.security."
	return strings.Join([]string{
		"process.roles=broker,controller",
		"node.id=" + strconv.Itoa(id),
		"controller.quorum.voters=" + strings.Join(voters, ","),
		"controller.listener.names=CONTROLLER",
		"listeners=OPEN://:9092,CONTROLLER://:9093,BROKER://:9094,SECURE://:9095,MUTUAL://:9096",
		strings.ReplaceAll("advertised.listeners=OPEN://NAME:9092,BROKER://NAME:9094,SECURE://NAME:9095,MUTUAL://NAME:9096", "NAME", nameOf(id)),
		"listener.security.protocol.map=OPEN:PLAINTEXT,CONTROLLER:PLAINTEXT,BROKER:PLAINTEXT,SECURE:SASL_SSL,MUTUAL:SSL",
		"inter.broker.listener.name=BROKER",
		"log.dirs=/tmp/kafka",

		"ssl.keystore.type=PEM",
		"ssl.keystore.location=/etc/kafka/secrets/broker.pem",
		"ssl.truststore.type=PEM",
		"ssl.truststore.location=/etc/kafka/secrets/ca.pem",
		"listener.name.mutual.ssl.client.auth=required",
		"listener.name.secure.sasl.enabled.mechanisms=PLAIN,SCRAM-SHA-256,SCRAM-SHA-512,OAUTHBEARER",
		fmt.Sprintf("listener.name.secure.plain.sasl.jaas.config=%splain.PlainLoginModule required user_%s=%q;", login, plainUser, passwordOf(plainUser)),
		"listener.name.secure.plain.connections.max.reauth.ms=" + strconv.FormatInt(plainLifetime.Milliseconds(), 10),
		"listener.name.secure.scram-sha-256.sasl.jaas.config=" + login + "scram.ScramLoginModule required;",
		"listener.name.secure.scram-sha-512.sasl.jaas.config=" + login + "scram.ScramLoginModule required;",
		// By default a broker takes tokens that nobody signed.
		"listener.name.secure.oauthbearer.sasl.jaas.config=" + login + "oauthbearer.OAuthBearerLoginModule required;",
		"authorizer.class.name=org.apache.kafka.metadata.authorizer.StandardAuthorizer",
		"super.users=User:ANONYMOUS",

		// A broker creates any topic that somebody asks for in the wrong way.
		"auto.create.topics.enable=true",
		// Any two brokers still have the groups and the transactions.
		"offsets.topic.num.partitions=1",
		"offsets.topic.replication.factor=3",
		"transaction.state.log.num.partitions=1",
		"transaction.state.log.replication.factor=3",
		// Old records go soon, as do those that compaction takes.
		"log.retention.check.interval.ms=1000",
		"log.cleaner.backoff.ms=1000",
		// The others notice soon that a broker was killed.
		"broker.session.timeout.ms=5000",
		"broker.heartbeat.interval.ms=1000",
		// By default the cleaner takes half of the heap.
		"log.cleaner.dedupe.buffer.size=2097152",
		"",
	}, "\n")
}

// dial connects to a broker by the name and the port that it goes by among the
// brokers.
func (c *cluster) dial(ctx context.Context, network, address string) (net.Conn, error) {
	id, port, err := brokerOf(address)
	if err != nil {
		return nil, err
	}
	at, err := c.at(ctx, id, port)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	return (&net.Dialer{}).DialContext(ctx, network, at)
}

// brokerOf returns the ID and the port of the broker that goes by address among the
// brokers.
func brokerOf(address string) (id int, port string, err error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return 0, "", err
	}
	id, err = strconv.Atoi(strings.TrimPrefix(host, "kafka-"))
	if err != nil || id < 1 || id > size {
		return 0, "", fmt.Errorf("the cluster has no broker %q", host)
	}
	return id, port, nil
}

// at returns the address at which the test reaches that port of a broker. It is
// another one each time that the broker starts, and there is none while it is stopped.
func (c *cluster) at(ctx context.Context, id int, port string) (string, error) {
	broker := c.brokers[id-1]
	mapped, err := broker.MappedPort(ctx, port+"/tcp")
	if err != nil {
		return "", err
	}
	machine, err := broker.Host(ctx)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(machine, mapped.Port()), nil
}

// stop stops the broker with that ID: in order, so that it hands over what it
// leads, or at once as one that crashes.
func (c *cluster) stop(t *testing.T, id int, inOrder bool) {
	t.Helper()
	var grace time.Duration
	if inOrder {
		grace = time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := c.brokers[id-1].Stop(ctx, &grace); err != nil {
		t.Errorf("stop broker %d: %v", id, err)
	}
}

// start starts a stopped broker again and does not wait for it.
func (c *cluster) start(t *testing.T, id int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := c.brokers[id-1].Start(ctx); err != nil {
		t.Errorf("start broker %d: %v", id, err)
	}
}

// run runs a command of the shell in the container of the first broker.
func (c *cluster) run(t *testing.T, command string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	code, out, err := c.brokers[0].Exec(ctx, []string{"bash", "-c", command}, exec.Multiplexed())
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	if code != 0 {
		text, _ := io.ReadAll(out)
		t.Fatalf("%s: exit code %d: %s", command, code, text)
	}
}

// until waits until ok holds.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", patience, what)
		}
	}
}
