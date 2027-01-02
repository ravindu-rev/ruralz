// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingress

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

func TestMessageID(t *testing.T) {
	t.Parallel()
	at := "orders/3/41"
	for _, tc := range []struct {
		name    string
		headers []messaging.Header
		want    string
	}{
		{"no header", nil, at},
		{"of a NATS publisher", []messaging.Header{{Name: "Nats-Msg-Id", Value: "order-7"}}, "order-7"},
		{"of any other publisher, in any case", []messaging.Header{{Name: "x", Value: "1"}, {Name: "Ruralz-Message-ID", Value: "order-7"}}, "order-7"},
		{"of both", []messaging.Header{{Name: "ruralz-message-id", Value: "a"}, {Name: "nats-msg-id", Value: "b"}}, "b"},
		{"the first one that says something", []messaging.Header{{Name: "ruralz-message-id", Value: ""}, {Name: "ruralz-message-id", Value: "b"}}, "b"},
		{"HTTP cannot carry it", []messaging.Header{{Name: "ruralz-message-id", Value: "order\r\n7"}}, at},
		{"the name only looks the same", []messaging.Header{{Name: "ruralz-meſſage-id", Value: "order-7"}}, at},
	} {
		if got := (&Message{Headers: tc.headers, Position: at}).ID(); got != tc.want {
			t.Errorf("%s: ID = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := (&Message{Topic: "devices/7"}).ID(); got != "" {
		t.Errorf("ID = %q of a message of MQTT without one", got)
	}
}

// TestResultOfEveryCode holds the result of each code that a request can end
// with, for a message that no Upstream can have and for one that may be there. A
// new code needs a line here, and where it is an outage one in the document.
func TestResultOfEveryCode(t *testing.T) {
	t.Parallel()
	type results struct{ away, reached Result }
	outage, again, poison := results{Held, Failed}, results{Failed, Failed}, results{Poison, Poison}
	want := map[string]results{
		"RZ-RT-001": poison, "RZ-RT-002": poison, "RZ-RT-003": poison, "RZ-RT-004": outage, "RZ-RT-005": outage,
		"RZ-RT-006": poison, "RZ-RT-007": again, "RZ-RT-008": poison, "RZ-RT-009": poison, "RZ-RT-010": poison,
		"RZ-RT-011": again, "RZ-RT-012": poison, "RZ-RT-013": poison, "RZ-RT-014": again, "RZ-RT-015": poison,
		"RZ-RT-016": again, "RZ-RT-017": poison, "RZ-RT-018": poison, "RZ-RT-019": poison, "RZ-RT-020": poison,
		"RZ-RT-021": poison, "RZ-RT-022": poison, "RZ-RT-023": poison, "RZ-RT-024": poison, "RZ-RT-025": again,
		"RZ-RT-026": poison, "RZ-RT-027": poison, "RZ-RT-028": poison, "RZ-RT-029": poison, "RZ-RT-030": poison,
		"RZ-RT-031": poison, "RZ-RT-032": poison, "RZ-RT-033": poison, "RZ-RT-034": poison, "RZ-RT-035": poison,
		"RZ-UP-001": outage, "RZ-UP-002": outage, "RZ-UP-003": outage, "RZ-UP-004": outage, "RZ-UP-005": outage,
		"RZ-UP-006": outage, "RZ-UP-007": outage, "RZ-UP-008": outage, "RZ-UP-009": again, "RZ-UP-010": poison,
		"RZ-UP-011": again, "RZ-UP-012": outage, "RZ-UP-013": outage,
		"RZ-AUTH-001": poison, "RZ-AUTH-002": poison, "RZ-AUTH-003": poison, "RZ-AUTH-004": poison, "RZ-AUTH-005": poison,
		"RZ-AUTH-006": poison, "RZ-AUTH-007": poison, "RZ-AUTH-008": poison, "RZ-AUTH-010": poison, "RZ-AUTH-011": poison,
		"RZ-AUTH-012": poison, "RZ-AUTH-013": poison, "RZ-AUTH-014": poison, "RZ-AUTH-015": poison, "RZ-AUTH-016": poison,
		"RZ-AUTH-020": outage,
		"RZ-RL-001":   outage, "RZ-RL-002": outage, "RZ-RL-003": outage, "RZ-RL-004": poison, "RZ-RL-005": poison,
		"RZ-PLG-001": poison, "RZ-PLG-002": poison, "RZ-PLG-003": poison, "RZ-PLG-004": outage, "RZ-PLG-005": outage,
		"RZ-PLG-006": poison, "RZ-PLG-007": poison, "RZ-PLG-008": poison, "RZ-PLG-009": outage, "RZ-PLG-010": outage,
		"RZ-PLG-011": poison,
		"RZ-STS-001": outage, "RZ-STS-002": outage, "RZ-STS-003": outage, "RZ-STS-004": outage, "RZ-STS-005": outage,
		"RZ-AI-001": poison, "RZ-AI-002": poison, "RZ-AI-003": poison, "RZ-AI-004": outage, "RZ-AI-005": outage,
		"RZ-AI-006": outage, "RZ-AI-007": poison, "RZ-AI-008": again, "RZ-AI-009": again, "RZ-AI-010": poison,
		"RZ-AI-011": poison, "RZ-AI-012": poison, "RZ-AI-013": again, "RZ-AI-014": poison, "RZ-AI-015": poison,
	}
	seen := 0
	for _, c := range errcode.All() {
		switch c.Area {
		case errcode.AreaRT, errcode.AreaUP, errcode.AreaAUTH, errcode.AreaRL, errcode.AreaPLG, errcode.AreaSTS, errcode.AreaAI:
		default:
			continue
		}
		w, ok := want[c.ID]
		if !ok {
			t.Errorf("%s: what does it mean for a message of an event source?", c.ID)
			continue
		}
		seen++
		got := results{(&Ending{Status: c.Status, Code: c.ID}).Result(), (&Ending{Status: c.Status, Code: c.ID, Reached: true}).Result()}
		if got != w {
			t.Errorf("%s: %v, want %v", c.ID, got, w)
		}
	}
	if seen != len(want) {
		t.Errorf("%d of %d codes are registered", seen, len(want))
	}
}

func TestResultOfAnAnswer(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]Result{
		0: Failed, 200: Succeeded, 204: Succeeded, 299: Succeeded, 300: Poison, 304: Poison, 400: Poison, 401: Poison,
		403: Poison, 404: Poison, 408: Failed, 409: Poison, 429: Failed, 499: Poison, 500: Failed, 503: Failed, 599: Failed,
	} {
		if got := (&Ending{Status: status, Reached: true}).Result(); got != want {
			t.Errorf("an answer of %d is %v, want %v", status, got, want)
		}
		// The step of a composition counts as its Upstream answered it.
		if got := (&Ending{Status: 502, Code: "RZ-UP-011", Answer: status, Reached: true}).Result(); got != want {
			t.Errorf("a step that got %d is %v, want %v", status, got, want)
		}
	}
	if got := (&Ending{Superseded: true}).Result(); got != Superseded {
		t.Errorf("a message that did not run is %v", got)
	}
	// A broker that refuses for good has an answer, whether it was asked once or
	// twice.
	for _, reached := range []bool{false, true} {
		if got := (&Ending{Status: 502, Code: "RZ-UP-013", Final: true, Reached: reached}).Result(); got != Poison {
			t.Errorf("a message refused for good is %v", got)
		}
	}
}
