// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// maxRenders is how many test renders an Admin keeps: the one that the child
// served last and the newest others.
const maxRenders = 64

// Why a call did not reach the child.
var (
	errNotListening = errors.New("its admin API does not listen yet: there is no admin.json in its data directory")
	errMoved        = errors.New("its admin API moved while the CLI connected to it")
)

// Admin is the client of a child's admin API, plain HTTP on loopback, and the
// only place that knows where it is
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by the
// CLI", Admin address). The child listens on the admin port of the test render
// that it serves, so it moves there when it activates one, at a time that only
// the child knows, and another process may have that port before or after. So
// every call goes where the child itself says that it listens, in the admin.json
// of its data directory, in which nobody else can write, and sends nothing
// before that is certain (dial): the operator token reaches the child alone. The
// test renders that the child was given (Supervisor.Swap) tell which one its
// answer names. An Admin is not safe for concurrent use.
type Admin struct {
	ws *Workspace
	o  Options
	// url is where the child was last, at first where it will be.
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
	var ans adminclient.Readiness
	err := a.call("", func(c *adminclient.Client) (err error) {
		ans, err = c.Readyz(ctx)
		return err
	})
	return ans, err
}

// Served asks the child which test render it serves: the newest one with the
// digest that /readyz names, nil when it names none that the child was given,
// as while the child is not ready.
func (a *Admin) Served(ctx context.Context) (*Render, error) {
	ans, err := a.Readyz(ctx)
	if err != nil || !ans.Ready {
		return nil, err
	}
	for _, r := range slices.Backward(a.renders) {
		if ans.Revision == r.TestDigest.Short() {
			a.served = r
			return r, nil
		}
	}
	return nil, nil
}

// newest returns the newest test render that the child was given.
func (a *Admin) newest() *Render { return a.renders[len(a.renders)-1] }

// LastRejected returns the last load that the child rejected, as
// /debug/snapshots tells it for the operator token; nil without one.
func (a *Admin) LastRejected(ctx context.Context) (*adminapi.Rejection, error) {
	var s adminapi.Snapshots
	err := a.call(a.ws.TokenFile(), func(c *adminclient.Client) (err error) {
		s, err = c.Snapshots(ctx)
		return err
	})
	return s.LastRejected, err
}

// TestMessage gives m to the event source of the child that it names, with the
// operator token, and calls tell for each line of the answer
// (adminclient.Client.TestMessage). Only a child with Settings.TestMessages
// takes it. The end of ctx calls m off.
func (a *Admin) TestMessage(ctx context.Context, m *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
	return a.call(a.ws.TokenFile(), func(c *adminclient.Client) error { return c.TestMessage(ctx, m, tell) })
}

// Draining reports whether /readyz shows that the child drains. The child
// removes its admin.json as its Drain starts and goes on answering, so this
// asks where it was last. Another process may answer there, which is why the
// question carries no token.
func (a *Admin) Draining(ctx context.Context) bool {
	if at, err := a.ws.Admin(); err == nil {
		a.url = urlOf(at)
	}
	c, err := a.client(a.url, "", a.o.Dial)
	if err != nil {
		return false
	}
	defer c.Close()
	ans, err := c.Readyz(ctx)
	return err == nil && slices.ContainsFunc(ans.Reasons, func(r adminapi.ReadyReason) bool { return r.Reason == adminapi.ReasonDraining })
}

// call has ask put a question to the child, with the operator token in
// tokenFile, "" for none. A child that moves meanwhile gives no answer, and the
// next call finds it.
func (a *Admin) call(tokenFile string, ask func(*adminclient.Client) error) error {
	at, err := a.ws.Admin()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errNotListening
	case err != nil:
		return fmt.Errorf("read admin.json: %w", err)
	}
	c, err := a.client(urlOf(at), tokenFile, a.dial(at))
	if err != nil {
		return err
	}
	defer c.Close()
	if err := ask(c); err != nil {
		return err
	}
	a.url = urlOf(at)
	return nil
}

// dial connects to the child, which said that it listens at at. The child takes
// that back before it stops listening there. So when it still says the same once
// the connection stands, the connection is the child's, else it is closed before
// a byte is sent.
func (a *Admin) dial(at nodedir.Admin) dialFunc {
	connect := a.o.Dial
	if connect == nil {
		connect = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := connect(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if now, err := a.ws.Admin(); err != nil || !now.Equal(at) {
			_ = conn.Close()
			return nil, errMoved
		}
		return conn, nil
	}
}

// dialFunc opens a connection, as Options.Dial does.
type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// urlOf returns the base URL of the admin API at at.
func urlOf(at nodedir.Admin) string { return "http://" + at.Addresses[0].String() }

// client returns a client of the admin API at url, which it reaches with dial,
// with the operator token in tokenFile, "" for none. The child has the CLI's own
// version (CheckHolder), so there is no version skew for the client to warn of.
func (a *Admin) client(url, tokenFile string, dial dialFunc) (*adminclient.Client, error) {
	return adminclient.New(adminclient.Config{URL: url, TokenFile: tokenFile, Timeout: adminclient.DefaultTimeout},
		adminclient.Options{Clock: a.o.timer(), Rand: a.o.Rand, Version: a.o.version(), Dial: dial})
}
