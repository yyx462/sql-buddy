package engine

import (
	"context"
	"database/sql"
	"math"
	"net"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

type clickhouseDialect struct {
	db *sql.DB
}

func (d *clickhouseDialect) pingFirst() bool { return false }

func (d *clickhouseDialect) ping(ctx context.Context, c *sql.Conn) (int64, error) {
	return 0, c.PingContext(ctx)
}

func (d *clickhouseDialect) abort(context.Context, int64) error { return nil }

func (d *clickhouseDialect) prepare(ctx context.Context, c *sql.Conn, budget, remaining time.Duration, statement string) (context.Context, func(), error) {
	settings := clickhouse.Settings{"max_execution_time": clickHouseSeconds(remaining)}
	if !hasSettingsClause(statement) {
		settings["readonly"] = int64(1)
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(settings)), func() {}, nil
}

func hasSettingsClause(statement string) bool {
	var quote byte
	upper := strings.ToUpper(statement)
	for i := 0; i < len(upper); i++ {
		ch := upper[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"' || ch == '`':
			quote = ch
		case ch == '-' && strings.HasPrefix(upper[i:], "--"):
			if nl := strings.IndexByte(upper[i:], '\n'); nl >= 0 {
				i += nl
			} else {
				return false
			}
		case ch == '/' && strings.HasPrefix(upper[i:], "/*"):
			end := strings.Index(upper[i:], "*/")
			if end < 0 {
				return false
			}
			i += end + 1
		case ch == 'S' && strings.HasPrefix(upper[i:], "SETTINGS") && (i == 0 || !isIdentifierByte(upper[i-1])) &&
			isSettingAssignment(upper[i+len("SETTINGS"):]):
			return true
		}
	}
	return false
}

func isSettingAssignment(text string) bool {
	i := 0
	for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
		i++
	}
	start := i
	for i < len(text) && isIdentifierByte(text[i]) {
		i++
	}
	if i == start {
		return false
	}
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	return i < len(text) && text[i] == '='
}

func isIdentifierByte(ch byte) bool {
	return ch == '_' || ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z'
}

func clickHouseSeconds(remaining time.Duration) float64 {
	return math.Max(0.001, math.Ceil(remaining.Seconds()*1000)/1000)
}

func openClickHouse(t target, o *Options) (dialect, *sql.DB, error) {
	dialer := &net.Dialer{Timeout: o.DialTimeout}
	opts := &clickhouse.Options{
		Addr:        []string{t.addr()},
		Auth:        clickhouse.Auth{Database: t.database, Username: t.user, Password: t.password},
		DialTimeout: o.DialTimeout,
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
		ReadTimeout:  o.MaxTimeout + 5*time.Second,
		MaxOpenConns: t.maxPool,
		MaxIdleConns: t.pool,
	}
	opts.ClientInfo.Products = append(opts.ClientInfo.Products, struct{ Name, Version string }{
		Name: "sql-buddy-go", Version: ClientVersion,
	})
	db := sql.OpenDB(&deadlineConnector{Connector: clickhouse.Connector(opts), helloTimeout: o.DialTimeout})
	db.SetMaxOpenConns(t.maxPool)
	db.SetMaxIdleConns(t.pool)
	db.SetConnMaxIdleTime(o.IdleLineLifetime)
	return &clickhouseDialect{db: db}, db, nil
}
