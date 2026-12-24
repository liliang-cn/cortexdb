package core

// Writers in one process take turns, first come first served.
//
// SQLite has one writer at a time, and a connection that finds the write lock
// taken waits in its busy handler: it sleeps and retries, the sleeps growing
// to 100ms, until busy_timeout (5s here) runs out. That is a poll, not a
// queue. With several goroutines writing through the pool, a writer that has
// waited longest sleeps longest, wakes after the lock was freed and taken
// again by one that only just started waiting, and can lose every round until
// its five seconds are gone. Measured with eight goroutines batch-upserting an
// agent's execution graph: four or five writes in fifteen thousand failed
// with "database is locked" after waiting 5–11s, while the median write took
// about a millisecond. The change feed's triggers lengthen every write
// transaction, so it showed with the feed on and not with it off — but it is
// the poll that starves, not the feed.
//
// Writers in one process cannot write at the same time anyway, so making them
// queue costs no throughput, and a queue has no starvation. Every connection
// the store opens is wrapped: a transaction that may write, and a statement
// outside a transaction that writes, first takes its turn on a channel shared
// by every pool open on the same file in this process — Go hands a channel's
// blocked senders the value in the order they arrived — and gives it back
// when the transaction ends or the statement finishes. Reads never queue.
// Other processes still meet this one at SQLite's lock, as before; this only
// stops the process from starving itself.
//
// A turn is waited for at most writeTurnWait. Waiting in a queue is not
// starvation, so that is longer than busy_timeout; it bounds what used to be
// a deadlock-shaped mistake — a goroutine holding a write transaction and
// writing through another connection — which SQLite turned into a "database
// is locked" after five seconds and which this turns into the same error,
// later.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// writeTurnWait bounds how long a writer queues for its turn. A variable so a
// test can see the timeout without waiting it out.
var writeTurnWait = 30 * time.Second

// writeTurn is one file's queue: a channel with room for the writer whose
// turn it is.
type writeTurn struct{ ch chan struct{} }

func newWriteTurn() *writeTurn { return &writeTurn{ch: make(chan struct{}, 1)} }

func (w *writeTurn) take(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Fast path: take an available turn without allocating a timer.
	select {
	case w.ch <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(writeTurnWait)
	defer t.Stop()
	select {
	case w.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		// Worded so the callers that already recognise SQLite's busy error
		// (retry loops look for "database is locked") treat it as one.
		return fmt.Errorf("cortexdb: no turn to write within %s, another writer in this process held it: database is locked (SQLITE_BUSY)", writeTurnWait)
	}
}

func (w *writeTurn) give() { <-w.ch }

var (
	writeTurnsMu sync.Mutex
	writeTurns   = map[string]*writeTurn{}
)

// writeTurnFor returns the queue shared by every pool on path in this
// process. An in-memory database is private to its pool, so it gets its own.
func writeTurnFor(path string) *writeTurn {
	if isMemoryPath(path) {
		return newWriteTurn()
	}
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = filepath.Clean(abs)
	}
	writeTurnsMu.Lock()
	defer writeTurnsMu.Unlock()
	w := writeTurns[key]
	if w == nil {
		w = newWriteTurn()
		writeTurns[key] = w
	}
	return w
}

// openQueuedSQLite opens dsn through the registered "sqlite" driver with every
// connection taking turns to write on path's queue.
func openQueuedSQLite(dsn, path string) (*sql.DB, error) {
	probe, err := sql.Open("sqlite", "") // no connection is made; this is how the driver is reached
	if err != nil {
		return nil, err
	}
	d := probe.Driver()
	_ = probe.Close()
	return sql.OpenDB(&queuedConnector{dsn: dsn, driver: d, turn: writeTurnFor(path)}), nil
}

type queuedConnector struct {
	dsn    string
	driver driver.Driver
	turn   *writeTurn
}

func (c *queuedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	qc := &queuedConn{Conn: conn, turn: c.turn}
	if h, err := sqliteHandleOf(conn); err == nil {
		qc.handle = &h
	}
	return qc, nil
}

func (c *queuedConnector) Driver() driver.Driver { return c.driver }

// queuedConn forwards everything to the driver's connection, taking a turn
// around writes. inTx is the connection's own transaction holding the turn:
// statements inside it must not queue behind themselves. database/sql uses a
// connection from one goroutine at a time, so it needs no lock of its own.
type queuedConn struct {
	driver.Conn
	turn *writeTurn
	inTx bool
	// handle reaches the connection's sqlite3*, to see what it still holds
	// when it goes back to the pool; nil if the driver is not the shape this
	// build knows, and then the driver's own checks are all there is.
	handle *sqliteHandle
	// broken is set when a transaction did not end cleanly.
	broken bool
}

func (c *queuedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		// No turn, but wrapped all the same, so that a read transaction that
		// fails to end marks the connection too.
		tx, err := c.beginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &queuedTx{Tx: tx, conn: c}, nil
	}
	if err := c.turn.take(ctx); err != nil {
		return nil, err
	}
	if err := c.reloadSchema(ctx); err != nil {
		c.turn.give()
		return nil, err
	}
	tx, err := c.beginTx(ctx, opts)
	if err != nil {
		c.turn.give()
		return nil, err
	}
	c.inTx = true
	return &queuedTx{Tx: tx, conn: c}, nil
}

func (c *queuedConn) beginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	dctx, stop := c.watch(ctx)
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(dctx, opts)
	return tx, stop(err)
}

// watch ends a statement when ctx ends, in place of the driver.
//
// modernc.org/sqlite (v1.38) interrupts the connection from a goroutine when
// a statement's context ends, and checks that the statement is still running
// before it does, but without a lock: the interrupt can arrive after the
// statement has returned, on the next one, a ROLLBACK among them, or on a
// connection already closed, where it reads the sqlite3* that Close is
// clearing. And a query whose context ends just as its first row arrives
// returns the context's error without closing the rows it opened. The driver
// is given a context that never ends, so none of that runs, and the
// interrupt is sent here only while the statement is running: stop takes
// the same lock, and once it has returned nothing is interrupted. stop
// returns ctx's error in place of the one an interrupted statement fails
// with, as the driver did.
func noopWatchStop(err error) error { return err }

func noopRelease() {}

func (c *queuedConn) watch(ctx context.Context) (context.Context, func(error) error) {
	if c.handle == nil || ctx.Done() == nil {
		return ctx, noopWatchStop
	}
	if err := ctx.Err(); err != nil {
		return ctx, func(error) error { return err }
	}
	h := *c.handle
	var mu sync.Mutex
	running, interrupted := true, false
	stopAfter := context.AfterFunc(ctx, func() {
		mu.Lock()
		if running {
			sqlite3.Xsqlite3_interrupt(h.tls, h.db)
			interrupted = true
		}
		mu.Unlock()
	})
	return context.Background(), func(err error) error {
		if stopAfter() {
			// Fast path: ctx did not cancel and the AfterFunc callback will never run.
			return err
		}
		// Slow path: ctx cancelled and the AfterFunc callback has started or finished.
		// Synchronize on mu so Xsqlite3_interrupt cannot run after stop returns.
		mu.Lock()
		running = false
		wasInterrupted := interrupted
		mu.Unlock()
		if wasInterrupted && err != nil {
			return ctx.Err()
		}
		return err
	}
}

func (c *queuedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *queuedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	dctx, stop := c.watch(ctx)
	st, err := retrySchema(c, ctx, dctx, true, func() (driver.Stmt, error) {
		return c.Conn.(driver.ConnPrepareContext).PrepareContext(dctx, query)
	})
	err = stop(err)
	if err != nil {
		return nil, err
	}
	return &queuedStmt{Stmt: st, conn: c, writes: writesSQL(query)}, nil
}

func (c *queuedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *queuedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	release, err := c.turnFor(ctx, true)
	if err != nil {
		return nil, err
	}
	defer release()
	dctx, stop := c.watch(ctx)
	r, err := c.Conn.(driver.ExecerContext).ExecContext(dctx, query, args)
	return r, stop(err)
}

func (c *queuedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	release, err := c.turnFor(ctx, writesSQL(query))
	if err != nil {
		return nil, err
	}
	dctx, stop := c.watch(ctx)
	rows, err := retrySchema(c, ctx, dctx, !writesSQL(query), func() (driver.Rows, error) {
		return c.Conn.(driver.QueryerContext).QueryContext(dctx, query, args)
	})
	err = stop(err)
	if err != nil {
		release()
		return nil, err
	}
	return &queuedRows{Rows: rows, release: release}, nil
}

// maxSchemaRetries bounds retrySchema. Each
// retry is needed only if yet another schema change lands while the statement
// is being prepared again.
const maxSchemaRetries = 20

// retrySchema runs a read or prepare again when another connection changed the
// schema under it. SQLite prepares an ordinary statement again by itself, but a
// full-text table reads its own configuration from the database while the
// statement is prepared, and when the schema moves at that moment the search
// fails with SQLITE_SCHEMA, "vtable constructor failed" (#244). The error comes
// before the first row, so nothing has been read and running it again is safe.
// Only reads and prepares retry: a string of several statements that writes may
// have run some of them. ctx is the caller's context (for cancellation checks);
// dctx is the watched context passed to the underlying driver.
func retrySchema[T any](c *queuedConn, ctx, dctx context.Context, retryable bool, run func() (T, error)) (T, error) {
	res, err := run()
	for i := 0; retryable && i < maxSchemaRetries && isSchemaChanged(err) && ctx.Err() == nil; i++ {
		_ = c.reloadSchemaWatched(dctx)
		res, err = run()
	}
	return res, err
}

// reloadSchema has the connection read the schema again if another one changed
// it, by reading an ordinary table, which SQLite checks and prepares again by
// itself. Statements on full-text tables cannot be left to find the change:
//   - a search would start its retry from the copy that was out of date, meet
//     the change inside the full-text table and fail the same way;
//   - a write to a table whose triggers fill a full-text table, on a connection
//     that has searched before, fails with "no such table: messages".
//
// Writes call it once they have their turn, when no other connection of this
// process can change the schema before they run, and before BEGIN, so the
// transaction does not start with a snapshot it has only read from. Only caller
// cancellation is returned here so a blocked lock does not hold the write turn
// past ctx; any other error is left for the statement itself to meet.
func (c *queuedConn) reloadSchema(ctx context.Context) error {
	dctx, stop := c.watch(ctx)
	err := stop(c.reloadSchemaWatched(dctx))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (c *queuedConn) reloadSchemaWatched(dctx context.Context) error {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(dctx, "SELECT 1 FROM sqlite_schema LIMIT 1", nil)
	if err == nil {
		_ = rows.Close()
	}
	return err
}

// isSchemaChanged reports whether err is SQLITE_SCHEMA.
func isSchemaChanged(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&0xff == sqlite3.SQLITE_SCHEMA
}

// turnFor takes a turn for a statement that writes and runs outside a
// transaction, and returns what gives it back.
func (c *queuedConn) turnFor(ctx context.Context, writes bool) (func(), error) {
	if !writes || c.inTx {
		return noopRelease, nil
	}
	if err := c.turn.take(ctx); err != nil {
		return nil, err
	}
	if err := c.reloadSchema(ctx); err != nil {
		c.turn.give()
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(c.turn.give) }, nil
}

func (c *queuedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *queuedConn) ResetSession(ctx context.Context) error {
	if !c.reusable() {
		return driver.ErrBadConn
	}
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *queuedConn) IsValid() bool {
	if !c.reusable() {
		return false
	}
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *queuedConn) Close() error {
	// A statement left running keeps sqlite3_close_v2 from closing: the
	// connection lives on as a zombie with whatever it held, a write
	// transaction's lock included. Stop them and end the transaction first.
	if c.handle != nil {
		c.handle.release()
	}
	if c.inTx { // a connection dropped mid-transaction must not keep the turn
		c.inTx = false
		c.turn.give()
	}
	return c.Conn.Close()
}

// A connection goes back to the pool only if it holds nothing: no
// transaction and no statement still running. Either one pins a read
// snapshot, and a later write on the connection fails with
// SQLITE_BUSY_SNAPSHOT (517) once anything else has committed; a transaction
// that has written also keeps the write lock, and every other writer fails
// with "database is locked" (#199).
//
// modernc.org/sqlite (v1.38) leaves both behind when a context ends at the
// wrong moment. Its interrupt can land on the statement after the one it was
// meant for, a ROLLBACK among them, which then fails and leaves the
// transaction open; and a query whose context ends just as its first row
// arrives returns the context's error without closing the rows it opened.
// In both cases the driver's own IsValid passes, the interrupt flag being
// clear by then, and database/sql reused the connection.
func (c *queuedConn) reusable() bool {
	if c.broken {
		return false
	}
	if c.inTx || c.handle == nil {
		return true
	}
	return c.handle.idle()
}

// idle reports whether the connection is outside any transaction with no
// statement running.
func (h *sqliteHandle) idle() bool {
	if sqlite3.Xsqlite3_get_autocommit(h.tls, h.db) == 0 {
		return false
	}
	for st := sqlite3.Xsqlite3_next_stmt(h.tls, h.db, 0); st != 0; st = sqlite3.Xsqlite3_next_stmt(h.tls, h.db, st) {
		if sqlite3.Xsqlite3_stmt_busy(h.tls, st) != 0 {
			return false
		}
	}
	return true
}

// release resets every statement on the connection, which stops the ones
// still running (their owners can still finalize them), and rolls back an
// open transaction. SQLite keeps a connection interrupted while any
// statement on it runs, so the ROLLBACK succeeds only after the reset.
func (h *sqliteHandle) release() {
	for st := sqlite3.Xsqlite3_next_stmt(h.tls, h.db, 0); st != 0; st = sqlite3.Xsqlite3_next_stmt(h.tls, h.db, st) {
		sqlite3.Xsqlite3_reset(h.tls, st)
	}
	if sqlite3.Xsqlite3_get_autocommit(h.tls, h.db) == 0 {
		zSQL, err := libc.CString("ROLLBACK")
		if err != nil {
			return
		}
		defer libc.Xfree(h.tls, zSQL)
		sqlite3.Xsqlite3_exec(h.tls, h.db, zSQL, 0, 0, 0)
	}
}

type queuedTx struct {
	driver.Tx
	conn *queuedConn
	once sync.Once
}

func (t *queuedTx) end() {
	t.once.Do(func() {
		if t.conn.inTx {
			t.conn.inTx = false
			t.conn.turn.give()
		}
	})
}

// A COMMIT or ROLLBACK that fails can leave the connection inside its
// transaction, and a write transaction holding the write lock. The connection
// is released before the turn is given up, so the next writer does not meet
// the lock, and is never reused.

func (t *queuedTx) Commit() error {
	defer t.end()
	err := t.Tx.Commit()
	if err != nil {
		t.abandon()
	}
	return err
}

func (t *queuedTx) Rollback() error {
	defer t.end()
	err := t.Tx.Rollback()
	if err != nil {
		t.abandon()
	}
	return err
}

func (t *queuedTx) abandon() {
	t.conn.broken = true
	if t.conn.handle != nil {
		t.conn.handle.release()
	}
}

type queuedStmt struct {
	driver.Stmt
	conn   *queuedConn
	writes bool
}

func (s *queuedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	release, err := s.conn.turnFor(ctx, true)
	if err != nil {
		return nil, err
	}
	defer release()
	dctx, stop := s.conn.watch(ctx)
	r, err := s.Stmt.(driver.StmtExecContext).ExecContext(dctx, args)
	return r, stop(err)
}

func (s *queuedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	release, err := s.conn.turnFor(ctx, s.writes)
	if err != nil {
		return nil, err
	}
	dctx, stop := s.conn.watch(ctx)
	rows, err := retrySchema(s.conn, ctx, dctx, !s.writes, func() (driver.Rows, error) {
		return s.Stmt.(driver.StmtQueryContext).QueryContext(dctx, args)
	})
	err = stop(err)
	if err != nil {
		release()
		return nil, err
	}
	return &queuedRows{Rows: rows, release: release}, nil
}

// queuedRows holds a writing query's turn until its rows are closed: the
// statement is still running while they are read.
type queuedRows struct {
	driver.Rows
	release func()
}

func (r *queuedRows) Close() error {
	defer r.release()
	return r.Rows.Close()
}

// writesSQL reports whether a statement run through Query writes: a DML
// statement with RETURNING, or a WAL checkpoint, which takes the write lock
// and holds new writers off while it waits for readers. Anything else read
// through Query is a read. Exec always counts as a write.
func writesSQL(query string) bool {
	q := strings.ToUpper(strings.TrimSpace(query))
	for _, p := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE", "PRAGMA WAL_CHECKPOINT"} {
		if strings.HasPrefix(q, p) {
			return true
		}
	}
	return false
}
