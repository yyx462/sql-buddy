package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/security"
)

const (
	DefaultLimit    = 10
	MaxLimit        = 2000
	MaxTableNames   = 2000
	CacheTTL        = 3 * 24 * time.Hour
	MetadataTimeout = 15 * time.Second
	FindTimeout     = 5 * time.Second
	// PingTimeout is what a health check may take (check_connection,
	// doctor --connect). Measured 2026-12-21 on a slow tunnel: a cold MySQL
	// handshake took 0.7–7.7 s, so the earlier 5 s called a live database down.
	PingTimeout          = 15 * time.Second
	MaxPingTimeout       = 60 * time.Second
	LogRetentionDays     = 30
	DefaultConnectionEnv = "SQL_BUDDY_DEFAULT_CONNECTION"
	FallbackDefaultName  = "ck"
	HistoryEnvOverride   = "DB_QUERY_HISTORY_DIR"
	StatusOK             = "ok"
	StatusError          = "error"
	KindBlocked          = "blocked"
)

var limitNumber = regexp.MustCompile(`(?i)LIMIT\s+(\d+)`)

type DB interface {
	Query(ctx context.Context, connection, statement string, timeout time.Duration) (*engine.Result, error)
	Ping(ctx context.Context, connection string, timeout time.Duration) (time.Duration, error)
	File() (*config.File, error)
	Sanitize(text string) string
}

type Server struct {
	db       DB
	dir      string
	log      *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
	prunedOn string
}

func DefaultDir() string {
	if root := os.Getenv(HistoryEnvOverride); root != "" {
		return filepath.Join(root, "v2")
	}
	if cache, err := os.UserCacheDir(); err == nil {
		return filepath.Join(cache, "sql-buddy", "v2")
	}
	return filepath.Join(os.TempDir(), "sql-buddy", "v2")
}

func New(db DB, dir string, logger *slog.Logger) *Server {
	if dir == "" {
		dir = DefaultDir()
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(discardWriter{}, nil))
	}
	return &Server{db: db, dir: dir, log: logger, now: time.Now}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func (s *Server) DefaultConnection() string {
	if name := os.Getenv(DefaultConnectionEnv); name != "" {
		return name
	}
	return FallbackDefaultName
}

func (s *Server) name(connection string) string {
	connection = strings.TrimSpace(connection)
	if connection == "" {
		connection = s.DefaultConnection()
	}
	return strings.ReplaceAll(connection, "_", "-")
}

func DurationOf(seconds float64) time.Duration {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// pingBudget is what a health check may take: PingTimeout, or the caller's
// timeout_s when it is set, and never more than MaxPingTimeout.
func pingBudget(seconds float64) time.Duration {
	if d := DurationOf(seconds); d > 0 {
		return min(d, MaxPingTimeout)
	}
	return PingTimeout
}

func applyLimit(sql string) (string, int) {
	trimmed := strings.ToUpper(strings.TrimSpace(sql))
	if !strings.HasPrefix(trimmed, "SELECT") && !strings.HasPrefix(trimmed, "WITH") {
		return sql, 0
	}
	if !strings.Contains(trimmed, "LIMIT") {
		body := strings.TrimRight(sql, " \t\r\n;")
		if at := engine.SettingsClauseAt(body); at >= 0 {
			return strings.TrimRight(body[:at], " \t\r\n") + " LIMIT " + strconv.Itoa(DefaultLimit) + " " + body[at:], DefaultLimit
		}
		return body + " LIMIT " + strconv.Itoa(DefaultLimit), DefaultLimit
	}
	match := limitNumber.FindStringSubmatch(sql)
	if match == nil {
		return sql, 0
	}
	if n, _ := strconv.Atoi(match[1]); n <= MaxLimit {
		return sql, 0
	}
	digits := strings.IndexAny(match[0], "0123456789")
	return strings.Replace(sql, match[0], match[0][:digits]+strconv.Itoa(MaxLimit), 1), 0
}

func (s *Server) Query(ctx context.Context, sql, connection string, timeoutSeconds float64) string {
	connection = s.name(connection)
	start := s.now()
	statement, autoLimit := applyLimit(sql)
	res, err := s.db.Query(ctx, connection, statement, DurationOf(timeoutSeconds))
	if err != nil {
		return s.failure("query", connection, start, statement, err)
	}
	return s.ok("query", connection, start, statement, res, struct {
		engine.Result
		AutoLimit int `json:"auto_limit,omitempty"`
	}{Result: *res, AutoLimit: autoLimit})
}

// CheckConnection is the health check. timeoutSeconds is the caller's
// timeout_s: zero means the default, and no check waits longer than
// MaxPingTimeout.
func (s *Server) CheckConnection(ctx context.Context, connection string, timeoutSeconds float64) string {
	connection = s.name(connection)
	start := s.now()
	latency, err := s.db.Ping(ctx, connection, pingBudget(timeoutSeconds))
	if err != nil {
		body := s.failureBody(connection, start, err)
		body.Status = StatusError
		return s.finish("check_connection", body, "")
	}
	return s.ok("check_connection", connection, start, "", nil, struct {
		Connection string  `json:"connection"`
		Status     string  `json:"status"`
		LatencyMS  float64 `json:"latency_ms"`
	}{connection, StatusOK, float64(latency.Microseconds()) / 1000})
}

func (s *Server) Explain(ctx context.Context, sql, connection string, timeoutSeconds float64) string {
	connection = s.name(connection)
	start := s.now()
	if _, err := security.CheckQuery(sql); err != nil {
		return s.failure("explain", connection, start, sql, err)
	}
	statement := "EXPLAIN " + strings.TrimRight(strings.TrimSpace(sql), ";")
	res, err := s.db.Query(ctx, connection, statement, DurationOf(timeoutSeconds))
	if err != nil {
		return s.failure("explain", connection, start, statement, err)
	}
	kind, _, err := s.kindOf(connection)
	if err != nil {
		return s.failure("explain", connection, start, statement, err)
	}
	var payload any
	if kind == config.TypeClickHouse {
		lines := make([]string, 0, len(res.Rows))
		for _, row := range res.Rows {
			lines = append(lines, text(row[0]))
		}
		payload = planBody{Dialect: config.TypeClickHouse, Plan: strings.Join(lines, "\n"), PlanLines: lines}
	} else {
		payload = mysqlPlanBody{Dialect: config.TypeMySQL, Columns: res.Columns, Rows: res.Rows}
	}
	return s.ok("explain", connection, start, statement, res, payload)
}

type planBody struct {
	Dialect   string   `json:"dialect"`
	Plan      string   `json:"plan"`
	PlanLines []string `json:"plan_lines"`
}

type mysqlPlanBody struct {
	Dialect string   `json:"dialect"`
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

func (s *Server) ListConnections(ctx context.Context) string {
	start := s.now()
	cfg, err := s.db.File()
	if err != nil {
		return s.failure("list_connections_tool", "", start, "", err)
	}
	connections := []connectionEntry{}
	for _, section := range cfg.Sections() {
		if config.IsBastionBlock(section) {
			continue
		}
		kind, _ := cfg.ConnectionType(section)
		connections = append(connections, connectionEntry{Name: section, Type: kind})
	}
	return s.ok("list_connections_tool", "", start, "", nil, connectionsBody{Connections: connections, Count: len(connections)})
}

type connectionEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type connectionsBody struct {
	Connections []connectionEntry `json:"connections"`
	Count       int               `json:"count"`
}

type failureBody struct {
	Error      string  `json:"error"`
	Connection string  `json:"connection,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	Hint       string  `json:"hint,omitempty"`
	Status     string  `json:"status,omitempty"`
	ElapsedMS  float64 `json:"elapsed_ms"`
}

func (s *Server) failureBody(connection string, start time.Time, err error) failureBody {
	body := failureBody{Connection: connection, ElapsedMS: msSince(start, s.now())}
	var fail *engine.Error
	var blocked *security.WriteKeywordError
	var notRead *security.ReadOnlyKeywordError
	switch {
	case errors.As(err, &fail):
		body.Kind, body.Error, body.Hint = string(fail.Kind), fail.Message, fail.Hint
	case errors.As(err, &blocked):
		body.Kind, body.Error, body.Hint = KindBlocked, err.Error(), "Write operations are blocked by design: sql-buddy is read-only."
	case errors.As(err, &notRead):
		body.Kind, body.Error, body.Hint = KindBlocked, err.Error(), "Only SELECT, SHOW, DESCRIBE, DESC, EXPLAIN, USE, WITH and EXISTS are allowed; sql-buddy is read-only."
	default:
		body.Error = security.SanitizeText(err.Error())
	}
	return body
}

func (s *Server) failure(tool, connection string, start time.Time, sql string, err error) string {
	return s.finish(tool, s.failureBody(connection, start, err), sql)
}

func (s *Server) finish(tool string, body failureBody, sql string) string {
	s.record(LogRow{Tool: tool, Connection: body.Connection, MS: body.ElapsedMS, Status: StatusError, Kind: body.Kind, SQL: s.db.Sanitize(sql)})
	encoded, err := engine.MarshalCompact(body)
	if err != nil {
		return `{"error":"the error could not be encoded"}`
	}
	return string(encoded)
}

func (s *Server) ok(tool, connection string, start time.Time, sql string, res *engine.Result, payload any) string {
	encoded, err := engine.MarshalCompact(payload)
	if err != nil {
		return s.failure(tool, connection, start, sql, err)
	}
	row := LogRow{Tool: tool, Connection: connection, MS: msSince(start, s.now()), Bytes: len(encoded), Status: StatusOK, SQL: s.db.Sanitize(sql)}
	if res != nil {
		row.Rows = res.RowCount
	}
	s.record(row)
	return string(encoded)
}

func msSince(start, now time.Time) float64 {
	return float64(now.Sub(start).Microseconds()) / 1000
}

func (s *Server) kindOf(connection string) (kind, section string, err error) {
	cfg, err := s.db.File()
	if err != nil {
		return "", "", err
	}
	sec, err := cfg.Connection(connection)
	if err != nil {
		return "", "", err
	}
	kind, typeErr := cfg.ConnectionType(sec.Name)
	if typeErr != nil {
		return "", "", typeErr
	}
	if kind != config.TypeClickHouse && kind != config.TypeMySQL {
		return "", "", &engine.Error{Kind: engine.KindUnsupportedType, Connection: connection, Stage: engine.StageConnect,
			Message: "section [" + sec.Name + "] has type '" + kind + "', which is not a database",
			Hint:    "Only clickhouse and mysql connections can be queried."}
	}
	return kind, sec.Name, nil
}

func (s *Server) queryable() ([]string, map[string]string, error) {
	cfg, err := s.db.File()
	if err != nil {
		return nil, nil, err
	}
	var names []string
	kinds := map[string]string{}
	for _, section := range cfg.Sections() {
		if config.IsBastionBlock(section) {
			continue
		}
		if kind, err := cfg.ConnectionType(section); err == nil && (kind == config.TypeClickHouse || kind == config.TypeMySQL) {
			names = append(names, section)
			kinds[section] = kind
		}
	}
	return names, kinds, nil
}

func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(v)
	}
}

func statementHash(statement string) string {
	sum := sha256.Sum256([]byte(statement))
	return hex.EncodeToString(sum[:4])
}
