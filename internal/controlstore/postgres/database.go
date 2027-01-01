// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// oldestServer is the oldest major version of PostgreSQL that the driver
// supports.
const oldestServer = 15

// The connections of a replica, shortConnections and bulkConnections at most:
// the short ones serve the loop, the writer of the letters and the mailbox,
// one each.
const shortConnections = 3

// Times of the connections (targets).
const (
	// connectTimeout bounds the attempt at one address of a server.
	connectTimeout = callTimeout
	// pingTimeout is how long a connection that was idle may take to show
	// that it still stands, so a broken one leaves time for a new one.
	pingTimeout = time.Second
	// bulkIdle is how long a bulk connection stays open without work.
	bulkIdle = 5 * time.Minute
	// maxLifetime is how long a connection is used, and lifetimeJitter what is
	// added to it at random: a changed name or password shows within this time.
	maxLifetime    = time.Hour
	lifetimeJitter = 10 * time.Minute
	// stallTimeout is how long the database may take for one step of a bulk
	// transaction.
	stallTimeout = 30 * time.Second
	// closePatience is how long connections may take to end in order.
	closePatience = time.Second
)

// database is the tables in PostgreSQL.
type database struct {
	url func() (string, error)
	clk clock.Clock
	// migrations are the versions of the schema that this binary knows.
	migrations []migration
	// session marks the sessions that this process has set up.
	session string
	// settings are the connection settings that the string had last.
	settings atomic.Pointer[pgconn.Config]
	// short has the connections of the transactions that answer at once, and
	// bulk those that carry content and snapshots.
	short, bulk *pgxpool.Pool
	// faulted hears of a panic while a connection opened.
	faulted func(goroutine.Fault)

	mu sync.Mutex
	// sockets are the open connections.
	sockets map[*socket]struct{}
	closed  bool
}

// Compile-time check of the contract.
var _ tables = (*database)(nil)

// openDatabase returns the database that the connection string of url names,
// with the schema versions ms. It connects when a transaction needs it, and
// stays open after ctx ends. faulted hears of a panic while a connection opens,
// on a goroutine of pgx: the transaction that needs the connection only fails,
// as the one of any connection that does not open.
func openDatabase(ctx context.Context, url func() (string, error), ms []migration, clk clock.Clock, faulted func(goroutine.Fault)) (*database, error) {
	d := &database{url: url, clk: clk, migrations: ms, session: newID(), faulted: faulted, sockets: map[*socket]struct{}{}}
	var err error
	if d.short, err = d.pool(ctx, shortConnections, callTimeout); err != nil {
		return nil, err
	}
	if d.bulk, err = d.pool(ctx, bulkConnections, 0); err != nil {
		d.short.Close()
		return nil, err
	}
	return d, nil
}

// pool returns a pool of at most size connections, whose statements the
// server ends after timeout, when positive.
func (d *database) pool(ctx context.Context, size int32, timeout time.Duration) (*pgxpool.Pool, error) {
	cfg, err := d.read()
	if err != nil {
		return nil, err
	}
	cfg.BeforeConnect = func(_ context.Context, c *pgx.ConnConfig) error {
		return d.opens(func() error { return d.configure(c) })
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		return d.opens(func() error { return d.begin(ctx, c, timeout) })
	}
	cfg.BeforeClose = func(c *pgx.Conn) {
		// pgx waits for the server to end a connection that broke. Until then
		// it keeps its place in the pool, so it is cut off here.
		if s, ok := c.PgConn().CustomData()[socketKey].(*socket); ok && c.IsClosed() {
			_ = s.Close()
		}
	}
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = size, 0, 0
	cfg.MaxConnLifetime, cfg.MaxConnLifetimeJitter = maxLifetime, lifetimeJitter
	cfg.MaxConnIdleTime, cfg.PingTimeout = bulkIdle, pingTimeout
	cfg.HealthCheckPeriod = time.Minute
	return pgxpool.NewWithConfig(ctx, cfg)
}

// errOpenPanicked is what becomes of a panic while a connection opened. It does
// not say what the panic said, which may hold the connection string.
var errOpenPanicked = errors.New("there is no connection to the database: opening one panicked")

// opens runs f, one of the steps in which a connection opens.
func (d *database) opens(f func() error) error {
	err := goroutine.Try(f)
	if fault, ok := errors.AsType[goroutine.Fault](err); ok {
		d.faulted(fault)
		return told{errOpenPanicked}
	}
	return err
}

// read reads the connection string and returns what it says.
func (d *database) read() (*pgxpool.Config, error) {
	text, err := d.url()
	if err != nil {
		return nil, told{fmt.Errorf("the connection string of the database cannot be read: %w", err)}
	}
	cfg, err := parseURL(text)
	if err != nil {
		return nil, told{fmt.Errorf("the connection string of the database: %w", err)}
	}
	d.settings.Store(&cfg.ConnConfig.Config)
	return cfg, nil
}

// configure sets up c for one new connection, from the connection string as
// it is at that moment.
func (d *database) configure(c *pgx.ConnConfig) error {
	cfg, err := d.read()
	if err != nil {
		return err
	}
	*c = *cfg.ConnConfig
	c.ConnectTimeout = connectTimeout
	c.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	c.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	if c.RuntimeParams["application_name"] == "" {
		c.RuntimeParams["application_name"] = "ruralz-control"
	}
	l := &line{d: d}
	c.DialFunc, c.AfterConnect = l.dial, l.stands
	return nil
}

// begin sets up the session of a new connection, whatever the defaults of the
// server, the database and the user are. synchronous_commit is at least on, so
// what the driver writes lasts once the server says so; search_path is empty,
// so nobody else's tables or functions come in between; and nothing ends a
// session that waits for its next transaction.
func (d *database) begin(ctx context.Context, c *pgx.Conn, timeout time.Duration) error {
	version := c.PgConn().ParameterStatus("server_version")
	digits := strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' })
	if digits < 0 {
		digits = len(version)
	}
	if major, err := strconv.Atoi(version[:digits]); err != nil || major < oldestServer {
		return told{fmt.Errorf("the server is PostgreSQL %.20q, and the Control Store needs PostgreSQL %d or newer", version, oldestServer)}
	}
	lock, idle := callTimeout, callTimeout
	if timeout == 0 {
		lock, idle = contentPatience, stallTimeout
	}
	_, err := c.Exec(ctx, `SELECT
		set_config('synchronous_commit', CASE current_setting('synchronous_commit') WHEN 'remote_apply' THEN 'remote_apply' ELSE 'on' END, false),
		set_config('statement_timeout', $1, false),
		set_config('lock_timeout', $2, false),
		set_config('idle_in_transaction_session_timeout', $3, false),
		set_config('idle_session_timeout', '0', false),
		CASE WHEN current_setting('transaction_timeout', true) IS NOT NULL THEN set_config('transaction_timeout', '0', false) END,
		set_config('default_transaction_isolation', 'read committed', false),
		set_config('search_path', '', false),
		set_config('client_encoding', 'UTF8', false),
		set_config('ruralz.session', $4, false)`,
		pgx.QueryExecModeExec, milliseconds(timeout), milliseconds(lock), milliseconds(idle), d.session)
	return err
}

// milliseconds returns d as a setting of PostgreSQL.
func milliseconds(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// errOtherSession reports a connection whose session is not the one that begin
// set up. What the driver relies on is not set there: that a commit lasts, and
// that the mailbox hears the notifications.
var errOtherSession = errors.New("the connection leads to sessions that other clients use too, as through a connection pooler in transaction mode: " +
	"connect to the server itself, or through a pooler in session mode")

// socketKey is where a connection keeps its socket.
const socketKey = "ruralz.socket"

// line is the way of one connection to the server. It dials only until the
// connection stands: pgx would dial once more to have the server cancel a
// transaction that it gave up, and a commit that is canceled while it waits for
// a standby stays without it.
type line struct {
	d *database

	mu     sync.Mutex
	socket *socket
	stood  bool
}

// errNoCancel refuses to cancel a transaction.
var errNoCancel = errors.New("the transaction goes on")

// dial connects to one address of the server.
func (l *line) dial(ctx context.Context, network, address string) (c net.Conn, err error) {
	err = l.d.opens(func() error {
		c, err = l.connect(ctx, network, address)
		return err
	})
	return c, err
}

// connect is dial without what becomes of a panic.
func (l *line) connect(ctx context.Context, network, address string) (net.Conn, error) {
	l.mu.Lock()
	stood := l.stood
	l.mu.Unlock()
	if stood {
		return nil, errNoCancel
	}
	var dialer net.Dialer
	c, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	s, err := l.d.open(c)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	l.mu.Lock()
	l.socket = s
	l.mu.Unlock()
	return s, nil
}

// stands notes that the connection stands, on the socket dialed last.
func (l *line) stands(_ context.Context, c *pgconn.PgConn) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stood = true
	c.CustomData()[socketKey] = l.socket
	return nil
}

// socket is an open network connection that the database knows, so close can
// end it.
type socket struct {
	net.Conn
	d *database
}

// Close implements net.Conn.
func (s *socket) Close() error {
	s.d.mu.Lock()
	delete(s.d.sockets, s)
	s.d.mu.Unlock()
	return s.Conn.Close()
}

// open notes a new network connection.
func (d *database) open(c net.Conn) (*socket, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, controlstore.ErrClosed
	}
	s := &socket{Conn: c, d: d}
	d.sockets[s] = struct{}{}
	return s, nil
}

// close ends every connection: in order where the server answers, and after
// closePatience whatever it does.
func (d *database) close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	timer := d.clk.AfterFunc(closePatience, func() {
		d.mu.Lock()
		open := make([]*socket, 0, len(d.sockets))
		for s := range d.sockets {
			open = append(open, s)
		}
		d.mu.Unlock()
		for _, s := range open {
			_ = s.Close()
		}
	})
	defer timer.Stop()
	var pools goroutine.Group
	pools.Go(d.short.Close)
	pools.Go(d.bulk.Close)
	pools.Wait()
}

// watched returns ctx with an end once the database took stallTimeout for a
// step, and the function that begins the next one.
func (d *database) watched(ctx context.Context) (context.Context, func(), context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := d.clk.AfterFunc(stallTimeout, func() { cancel(errTookTooLong) })
	return ctx, func() { timer.Reset(stallTimeout) }, func() {
		timer.Stop()
		cancel(nil)
	}
}

// refused returns the error of a transaction that changed nothing.
func (d *database) refused(ctx context.Context, err error) error {
	switch code := pgCode(err); {
	case err == nil || isHalt(err):
		return err
	case code == codeUnknownTable, code == codeUnknownSchema:
		return errNoDeployment
	case code == codeUnknownStatement, code == codeDuplicateStatement:
		return errOtherSession
	default:
		return d.reason(ctx, err)
	}
}

// ended returns the error of a transaction that would have changed something
// and ended with err: errOutcomeUnknown unless it changed nothing for certain.
func (d *database) ended(ctx context.Context, err error) error {
	if err == nil || changedNothing(err) {
		return d.refused(ctx, err)
	}
	return fmt.Errorf("%w: %w", errOutcomeUnknown, d.reason(ctx, err))
}

// exec runs one statement, which is a transaction of its own, and returns how
// many rows it changed.
func (d *database) exec(ctx context.Context, p *pgxpool.Pool, sql string, args ...any) (int64, error) {
	c, err := p.Acquire(ctx)
	if err != nil {
		return 0, d.refused(ctx, err)
	}
	defer c.Release()
	tag, err := c.Exec(ctx, sql, args...)
	return tag.RowsAffected(), d.ended(ctx, err)
}

// row runs one statement, which is a transaction of its own, and scans the row
// that it returns into dest. It reports false when there is none. failed is
// what becomes of an error: refused for a statement that only reads, and ended
// for one that changes something.
func (d *database) row(ctx context.Context, failed func(context.Context, error) error, dest []any, sql string, args ...any) (bool, error) {
	c, err := d.short.Acquire(ctx)
	if err != nil {
		return false, d.refused(ctx, err)
	}
	defer c.Release()
	switch err := c.QueryRow(ctx, sql, args...).Scan(dest...); {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, failed(ctx, err)
	default:
		return true, nil
	}
}

// transact runs fn in a transaction, which commits when fn returns true.
func (d *database) transact(ctx context.Context, p *pgxpool.Pool, fn func(pgx.Tx) (bool, error)) error {
	c, err := p.Acquire(ctx)
	if err != nil {
		return d.refused(ctx, err)
	}
	// A connection in the middle of a transaction does not go back to the
	// pool, and the server rolls the transaction back.
	defer c.Release()
	tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return d.refused(ctx, err)
	}
	commit, err := fn(tx)
	switch {
	case err != nil:
		return d.refused(ctx, err)
	case !commit:
		_ = tx.Rollback(ctx)
		return nil
	default:
		return d.ended(ctx, tx.Commit(ctx))
	}
}

// microseconds returns d as the statements take it, and as the clock of
// PostgreSQL counts.
func microseconds(d time.Duration) int64 { return d.Microseconds() }
