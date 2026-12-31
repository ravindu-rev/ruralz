// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// engine is the vector search one server offers the Semantic Cache.
type engine uint8

const (
	// engineUnknown is a server that has not told yet.
	engineUnknown engine = iota
	// engineNone is a server without a vector search the driver uses: its
	// lookups and stores fail with RZ-STS-005.
	engineNone
	// engineVectorSets are the Vector Sets of Redis.
	engineVectorSets
	// engineSearch is the valkey-search module on Valkey.
	engineSearch
)

// The oldest servers the Semantic Cache runs on, packed as versionOf packs
// them (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"): older
// Vector Sets and older modules answer the same commands with defects.
const (
	minRedis        = 8<<16 | 4<<8 | 6
	minValkey       = 9<<16 | 0<<8 | 1
	minValkeySearch = 1<<16 | 2<<8
)

// versionOf packs a version major.minor.patch as valkey-search packs its
// own, one byte each; a part that is missing is 0, and one that is no number
// ends the version. Text without a number is 0, below every floor.
func versionOf(s string) int {
	v := 0
	for i, part := range strings.SplitN(s, ".", 4) {
		if i == 3 {
			break
		}
		digits := part
		if j := strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }); j >= 0 {
			digits = part[:j]
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			break
		}
		v |= min(n, 0xff) << (16 - 8*i)
		if digits != part {
			break
		}
	}
	return v
}

// identity is what one server said of itself.
type identity struct {
	engine engine
	// run is the server's run_id, another one after every restart, so a new
	// one is a server whose indexes and clock are not known.
	run string
	// ms is the server's time in Unix milliseconds, 0 when it did not say.
	ms int64
}

// asker sends one command to a server and returns its reply when that is
// text, "" for any other, and a replyError for an error reply.
type asker func(args ...string) (string, error)

// identify asks a server what it is, and so which vector search it offers.
// Its name alone never decides: Redis and Valkey tell their own version, the
// module of valkey-search tells its, and the command of a lookup, sent for a
// key or an index that does not exist, shows that the server knows it and
// that this user may run it. A server that hides INFO from the user counts
// as one without vector search. The error is a connection that failed; any
// other error reply, such as LOADING, leaves the engine unknown.
func identify(ask asker) (identity, error) {
	text, err := ask("INFO", "server")
	if engine, done, err := answered(err); done {
		return identity{engine: engine}, err
	}
	srv := parseServer(text)
	id := identity{run: srv.run, ms: srv.ms}
	probe := []string{"VSIM", keys.SemanticProbe, "FP32", "\x00\x00\x80\x3f", "COUNT", "1"}
	want := engineVectorSets
	switch {
	case srv.dragonfly || srv.valkey == 0 && srv.redis < minRedis || srv.valkey != 0 && srv.valkey < minValkey:
		id.engine = engineNone
		return id, nil
	case srv.valkey != 0:
		modules, err := ask("INFO", "modules")
		if engine, done, err := answered(err); done {
			id.engine = engine
			return id, err
		}
		if searchModule(modules) < minValkeySearch {
			id.engine = engineNone
			return id, nil
		}
		probe, want = []string{"FT.SEARCH", keys.SemanticProbe, "*"}, engineSearch
	}
	_, err = ask(probe...)
	var refusal *replyError
	switch {
	case err == nil, errors.As(err, &refusal) && !lacksCommandMsg(refusal.msg):
		// A server that knows the command answers that the index is not
		// there, or that another one holds the key's slot.
		id.engine = want
		return id, nil
	case refusal != nil:
		id.engine = engineNone
		return id, nil //nolint:nilerr // the refusal says that the server lacks the command.
	default:
		return id, err
	}
}

// answered reads the error of an INFO: done is true when there is no text to
// read, with engineNone for a server that refuses INFO to this user,
// engineUnknown for any other error reply, and err for a connection that
// failed.
func answered(err error) (e engine, done bool, failed error) {
	var refusal *replyError
	switch {
	case err == nil:
		return engineUnknown, false, nil
	case !errors.As(err, &refusal):
		return engineUnknown, true, err
	case lacksCommandMsg(refusal.msg):
		return engineNone, true, nil
	default:
		return engineUnknown, true, nil
	}
}

// serverInfo is an INFO server reply: packed versions, 0 for a name the
// server does not go by, its run_id, and its time in Unix milliseconds.
type serverInfo struct {
	redis, valkey int
	dragonfly     bool
	run           string
	ms            int64
}

// parseServer reads an INFO server reply. Valkey and Dragonfly also give the
// Redis version they are compatible with.
func parseServer(text string) serverInfo {
	var s serverInfo
	for line := range strings.Lines(text) {
		k, v, _ := strings.Cut(strings.TrimRight(line, "\r\n"), ":")
		switch k {
		case "redis_version":
			s.redis = versionOf(v)
		case "valkey_version":
			s.valkey = versionOf(v)
		case "dragonfly_version":
			s.dragonfly = true
		case "run_id":
			s.run = v
		case "server_time_usec":
			if usec, err := strconv.ParseInt(v, 10, 64); err == nil && usec > 0 {
				s.ms = usec / 1000
			}
		}
	}
	return s
}

// searchModule returns the packed version of the module named search in an
// INFO modules reply, 0 without one.
func searchModule(modules string) int {
	for line := range strings.Lines(modules) {
		fields, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "module:")
		if !ok {
			continue
		}
		name, version := "", 0
		for f := range strings.SplitSeq(fields, ",") {
			switch k, v, _ := strings.Cut(f, "="); k {
			case "name":
				name = v
			case "ver":
				version, _ = strconv.Atoi(v)
			}
		}
		if name == "search" {
			return version
		}
	}
	return 0
}

// connAsker asks on a connection the dialer is opening, in RESP2.
func connAsker(nc net.Conn, r *bufio.Reader) asker {
	return func(args ...string) (string, error) {
		if _, err := io.WriteString(nc, command(args)); err != nil {
			return "", err
		}
		kind, err := r.Peek(1)
		if err != nil {
			return "", err
		}
		if kind[0] != '$' {
			return "", skipReply(r, maxReplyDepth)
		}
		line, err := readLine(r)
		if err != nil {
			return "", err
		}
		return readBlob(r, line)
	}
}

// clientAsker asks through a server's client, each command within the admin
// timeout.
func (d *Driver) clientAsker(ctx context.Context, c doer) asker {
	return func(args ...string) (string, error) {
		m, err := d.admin(ctx, c, args...)
		if err != nil {
			return "", err
		}
		s, _ := m.ToString()
		return s, nil
	}
}

// doer is what the driver needs of a rueidis client, a dedicated one or not,
// to run one of its own commands.
type doer interface {
	B() rueidis.Builder
	Do(ctx context.Context, cmd rueidis.Completed) rueidis.RedisResult
}

// admin runs one of the driver's own commands on c within the admin timeout:
// its message, a null one for a null reply, or a replyError for an error
// reply.
func (d *Driver) admin(ctx context.Context, c doer, args ...string) (rueidis.RedisMessage, error) {
	return d.adminOn(ctx, c, "", args...)
}

// adminOn is admin for a command on key, its first argument, which a cluster
// client sends to the key's server.
func (d *Driver) adminOn(ctx context.Context, c doer, key string, args ...string) (rueidis.RedisMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, d.opts.AdminTimeout)
	defer cancel()
	b := c.B()
	cmd := b.Arbitrary(args[0])
	args = args[1:]
	if key != "" {
		cmd = cmd.Keys(key)
	}
	m, err := c.Do(ctx, cmd.Args(args...).Build()).ToMessage()
	if re, ok := rueidis.IsRedisErr(err); ok {
		return m, &replyError{msg: re.Error()}
	}
	if rueidis.IsRedisNil(err) {
		err = nil
	}
	return m, err
}

// identified records what sh's server said of itself on a new connection, or
// when the driver asked. Another run_id or engine is another server, whose
// indexes are all to be created.
func (d *Driver) identified(ctx context.Context, sh *shard, id identity) {
	v, now := sh.vec, d.clk.Now()
	if id.ms > 0 {
		sh.clock.Store(&serverClock{ms: id.ms, at: now})
	}
	v.mu.Lock()
	was := v.engine
	if v.run != id.run || was != id.engine {
		v.run, v.engine = id.run, id.engine
		clear(v.indexes)
	}
	v.asked = now
	v.mu.Unlock()
	if was == id.engine {
		return
	}
	d.changes.raise()
	shard := slog.String(catalog.KeyShard, sh.id)
	switch id.engine {
	case engineNone:
		d.log.WarnContext(ctx, "state store offers no vector search; Semantic Cache calls fail with RZ-STS-005", shard)
	case engineVectorSets:
		d.log.InfoContext(ctx, "state store holds the Semantic Cache in Vector Sets", shard)
	case engineSearch:
		d.log.InfoContext(ctx, "state store holds the Semantic Cache in valkey-search indexes", shard)
	case engineUnknown:
		// The server said nothing; the next upkeep pass asks again.
	}
}
