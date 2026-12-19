// Package security holds the two safety layers every SQL Buddy path crosses
// before anything reaches a database or a log:
//
//   - the read-only guard — the Locked layer of UBIQUITOUS_LANGUAGE.md, ported
//     from connections/readonly.py plus the tool-layer rule in db_query.py
//     (this file);
//   - the secret redaction ported from db_security.py (redact.go).
//
// This file is a behaviour-for-behaviour port. The two checks, their keyword
// lists and their error texts are the Python tool's, so the shadow run (ADR
// 0006) sees the same Query accepted or rejected with the same message from
// either implementation. readonly_test.go replays verdicts recorded from the
// Python code; change a rule here only together with the Python side.
package security

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yyx462/sql-buddy/go/internal/pystr"
)

// writeKeywords are the SQL verbs that mutate state. Matched as whole words
// (case-insensitive) against a Query that does not begin with a read-only
// keyword. The order matters once: CREATE is checked before the verbs after
// it, and its SHOW exception only skips CREATE itself.
var writeKeywords = [...]string{
	"INSERT", "UPDATE", "DELETE", "DROP", "CREATE", "ALTER",
	"TRUNCATE", "REPLACE", "MERGE", "CALL", "EXEC", "EXECUTE",
	"GRANT", "REVOKE", "LOCK", "UNLOCK", "SET GLOBAL",
	"KILL", "LOAD DATA", "START TRANSACTION", "BEGIN",
}

// readOnlyKeywords are the verbs a Query may begin with for the Locked layer
// to pass it without a keyword scan. A Query that starts with one is a read
// by construction, so a Write keyword inside it — a string literal, a column
// named update_log — is never mistaken for a write.
var readOnlyKeywords = [...]string{
	"SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN",
	"USE", "WITH", "EXISTS", "CHECK", "HELP",
}

// toolKeywords are the verbs an agent's Query must begin with before any tool
// runs it (db_query._is_query_allowed). A strict subset of
// readOnlyKeywords: CHECK and HELP pass the Locked layer but no tool will
// issue them. This rule, not the keyword list, is what stops statements the
// list does not name (RENAME, OPTIMIZE, SYSTEM, SET, ATTACH, …).
var toolKeywords = [...]string{
	"SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "USE", "WITH", "EXISTS",
}

// WriteKeywordError reports a Query the Locked layer rejected because it is a
// write: the port of the PermissionError connections/readonly.py raises.
// server.py's hint logic maps it to the "write operations are blocked by
// design" hint; the MCP tools check for it with errors.As.
type WriteKeywordError struct {
	// SQL is the blocked Query, unchanged.
	SQL string
	// Keyword is the Write keyword that tripped the Locked layer.
	Keyword string
}

func (e *WriteKeywordError) Error() string {
	return "Write operation blocked by sql-buddy's read-only guard. " +
		"Only READ queries are allowed. Blocked SQL: " + pystr.Prefix(e.SQL, 100) + "..."
}

// ReadOnlyKeywordError reports a Query that does not begin with a Read-only
// keyword: the port of the AssertionError db_query.execute_limit_query raises
// before it touches a Connection. server.py's hint logic maps it to the
// "Only SELECT/SHOW/… are allowed" hint.
type ReadOnlyKeywordError struct {
	// SQL is the rejected Query, unchanged.
	SQL string
}

func (e *ReadOnlyKeywordError) Error() string {
	return "Query must start with: SELECT, SHOW, DESCRIBE, DESC, EXPLAIN, " +
		"USE, WITH, or EXISTS. Got: " + pystr.Prefix(pystr.Upper(pystr.Strip(e.SQL)), 50)
}

// IsWriteOperation reports whether the Locked layer treats sql as a write:
// connections.readonly._is_write_operation.
func IsWriteOperation(sql string) bool {
	upper := pystr.Upper(pystr.Strip(sql))
	for _, keyword := range readOnlyKeywords {
		if strings.HasPrefix(upper, keyword) {
			return false
		}
	}
	for _, keyword := range writeKeywords {
		if !containsWord(upper, keyword) {
			continue
		}
		if keyword == "CREATE" && strings.Contains(upper, "SHOW") {
			continue // SHOW CREATE TABLE reads a Schema; it does not write one
		}
		return true
	}
	return false
}

// FilterSQL passes sql through unchanged, or rejects it with a
// *WriteKeywordError when the Locked layer treats it as a write. It is the
// seam every statement crosses right before the driver sends it — internal
// SQL included — the port of connections.readonly._filter_sql.
func FilterSQL(sql string) (string, error) {
	if IsWriteOperation(sql) {
		return "", &WriteKeywordError{SQL: sql, Keyword: writeKeyword(sql)}
	}
	return sql, nil
}

// IsQueryAllowed reports whether sql begins with a Read-only keyword an
// agent's Query may begin with: db_query._is_query_allowed.
func IsQueryAllowed(sql string) bool {
	upper := pystr.Upper(pystr.Strip(sql))
	for _, keyword := range toolKeywords {
		if strings.HasPrefix(upper, keyword) {
			return true
		}
	}
	return false
}

// CheckQuery is the gate a tool applies to an agent's Query before anything
// else: first the leading-keyword rule (a *ReadOnlyKeywordError), then the
// Locked layer's keyword scan (a *WriteKeywordError). On success it returns
// sql unchanged.
func CheckQuery(sql string) (string, error) {
	if !IsQueryAllowed(sql) {
		return "", &ReadOnlyKeywordError{SQL: sql}
	}
	return FilterSQL(sql)
}

// writeKeyword names the first Write keyword the scan trips on; "" when none.
func writeKeyword(sql string) string {
	upper := pystr.Upper(pystr.Strip(sql))
	for _, keyword := range writeKeywords {
		if containsWord(upper, keyword) && !(keyword == "CREATE" && strings.Contains(upper, "SHOW")) {
			return keyword
		}
	}
	return ""
}

// containsWord reports whether keyword occurs in upper as a whole word — the
// `\bkeyword\b` of the Python guard, whose \b counts any Unicode letter,
// digit or underscore as a word character (Go's regexp \b is ASCII-only, so
// `ÉINSERT` and `表INSERT` would otherwise split where Python does not).
func containsWord(upper, keyword string) bool {
	for i := 0; ; {
		j := strings.Index(upper[i:], keyword)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(keyword)
		before, _ := utf8.DecodeLastRuneInString(upper[:start])
		after, _ := utf8.DecodeRuneInString(upper[end:])
		if (start == 0 || !isWordChar(before)) && (end == len(upper) || !isWordChar(after)) {
			return true
		}
		i = end
	}
}

func isWordChar(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
