// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
)

// readEvents has a client of the Responses API read the events of an answer.
func readEvents(tb testing.TB, events []*Event) *aiclient.Reader {
	tb.Helper()
	c := &aiclient.Reader{}
	for _, e := range events {
		if e.Hidden {
			continue
		}
		frame, err := e.Bytes()
		if err != nil {
			tb.Fatal(err)
		}
		c.Read(frame)
	}
	return c
}

// linesOf returns what a client has of the answer. Of what reasoning is encrypted in, it has
// the letter of its kind and the data of the provider.
func linesOf(c *aiclient.Reader) []string {
	return c.Report(func(sealed string) string {
		s, ok := unseal([]byte(sealed))
		if !ok {
			return "what nobody can read: " + sealed
		}
		return fmt.Sprintf("%c %s", s.kind, s.data)
	})
}

// checkResponse compares what a client gets with the lines of want.
func checkResponse(t *testing.T, name string, events []*Event, want ...string) *aiclient.Reader {
	t.Helper()
	c := readEvents(t, events)
	c.Check(t, name)
	if got := linesOf(c); !slices.Equal(got, want) {
		t.Errorf("%s: the client has\n\t%s\nwant\n\t%s", name, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
	return c
}
