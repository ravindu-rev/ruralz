// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
)

// maxRenders is how many test renders an Admin keeps: the one that the child
// served last and the newest others.
const maxRenders = 64

// Admin is the client of a child's admin API, plain HTTP on loopback, and the
// only place that knows where it is
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by the
// CLI", Admin address). The child listens on the admin port of the test render
// that it serves, so it moves there when it activates one, at a time that only
// the child knows. An Admin therefore keeps the test renders that the child
// was given (Supervisor.Swap). It asks where the child answered last, then at
// the admin ports of these test renders, the newest first. It is not safe for
// concurrent use.
type Admin struct {
	ws *Workspace
	o  Options
	// url is where the child answered last, at first where it will answer.
	url string
	// renders are the test renders that the child was given, the newest last,
	// and served the one that it named last, nil before that.
	renders []*Render
	served  *Render
}

// follow adds rend to the test renders that the child was given. rend lets go
// of its content, which the child reads from the file.
func (a *Admin) follow(rend *Render) {
	rend.Bundle, rend.Diagnostics, rend.bytes, rend.secrets, rend.pinned = nil, nil, nil, nil, nil
	if a.url == "" {
		a.url = rend.adminURL()
	}
	if len(a.renders) == maxRenders {
		oldest := 0
		if a.renders[0] == a.served {
			oldest = 1
		}
		a.renders = slices.Delete(a.renders, oldest, oldest+1)
	}
	a.renders = append(a.renders, rend)
}

// URL returns the base URL at which the child's admin API answered last,
// before its first answer that of the first test render.
func (a *Admin) URL() string { return a.url }

// Readyz returns one /readyz answer of the child, or why there is none.
func (a *Admin) Readyz(ctx context.Context) (adminclient.Readiness, error) {
	ans, _, err := a.ask(ctx)
	return ans, err
}

// Served asks the child which test render it serves: the newest one with the
// digest that /readyz names, nil when it names none that the child was given,
// as while the child is not ready.
func (a *Admin) Served(ctx context.Context) (*Render, error) {
	_, rend, err := a.ask(ctx)
	return rend, err
}

// LastRejected returns the last load that the child rejected, as
// /debug/snapshots tells it; nil without one. It sends the operator token to
// where the child answered last, so a caller first asks what the child serves
// (Served).
func (a *Admin) LastRejected(ctx context.Context) (*adminapi.Rejection, error) {
	c, err := a.client(a.url, a.ws.TokenFile())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	s, err := c.Snapshots(ctx)
	return s.LastRejected, err
}

// ask finds the child and returns its /readyz answer with the test render that
// the answer names, nil for none. On a port that the child left, or could not
// take, another process may answer: only an answer that names a test render
// shows that the child is there. Without one, ask returns what came from where
// the child answered last. Its calls send no token, which /readyz does not
// need, so no other process sees it.
func (a *Admin) ask(ctx context.Context) (adminclient.Readiness, *Render, error) {
	first, err := a.readyz(ctx, a.url)
	if rend := a.named(first); err == nil && rend != nil {
		a.served = rend
		return first, rend, nil
	}
	asked := []string{a.url}
	for _, r := range slices.Backward(a.renders) {
		if ctx.Err() != nil {
			break
		}
		url := r.adminURL()
		if slices.Contains(asked, url) {
			continue
		}
		asked = append(asked, url)
		ans, askErr := a.readyz(ctx, url)
		if rend := a.named(ans); askErr == nil && rend != nil {
			a.url, a.served = url, rend
			return ans, rend, nil
		}
	}
	return first, nil, err
}

// named returns the newest test render that ans names, nil for none.
func (a *Admin) named(ans adminclient.Readiness) *Render {
	for _, r := range slices.Backward(a.renders) {
		if ans.Ready && ans.Revision == r.TestDigest.Short() {
			return r
		}
	}
	return nil
}

// readyz returns the /readyz answer at url.
func (a *Admin) readyz(ctx context.Context, url string) (adminclient.Readiness, error) {
	c, err := a.client(url, "")
	if err != nil {
		return adminclient.Readiness{}, err
	}
	defer c.Close()
	return c.Readyz(ctx)
}

// client returns a client of the admin API at url with the operator token in
// tokenFile, "" for none. The child has the CLI's own version (CheckHolder), so
// there is no version skew for the client to warn of.
func (a *Admin) client(url, tokenFile string) (*adminclient.Client, error) {
	return adminclient.New(adminclient.Config{URL: url, TokenFile: tokenFile, Timeout: adminclient.DefaultTimeout},
		adminclient.Options{Clock: a.o.timer(), Rand: a.o.Rand, Version: a.o.version(), Dial: a.o.Dial})
}
