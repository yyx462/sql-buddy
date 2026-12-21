package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/security"
)

const testINI = `[ssh:bastion]
host = bastion.example

[ck-one]
type = clickhouse
host = db.example
user = reader
password = stub-password-1

[db-two]
type = mysql
host = db.example
password = stub-password-2

[ck-quiet]
type = clickhouse
host = db.example

[web]
type = http
host = db.example
`

type call struct {
	Connection string
	SQL        string
	Timeout    time.Duration
}

type route struct {
	conn    string
	key     string
	delay   time.Duration
	respond func(sql string) (*engine.Result, error)
}

type fakeDB struct {
	mu      sync.Mutex
	cfg     *config.File
	calls   []call
	routes  []route
	pingErr map[string]error
}

func result(columns []string, data ...[]any) (*engine.Result, error) {
	return &engine.Result{Columns: columns, Rows: data, RowCount: len(data)}, nil
}

func errOf(kind engine.Kind, message, hint string) error {
	return &engine.Error{Kind: kind, Stage: engine.StageStatement, Connection: "ck-one", Message: message, Hint: hint}
}

func newFake(t *testing.T, routes ...route) *fakeDB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.ini")
	if err := os.WriteFile(path, []byte(testINI), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeDB{cfg: cfg, routes: routes, pingErr: map[string]error{}}
}

func (f *fakeDB) Query(_ context.Context, connection, statement string, timeout time.Duration) (*engine.Result, error) {
	if _, err := security.CheckQuery(statement); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{Connection: connection, SQL: statement, Timeout: timeout})
	routes := append([]route(nil), f.routes...)
	f.mu.Unlock()
	for _, r := range routes {
		if (r.conn != "" && r.conn != connection) || !strings.Contains(statement, r.key) {
			continue
		}
		if r.delay > 0 {
			time.Sleep(r.delay)
		}
		if r.respond != nil {
			return r.respond(statement)
		}
	}
	return result([]string{"n"}, []any{int64(1)})
}

func (f *fakeDB) Ping(_ context.Context, connection string, timeout time.Duration) (time.Duration, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{Connection: connection, SQL: "SELECT 1", Timeout: timeout})
	f.mu.Unlock()
	if err := f.pingErr[connection]; err != nil {
		return 0, err
	}
	return 12 * time.Millisecond, nil
}

func (f *fakeDB) File() (*config.File, error) { return f.cfg, nil }

func (f *fakeDB) Sanitize(text string) string {
	return strings.ReplaceAll(text, "stub-password-1", "***")
}

func (f *fakeDB) statements() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.Connection+" | "+c.SQL)
	}
	return out
}

func (f *fakeDB) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func newServer(t *testing.T, db *fakeDB) *Server {
	t.Helper()
	return New(db, filepath.Join(t.TempDir(), "v2"), nil)
}

func decode(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, text)
	}
	return out
}

func TestApplyLimitKeepsTheV1RuleAndRespectsASettingsClause(t *testing.T) {
	cases := map[string]string{
		"SELECT 1":                                             "SELECT 1 LIMIT 10",
		"select * from t;":                                     "select * from t LIMIT 10",
		"WITH x AS (SELECT 1) SELECT * FROM x":                 "WITH x AS (SELECT 1) SELECT * FROM x LIMIT 10",
		"SELECT * FROM t SETTINGS join_use_nulls = 1":          "SELECT * FROM t LIMIT 10 SETTINGS join_use_nulls = 1",
		"SELECT * FROM t WHERE s = 'no limit here' LIMIT 5000": "SELECT * FROM t WHERE s = 'no limit here' LIMIT 2000",
		"SELECT * FROM t LIMIT 5":                              "SELECT * FROM t LIMIT 5",
		"SHOW TABLES":                                          "SHOW TABLES",
		"SELECT limit FROM t":                                  "SELECT limit FROM t",
	}
	for in, want := range cases {
		if got, _ := applyLimit(in); got != want {
			t.Errorf("applyLimit(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQueryAnswersCompactAndLogsTheStatement(t *testing.T) {
	db := newFake(t, route{key: "SELECT name", respond: func(string) (*engine.Result, error) {
		return result([]string{"id", "label"}, []any{int64(1), "a <b> & c"})
	}})
	s := newServer(t, db)
	out := decode(t, s.Query(context.Background(), "SELECT name, label FROM t", "ck_one", 2.5))
	if out["auto_limit"] != float64(10) {
		t.Fatalf("auto_limit = %v", out["auto_limit"])
	}
	if rows := out["rows"].([]any)[0].([]any); rows[1] != "a <b> & c" {
		t.Fatalf("HTML must stay unescaped: %v", rows)
	}
	raw := s.Query(context.Background(), "SELECT name, label FROM t", "ck_one", 2.5)
	if strings.Contains(raw, "\\u003c") || strings.Contains(raw, "\n") {
		t.Fatalf("output is escaped or indented: %s", raw)
	}
	last := db.statements()[len(db.statements())-1]
	if last != "ck-one | SELECT name, label FROM t LIMIT 10" {
		t.Fatalf("the driver saw %q", last)
	}
	if db.calls[len(db.calls)-1].Timeout != 2500*time.Millisecond {
		t.Fatalf("timeout_s did not reach the engine: %s", db.calls[len(db.calls)-1].Timeout)
	}
	logRows, err := ReadLog(s.dir, time.Now().Add(-time.Hour))
	if err != nil || len(logRows) != 2 {
		t.Fatalf("log rows = %d, %v", len(logRows), err)
	}
	if logRows[1].Tool != "query" || logRows[1].Connection != "ck-one" || logRows[1].Status != StatusOK || logRows[1].Rows != 1 || logRows[1].SQL != "SELECT name, label FROM t LIMIT 10" || logRows[1].SQLHash == "" {
		t.Fatalf("log row = %+v", logRows[1])
	}
}

func TestAFailureCarriesItsKindAndHintAndIsLogged(t *testing.T) {
	db := newFake(t, route{key: "SELECT slow", respond: func(string) (*engine.Result, error) {
		return nil, errOf(engine.KindTimeout, "statement stopped after 60 s", "The database stopped the statement.")
	}})
	s := newServer(t, db)
	out := decode(t, s.Query(context.Background(), "SELECT slow", "ck-one", 0))
	if out["error"] != "statement stopped after 60 s" || out["kind"] != "timeout" || out["connection"] != "ck-one" || out["hint"] != "The database stopped the statement." {
		t.Fatalf("failure = %v", out)
	}
	if _, has := out["elapsed_ms"]; !has {
		t.Fatalf("failure carries no elapsed time: %v", out)
	}
	db.reset()
	blocked := decode(t, s.Query(context.Background(), "DROP TABLE t", "ck-one", 0))
	if blocked["kind"] != KindBlocked || db.statements() != nil {
		t.Fatalf("a blocked statement = %v, driver calls = %v", blocked, db.statements())
	}
	logRows, _ := ReadLog(s.dir, time.Now().Add(-time.Hour))
	if len(logRows) != 2 || logRows[0].Kind != "timeout" || logRows[0].Status != StatusError || logRows[1].Kind != KindBlocked {
		t.Fatalf("log rows = %+v", logRows)
	}
}

func TestTheLogNeverKeepsASecret(t *testing.T) {
	db := newFake(t)
	s := newServer(t, db)
	s.Query(context.Background(), "SELECT 'stub-password-1' AS token", "ck-one", 0)
	logRows, _ := ReadLog(s.dir, time.Now().Add(-time.Hour))
	raw, _ := os.ReadFile(filepath.Join(s.dir, "query_log", time.Now().UTC().Format(logDayLayout)+".jsonl"))
	if strings.Contains(string(raw), "stub-password-1") || strings.Contains(logRows[0].SQL, "stub-password-1") {
		t.Fatal("a credential reached the query log")
	}
}

// Measured 2026-12-21: a cold handshake on a slow tunnel took up to 7.7 s, so
// the check's old 5 s called a live database down.
func TestTheCheckWaitsFifteenSecondsUnlessTheCallerAsksForMore(t *testing.T) {
	db := newFake(t)
	s := newServer(t, db)
	for _, tc := range []struct {
		seconds float64
		want    time.Duration
	}{
		{0, PingTimeout},
		{-1, PingTimeout},
		{30, 30 * time.Second},
		{600, MaxPingTimeout}, // a check that can wait as long as a query is no check
	} {
		db.reset()
		decode(t, s.CheckConnection(context.Background(), "ck-one", tc.seconds))
		if got := db.calls[len(db.calls)-1].Timeout; got != tc.want {
			t.Fatalf("timeout_s %v gave the engine %s, want %s", tc.seconds, got, tc.want)
		}
	}
	if PingTimeout != 15*time.Second {
		t.Fatalf("PingTimeout = %s, want 15 s", PingTimeout)
	}
}

func TestCheckConnectionAndExplain(t *testing.T) {
	db := newFake(t, route{key: "EXPLAIN", respond: func(string) (*engine.Result, error) {
		return result([]string{"explain"}, []any{"ExpressionTransform"}, []any{"ReadFromMergeTree"})
	}})
	s := newServer(t, db)
	ok := decode(t, s.CheckConnection(context.Background(), "ck-one", 0))
	if ok["status"] != "ok" || ok["latency_ms"] != float64(12) || ok["connection"] != "ck-one" {
		t.Fatalf("check = %v", ok)
	}
	db.pingErr["db-two"] = errOf(engine.KindTransport, "Cannot reach 127.0.0.1:20011.", "db-tunnel up db-two")
	bad := decode(t, s.CheckConnection(context.Background(), "db-two", 0))
	if bad["status"] != "error" || bad["kind"] != "transport" || bad["hint"] != "db-tunnel up db-two" {
		t.Fatalf("check = %v", bad)
	}
	plan := decode(t, s.Explain(context.Background(), "SELECT a FROM t", "ck-one", 0))
	if plan["dialect"] != "clickhouse" || plan["plan"] != "ExpressionTransform\nReadFromMergeTree" {
		t.Fatalf("explain = %v", plan)
	}
	mysql := decode(t, s.Explain(context.Background(), "SELECT a FROM t", "db-two", 0))
	if mysql["dialect"] != "mysql" || mysql["columns"] == nil {
		t.Fatalf("explain = %v", mysql)
	}
	if got := decode(t, s.Explain(context.Background(), "UPDATE t SET a = 1", "ck-one", 0)); got["kind"] != KindBlocked {
		t.Fatalf("explain of a write = %v", got)
	}
}

func TestListConnectionsSkipsBastionsAndKeepsTheV1Shape(t *testing.T) {
	s := newServer(t, newFake(t))
	out := decode(t, s.ListConnections(context.Background()))
	if out["count"] != float64(4) {
		t.Fatalf("list = %v", out)
	}
	if raw := s.ListConnections(context.Background()); !strings.HasPrefix(raw, `{"connections":[{"name":"ck-one","type":"clickhouse"}`) {
		t.Fatalf("shape = %s", raw)
	}
}

func TestGetTableDefinitionReadsTheCatalogNotTheDDL(t *testing.T) {
	db := newFake(t,
		route{key: "system.columns", respond: func(string) (*engine.Result, error) {
			return result([]string{"name", "type", "comment"}, []any{"id", "UInt64", ""}, []any{"create_time", "DateTime", "made"}, []any{"amount", "Decimal(18, 2)", nil})
		}},
		route{key: "system.tables", respond: func(string) (*engine.Result, error) {
			return result([]string{"engine", "partition_key", "sorting_key", "primary_key", "sampling_key"},
				[]any{"MergeTree", "toYYYYMM(create_time)", "(id, create_time)", "id", nil})
		}},
		route{key: "SHOW CREATE TABLE", respond: func(string) (*engine.Result, error) {
			return result([]string{"statement"}, []any{"CREATE TABLE shop.orders (…)"})
		}},
	)
	s := newServer(t, db)
	out := decode(t, s.GetTableDefinition(context.Background(), "shop.orders", "ck_one", false, false))
	if out["table"] != "shop.orders" || out["engine"] != "MergeTree" || out["partition"] != "toYYYYMM(create_time)" ||
		out["order_by"] != "(id, create_time)" || out["primary_key"] != "id" || out["sampling_key"] != nil {
		t.Fatalf("definition = %v", out)
	}
	if columns := out["columns"].([]any); len(columns) != 3 || columns[2].([]any)[0] != "amount" {
		t.Fatalf("columns = %v", out["columns"])
	}
	if out["column_fields"].([]any)[0] != "name" || out["time_columns"].([]any)[0] != "create_time" {
		t.Fatalf("column_fields = %v, time_columns = %v", out["column_fields"], out["time_columns"])
	}
	statements := db.statements()
	if len(statements) != 2 || strings.Contains(strings.Join(statements, "\n"), "SHOW CREATE") {
		t.Fatalf("the DDL must not be read unless asked for: %v", statements)
	}
	if !strings.Contains(statements[0], "table = 'orders' ORDER BY position") || !strings.Contains(statements[1], "name = 'orders'") {
		t.Fatalf("the table name must travel as a quoted literal: %v", statements)
	}

	db.reset()
	cached := decode(t, s.GetTableDefinition(context.Background(), "shop.orders", "ck-one", false, false))
	if cached["age_seconds"] != float64(0) || db.statements() != nil {
		t.Fatalf("the second call must come from the cache: %v", db.statements())
	}
	if _, has := decode(t, s.GetTableDefinition(context.Background(), "shop.orders", "ck-one", false, true))["ddl"]; !has {
		t.Fatal("include_ddl must add the DDL")
	}
	if joined := strings.Join(db.statements(), "\n"); !strings.Contains(joined, "SHOW CREATE TABLE `shop`.`orders`") {
		t.Fatalf("include_ddl = %v", db.statements())
	}

	forced := s.now().Add(4 * 24 * time.Hour)
	db.reset()
	later := newServer(t, db)
	later.now = func() time.Time { return forced }
	later.GetTableDefinition(context.Background(), "shop.orders", "ck-one", false, false)
	if db.statements() == nil {
		t.Fatal("a definition older than three days must be read again")
	}
}

func TestATableNameCannotInjectSQL(t *testing.T) {
	db := newFake(t, route{key: "system.columns", respond: func(string) (*engine.Result, error) {
		return result([]string{"name", "type", "comment"}, []any{"a", "Int64", ""})
	}})
	s := newServer(t, db)
	s.GetTableDefinition(context.Background(), "x'); DROP TABLE y; --", "ck-one", false, true)
	joined := strings.Join(db.statements(), "\n")
	if !strings.Contains(joined, `table = 'x''); DROP TABLE y; --'`) || strings.Contains(joined, "table = 'x')") {
		t.Fatalf("unquoted input reached a statement: %s", joined)
	}
	if !strings.Contains(joined, "SHOW CREATE TABLE `x'); DROP TABLE y; --`") || strings.Contains(joined, "SHOW CREATE TABLE x") {
		t.Fatalf("the identifier must be re-quoted as one identifier: %s", joined)
	}
}

func TestAMissingTableIsNamedAndADeadDatabaseFallsBackToTheCache(t *testing.T) {
	empty := func(string) (*engine.Result, error) {
		return result([]string{"name", "type", "comment"})
	}
	db := newFake(t, route{key: "system.columns", respond: empty})
	s := newServer(t, db)
	out := decode(t, s.GetTableDefinition(context.Background(), "nope", "ck-one", false, false))
	if out["kind"] != "missing_table" || !strings.Contains(out["hint"].(string), "find_table") {
		t.Fatalf("missing table = %v", out)
	}

	good := route{key: "system.columns", respond: func(string) (*engine.Result, error) {
		return result([]string{"name", "type", "comment"}, []any{"id", "UInt64", ""})
	}}
	db.routes = []route{good, {key: "system.tables", respond: func(string) (*engine.Result, error) {
		return result([]string{"engine"}, []any{"MergeTree"})
	}}}
	s.GetTableDefinition(context.Background(), "orders", "ck-one", true, false)
	db.routes = []route{{key: "system.", respond: func(string) (*engine.Result, error) {
		return nil, errOf(engine.KindTransport, "Cannot reach 127.0.0.1:20021.", "db-tunnel up ck-one")
	}}}
	aged := newServer(t, db)
	aged.dir = s.dir
	later := s.now().Add(4 * 24 * time.Hour)
	aged.now = func() time.Time { return later }
	stale := decode(t, aged.GetTableDefinition(context.Background(), "orders", "ck-one", false, false))
	if stale["stale"] != true || stale["engine"] != "MergeTree" {
		t.Fatalf("a dead database must still answer from the cache: %v", stale)
	}
}

func TestMySQLDefinitionListsThePrimaryKeyWithoutScanningTheTable(t *testing.T) {
	db := newFake(t,
		route{key: "information_schema.columns", respond: func(string) (*engine.Result, error) {
			return result([]string{"column_name", "column_type", "is_nullable", "column_key", "column_comment"},
				[]any{"id", "bigint unsigned", "NO", "PRI", ""}, []any{"created", "datetime(3)", "NO", "", "when"})
		}},
		route{key: "information_schema.tables", respond: func(statement string) (*engine.Result, error) {
			if strings.Contains(statement, "table_rows") {
				return result([]string{"table_rows", "data_length", "index_length"}, []any{int64(1200), int64(16384), int64(8192)})
			}
			return result([]string{"engine"}, []any{"InnoDB"})
		}},
		route{key: "information_schema.statistics", respond: func(string) (*engine.Result, error) {
			return result([]string{"index_name", "column_name", "non_unique"},
				[]any{"PRIMARY", "id", int64(0)}, []any{"idx_created", "created", int64(1)})
		}},
	)
	s := newServer(t, db)
	def := decode(t, s.GetTableDefinition(context.Background(), "shop.orders", "db-two", false, false))
	if def["primary_key"] != "id" || def["engine"] != "InnoDB" || def["column_fields"].([]any)[2] != "nullable" {
		t.Fatalf("definition = %v", def)
	}
	if columns := def["columns"].([]any); columns[1].([]any)[2] != "NO" || columns[1].([]any)[4] != "when" {
		t.Fatalf("columns = %v", def["columns"])
	}
	if !strings.Contains(strings.Join(db.statements(), "\n"), "DATABASE()") && !strings.Contains(strings.Join(db.statements(), "\n"), "table_schema = 'shop'") {
		t.Fatal("the schema must be a literal or DATABASE()")
	}

	db.reset()
	info := decode(t, s.GetInfo(context.Background(), "shop.orders", "db-two", false))
	if info["row_estimate"] != float64(1200) || info["row_count"] != nil || info["bytes_on_disk"] != float64(24576) {
		t.Fatalf("info = %v", info)
	}
	indexes := info["indexes"].([]any)
	if len(indexes) != 2 || indexes[0].(map[string]any)["unique"] != true || indexes[1].(map[string]any)["columns"].([]any)[0] != "created" {
		t.Fatalf("indexes = %v", info["indexes"])
	}
	joined := strings.Join(db.statements(), "\n")
	if strings.Contains(strings.ToLower(joined), "count(*)") || strings.Contains(strings.ToLower(joined), "count()") {
		t.Fatalf("get_info must never count rows by scanning: %s", joined)
	}
}

func TestClickHouseInfoComesFromSystemTables(t *testing.T) {
	db := newFake(t,
		route{key: "system.tables", respond: func(string) (*engine.Result, error) {
			return result([]string{"total_rows", "total_bytes"}, []any{uint64(9007199254740993), uint64(4096)})
		}},
		route{key: "system.parts", respond: func(string) (*engine.Result, error) {
			return result([]string{"partition", "parts", "rows", "bytes"}, []any{"202611", int64(3), uint64(50), uint64(2048)})
		}},
	)
	s := newServer(t, db)
	info := decode(t, s.GetInfo(context.Background(), "orders", "ck-one", false))
	if info["row_count"] != float64(9007199254740992) && info["row_count"] != float64(9007199254740993) {
		t.Fatalf("row_count = %v", info["row_count"])
	}
	if partitions := info["partitions"].([]any); partitions[0].(map[string]any)["parts"] != float64(3) {
		t.Fatalf("partitions = %v", info["partitions"])
	}
}

func TestListTablesCapsTheNamesAndPassesLikeAsAPattern(t *testing.T) {
	many := make([][]any, 0, MaxTableNames+5)
	for i := range MaxTableNames + 5 {
		many = append(many, []any{"t" + string(rune('a'+i%26)) + itoa(i), "MergeTree"})
	}
	db := newFake(t, route{key: "system.tables", respond: func(string) (*engine.Result, error) {
		return result([]string{"name", "engine"}, many...)
	}})
	s := newServer(t, db)
	out := decode(t, s.ListTables(context.Background(), "ck-one", "", ""))
	if out["count"] != float64(MaxTableNames) || out["truncated"] != true {
		t.Fatalf("list = %v", out)
	}
	db.reset()
	s.ListTables(context.Background(), "ck-one", "shop", "ord'er%")
	if joined := strings.Join(db.statements(), "\n"); !strings.Contains(joined, "database = 'shop' AND name LIKE 'ord''er%'") {
		t.Fatalf("like = %s", joined)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func TestFindTableFansOutAtOnceAndRanks(t *testing.T) {
	db := newFake(t,
		route{conn: "ck-one", key: "positionCaseInsensitive", delay: 120 * time.Millisecond, respond: func(string) (*engine.Result, error) {
			return result([]string{"db_name", "tbl_name", "engine"}, []any{"shop", "orders", "MergeTree"}, []any{"archive", "old_orders_2024", "MergeTree"})
		}},
		route{conn: "db-two", key: "LOWER(table_name)", delay: 120 * time.Millisecond, respond: func(string) (*engine.Result, error) {
			return result([]string{"db_name", "tbl_name", "engine"})
		}},
		route{conn: "db-two", key: "FROM information_schema.tables WHERE table_schema NOT IN", respond: func(string) (*engine.Result, error) {
			return result([]string{"db_name", "tbl_name", "engine"}, []any{"shop", "order_lines", "InnoDB"}, []any{"shop", "users", "InnoDB"})
		}},
		route{conn: "ck-quiet", key: "system.tables", respond: func(string) (*engine.Result, error) {
			return nil, errOf(engine.KindTransport, "Cannot reach 127.0.0.1:20021.", "db-tunnel up ck-quiet")
		}},
	)
	s := newServer(t, db)
	start := time.Now()
	out := decode(t, s.FindTable(context.Background(), "or-ders!", 5))
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("find_table took %s; the connections were visited one after the other", elapsed)
	}
	if out["normalized_search"] != "orders" {
		t.Fatalf("normalized = %v", out["normalized_search"])
	}
	matches := out["matches"].([]any)
	if out["total_matches"] != float64(4) || len(matches) != 4 {
		t.Fatalf("matches = %v, total = %v", matches, out["total_matches"])
	}
	want := []struct{ name, kind string }{{"shop.orders", "exact"}, {"archive.old_orders_2024", "substring"}, {"shop.order_lines", "fuzzy"}, {"shop.users", "fuzzy"}}
	for i, w := range want {
		got := matches[i].(map[string]any)
		if got["qualified_name"] != w.name || got["match_type"] != w.kind {
			t.Errorf("match %d = %v, want %s (%s)", i, got, w.name, w.kind)
		}
	}
	statuses := map[string]map[string]any{}
	for _, entry := range out["searched_connections"].([]any) {
		e := entry.(map[string]any)
		statuses[e["name"].(string)] = e
	}
	if len(statuses) != 3 || statuses["ck-quiet"]["status"] != "error" || statuses["db-two"]["match_count"] != float64(2) {
		t.Fatalf("searched = %v", out["searched_connections"])
	}
	if limited := decode(t, s.FindTable(context.Background(), "orders", 1)); len(limited["matches"].([]any)) != 1 || limited["total_matches"] != float64(4) {
		t.Fatalf("limit = %v", limited)
	}
}

func TestTheReportSummarisesTheLogAndOldDaysArePruned(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "v2")
	old := time.Now().AddDate(0, 0, -(LogRetentionDays + 3))
	appendLog(dir, LogRow{At: old, Tool: "query", Status: StatusOK, MS: 1}, old, LogRetentionDays, new(string))
	s := New(newFake(t), dir, nil)
	s.Query(context.Background(), "SELECT 1", "ck-one", 0)
	s.Query(context.Background(), "SELECT 2", "ck-one", 0)
	s.CheckConnection(context.Background(), "db-two", 0)
	rows, err := ReadLog(dir, old)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "query_log", old.Format(logDayLayout)+".jsonl")); !os.IsNotExist(err) {
		t.Fatal("a log older than the retention was kept")
	}
	report := BuildReport(rows)
	if report.Tools["query"].Calls != 2 || report.Tools["check_connection"].Calls != 1 || report.Connections["ck-one"] != 2 || len(report.Slowest) != 3 {
		t.Fatalf("report = %+v", report)
	}
	if raw, _ := engine.MarshalCompact(report); !strings.Contains(string(raw), `"p50_ms"`) {
		t.Fatalf("report = %s", raw)
	}
}

func TestDurationOfRejectsNonsense(t *testing.T) {
	for _, seconds := range []float64{0, -3, nan(), inf()} {
		if got := DurationOf(seconds); got != 0 {
			t.Fatalf("DurationOf(%v) = %s, want the engine default", seconds, got)
		}
	}
	if DurationOf(2.5) != 2500*time.Millisecond {
		t.Fatal("DurationOf(2.5)")
	}
}

func nan() float64 {
	var f float64
	return f / f
}

func inf() float64 {
	return 1 / nan()
}
