package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-sql-driver/mysql"

	"github.com/yyx462/sql-buddy/go/internal/security"
)

type Kind string

const (
	KindUnknownConnection Kind = "unknown_connection"
	KindUnsupportedType   Kind = "unsupported_type"
	KindConfig            Kind = "config"
	KindBlocked           Kind = "blocked"
	KindPoolBusy          Kind = "pool_busy"
	KindTimeout           Kind = "timeout"
	KindCancelled         Kind = "cancelled"
	KindTransport         Kind = "transport"
	KindAuth              Kind = "auth"
	KindMissingTable      Kind = "missing_table"
	KindUnknownColumn     Kind = "unknown_column"
	KindSyntax            Kind = "syntax"
	KindServerBusy        Kind = "server_busy"
	KindQuery             Kind = "query"
)

type Stage string

const (
	StageConnect   Stage = "connect"
	StagePing      Stage = "ping"
	StageStatement Stage = "statement"
)

const clickHouseMemoryLimitCode = 241

type Error struct {
	Kind       Kind
	Stage      Stage
	Connection string
	Address    string
	Message    string
	Hint       string
	Code       int
	MaxPool    int
	InUse      int
	Budget     time.Duration
	// note completes the hint with how to reach the Connection; failure sets
	// it, since only it knows the tunnel's state at that moment.
	note string
	err  error
}

func (e *Error) Error() string {
	if e.Connection == "" {
		return e.Message
	}
	return e.Connection + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.err }

type attemptError struct {
	stage Stage
	err   error
}

func (a *attemptError) Error() string { return a.err.Error() }

func (a *attemptError) Unwrap() error { return a.err }

func (e *Engine) failure(ctx context.Context, t *target, stage Stage, err error, budget time.Duration, inUse, maxOpen int) *Error {
	kind, code, memory := classify(err)
	switch {
	case isServerError(err):
	case errors.Is(ctx.Err(), context.Canceled):
		kind = KindCancelled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		kind = KindTimeout
	case errors.Is(err, context.Canceled):
		kind = KindCancelled
	}
	if kind == KindTimeout && stage == StageConnect && maxOpen > 0 && inUse >= maxOpen {
		kind = KindPoolBusy
	}
	out := &Error{
		Kind:       kind,
		Stage:      stage,
		Connection: t.name,
		Code:       code,
		MaxPool:    maxOpen,
		InUse:      inUse,
		Budget:     budget,
		err:        err,
	}
	if t.port > 0 {
		out.Address = t.addr()
	}
	if memory {
		out.Code = clickHouseMemoryLimitCode
	}
	out.Message = e.redact.clean(failureMessage(kind, stage, err, e.waited(kind, stage, ctx, budget), maxOpen))
	if kind == KindTransport && stage == StageConnect && t.port > 0 {
		out.Message = "nothing answers at " + t.addr()
	}
	if stage != StageStatement && (kind == KindTimeout || kind == KindTransport) {
		out.note = e.tunnelNote(ctx, t, kind)
	}
	out.Hint = hintFor(out, t)
	return out
}

func (e *Engine) waited(kind Kind, stage Stage, ctx context.Context, budget time.Duration) time.Duration {
	if kind == KindTimeout && stage == StageConnect && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return e.opts.DialTimeout
	}
	return budget
}

func (e *Engine) newFailure(t *target, kind Kind, message, hint string) *Error {
	out := &Error{Kind: kind, Stage: StageConnect, Connection: t.name, Message: e.redact.clean(message)}
	if t.port > 0 {
		out.Address = t.addr()
	}
	out.Hint = hint
	if out.Hint == "" {
		out.Hint = hintFor(out, t)
	}
	return out
}

func failureMessage(kind Kind, stage Stage, err error, budget time.Duration, maxOpen int) string {
	switch kind {
	case KindTimeout:
		if stage == StageStatement {
			return "statement stopped after " + secondsString(budget) + " s"
		}
		return "no answer within " + secondsString(budget) + " s while connecting"
	case KindPoolBusy:
		return "all " + strconv.Itoa(maxOpen) + " connections are in use; gave up after " + secondsString(budget) + " s"
	case KindCancelled:
		return "cancelled by the caller"
	}
	return cleanMessage(err)
}

func cleanMessage(err error) string {
	var blocked *security.WriteKeywordError
	if errors.As(err, &blocked) {
		return "Write operation blocked by sql-buddy's read-only guard. Only READ queries are allowed."
	}
	var notRead *security.ReadOnlyKeywordError
	if errors.As(err, &notRead) {
		return "Query must start with SELECT, SHOW, DESCRIBE, DESC, EXPLAIN, USE, WITH, or EXISTS; sql-buddy is read-only."
	}
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		return cutStackTrace(my.Message)
	}
	var ch *clickhouse.Exception
	if errors.As(err, &ch) {
		return cutStackTrace(strings.TrimPrefix(ch.Message, "DB::Exception: "))
	}
	return cutStackTrace(err.Error())
}

func cutStackTrace(message string) string {
	if i := strings.Index(message, "Stack trace:"); i >= 0 {
		message = message[:i]
	}
	return strings.TrimSpace(message)
}

func secondsString(d time.Duration) string {
	if d >= 10*time.Second {
		return strconv.FormatInt(int64(d/time.Second), 10)
	}
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
}

func classify(err error) (Kind, int, bool) {
	var blocked *security.WriteKeywordError
	var notRead *security.ReadOnlyKeywordError
	if errors.As(err, &blocked) || errors.As(err, &notRead) {
		return KindBlocked, 0, false
	}
	var my *mysql.MySQLError
	if errors.As(err, &my) {
		return mysqlKind(my.Number), int(my.Number), false
	}
	var ch *clickhouse.Exception
	if errors.As(err, &ch) {
		kind, known := clickHouseKind(ch.Code)
		if known {
			return kind, int(ch.Code), false
		}
		return messageKind(cutStackTrace(ch.Message)), int(ch.Code), false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return KindTimeout, 0, false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return KindTransport, 0, false
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return KindTransport, 0, false
	}
	kind := messageKind(err.Error())
	return kind, 0, false
}

func isServerError(err error) bool {
	var my *mysql.MySQLError
	var ch *clickhouse.Exception
	return errors.As(err, &my) || errors.As(err, &ch)
}

func mysqlKind(number uint16) Kind {
	switch number {
	case 1044, 1045, 1142, 1698:
		return KindAuth
	case 1064, 1149, 1235, 1305:
		return KindSyntax
	case 1054:
		return KindUnknownColumn
	case 1049, 1146:
		return KindMissingTable
	case 1205, 1317, 3024:
		return KindTimeout
	case 1040, 1203:
		return KindServerBusy
	case 2002, 2003, 2006, 2013:
		return KindTransport
	}
	return KindQuery
}

func clickHouseKind(code int32) (Kind, bool) {
	switch code {
	case 47:
		return KindUnknownColumn, true
	case 60, 81:
		return KindMissingTable, true
	case 62:
		return KindSyntax, true
	case 159, 160:
		return KindTimeout, true
	case 394:
		return KindCancelled, true
	case 497, 516:
		return KindAuth, true
	case clickHouseMemoryLimitCode:
		return KindQuery, true
	}
	return KindQuery, false
}

func messageKind(message string) Kind {
	m := strings.ToLower(message)
	switch {
	case containsAny(m, "authentication failed", "access denied", "incorrect password", "invalid password",
		"password is incorrect", "unknown user", "command denied to user"):
		return KindAuth
	case containsAny(m, "too many simultaneous queries", "too many connections", "max_user_connections",
		"too many queries"):
		return KindServerBusy
	case containsAny(m, "was cancelled", "was canceled"):
		return KindCancelled
	case containsAny(m, "timeout exceeded", "maximum statement execution time exceeded", "query execution was interrupted",
		"lock wait timeout", "i/o timeout", "read timed out", "deadline exceeded"):
		return KindTimeout
	case containsAny(m, "unknown table", "no such table", "missing table", "unknown database") ||
		containsAny(m, "doesn't exist", "does not exist") && containsAny(m, "table", "database"):
		return KindMissingTable
	case containsAny(m, "missing columns", "unknown column", "unknown identifier", "no such column", "bad field"):
		return KindUnknownColumn
	case containsAny(m, "syntax error", "error in your sql syntax", "multi-statements are not allowed",
		"unknown function", "unexpected token", "does not exist", "doesn't exist"):
		return KindSyntax
	case containsAny(m, "memory limit"):
		return KindQuery
	case containsAny(m, "connection refused", "no such host", "no route to host", "network is unreachable",
		"connection reset", "broken pipe", "unexpected eof", "io.eof", "invalid connection",
		"server has gone away", "lost connection", "connection was closed", "connection is closed",
		"bad connection", "bad idle connection"):
		return KindTransport
	}
	return KindQuery
}

func containsAny(text string, parts ...string) bool {
	for _, p := range parts {
		if strings.Contains(text, p) {
			return true
		}
	}
	return false
}

func hintFor(e *Error, t *target) string {
	switch e.Kind {
	case KindUnknownConnection:
		return "Unknown connection '" + e.Connection + "'. Call list_connections_tool to list valid names."
	case KindUnsupportedType:
		return "Only clickhouse and mysql connections can be queried."
	case KindConfig:
		return "Fix the [" + t.section + "] section in db.ini."
	case KindBlocked:
		return "Write operations are blocked by design: sql-buddy is read-only."
	case KindPoolBusy:
		return "Retry in a moment, or raise max_pool in db.ini (now " + strconv.Itoa(e.MaxPool) + ")."
	case KindTimeout:
		if e.Stage == StageStatement {
			return "The database stopped the statement. Narrow it (a filter on the partition key, fewer columns, a LIMIT)" +
				" or pass a larger timeout_s (at most 900)."
		}
		return "No answer while connecting." + e.note
	case KindCancelled:
		return "The call was cancelled and its connection was closed."
	case KindTransport:
		if e.Stage == StageStatement {
			return "The connection dropped while the statement ran; the database may still be running it. Retry once."
		}
		return "Cannot reach " + e.Address + "." + e.note
	case KindAuth:
		return "Database login failed; ask the user to check user/password in db.ini."
	case KindMissingTable:
		return "Table not found. Call find_table to locate it across all connections."
	case KindUnknownColumn:
		return "Call get_table_definition for the table's columns."
	case KindSyntax:
		return "Check the dialect: this connection speaks " + t.kind + "."
	case KindServerBusy:
		return "The database itself is at its limit; retry in a moment."
	case KindQuery:
		if e.Code == clickHouseMemoryLimitCode {
			return "Memory limit exceeded; narrow the statement (fewer columns, a date filter, a LIMIT)."
		}
	}
	return ""
}
