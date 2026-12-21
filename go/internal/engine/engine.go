package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/security"
)

const (
	DefaultTimeout      = 60 * time.Second
	MaxTimeout          = 900 * time.Second
	PingTimeout         = 3 * time.Second
	DefaultPool         = 8
	DefaultMaxPool      = 32
	IdleLineLifetime    = 5 * time.Minute
	DialTimeout         = 10 * time.Second
	MaxRows             = 100_000
	MaxBytes            = 64 << 20
	sessionResetTimeout = 2 * time.Second
)

var ClientVersion = "dev"

type Options struct {
	DefaultTimeout   time.Duration
	MaxTimeout       time.Duration
	PingTimeout      time.Duration
	DefaultPool      int
	DefaultMaxPool   int
	IdleLineLifetime time.Duration
	DialTimeout      time.Duration
	// PortOpen tells whether a tunnel's local port accepts a connection; it
	// is how a failure's hint tells a tunnel that is up from one that is down.
	// Tests replace it, so no hint depends on what runs on the machine.
	PortOpen func(addr string) bool
	MaxRows  int
	MaxBytes int
	Logger   *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.DefaultTimeout <= 0 {
		o.DefaultTimeout = DefaultTimeout
	}
	if o.MaxTimeout <= 0 {
		o.MaxTimeout = MaxTimeout
	}
	if o.MaxTimeout < o.DefaultTimeout {
		o.MaxTimeout = o.DefaultTimeout
	}
	if o.PingTimeout <= 0 {
		o.PingTimeout = PingTimeout
	}
	if o.DefaultPool <= 0 {
		o.DefaultPool = DefaultPool
	}
	if o.DefaultMaxPool <= 0 {
		o.DefaultMaxPool = DefaultMaxPool
	}
	if o.DefaultMaxPool < o.DefaultPool {
		o.DefaultMaxPool = o.DefaultPool
	}
	if o.IdleLineLifetime <= 0 {
		o.IdleLineLifetime = IdleLineLifetime
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = DialTimeout
	}
	if o.MaxRows <= 0 {
		o.MaxRows = MaxRows
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = MaxBytes
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.PortOpen == nil {
		o.PortOpen = localPortOpen
	}
	return o
}

type Result struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	ElapsedMS float64  `json:"elapsed_ms"`
	Truncated bool     `json:"truncated,omitempty"`
}

type dialect interface {
	pingFirst() bool
	ping(ctx context.Context, c *sql.Conn) (serverConnectionID int64, err error)
	prepare(ctx context.Context, c *sql.Conn, budget, remaining time.Duration, statement string) (context.Context, func(), error)
	abort(ctx context.Context, serverConnectionID int64) error
}

type pool struct {
	t  target
	d  dialect
	db *sql.DB
}

func (p *pool) inUse() (int, int) {
	stats := p.db.Stats()
	return stats.InUse, stats.MaxOpenConnections
}

func (p *pool) close() {
	p.db.Close()
}

type opener func(t target, o *Options) (dialect, *sql.DB, error)

type Engine struct {
	cfgPath string
	opts    Options
	log     *slog.Logger
	redact  secrets

	mu    sync.Mutex
	cfg   *config.File
	cfgAt time.Time
	pools map[string]*pool

	open opener
}

func New(cfgPath string, opts Options) *Engine {
	if cfgPath == "" {
		cfgPath = config.Path()
	}
	o := opts.withDefaults()
	return &Engine{
		cfgPath: cfgPath,
		opts:    o,
		log:     o.Logger,
		pools:   map[string]*pool{},
		open:    openDialect,
	}
}

func (e *Engine) Options() Options { return e.opts }

func (e *Engine) Sanitize(text string) string { return e.redact.clean(text) }

func (e *Engine) Budget(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return e.opts.DefaultTimeout
	}
	return min(timeout, e.opts.MaxTimeout)
}

func (e *Engine) File() (*config.File, error) {
	cfg, err := e.file()
	if err != nil {
		return nil, e.newFailure(&target{}, KindConfig, err.Error(), "Create db.ini at "+e.cfgPath)
	}
	return cfg, nil
}

func (e *Engine) Query(ctx context.Context, connection, statement string, timeout time.Duration) (*Result, error) {
	budget := e.Budget(timeout)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if _, err := security.CheckQuery(statement); err != nil {
		return nil, e.failure(ctx, &target{name: connection}, StageStatement, err, budget, 0, 0)
	}
	p, err := e.poolFor(connection)
	if err != nil {
		return nil, err
	}
	res, err := e.onLine(ctx, p, budget, statement)
	if err != nil && e.reopenAfterTunnel(ctx, p, err) {
		if reopened, reopenErr := e.poolFor(connection); reopenErr == nil {
			p = reopened
			res, err = e.onLine(ctx, p, budget, statement)
		}
	}
	if err != nil {
		stage, cause := StageStatement, err
		var attempt *attemptError
		if errors.As(err, &attempt) {
			stage, cause = attempt.stage, attempt.err
		}
		inUse, maxOpen := p.inUse()
		return nil, e.failure(ctx, &p.t, stage, cause, budget, inUse, maxOpen)
	}
	return res, nil
}

// Ping is the health check: one `SELECT 1` under its own budget. When that
// statement runs out of time, the hint must not repeat a query's advice, since
// there is nothing to narrow in `SELECT 1`.
func (e *Engine) Ping(ctx context.Context, connection string, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	_, err := e.Query(ctx, connection, "SELECT 1", timeout)
	var fail *Error
	if errors.As(err, &fail) && fail.Kind == KindTimeout && fail.Stage == StageStatement {
		check := *fail
		check.Hint = "The database took the connection but was slow on SELECT 1: the link is slow or the database is busy. Retry, or pass a larger timeout_s."
		return time.Since(start), &check
	}
	return time.Since(start), err
}

func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for name, p := range e.pools {
		p.close()
		delete(e.pools, name)
	}
}

func (e *Engine) file() (*config.File, error) {
	info, statErr := os.Stat(e.cfgPath)
	e.mu.Lock()
	defer e.mu.Unlock()
	if statErr == nil && e.cfg != nil && e.cfgAt.Equal(info.ModTime()) {
		return e.cfg, nil
	}
	cfg, err := config.LoadFile(e.cfgPath)
	if err != nil {
		if e.cfg != nil {
			e.log.Warn("db.ini is unreadable; keeping the last good copy", "path", e.cfgPath, "error", e.redact.clean(err.Error()))
			return e.cfg, nil
		}
		return nil, err
	}
	e.cfg, e.cfgAt = cfg, info.ModTime()
	return cfg, nil
}

func (e *Engine) poolFor(connection string) (*pool, error) {
	cfg, err := e.file()
	if err != nil {
		return nil, e.newFailure(&target{name: connection}, KindConfig, err.Error(), "Create db.ini at "+e.cfgPath)
	}
	t, ignored, err := e.resolve(cfg, connection)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.pools[t.section]; ok && p.t == t {
		return p, nil
	}
	if old, ok := e.pools[t.section]; ok {
		delete(e.pools, t.section)
		go old.close()
	}
	d, db, err := e.open(t, &e.opts)
	if err != nil {
		return nil, e.newFailure(&t, KindConfig, err.Error(), "")
	}
	if len(ignored) > 0 {
		e.log.Debug("db.ini keys the engine does not read", "section", t.section, "keys", strings.Join(ignored, ","))
	}
	p := &pool{t: t, d: d, db: db}
	e.pools[t.section] = p
	return p, nil
}

func (e *Engine) onLine(ctx context.Context, p *pool, budget time.Duration, statement string) (*Result, error) {
	c, err := p.db.Conn(ctx)
	if err != nil {
		return nil, &attemptError{StageConnect, err}
	}
	res, _, err := e.runOnce(ctx, c, p, budget, statement)
	if err != nil && failedAtPing(err) {
		discardLine(c)
	}
	if err == nil || ctx.Err() != nil || !swapsLine(err) {
		c.Close()
		return res, err
	}
	c.Close()
	c, err = p.db.Conn(ctx)
	if err != nil {
		return nil, &attemptError{StageConnect, err}
	}
	res, _, err = e.runOnce(ctx, c, p, budget, statement)
	c.Close()
	return res, err
}

func (e *Engine) stopOnServer(p *pool, serverConnectionID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionResetTimeout)
	defer cancel()
	if err := p.d.abort(ctx, serverConnectionID); err != nil {
		e.log.Warn("could not stop the statement on the database", "connection", p.t.name, "error", e.redact.clean(err.Error()))
	}
}

const (
	tunnelTool      = "db-tunnel"
	tunnelUpTimeout = 45 * time.Second
)

func (e *Engine) reopenAfterTunnel(ctx context.Context, p *pool, err error) bool {
	var attempt *attemptError
	if !errors.As(err, &attempt) || attempt.stage != StageConnect {
		return false
	}
	if kind, _, _ := classify(attempt.err); kind != KindTransport || !p.t.autoUp || p.t.tunnel != tunnelOwnedByDBTunnel {
		return false
	}
	if !e.bringUp(ctx, &p.t) {
		return false
	}
	e.mu.Lock()
	if e.pools[p.t.section] == p {
		delete(e.pools, p.t.section)
	}
	e.mu.Unlock()
	go p.close()
	return true
}

func (e *Engine) bringUp(ctx context.Context, t *target) bool {
	tool, err := exec.LookPath(tunnelTool)
	if err != nil {
		e.log.Warn("tunnel_auto_up is set but db-tunnel is not on PATH", "connection", t.name)
		return false
	}
	runCtx, cancel := context.WithTimeout(ctx, tunnelUpTimeout)
	defer cancel()
	out, err := exec.CommandContext(runCtx, tool, "up", t.section).CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			e.log.Info("db-tunnel up "+t.section, "report", e.redact.clean(line))
		}
	}
	return err == nil
}

func failedAtPing(err error) bool {
	var attempt *attemptError
	return errors.As(err, &attempt) && attempt.stage == StagePing
}

func swapsLine(err error) bool {
	var attempt *attemptError
	if !errors.As(err, &attempt) {
		return false
	}
	if attempt.stage == StagePing {
		return true
	}
	return errors.Is(attempt.err, driver.ErrBadConn)
}

func (e *Engine) runOnce(ctx context.Context, c *sql.Conn, p *pool, budget time.Duration, statement string) (*Result, int64, error) {
	serverConnectionID := int64(0)
	if p.d.pingFirst() {
		pingCtx, cancel := context.WithTimeout(ctx, e.opts.PingTimeout)
		var err error
		serverConnectionID, err = p.d.ping(pingCtx, c)
		cancel()
		if err != nil {
			return nil, 0, &attemptError{StagePing, err}
		}
	}
	queryCtx, cleanup, err := p.d.prepare(ctx, c, budget, time.Until(e.deadlineOf(ctx)), statement)
	defer cleanup()
	if err != nil {
		return nil, serverConnectionID, &attemptError{StageStatement, err}
	}
	res, err := e.readAll(c, queryCtx, statement)
	if err != nil && ctx.Err() != nil && serverConnectionID != 0 {
		e.stopOnServer(p, serverConnectionID)
	}
	if err == nil && changesSessionState(statement) {
		discardLine(c)
	}
	return res, serverConnectionID, err
}

func (e *Engine) deadlineOf(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(e.opts.DefaultTimeout)
}

func discardLine(c *sql.Conn) {
	c.Raw(func(driverConn any) error { return driver.ErrBadConn })
}

func changesSessionState(statement string) bool {
	trimmed := strings.TrimSpace(statement)
	if len(trimmed) >= len("USE") && strings.EqualFold(trimmed[:len("USE")], "USE") &&
		(len(trimmed) == len("USE") || isSpaceByte(trimmed[len("USE")])) {
		return true
	}
	return hasUnquotedAt(statement)
}

func isSpaceByte(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func hasUnquotedAt(statement string) bool {
	var quote byte
	for i := 0; i < len(statement); i++ {
		ch := statement[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"' || ch == '`':
			quote = ch
		case ch == '@':
			return true
		}
	}
	return false
}

func (e *Engine) readAll(c *sql.Conn, ctx context.Context, statement string) (*Result, error) {
	start := time.Now()
	rows, err := c.QueryContext(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	types, _ := rows.ColumnTypes()
	decimalCols := make([]bool, len(cols))
	for i, ct := range types {
		if ct != nil {
			decimalCols[i] = isDecimalTypeName(ct.DatabaseTypeName())
		}
	}
	res := &Result{Columns: cols}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	size := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]any, len(cols))
		for i := range vals {
			v := jsonValue(vals[i])
			if decimalCols[i] {
				v = decimalColumnValue(v)
			}
			row[i] = v
			size += valueSize(v)
		}
		res.Rows = append(res.Rows, row)
		if len(res.Rows) >= e.opts.MaxRows || size >= e.opts.MaxBytes {
			res.Truncated = rows.Next()
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.RowCount = len(res.Rows)
	res.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000
	return res, nil
}

func openDialect(t target, o *Options) (dialect, *sql.DB, error) {
	switch t.kind {
	case config.TypeClickHouse:
		return openClickHouse(t, o)
	case config.TypeMySQL:
		return openMySQL(t, o)
	}
	return nil, nil, fmt.Errorf("unsupported connection type %q", t.kind)
}

type deadlineConnector struct {
	driver.Connector
	helloTimeout time.Duration
}

type connectOutcome struct {
	conn driver.Conn
	err  error
}

func (c deadlineConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.helloTimeout)
	defer cancel()
	done := make(chan connectOutcome, 1)
	go func() {
		conn, err := c.Connector.Connect(ctx)
		done <- connectOutcome{conn: conn, err: err}
	}()
	select {
	case out := <-done:
		return out.conn, out.err
	case <-ctx.Done():
		go func() {
			out := <-done
			if out.conn != nil {
				out.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}
