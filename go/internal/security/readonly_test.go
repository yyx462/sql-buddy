package security

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// guardVector is one Query with the Python tool's recorded verdicts.
//
// Every row was recorded — not derived — by running the Python 0.4.2 code this
// file ports: connections.readonly._is_write_operation and _filter_sql, plus
// db_query._is_query_allowed and the AssertionError execute_limit_query raises
// before it touches a Connection (CPython 3.13). A row changes only by
// re-running that recorder after a deliberate change on the Python side.
type guardVector struct {
	name string
	sql  string
	// write is _is_write_operation: the Locked layer's verdict.
	write bool
	// allowed is _is_query_allowed: the tool layer's leading-keyword rule.
	allowed bool
	// filter is str(PermissionError) from _filter_sql; "" when the Locked
	// layer passes the Query.
	filter string
	// tool is str(AssertionError) from execute_limit_query; "" when the tool
	// layer accepts the Query.
	tool string
}

const filterPrefix = "Write operation blocked by sql-buddy's read-only guard. Only READ queries are allowed. Blocked SQL: "

const toolPrefix = "Query must start with: SELECT, SHOW, DESCRIBE, DESC, EXPLAIN, USE, WITH, or EXISTS. Got: "

// blocked expands the recorded message shortcuts used below.
func blocked(sql string) string { return filterPrefix + sql + "..." }

// got is the `Got:` excerpt: the first 50 code points of sql.strip().upper().
func got(sql string) string { return toolPrefix + sql }

var guardVectors = []guardVector{
	// --- MySQL: every Write keyword in connections/readonly.py --------------
	{"insert", "INSERT INTO t VALUES (1)", true, false, blocked("INSERT INTO t VALUES (1)"), got("INSERT INTO T VALUES (1)")},
	{"insert lower", "insert into t values (1)", true, false, blocked("insert into t values (1)"), got("INSERT INTO T VALUES (1)")},
	{"insert padded", "  \n INSERT INTO t VALUES (1)  ", true, false, blocked("  \n INSERT INTO t VALUES (1)  "), got("INSERT INTO T VALUES (1)")},
	{"update", "UPDATE t SET a = 1", true, false, blocked("UPDATE t SET a = 1"), got("UPDATE T SET A = 1")},
	{"delete", "DELETE FROM t1", true, false, blocked("DELETE FROM t1"), got("DELETE FROM T1")},
	{"drop table", "DROP TABLE t", true, false, blocked("DROP TABLE t"), got("DROP TABLE T")},
	{"drop database", "DROP DATABASE db", true, false, blocked("DROP DATABASE db"), got("DROP DATABASE DB")},
	{"create table", "CREATE TABLE t (id INT)", true, false, blocked("CREATE TABLE t (id INT)"), got("CREATE TABLE T (ID INT)")},
	{"create view", "CREATE VIEW v AS SELECT 1", true, false, blocked("CREATE VIEW v AS SELECT 1"), got("CREATE VIEW V AS SELECT 1")},
	{"create user", "CREATE USER u", true, false, blocked("CREATE USER u"), got("CREATE USER U")},
	{"alter add", "ALTER TABLE t ADD COLUMN c INT", true, false, blocked("ALTER TABLE t ADD COLUMN c INT"), got("ALTER TABLE T ADD COLUMN C INT")},
	{"truncate", "TRUNCATE TABLE t", true, false, blocked("TRUNCATE TABLE t"), got("TRUNCATE TABLE T")},
	{"replace", "REPLACE INTO t VALUES (1)", true, false, blocked("REPLACE INTO t VALUES (1)"), got("REPLACE INTO T VALUES (1)")},
	{"merge", "MERGE INTO t USING s ON t.id = s.id", true, false, blocked("MERGE INTO t USING s ON t.id = s.id"), got("MERGE INTO T USING S ON T.ID = S.ID")},
	{"call", "CALL p()", true, false, blocked("CALL p()"), got("CALL P()")},
	{"exec", "EXEC stmt", true, false, blocked("EXEC stmt"), got("EXEC STMT")},
	{"execute", "EXECUTE stmt USING @a", true, false, blocked("EXECUTE stmt USING @a"), got("EXECUTE STMT USING @A")},
	{"grant", "GRANT SELECT ON db.* TO u", true, false, blocked("GRANT SELECT ON db.* TO u"), got("GRANT SELECT ON DB.* TO U")},
	{"revoke", "REVOKE SELECT ON db.* FROM u", true, false, blocked("REVOKE SELECT ON db.* FROM u"), got("REVOKE SELECT ON DB.* FROM U")},
	{"lock", "LOCK TABLES t WRITE", true, false, blocked("LOCK TABLES t WRITE"), got("LOCK TABLES T WRITE")},
	{"unlock", "UNLOCK TABLES", true, false, blocked("UNLOCK TABLES"), got("UNLOCK TABLES")},
	{"set global", "SET GLOBAL max_connections = 10", true, false, blocked("SET GLOBAL max_connections = 10"), got("SET GLOBAL MAX_CONNECTIONS = 10")},
	{"kill", "KILL 1234", true, false, blocked("KILL 1234"), got("KILL 1234")},
	{"load data", "LOAD DATA INFILE '/tmp/x.csv' INTO TABLE t", true, false, blocked("LOAD DATA INFILE '/tmp/x.csv' INTO TABLE t"), got("LOAD DATA INFILE '/TMP/X.CSV' INTO TABLE T")},
	{"start transaction", "START TRANSACTION", true, false, blocked("START TRANSACTION"), got("START TRANSACTION")},
	{"begin", "BEGIN", true, false, blocked("BEGIN"), got("BEGIN")},
	{"begin work", "BEGIN WORK", true, false, blocked("BEGIN WORK"), got("BEGIN WORK")},

	// --- writes the keyword list does not name: the Locked layer passes
	// them; only the tool layer's leading-keyword rule stops them. ----------
	{"rename", "RENAME TABLE a TO b", false, false, "", got("RENAME TABLE A TO B")},
	{"optimize", "OPTIMIZE TABLE t", false, false, "", got("OPTIMIZE TABLE T")},
	{"set session", "SET SESSION sql_mode = ''", false, false, "", got("SET SESSION SQL_MODE = ''")},
	{"set var", "SET @x = 1", false, false, "", got("SET @X = 1")},
	{"multi-word keywords need one space", "SET  GLOBAL x = 1", false, false, "", got("SET  GLOBAL X = 1")},
	{"load data double space", "LOAD  DATA INFILE 'f' INTO TABLE t", false, false, "", got("LOAD  DATA INFILE 'F' INTO TABLE T")},
	{"start transaction double space", "START  TRANSACTION", false, false, "", got("START  TRANSACTION")},
	{"parenthesised select", "((SELECT 1))", false, false, "", got("((SELECT 1))")},

	// --- ClickHouse writes ----------------------------------------------------
	{"ch insert format", "INSERT INTO t FORMAT CSV", true, false, blocked("INSERT INTO t FORMAT CSV"), got("INSERT INTO T FORMAT CSV")},
	{"ch alter drop column", "ALTER TABLE t DROP COLUMN c", true, false, blocked("ALTER TABLE t DROP COLUMN c"), got("ALTER TABLE T DROP COLUMN C")},
	{"ch lightweight delete", "ALTER TABLE t DELETE WHERE x = 1", true, false, blocked("ALTER TABLE t DELETE WHERE x = 1"), got("ALTER TABLE T DELETE WHERE X = 1")},
	{"ch alter update", "ALTER TABLE t UPDATE a = 1 WHERE 1", true, false, blocked("ALTER TABLE t UPDATE a = 1 WHERE 1"), got("ALTER TABLE T UPDATE A = 1 WHERE 1")},
	{"ch system", "SYSTEM FLUSH LOGS", false, false, "", got("SYSTEM FLUSH LOGS")},
	{"ch optimize final", "OPTIMIZE TABLE t FINAL", false, false, "", got("OPTIMIZE TABLE T FINAL")},
	{"ch kill query", "KILL QUERY WHERE query_id = 'x'", true, false, blocked("KILL QUERY WHERE query_id = 'x'"), got("KILL QUERY WHERE QUERY_ID = 'X'")},
	{"ch truncate qualified", "TRUNCATE TABLE db.t", true, false, blocked("TRUNCATE TABLE db.t"), got("TRUNCATE TABLE DB.T")},
	{"ch attach", "ATTACH TABLE t", false, false, "", got("ATTACH TABLE T")},
	{"ch set", "SET allow_experimental_analyzer = 1", false, false, "", got("SET ALLOW_EXPERIMENTAL_ANALYZER = 1")},

	// --- whole words only (\b on both sides) ----------------------------------
	{"bare delete", "DELETE", true, false, blocked("DELETE"), got("DELETE")},
	{"killing", "killing me softly", false, false, "", got("KILLING ME SOFTLY")},
	{"inserted", "inserted", false, false, "", got("INSERTED")},
	{"insert after dash", "-INSERT INTO t VALUES (1)", true, false, blocked("-INSERT INTO t VALUES (1)"), got("-INSERT INTO T VALUES (1)")},
	{"insert after accented letter", "ÉINSERT INTO t VALUES (1)", false, false, "", got("ÉINSERT INTO T VALUES (1)")},
	{"insert after underscore", "_INSERT INTO t VALUES (1)", false, false, "", got("_INSERT INTO T VALUES (1)")},
	{"insert after digit", "1INSERT INTO t VALUES (1)", false, false, "", got("1INSERT INTO T VALUES (1)")},
	{"insert after cjk", "表INSERT INTO t VALUES (1)", false, false, "", got("表INSERT INTO T VALUES (1)")},
	{"comment then delete", "/* x */ DELETE FROM t", true, false, blocked("/* x */ DELETE FROM t"), got("/* X */ DELETE FROM T")},

	// --- the one exception: CREATE when the Query also mentions SHOW ----------
	{"create with show", "CREATE TABLE t SHOW", false, false, "", got("CREATE TABLE T SHOW")},
	{"drop with show", "DROP TABLE t SHOW", true, false, blocked("DROP TABLE t SHOW"), got("DROP TABLE T SHOW")},

	// --- reads: the tool layer and the Locked layer both accept --------------
	{"select", "SELECT 1", false, true, "", ""},
	{"select lower", "select 1", false, true, "", ""},
	{"select star", "SELECT * FROM t", false, true, "", ""},
	{"select literal delete", "SELECT 'delete' AS action", false, true, "", ""},
	{"select update_log column", "SELECT * FROM update_log", false, true, "", ""},
	{"select literal insert", "SELECT * FROM t WHERE note = 'INSERT INTO x'", false, true, "", ""},
	{"show tables", "SHOW TABLES", false, true, "", ""},
	{"show create table", "SHOW CREATE TABLE t", false, true, "", ""},
	{"show databases", "SHOW DATABASES", false, true, "", ""},
	{"show processlist", "SHOW PROCESSLIST", false, true, "", ""},
	{"show grants", "SHOW GRANTS", false, true, "", ""},
	{"describe", "DESCRIBE t", false, true, "", ""},
	{"desc", "DESC t", false, true, "", ""},
	{"explain", "EXPLAIN SELECT 1", false, true, "", ""},
	{"use", "USE db", false, true, "", ""},
	{"with cte", "WITH cte AS (SELECT 1) SELECT * FROM cte", false, true, "", ""},
	{"exists", "EXISTS (SELECT 1)", false, true, "", ""},
	{"bare select", "SELECT", false, true, "", ""},
	{"bare with", "WITH", false, true, "", ""},
	{"select ends with semicolon", "SELECT 1;", false, true, "", ""},

	// --- CHECK and HELP are Locked-layer reads but not tool-layer reads --------
	{"check", "CHECK (SELECT 1)", false, false, "", got("CHECK (SELECT 1)")},
	{"help", "HELP SELECT", false, false, "", got("HELP SELECT")},

	// --- nothing to run -------------------------------------------------------
	{"empty", "", false, false, "", got("")},
	{"blank", "   ", false, false, "", got("")},

	// --- excerpts are cut at code points, not bytes ---------------------------
	{"cjk drop long", "DROP TABLE " + strings.Repeat("表", 150), true, false,
		filterPrefix + "DROP TABLE " + strings.Repeat("表", 89) + "...",
		toolPrefix + "DROP TABLE " + strings.Repeat("表", 39)},
	{"cjk delete long", "DELETE FROM " + strings.Repeat("订单", 80), true, false,
		filterPrefix + "DELETE FROM " + strings.Repeat("订单", 44) + "...",
		toolPrefix + "DELETE FROM " + strings.Repeat("订单", 19)},

	// --- gaps the Python tool has too (ADR 0006). Pinned so that fixing either
	// implementation is a deliberate, visible change, never a silent drift. ---
	{"gap: WITH-prefixed DELETE passes both layers", "WITH cte AS (SELECT 1) DELETE FROM t WHERE id IN (SELECT * FROM cte)", false, true, "", ""},
	{"gap: WITH-prefixed UPDATE passes both layers", "WITH cte AS (SELECT 1) UPDATE t SET a = 1", false, true, "", ""},
	{"gap: stacked statements pass both layers", "SELECT 1; DROP TABLE t", false, true, "", ""},
}

func TestIsWriteOperationMatchesPython(t *testing.T) {
	for _, v := range guardVectors {
		if got := IsWriteOperation(v.sql); got != v.write {
			t.Errorf("%s: IsWriteOperation(%q) = %v, Python says %v", v.name, v.sql, got, v.write)
		}
	}
}

func TestIsQueryAllowedMatchesPython(t *testing.T) {
	for _, v := range guardVectors {
		if got := IsQueryAllowed(v.sql); got != v.allowed {
			t.Errorf("%s: IsQueryAllowed(%q) = %v, Python says %v", v.name, v.sql, got, v.allowed)
		}
	}
}

func TestFilterSQLMatchesPython(t *testing.T) {
	for _, v := range guardVectors {
		out, err := FilterSQL(v.sql)
		if !v.write {
			// A read passes through unchanged — the same string, not a copy
			// with whitespace trimmed.
			if err != nil || out != v.sql {
				t.Errorf("%s: FilterSQL(%q) = (%q, %v), want it unchanged and no error", v.name, v.sql, out, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: FilterSQL(%q) passed a write", v.name, v.sql)
			continue
		}
		var we *WriteKeywordError
		if !errors.As(err, &we) {
			t.Errorf("%s: FilterSQL error is %T, want *WriteKeywordError", v.name, err)
			continue
		}
		if we.SQL != v.sql {
			t.Errorf("%s: WriteKeywordError.SQL = %q, want the Query unchanged", v.name, we.SQL)
		}
		msg := err.Error()
		if msg != v.filter {
			t.Errorf("%s: message = %q, Python says %q", v.name, msg, v.filter)
		}
		if !utf8.ValidString(msg) {
			t.Errorf("%s: message is not valid UTF-8: %q", v.name, msg)
		}
	}
}

// TestCheckQueryMatchesPython pins the gate every agent-facing tool applies
// first (db_query.execute_limit_query): the leading-keyword rule, with the
// AssertionError's exact text.
func TestCheckQueryMatchesPython(t *testing.T) {
	for _, v := range guardVectors {
		out, err := CheckQuery(v.sql)
		if v.allowed {
			if err != nil || out != v.sql {
				t.Errorf("%s: CheckQuery(%q) = (%q, %v), want it unchanged and no error", v.name, v.sql, out, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: CheckQuery(%q) accepted a Query that does not start with a read-only keyword", v.name, v.sql)
			continue
		}
		var re *ReadOnlyKeywordError
		if !errors.As(err, &re) {
			t.Errorf("%s: CheckQuery error is %T, want *ReadOnlyKeywordError", v.name, err)
			continue
		}
		msg := err.Error()
		if msg != v.tool {
			t.Errorf("%s: message = %q, Python says %q", v.name, msg, v.tool)
		}
	}
}

// TestLockedQueryRowsFiltersWriteSQL ports
// tests/test_query_rows.py::test_locked_query_rows_filters_write_sql (the
// Tier-1 pin). The Python test drives the Locked wrapper's read path; the
// executor that wraps every Go statement with FilterSQL arrives with the
// tools, so the same two assertions are made at the wrapper's own seam.
func TestLockedQueryRowsFiltersWriteSQL(t *testing.T) {
	_, err := FilterSQL("DELETE FROM t1")
	if err == nil {
		t.Fatal("DELETE reached the client: FilterSQL returned no error")
	}
	if !regexp.MustCompile(`(?i)read.?only|write|not allowed|forbidden|security`).MatchString(err.Error()) {
		t.Errorf("error does not say the Query was blocked: %v", err)
	}
	// and a plain read passes through to the wrapped client
	if out, err := FilterSQL("SELECT 1"); err != nil || out != "SELECT 1" {
		t.Errorf("FilterSQL(\"SELECT 1\") = (%q, %v), want it unchanged and no error", out, err)
	}
}

// TestErrorsAreToldApartByClass pins what server.py's hint logic keys on:
// PermissionError (isinstance) maps to the write-blocked hint, AssertionError
// to the leading-keyword hint, and neither is ever the other.
func TestErrorsAreToldApartByClass(t *testing.T) {
	_, writeErr := FilterSQL("DROP TABLE t")
	var we *WriteKeywordError
	if !errors.As(writeErr, &we) {
		t.Fatalf("FilterSQL error is %T, want *WriteKeywordError", writeErr)
	}
	var re *ReadOnlyKeywordError
	if errors.As(writeErr, &re) {
		t.Errorf("a WriteKeywordError also reads as ReadOnlyKeywordError")
	}

	_, toolErr := CheckQuery("RENAME TABLE a TO b")
	if !errors.As(toolErr, &re) {
		t.Fatalf("CheckQuery error is %T, want *ReadOnlyKeywordError", toolErr)
	}
	if errors.As(toolErr, &we) {
		t.Errorf("a ReadOnlyKeywordError also reads as WriteKeywordError")
	}
}
