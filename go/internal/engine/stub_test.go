package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubState struct {
	mu        sync.Mutex
	conns     int
	openErr   error
	pingErr   map[int]error
	pingFirst bool
	resetBad  map[int]bool
	hang      bool
	delay     time.Duration
	columns   []string
	data      [][]driver.Value
	errFor    map[string]error
	pings     int
	resets    int
	queries   int
	execs     []string
	active    int
	peak      int
	closed    int
	prepared  []time.Duration
	lastSQL   string
	aborts    []int64
}

type stubView struct {
	Opens, Pings, Resets, Queries, Closed, Peak, Active int
	Execs, SQL                                          []string
	Prepared                                            []time.Duration
	Aborts                                              []int64
}

func newStubState() *stubState {
	return &stubState{
		pingErr:  map[int]error{},
		resetBad: map[int]bool{},
		errFor:   map[string]error{},
		columns:  []string{"n", "label"},
		data:     [][]driver.Value{{int64(1), "one"}, {int64(2), "two <&>"}},
	}
}

func (s *stubState) view() stubView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return stubView{
		Opens: s.conns, Pings: s.pings, Resets: s.resets, Queries: s.queries, Closed: s.closed,
		Peak: s.peak, Active: s.active,
		Execs:    append([]string(nil), s.execs...),
		SQL:      []string{s.lastSQL},
		Prepared: append([]time.Duration(nil), s.prepared...),
		Aborts:   append([]int64(nil), s.aborts...),
	}
}

func (s *stubState) setPingErr(conn int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pingErr[conn] = err
}

func (s *stubState) setResetBad(conn int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetBad[conn] = true
}

type stubConnector struct{ s *stubState }

func (c stubConnector) Connect(context.Context) (driver.Conn, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if c.s.openErr != nil {
		return nil, c.s.openErr
	}
	c.s.conns++
	return &stubConn{s: c.s, id: c.s.conns - 1}, nil
}

func (c stubConnector) Driver() driver.Driver { return stubDriver{} }

type stubDriver struct{}

func (stubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub: open by dsn is not supported")
}

type stubConn struct {
	s  *stubState
	id int
}

func (c *stubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("stub: prepare is not supported")
}

func (c *stubConn) Close() error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.s.closed++
	return nil
}

func (c *stubConn) Begin() (driver.Tx, error) { return nil, errors.New("stub: no transactions") }

func (c *stubConn) Ping(context.Context) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.s.pings++
	return c.s.pingErr[c.id]
}

func (c *stubConn) ResetSession(context.Context) error {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.s.resets++
	if c.s.resetBad[c.id] {
		return driver.ErrBadConn
	}
	return nil
}

func (c *stubConn) IsValid() bool { return true }

func (c *stubConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *stubConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.s.mu.Lock()
	c.s.execs = append(c.s.execs, query)
	c.s.mu.Unlock()
	return driver.RowsAffected(0), ctx.Err()
}

func (c *stubConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.s.mu.Lock()
	c.s.queries++
	c.s.lastSQL = query
	c.s.active++
	if c.s.active > c.s.peak {
		c.s.peak = c.s.active
	}
	err := error(nil)
	for key, match := range c.s.errFor {
		if strings.Contains(query, key) {
			err = match
			break
		}
	}
	hang, delay := c.s.hang, c.s.delay
	cols, data := c.s.columns, c.s.data
	c.s.mu.Unlock()
	defer func() {
		c.s.mu.Lock()
		c.s.active--
		c.s.mu.Unlock()
	}()
	if err != nil {
		return nil, err
	}
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &stubRows{columns: cols, data: data}, nil
}

type stubRows struct {
	columns []string
	data    [][]driver.Value
	next    int
}

func (r *stubRows) Columns() []string { return r.columns }

func (r *stubRows) Close() error { return nil }

func (r *stubRows) Next(dest []driver.Value) error {
	if r.next >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.next])
	r.next++
	return nil
}

type stubDialect struct {
	s *stubState
}

func (d *stubDialect) pingFirst() bool {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.pingFirst
}

func (d *stubDialect) ping(ctx context.Context, c *sql.Conn) (int64, error) {
	err := c.PingContext(ctx)
	return stubServerID(c), err
}

func (d *stubDialect) abort(ctx context.Context, serverConnectionID int64) error {
	d.s.mu.Lock()
	d.s.aborts = append(d.s.aborts, serverConnectionID)
	d.s.mu.Unlock()
	return ctx.Err()
}

func stubServerID(c *sql.Conn) int64 {
	id := int64(0)
	c.Raw(func(driverConn any) error {
		id = int64(driverConn.(*stubConn).id + 9000)
		return nil
	})
	return id
}

func (d *stubDialect) prepare(ctx context.Context, c *sql.Conn, budget, remaining time.Duration, _ string) (context.Context, func(), error) {
	d.s.mu.Lock()
	d.s.prepared = append(d.s.prepared, budget)
	d.s.mu.Unlock()
	return ctx, func() {}, nil
}

const stubINI = `[ck-one]
type = clickhouse
host = db.example
user = reader
password = stub-password-1
database = default

[db-two]
type = mysql
host = db.example
user = reader
password = stub-password-2

[web]
type = http
host = db.example
`

func newStubEngine(t *testing.T, ini string, opts Options) (*Engine, *stubState, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.ini")
	if err := os.WriteFile(path, []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newStubState()
	e := New(path, opts)
	e.open = func(tg target, o *Options) (dialect, *sql.DB, error) {
		db := sql.OpenDB(stubConnector{s})
		db.SetMaxOpenConns(tg.maxPool)
		db.SetMaxIdleConns(tg.pool)
		db.SetConnMaxIdleTime(o.IdleLineLifetime)
		return &stubDialect{s: s}, db, nil
	}
	t.Cleanup(e.Close)
	return e, s, path
}

func fastOptions() Options {
	return Options{
		DefaultTimeout:   400 * time.Millisecond,
		MaxTimeout:       2 * time.Second,
		PingTimeout:      100 * time.Millisecond,
		IdleLineLifetime: time.Minute,
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func bumpMtime(t *testing.T, path string) {
	t.Helper()
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}
