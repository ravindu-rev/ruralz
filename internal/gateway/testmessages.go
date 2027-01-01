// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/eventsource"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/testmessage"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// betweenTests is the pause after an attempt at a message of ruralz test run that failed
// (target). Nobody but the case waits for its Upstream, so that needs no seconds to recover.
const betweenTests = 10 * time.Millisecond

// testMessages is the roadmap item of RURALZ_TEST_MESSAGES.
func testMessages() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.EventIngress}
}

// takesTestMessages reports whether the event sources take their messages from the admin port.
// A build that serves no event source has none that could, so it starts with the setting as
// without it, and refuses a Revision that has one (RZ-CFG-040): ruralz test run gives every
// ruralzd the setting whose Bundle has event sources.
func (n *node) takesTestMessages() bool { return n.s.TestMessages && n.serves(testMessages()) }

// logTestMessages says in the process log that the Node is one for tests, as
// RURALZ_TEST_MESSAGES=true makes it (docs/architecture/08-security-and-identity.md "Admin
// ports"), or that this build makes nothing of the setting.
func (n *node) logTestMessages(ctx context.Context) {
	switch {
	case n.takesTestMessages():
		n.log.WarnContext(ctx, "process setting for tests is on: the event sources connect to no broker and take their messages from the admin port",
			"setting", setting.EnvTestMessages)
	case n.s.TestMessages:
		n.log.WarnContext(ctx, "process setting unused in this build, which reads no event source",
			"setting", setting.EnvTestMessages, "reason", testMessages().Tag())
	}
}

// fromDesk has the event sources of c take the messages of the desk, in the place of those of
// their brokers. They are never degraded: what keeps one from its messages, such as a buffer
// budget without room, is for the case to hear that waits for it.
func (n *node) fromDesk(c *eventsource.Config) {
	c.Consumers = make(map[v1alpha1.UpstreamProtocol]ingress.Open, len(n.p.consumers))
	for protocol := range n.p.consumers {
		c.Consumers[protocol] = n.desk.Open(protocol)
	}
	c.Status, c.Between = undegraded{}, betweenTests
}

// undegraded is an emit.NodeStatus that keeps nothing.
type undegraded struct{}

func (undegraded) SetDegraded(catalog.Reason, string, bool) {}

func (undegraded) SetCleartextHops(catalog.Hop, int) {}

// testHandler returns what serves POST /test/messages, nil for a Node without the setting.
func (n *node) testHandler() http.Handler {
	if n.desk == nil {
		return nil
	}
	return n.desk
}

// deskSources are the event sources of a Node with a desk as its Drain ends them.
type deskSources struct {
	*eventsource.Engine
	desk *testmessage.Desk
}

// Drain implements drain.Sources. Each message that waits has its answer at once, and the
// others have theirs once their work is over.
func (s deskSources) Drain(by time.Time) {
	s.Engine.Drain(by)
	s.desk.Drain()
}
