// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// Identifiers of the fixtures.
const (
	rolloutID   = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"
	olderID     = "01J9ZK3M7Q8R2T4V6X8Y0A1B2A"
	promotionID = "01J9ZJ00000000000000000000"
)

// Digests of the fixtures: the Cluster ran old and gets current.
var (
	old     = "sha256:" + strings.Repeat("a", 64)
	current = "sha256:" + strings.Repeat("b", 64)
)

// commit is the source of the fixtures.
const commit = `{"kind":"git","name":"https://git.shop.example/platform.git","path":"gateway",` +
	`"ref":"9fceb02d0ae598e95dc970b74767f19372d61af8","subject":"Raise the checkout timeout","time":"2026-06-01T09:00:00Z",` +
	`"authors":[{"user":"ana","name":"Ana","email":"ana@shop.example","verified":true},{"name":"Bo","email":"bo@shop.example"}]}`

// aRollout is the answer of rollouts.get for a Rollout in a state, with more
// members, each `"name":value`, which replace those of the same name, null
// leaving a member out.
func aRollout(t *testing.T, id, state string, more ...string) string {
	t.Helper()
	return object(t, `{"id":"`+id+`","cluster":"prod-eu","environment":"prod","digest":"`+current+`","previous":"`+old+`",`+
		`"promotion":"`+promotionID+`","source":`+commit+`,"state":"`+state+`","strategy":"canary",`+
		`"at":"2026-06-01T10:00:00Z","updatedAt":"2026-06-01T10:05:00Z","nodes":0,"batches":0,"dispatched":0,`+
		`"baseline":{"requests":0,"serverErrors":0,"rejections":0},"plan":[],"gates":[],"outstanding":[],"outstandingCount":0}`, more...)
}

// held are the members of a revert that waits for an approval.
func held(approvals string) []string {
	return []string{
		`"held":{"reasons":["older-target","security-impact"],"needs":1,"approvals":` + approvals + `}`,
		`"impact":{"impacts":["routing","security"],"grantsCapability":true,"unknown":false}`,
		`"promotion":""`, `"startedBy":"omar"`,
	}
}

// aPromotion is the answer of promotions.get, as aRollout is.
func aPromotion(t *testing.T, state string, more ...string) string {
	t.Helper()
	return object(t, `{"id":"`+promotionID+`","kind":"revision","environment":"prod","digest":"`+current+`","source":`+commit+`,`+
		`"state":"`+state+`","needs":2,"approvals":[],"at":"2026-06-01T10:00:00Z","updatedAt":"2026-06-01T10:00:00Z"}`, more...)
}

// object merges members into a JSON object.
func object(t *testing.T, base string, more ...string) string {
	t.Helper()
	m := map[string]json.RawMessage{}
	for _, part := range append([]string{base}, more...) {
		if !strings.HasPrefix(part, "{") {
			part = "{" + part + "}"
		}
		if err := json.Unmarshal([]byte(part), &m); err != nil {
			t.Fatalf("fixture %s: %v", part, err)
		}
	}
	maps.DeleteFunc(m, func(_ string, v json.RawMessage) bool { return string(v) == "null" })
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// answers returns the handler of an operation that succeeds.
func answers(body string) http.HandlerFunc { return resttest.JSON(http.StatusOK, body) }

// result is what an invocation left behind.
type result struct {
	code           int
	stdout, stderr string
}

// want checks a result.
func (r result) want(t *testing.T, name string, code int, stdout, stderr string) {
	t.Helper()
	if r.code != code || r.stdout != stdout || r.stderr != stderr {
		t.Errorf("%s: exit %d, want %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s\nwant:\n%s", name, r.code, code, r.stdout, stdout, r.stderr, stderr)
	}
}

// totp answers every prompt with the code that satisfies resttest.StepUp.
func totp(context.Context, string) (string, error) { return resttest.TOTP + "\n", nil }

// run executes ruralz rollout with args and the flags of c.
func run(t *testing.T, o Options, c *resttest.Control, args ...string) result {
	t.Helper()
	return runIn(t.Context(), o, c, args...)
}

// runIn is run in a context.
func runIn(ctx context.Context, o Options, c *resttest.Control, args ...string) result {
	args = append([]string{"rollout"}, args...)
	if c != nil {
		args = append(args, c.Args()...)
	}
	var stdout, stderr bytes.Buffer
	code := command.Execute(ctx, command.NewIO(&stdout, &stderr, nil, nil, ""), "ruralz", Specs(o), args)
	return result{code, stdout.String(), stderr.String()}
}

// person is a terminal whose user answers every prompt with the next line of
// answers, and keeps the prompts.
type person struct {
	answers []string
	prompts []string
}

// options returns the options of a command the person runs.
func (p *person) options() Options {
	return Options{
		Terminal: func(io.Writer) bool { return true },
		Prompt: func(_ context.Context, prompt string) (string, error) {
			p.prompts = append(p.prompts, prompt)
			if len(p.answers) == 0 {
				return "", io.EOF
			}
			line := p.answers[0]
			p.answers = p.answers[1:]
			return line, nil
		},
	}
}

// posts returns the requests of c that were no reads.
func posts(c *resttest.Control) []resttest.Request {
	return slices.DeleteFunc(c.Requests(), func(r resttest.Request) bool { return strings.HasPrefix(r.Line, "GET ") })
}

// sleeper is a clock that stands still while the command works and moves on
// a second at a time while it sleeps, so a request takes no time, whatever
// timers bound it, and a --timeout that passes ends the sleep on its second.
type sleeper struct{ *clocktest.Fake }

// Sleep moves the clock on by d, or until ctx is done.
func (s sleeper) Sleep(ctx context.Context, d time.Duration) error {
	for end := s.Now().Add(d); ctx.Err() == nil && s.Now().Before(end); {
		s.Advance(min(time.Second, end.Sub(s.Now())))
	}
	return ctx.Err()
}

// follow runs ruralz rollout status --wait on clk as a sleeper.
func follow(ctx context.Context, t *testing.T, clk *clocktest.Fake, c *resttest.Control, args ...string) result {
	t.Helper()
	return runIn(ctx, Options{Clock: sleeper{clk}}, c, append([]string{"status", "--wait"}, args...)...)
}

// indented returns a JSON document as --output json prints it.
func indented(t *testing.T, doc string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Indent(&b, []byte(doc), "", "  "); err != nil {
		t.Fatal(err)
	}
	return b.String() + "\n"
}
