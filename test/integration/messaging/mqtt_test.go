// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha512"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// mqttPasswords is where the broker has the passwords of its users.
const mqttPasswords = "/mosquitto/config/passwords" //nolint:gosec // G101: a file of hashes, no password

// forbidden is the one topic that nodeUser may neither publish to nor read.
const forbidden = "forbidden"

// mqttOperator signs in to the broker as adminUser.
type mqttOperator struct {
	ctr     testcontainers.Container
	address string
	roots   *tls.Config
}

// startMosquitto runs one Mosquitto.
func startMosquitto(t *testing.T, leaf *pki.Leaf, roots *tls.Config, _ string) (operator, string) {
	t.Helper()
	ctr := contain(t, brokerimage.Mosquitto, map[string]string{
		"/mosquitto/config/mosquitto.conf": `
password_file /mosquitto/config/passwords
acl_file /mosquitto/config/permissions
allow_anonymous false
max_queued_messages 0
max_packet_size 100000000
listener 8883
certfile /mosquitto/config/server.crt
keyfile /mosquitto/config/server.key
`,
		"/mosquitto/config/permissions": "user " + nodeUser + "\ntopic readwrite #\ntopic deny " + forbidden + "\nuser " + adminUser + "\ntopic readwrite #\n",
		"/mosquitto/config/server.crt":  string(leaf.ChainPEM),
		"/mosquitto/config/server.key":  string(leaf.KeyPEM),
		mqttPasswords:                   mqttUsers(t, nobody),
	}, []string{"8883/tcp"}, testcontainers.WithWaitStrategyAndDeadline(startTimeout, wait.ForListeningPort("8883/tcp").WithStartupTimeout(startTimeout)))
	m := &mqttOperator{ctr: ctr, address: endpoint(t, ctr, "8883/tcp"), roots: roots}
	return m, m.address
}

// mqttUsers returns the password file of the broker.
func mqttUsers(t *testing.T, password string) string {
	t.Helper()
	const rounds = 1000
	var all strings.Builder
	for user, of := range map[string]string{nodeUser: password, adminUser: adminPassword} {
		salt := []byte("twelve bytes")
		hash, err := pbkdf2.Key(sha512.New, of, salt, rounds, sha512.Size)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(&all, "%s:$7$%d$%s$%s\n", user, rounds, base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(hash))
	}
	return all.String()
}

// connect signs in to the broker, with a client that gives got what comes.
func (m *mqttOperator) connect(ctx context.Context, user, password string, got func(*paho.Publish)) (*paho.Client, error) {
	conn, err := (&tls.Dialer{Config: m.roots}).DialContext(ctx, "tcp", m.address)
	if err != nil {
		return nil, err
	}
	// The library writes from more than one goroutine, and a packet to a TLS session in several pieces.
	c := paho.NewClient(paho.ClientConfig{Conn: packets.NewThreadSafeConn(conn), PacketTimeout: patience, OnPublishReceived: []func(paho.PublishReceived) (bool, error){
		func(p paho.PublishReceived) (bool, error) {
			got(p.Packet)
			return true, nil
		},
	}})
	hello := &paho.Connect{CleanStart: true, UsernameFlag: true, Username: user, PasswordFlag: true, Password: []byte(password)}
	if _, err := c.Connect(ctx, hello); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

func (m *mqttOperator) password(t *testing.T, value string) {
	t.Helper()
	replace(t, m.ctr, mqttPasswords, mqttUsers(t, value), "kill", "-HUP", "1")
	until(t, "another password", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		c, err := m.connect(ctx, nodeUser, value, nil)
		if err == nil {
			_ = c.Disconnect(&paho.Disconnect{})
		}
		return err == nil
	})
}

// create has nothing to do: the broker takes messages for every topic.
func (m *mqttOperator) create(*testing.T, string, int, ...string) {}

func (m *mqttOperator) publish(t *testing.T, one message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	c, err := m.connect(ctx, adminUser, adminPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Disconnect(&paho.Disconnect{}) }()
	p := &paho.Publish{Topic: one.topic, QoS: 1, Payload: []byte(one.value), Properties: &paho.PublishProperties{}}
	for name, value := range one.headers {
		if name == "content-type" {
			p.Properties.ContentType = value
			continue
		}
		p.Properties.User = append(p.Properties.User, paho.UserProperty{Key: name, Value: value})
	}
	if one.id != "" {
		p.Properties.User = append(p.Properties.User, paho.UserProperty{Key: idHeader, Value: one.id})
	}
	if _, err := c.Publish(ctx, p); err != nil {
		t.Fatalf("publish to %s: %v", one.topic, err)
	}
}

func (m *mqttOperator) read(t *testing.T, name string) <-chan message {
	t.Helper()
	all := make(chan *paho.Publish, 1)
	c, err := m.connect(t.Context(), adminUser, adminPassword, func(p *paho.Publish) {
		select {
		case all <- p:
		case <-t.Context().Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Subscribe(t.Context(), &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: name, QoS: 1}}}); err != nil {
		t.Fatalf("subscribe to %s: %v", name, err)
	}
	return reading(t, func(ctx context.Context, give func(message)) {
		defer func() { _ = c.Disconnect(&paho.Disconnect{}) }()
		for {
			select {
			case p := <-all:
				m := message{topic: p.Topic, value: string(p.Payload), headers: map[string]string{}}
				if kind := p.Properties.ContentType; kind != "" {
					m.headers["content-type"] = kind
				}
				for _, u := range p.Properties.User {
					if strings.EqualFold(u.Key, "content-type") {
						t.Errorf("there came the user property %s, want the property Content Type", u.Key)
					}
					m.header(u.Key, u.Value, idHeader)
				}
				give(m)
			case <-ctx.Done():
				return
			}
		}
	})
}
