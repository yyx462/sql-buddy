package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/yyx462/sql-buddy/go/internal/config"
)

const (
	mysqlUnknownSystemVariable = 1193
	mysqlMaxAllowedPacket      = 64 << 20
)

type mysqlDialect struct {
	db            *sql.DB
	session       *mysqlSession
	defaultBudget time.Duration
}

func (d *mysqlDialect) pingFirst() bool { return true }

func (d *mysqlDialect) ping(ctx context.Context, c *sql.Conn) (int64, error) {
	var id int64
	err := c.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id)
	return id, err
}

func (d *mysqlDialect) abort(ctx context.Context, serverConnectionID int64) error {
	c, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.ExecContext(ctx, "KILL QUERY "+strconv.FormatInt(serverConnectionID, 10))
	return err
}

func (d *mysqlDialect) prepare(ctx context.Context, c *sql.Conn, budget, remaining time.Duration, _ string) (context.Context, func(), error) {
	if budget == d.defaultBudget || !d.session.maxExecution.Load() {
		return ctx, func() {}, nil
	}
	if _, err := c.ExecContext(ctx, maxExecutionStatement(remaining)); err != nil {
		return ctx, func() {}, err
	}
	return ctx, func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), sessionResetTimeout)
		defer cancel()
		c.ExecContext(resetCtx, maxExecutionStatement(d.defaultBudget))
	}, nil
}

func maxExecutionStatement(budget time.Duration) string {
	ms := max(int64(1), budget.Milliseconds())
	return "SET SESSION max_execution_time = " + strconv.FormatInt(ms, 10)
}

type mysqlSession struct {
	driver.Connector
	defaultBudget time.Duration
	readOnlyMode  atomic.Bool
	maxExecution  atomic.Bool
}

func (s *mysqlSession) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := s.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		return conn, nil
	}
	if err := s.apply(ctx, exec, "SET SESSION transaction_read_only = ON", &s.readOnlyMode); err != nil {
		conn.Close()
		return nil, err
	}
	if err := s.apply(ctx, exec, maxExecutionStatement(s.defaultBudget), &s.maxExecution); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (s *mysqlSession) apply(ctx context.Context, exec driver.ExecerContext, statement string, supported *atomic.Bool) error {
	if !supported.Load() {
		return nil
	}
	_, err := exec.ExecContext(ctx, statement, nil)
	var my *mysql.MySQLError
	if err != nil && errors.As(err, &my) && my.Number == mysqlUnknownSystemVariable {
		supported.Store(false)
		return nil
	}
	return err
}

func newMySQLSession(base driver.Connector, defaultBudget time.Duration) *mysqlSession {
	s := &mysqlSession{Connector: base, defaultBudget: defaultBudget}
	s.readOnlyMode.Store(true)
	s.maxExecution.Store(true)
	return s
}

func openMySQL(t target, o *Options) (dialect, *sql.DB, error) {
	if t.kind != config.TypeMySQL {
		return nil, nil, fmt.Errorf("not a mysql connection: %q", t.kind)
	}
	cfg := mysql.NewConfig()
	cfg.User = t.user
	cfg.Passwd = t.password
	cfg.Net = "tcp"
	cfg.Addr = t.addr()
	cfg.DBName = t.database
	cfg.ParseTime = true
	cfg.MultiStatements = false
	cfg.Timeout = o.DialTimeout
	cfg.ReadTimeout = o.MaxTimeout + 5*time.Second
	cfg.WriteTimeout = o.MaxTimeout + 5*time.Second
	cfg.MaxAllowedPacket = mysqlMaxAllowedPacket
	cfg.Logger = log.New(io.Discard, "", 0)
	base, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, err
	}
	session := newMySQLSession(base, o.DefaultTimeout)
	db := sql.OpenDB(&deadlineConnector{Connector: session, helloTimeout: o.DialTimeout})
	db.SetMaxOpenConns(t.maxPool)
	db.SetMaxIdleConns(t.pool)
	db.SetConnMaxIdleTime(o.IdleLineLifetime)
	return &mysqlDialect{db: db, session: session, defaultBudget: o.DefaultTimeout}, db, nil
}
