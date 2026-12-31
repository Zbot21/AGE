// Package sqlprobe registers a database/sql driver that forwards to the
// pure-Go SQLite driver and counts everything that passes through it.
package sqlprobe

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

// Driver is the name to pass as store.SQLiteOptions.Driver.
const Driver = "sqlite-probe"

// Counters since process start.
var (
	Reads   atomic.Int64 // queries run
	Writes  atomic.Int64 // statements executed
	Begins  atomic.Int64 // transactions begun
	Commits atomic.Int64 // transactions committed
)

// Total is the sum of all counters: any SQL activity changes it.
func Total() int64 { return Reads.Load() + Writes.Load() + Begins.Load() + Commits.Load() }

func init() {
	db, err := sql.Open("sqlite", "")
	if err != nil {
		panic(err)
	}
	sql.Register(Driver, probe{db.Driver()})
	db.Close()
}

type probe struct{ driver.Driver }

func (p probe) Open(name string) (driver.Conn, error) {
	c, err := p.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return conn{c}, nil
}

type conn struct{ driver.Conn }

func (c conn) Prepare(q string) (driver.Stmt, error) {
	s, err := c.Conn.Prepare(q)
	if err != nil {
		return nil, err
	}
	return stmt{s}, nil
}

func (c conn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	Begins.Add(1)
	t, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	return tx{t}, nil
}

func (c conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	Writes.Add(1)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c conn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	Reads.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

type tx struct{ driver.Tx }

func (t tx) Commit() error {
	Commits.Add(1)
	return t.Tx.Commit()
}

type stmt struct{ driver.Stmt }

func (s stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	Writes.Add(1)
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	Reads.Add(1)
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}
