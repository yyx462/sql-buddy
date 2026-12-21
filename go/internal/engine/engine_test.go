package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/shopspring/decimal"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/security"
)

func TestQueryReturnsCompactRows(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	res, err := e.Query(context.Background(), "ck-one", "SELECT n, label FROM t", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(res.Columns, ","), "n,label"; got != want {
		t.Fatalf("columns = %q, want %q", got, want)
	}
	encoded, _ := MarshalCompact(res.Rows)
	if got, want := string(encoded), `[[1,"one"],[2,"two <&>"]]`; got != want {
		t.Fatalf("rows = %s, want %s", got, want)
	}
	if res.RowCount != 2 || res.Truncated {
		t.Fatalf("row_count = %d, truncated = %v", res.RowCount, res.Truncated)
	}
	if view := s.view(); len(view.SQL) != 1 || view.SQL[0] != "SELECT n, label FROM t" {
		t.Fatalf("the statement did not reach the driver unchanged: %q", view.SQL)
	}
}

func TestBudgetClampsToDefaultAndMax(t *testing.T) {
	e := New(filepath.Join(t.TempDir(), "db.ini"), Options{})
	if got, want := e.Budget(0), DefaultTimeout; got != want {
		t.Fatalf("Budget(0) = %s, want %s", got, want)
	}
	if got, want := e.Budget(-5*time.Second), DefaultTimeout; got != want {
		t.Fatalf("Budget(-5s) = %s, want %s", got, want)
	}
	if got, want := e.Budget(30*time.Second), 30*time.Second; got != want {
		t.Fatalf("Budget(30s) = %s, want %s", got, want)
	}
	if got, want := e.Budget(1000*time.Second), MaxTimeout; got != want {
		t.Fatalf("Budget(1000s) = %s, want %s", got, want)
	}
}

func TestBlockedStatementNeverReachesTheDriver(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	for _, statement := range []string{"DROP TABLE t", "RENAME TABLE a TO b", "OPTIMIZE TABLE t", "SET GLOBAL x = 1", "sleep(1)"} {
		_, err := e.Query(context.Background(), "ck-one", statement, 0)
		var fail *Error
		if !errors.As(err, &fail) {
			t.Fatalf("%q: got %v, want an *Error", statement, err)
		}
		if fail.Kind != KindBlocked {
			t.Fatalf("%q: kind = %s, want %s", statement, fail.Kind, KindBlocked)
		}
		if !strings.Contains(fail.Hint, "read-only") {
			t.Fatalf("%q: hint = %q", statement, fail.Hint)
		}
	}
	if view := s.view(); view.Opens != 0 || view.Queries != 0 {
		t.Fatalf("a blocked statement reached the driver: %+v", view)
	}
}

func TestUnknownConnectionAndUnsupportedType(t *testing.T) {
	e, _, _ := newStubEngine(t, stubINI, fastOptions())
	_, err := e.Query(context.Background(), "nope", "SELECT 1", 0)
	var fail *Error
	if !errors.As(err, &fail) || fail.Kind != KindUnknownConnection || !strings.Contains(fail.Hint, "list_connections_tool") {
		t.Fatalf("unknown connection: %v", err)
	}
	_, err = e.Query(context.Background(), "web", "SELECT 1", 0)
	if !errors.As(err, &fail) || fail.Kind != KindUnsupportedType {
		t.Fatalf("http section: %v", err)
	}
	if _, err := e.Query(context.Background(), "ck_one", "SELECT 1", 0); err != nil {
		t.Fatalf("an underscore Connection name must find its dash section: %v", err)
	}
}

func TestHangReturnsAtTheBudgetAsAStatementTimeout(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.hang = true
	s.mu.Unlock()
	start := time.Now()
	_, err := e.Query(context.Background(), "ck-one", "SELECT 1", 300*time.Millisecond)
	elapsed := time.Since(start)
	var fail *Error
	if !errors.As(err, &fail) {
		t.Fatalf("got %v, want an *Error", err)
	}
	if fail.Kind != KindTimeout || fail.Stage != StageStatement {
		t.Fatalf("kind = %s, stage = %s", fail.Kind, fail.Stage)
	}
	if fail.Message != "statement stopped after 0.3 s" {
		t.Fatalf("message = %q", fail.Message)
	}
	if !strings.Contains(fail.Hint, "timeout_s") {
		t.Fatalf("hint = %q", fail.Hint)
	}
	if elapsed < 300*time.Millisecond || elapsed > 900*time.Millisecond {
		t.Fatalf("returned after %s, want about 300 ms", elapsed)
	}
}

func TestTheThirtyThirdCallWaitsForAThirtyTwoLineEdit(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.hang = true
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 32)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.Query(ctx, "ck-one", "SELECT 1", 0)
			errs <- err
		}()
	}
	waitFor(t, "32 statements in flight", func() bool { return s.view().Active == 32 })
	_, err := e.Query(context.Background(), "ck-one", "SELECT 1", 300*time.Millisecond)
	var fail *Error
	if !errors.As(err, &fail) {
		t.Fatalf("33rd call: got %v, want an *Error", err)
	}
	if fail.Kind != KindPoolBusy || fail.MaxPool != 32 || fail.InUse != 32 {
		t.Fatalf("33rd call: kind = %s, max = %d, in use = %d", fail.Kind, fail.MaxPool, fail.InUse)
	}
	if !strings.Contains(fail.Hint, "max_pool") {
		t.Fatalf("hint = %q", fail.Hint)
	}
	cancel()
	wg.Wait()
	close(errs)
	for err := range errs {
		var cancelled *Error
		if !errors.As(err, &cancelled) || cancelled.Kind != KindCancelled {
			t.Fatalf("a released call returned %v, want cancelled", err)
		}
	}
}

func TestTwentyFourStatementsAllRunAtOnce(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.delay = 300 * time.Millisecond
	s.mu.Unlock()
	errs := make(chan error, 24)
	for range 24 {
		go func() {
			_, err := e.Query(context.Background(), "ck-one", "SELECT 1", 2*time.Second)
			errs <- err
		}()
	}
	for range 24 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if peak := s.view().Peak; peak != 24 {
		t.Fatalf("peak statements at once = %d, want 24", peak)
	}
}

func TestAPooledLineThatFailsThePingIsDiscardedAndReplacedOnce(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.pingFirst = true
	s.mu.Unlock()
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	s.setPingErr(0, errors.New("dead line"))
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatalf("the dead line was not replaced: %v", err)
	}
	view := s.view()
	if view.Opens != 2 || view.Closed != 1 {
		t.Fatalf("after the swap: opens = %d, closed = %d; want 2 and 1", view.Opens, view.Closed)
	}
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	if opens := s.view().Opens; opens != 2 {
		t.Fatalf("the dead line stayed in the pool: opens = %d after a third call", opens)
	}
}

func TestAPooledLineTheDriverRejectsIsReplacedOnce(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	s.setResetBad(0)
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatalf("the rejected line was not replaced: %v", err)
	}
	if opens := s.view().Opens; opens != 2 {
		t.Fatalf("opens = %d, want 2", opens)
	}
}

func TestAServerErrorKeepsItsMessageCodeAndHint(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.errFor["1146"] = &mysql.MySQLError{Number: 1146, SQLState: [5]byte{'4', '2', 'S', '0', '2'}, Message: "Table 'shop.orders' doesn't exist"}
	s.mu.Unlock()
	_, err := e.Query(context.Background(), "ck-one", "SELECT 1146", 0)
	var fail *Error
	if !errors.As(err, &fail) {
		t.Fatalf("got %v, want an *Error", err)
	}
	if fail.Kind != KindMissingTable || fail.Code != 1146 || fail.Message != "Table 'shop.orders' doesn't exist" {
		t.Fatalf("kind = %s, code = %d, message = %q", fail.Kind, fail.Code, fail.Message)
	}
	if !strings.Contains(fail.Hint, "find_table") {
		t.Fatalf("hint = %q", fail.Hint)
	}
}

func TestFailureKindsAndHints(t *testing.T) {
	down := Options{PortOpen: func(string) bool { return false }}
	e := New(filepath.Join(t.TempDir(), "db.ini"), down)
	viaTunnel := &target{name: "shop", section: "shop", kind: config.TypeMySQL, host: "127.0.0.1", port: 20011, tunnel: tunnelOwnedByDBTunnel}
	direct := &target{name: "shop", section: "shop", kind: config.TypeClickHouse, host: "db.example", port: 9000}
	refused := &net.OpError{Op: "dial", Err: errors.New("connect: connection refused")}
	cases := []struct {
		name, message, hint string
		err                 error
		target              *target
		stage               Stage
		kind                Kind
		code                int
	}{
		{"mysql syntax", "", "speaks mysql", &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}, viaTunnel, StageStatement, KindSyntax, 1064},
		{"mysql auth", "", "user/password", &mysql.MySQLError{Number: 1045, Message: "Access denied for user 'reader'@'198.51.100.1' (using password: YES)"}, viaTunnel, StageConnect, KindAuth, 1045},
		{"mysql server timeout", "", "database stopped", &mysql.MySQLError{Number: 3024, Message: "Query execution was interrupted, maximum statement execution time exceeded"}, viaTunnel, StageStatement, KindTimeout, 3024},
		{"mysql unknown column", "", "get_table_definition", &mysql.MySQLError{Number: 1054, Message: "Unknown column 'orde_id' in 'field list'"}, viaTunnel, StageStatement, KindUnknownColumn, 1054},
		{"mysql too many connections", "", "at its limit", &mysql.MySQLError{Number: 1040, Message: "Too many connections"}, viaTunnel, StageConnect, KindServerBusy, 1040},
		{"mysql lost connection", "", "connection dropped", &mysql.MySQLError{Number: 2013, Message: "Lost connection to MySQL server during query"}, viaTunnel, StageStatement, KindTransport, 2013},
		{"clickhouse missing table", "Table default.nope doesn't exist. (UNKNOWN_TABLE)", "find_table", &clickhouse.Exception{Code: 60, Message: "DB::Exception: Table default.nope doesn't exist. (UNKNOWN_TABLE)"}, direct, StageStatement, KindMissingTable, 60},
		{"clickhouse unknown column", "", "get_table_definition", &clickhouse.Exception{Code: 47, Message: "DB::Exception: Missing columns: 'orde_id' while processing"}, direct, StageStatement, KindUnknownColumn, 47},
		{"clickhouse timeout", "", "database stopped", &clickhouse.Exception{Code: 159, Message: "DB::Exception: Timeout exceeded: elapsed 2.0 seconds, maximum: 2.0. (TIMEOUT_EXCEEDED)"}, direct, StageStatement, KindTimeout, 159},
		{"clickhouse syntax", "", "speaks clickhouse", &clickhouse.Exception{Code: 62, Message: "DB::Exception: Syntax error (Multi-statements are not allowed)"}, direct, StageStatement, KindSyntax, 62},
		{"clickhouse memory", "", "Memory limit", &clickhouse.Exception{Code: 241, Message: "DB::Exception: Memory limit (for query) exceeded"}, direct, StageStatement, KindQuery, 241},
		{"clickhouse auth", "", "user/password", &clickhouse.Exception{Code: 516, Message: "DB::Exception: Authentication failed: password is incorrect"}, direct, StageConnect, KindAuth, 516},
		{"clickhouse busy by message", "", "at its limit", &clickhouse.Exception{Code: 999, Message: "DB::Exception: Too many simultaneous queries"}, direct, StageConnect, KindServerBusy, 999},
		{"clickhouse stack trace is cut", "Code: 47. DB::Exception: Missing columns: 'x'", "", &clickhouse.Exception{Code: 999, Message: "Code: 47. DB::Exception: Missing columns: 'x'. Stack trace:\n\n0. DB::Exception::Exception"}, direct, StageStatement, KindUnknownColumn, 999},
		{"connection reset", "nothing answers at 127.0.0.1:20011", "", &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, viaTunnel, StageConnect, KindTransport, 0},
		{"unexpected eof", "", "connection dropped", io.ErrUnexpectedEOF, viaTunnel, StageStatement, KindTransport, 0},
		{"cancelled", "cancelled by the caller", "connection was closed", context.Canceled, viaTunnel, StageStatement, KindCancelled, 0},
		{"write keyword", "Write operation blocked", "read-only", &security.WriteKeywordError{SQL: "DROP TABLE t", Keyword: "DROP"}, viaTunnel, StageStatement, KindBlocked, 0},
		{"leading keyword rule", "Query must start with", "read-only", &security.ReadOnlyKeywordError{SQL: "RENAME TABLE a TO b"}, viaTunnel, StageStatement, KindBlocked, 0},
	}
	for _, tc := range cases {
		fail := e.failure(context.Background(), tc.target, tc.stage, tc.err, 60*time.Second, 0, 32)
		if fail.Kind != tc.kind || fail.Code != tc.code {
			t.Errorf("%s: kind = %s, code = %d; want %s, %d", tc.name, fail.Kind, fail.Code, tc.kind, tc.code)
		}
		if tc.message != "" && !strings.Contains(fail.Message, tc.message) {
			t.Errorf("%s: message = %q, want %q", tc.name, fail.Message, tc.message)
		}
		if tc.hint != "" && !strings.Contains(fail.Hint, tc.hint) {
			t.Errorf("%s: hint = %q, want it to contain %q", tc.name, fail.Hint, tc.hint)
		}
	}
	busy := e.failure(context.Background(), viaTunnel, StageConnect, context.DeadlineExceeded, time.Second, 32, 32)
	if busy.Kind != KindPoolBusy || busy.Message != "all 32 connections are in use; gave up after 1 s" {
		t.Fatalf("pool busy: kind = %s, message = %q", busy.Kind, busy.Message)
	}
	refuseErr := e.failure(context.Background(), viaTunnel, StageConnect, refused, time.Second, 0, 32)
	if refuseErr.Kind != KindTransport || !strings.Contains(refuseErr.Hint, "tunnel is down") || !strings.Contains(refuseErr.Hint, "db-tunnel up shop") {
		t.Fatalf("refused: kind = %s, hint = %q", refuseErr.Kind, refuseErr.Hint)
	}
	up := New(filepath.Join(t.TempDir(), "db.ini"), Options{PortOpen: func(string) bool { return true }})
	if hint := up.failure(context.Background(), viaTunnel, StageConnect, refused, time.Second, 0, 32).Hint; !strings.Contains(hint, "tunnel is up") || !strings.Contains(hint, "dropped the connection") {
		t.Fatalf("a tunnel that is up, connection refused: hint = %q", hint)
	}
	// The connect limit ended this wait, so a larger timeout_s would not have helped.
	limited := up.failure(context.Background(), viaTunnel, StageConnect, context.DeadlineExceeded, 15*time.Second, 0, 32).Hint
	if !strings.Contains(limited, "tunnel is up") || !strings.Contains(limited, "within 10 s") || strings.Contains(limited, "timeout_s") {
		t.Fatalf("a tunnel that is up, the connect limit ended the wait: hint = %q", limited)
	}
	// The call's own budget ended this one, so a larger timeout_s helps.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	spent := up.failure(expired, viaTunnel, StageConnect, context.DeadlineExceeded, 15*time.Second, 0, 32).Hint
	if !strings.Contains(spent, "tunnel is up") || !strings.Contains(spent, "slow") || !strings.Contains(spent, "timeout_s") {
		t.Fatalf("a tunnel that is up, the budget ended the wait: hint = %q", spent)
	}
	if hint := up.failure(context.Background(), direct, StageConnect, context.DeadlineExceeded, time.Second, 0, 32).Hint; strings.Contains(hint, "tunnel") {
		t.Fatalf("a direct address must not speak of a tunnel: %q", hint)
	}
	missing := e.newFailure(&target{name: "ck_prod"}, KindUnknownConnection, "No section [ck-prod] in config", "a hint")
	if missing.Error() != "ck_prod: No section [ck-prod] in config" {
		t.Fatalf("Error() = %q", missing.Error())
	}
}

func TestADeadlineMessageNamesTheTimeActuallyWaited(t *testing.T) {
	e := New(filepath.Join(t.TempDir(), "db.ini"), Options{})
	viaTunnel := &target{name: "shop", section: "shop", kind: config.TypeMySQL, host: "127.0.0.1", port: 20011, tunnel: tunnelOwnedByDBTunnel}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	cases := []struct {
		ctx   context.Context
		stage Stage
		inUse int
		msg   string
		kind  Kind
	}{
		{expired, StageConnect, 0, "no answer within 60 s while connecting", KindTimeout},
		{expired, StageStatement, 0, "statement stopped after 60 s", KindTimeout},
		{context.Background(), StageConnect, 0, "no answer within 10 s while connecting", KindTimeout},
		{context.Background(), StageConnect, 32, "all 32 connections are in use; gave up after 1 s", KindPoolBusy},
	}
	for _, tc := range cases {
		fail := e.failure(tc.ctx, viaTunnel, tc.stage, context.DeadlineExceeded, 60*time.Second, tc.inUse, 32)
		if tc.kind == KindPoolBusy {
			fail = e.failure(tc.ctx, viaTunnel, tc.stage, context.DeadlineExceeded, time.Second, tc.inUse, 32)
		}
		if fail.Kind != tc.kind || fail.Message != tc.msg {
			t.Errorf("stage %s, in use %d: kind = %s, message = %q; want %s, %q", tc.stage, tc.inUse, fail.Kind, fail.Message, tc.kind, tc.msg)
		}
	}
}

func TestAPasswordNeverAppearsInAnError(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.errFor["leak"] = errors.New("login stub-password-1 rejected for reader")
	s.mu.Unlock()
	_, err := e.Query(context.Background(), "ck-one", "SELECT 'leak'", 0)
	var fail *Error
	if !errors.As(err, &fail) {
		t.Fatalf("got %v, want an *Error", err)
	}
	for _, text := range []string{fail.Message, fail.Hint, fail.Error()} {
		if strings.Contains(text, "stub-password-1") {
			t.Fatalf("a credential reached the response: %q", text)
		}
	}
	if !strings.Contains(fail.Message, "***") {
		t.Fatalf("the credential was not masked: %q", fail.Message)
	}
}

func TestAStatementTheCallerAbandonsIsStoppedOnTheServer(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.pingFirst = true
	s.hang = true
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, cancelled := e.Query(ctx, "ck-one", "SELECT 1", 0)
	var fail *Error
	if !errors.As(cancelled, &fail) || fail.Kind != KindCancelled {
		t.Fatalf("got %v, want cancelled", cancelled)
	}
	_, timedOut := e.Query(context.Background(), "ck-one", "SELECT 1", 200*time.Millisecond)
	if !errors.As(timedOut, &fail) || fail.Kind != KindTimeout {
		t.Fatalf("got %v, want a timeout", timedOut)
	}
	if aborts := s.view().Aborts; len(aborts) != 2 {
		t.Fatalf("statements to stop on the server = %v; want the two abandoned ones, by their own connection id", aborts)
	}
	s.mu.Lock()
	s.hang = false
	s.mu.Unlock()
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	if aborts := s.view().Aborts; len(aborts) != 2 {
		t.Fatalf("a statement that finished must not be killed: %v", aborts)
	}
}

func TestAStatementThatNeverStartedIsNotKilled(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.openErr = errors.New("tunnel down")
	s.mu.Unlock()
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err == nil {
		t.Fatal("want a connect error")
	}
	if aborts := s.view().Aborts; len(aborts) != 0 {
		t.Fatalf("abort called %v times for a statement that never reached a line", aborts)
	}
}

func TestSanitizeMasksConnectionPasswordsAndEnvironmentSecrets(t *testing.T) {
	e, _, _ := newStubEngine(t, stubINI, fastOptions())
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	if got := e.Sanitize("login stub-password-1 as reader"); got != "login *** as reader" {
		t.Fatalf("Sanitize = %q", got)
	}
	if got := e.Sanitize("stub-password-2 was never loaded"); got != "stub-password-2 was never loaded" {
		t.Fatalf("a password from a section never used = %q", got)
	}
	if _, err := e.Query(context.Background(), "db-two", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	if got := e.Sanitize("stub-password-2 now"); got != "*** now" {
		t.Fatalf("Sanitize after a second Connection = %q", got)
	}
}

func TestACallCancelledByTheCallerReturnsAtOnce(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.hang = true
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := e.Query(ctx, "ck-one", "SELECT 1", 0)
	var fail *Error
	if !errors.As(err, &fail) || fail.Kind != KindCancelled {
		t.Fatalf("got %v, want cancelled", err)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("returned after %s", elapsed)
	}
}

func TestTheRowCapMarksTheResultTruncated(t *testing.T) {
	opts := fastOptions()
	opts.MaxRows = 1
	e, _, _ := newStubEngine(t, stubINI, opts)
	res, err := e.Query(context.Background(), "ck-one", "SELECT n, label FROM t", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 1 || !res.Truncated {
		t.Fatalf("row_count = %d, truncated = %v", res.RowCount, res.Truncated)
	}
}

func TestAConfigEditIsPickedUpWithoutARestart(t *testing.T) {
	e, _, path := newStubEngine(t, stubINI, fastOptions())
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	before := e.pools["ck-one"]
	e.mu.Unlock()
	os.WriteFile(path, []byte(strings.Replace(stubINI, "database = default\n", "database = default\npool = 2\n", 1)+
		"\n[ck-three]\ntype = clickhouse\nhost = db.example\n"), 0o600)
	bumpMtime(t, path)
	if _, err := e.Query(context.Background(), "ck-three", "SELECT 1", 0); err != nil {
		t.Fatalf("the new section was not seen: %v", err)
	}
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	after := e.pools["ck-one"]
	e.mu.Unlock()
	if before == after {
		t.Fatal("a changed Connection kept its old pool")
	}
}

func TestAnUnreadableConfigKeepsTheLastGoodCopy(t *testing.T) {
	e, _, path := newStubEngine(t, stubINI, fastOptions())
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("this line has no section header\n"), 0o600)
	bumpMtime(t, path)
	if _, err := e.Query(context.Background(), "ck-one", "SELECT 1", 0); err != nil {
		t.Fatalf("a broken edit took a working Connection down: %v", err)
	}
	fresh, _, _ := newStubEngine(t, "still no section header\n", fastOptions())
	_, err := fresh.Query(context.Background(), "ck-one", "SELECT 1", 0)
	var fail *Error
	if !errors.As(err, &fail) || fail.Kind != KindConfig {
		t.Fatalf("a broken first config: got %v, want a config error", err)
	}
}

func TestAStatementThatChangesSessionStateDiscardsItsLine(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	if _, err := e.Query(context.Background(), "ck-one", "USE otherdb", 0); err != nil {
		t.Fatal(err)
	}
	if closed := s.view().Closed; closed != 1 {
		t.Fatalf("closed = %d after USE, want 1: the line must not carry the new database to the next caller", closed)
	}
	if _, err := e.Query(context.Background(), "db-two", "SELECT 'reader@example.com'", 0); err != nil {
		t.Fatal(err)
	}
	if closed := s.view().Closed; closed != 1 {
		t.Fatalf("closed = %d after a quoted @, want 1", closed)
	}
	if _, err := e.Query(context.Background(), "db-two", "SELECT @counter := 1", 0); err != nil {
		t.Fatal(err)
	}
	if closed := s.view().Closed; closed != 2 {
		t.Fatalf("closed = %d after a user variable, want 2", closed)
	}
}

func TestTheAddressRuleAndThePoolClamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.ini")
	os.WriteFile(path, []byte(`[ck-prod]
type = clickhouse
persistent_port = 20021
local_port = 10021
host = ignored.example
port = 9000
user = reader
password = stub-password-1
alt_hosts = db-b.example

[db-old]
type = mysql
local_port = 10011

[db-direct]
type = mysql
host = db.example
port = 3307
pool = 40
max_pool = 10

[ck-clash]
type = clickhouse
persistent_port = 10021
local_port = 10021

[ck-badpool]
type = clickhouse
host = db.example
pool = abc

[ck-tiny]
type = clickhouse
host = db.example
pool = 1
max_pool = 1

[ck-zero]
type = clickhouse
host = db.example
pool = 0
`), 0o600)
	e := New(path, Options{})
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tunneled, ignored, err := e.resolve(cfg, "ck_prod")
	if err != nil {
		t.Fatal(err)
	}
	if tunneled.addr() != "127.0.0.1:20021" || tunneled.tunnel != tunnelOwnedByDBTunnel || tunneled.section != "ck-prod" {
		t.Fatalf("persistent_port must win over host:port and local_port: %+v", tunneled)
	}
	if tunneled.pool != DefaultPool || tunneled.maxPool != DefaultMaxPool {
		t.Fatalf("pool = %d, max = %d; want the defaults 8 and 32", tunneled.pool, tunneled.maxPool)
	}
	if strings.Join(ignored, ",") != "alt_hosts" {
		t.Fatalf("ignored keys = %v; values are never kept, only names", ignored)
	}
	python, _, err := e.resolve(cfg, "db-old")
	if err != nil || python.addr() != "127.0.0.1:10011" || python.tunnel != tunnelOwnedByPython {
		t.Fatalf("local_port: %+v, %v", python, err)
	}
	direct, _, err := e.resolve(cfg, "db-direct")
	if err != nil || direct.addr() != "db.example:3307" || direct.tunnel != "" || direct.pool != 10 || direct.maxPool != 10 {
		t.Fatalf("direct: %+v, %v", direct, err)
	}
	if _, _, err := e.resolve(cfg, "ck-clash"); err == nil {
		t.Fatal("persistent_port == local_port must be refused")
	}
	_, _, badPool := e.resolve(cfg, "ck-badpool")
	var fail *Error
	if !errors.As(badPool, &fail) || fail.Kind != KindConfig || strings.Contains(fail.Message, "abc") {
		t.Fatalf("a non-numeric pool: %v", badPool)
	}
	tiny, _, err := e.resolve(cfg, "ck-tiny")
	if err != nil || tiny.pool != 1 || tiny.maxPool != 1 {
		t.Fatalf("tiny: %+v, %v", tiny, err)
	}
	if _, _, err := e.resolve(cfg, "ck-zero"); err == nil {
		t.Fatal("pool = 0 must be refused")
	}
}

func TestOnlyAStatementWithItsOwnSettingsClauseIsLeftUnlocked(t *testing.T) {
	for statement, want := range map[string]bool{
		"SELECT a FROM t SETTINGS join_use_nulls = 1":            true,
		"select * from t settings max_execution_time=300":        true,
		"SELECT 1 SETTINGS a = 1":                                true,
		"WITH x AS (SELECT 1) SELECT * FROM x SETTINGS a=1, b=2": true,
		"SELECT settings FROM t":                                 false,
		"SELECT * FROM t WHERE settings = 1":                     false,
		"SELECT 'SETTINGS a=1' AS literal, \"settings\" FROM t":  false,
		"SELECT `settings` FROM t /* SETTINGS a=1 */":            false,
		"-- SETTINGS a=1\nSELECT 1":                              false,
		"SELECT 1 -- SETTINGS a=1":                               false,
		"SELECT 1":                                               false,
	} {

		if got := SettingsClauseAt(statement) >= 0; got != want {
			t.Errorf("SettingsClauseAt(%q) = %d, want a clause: %v", statement, SettingsClauseAt(statement), want)
		}
	}
}

func tunnelStandIn(t *testing.T) (dir, record string) {
	t.Helper()
	dir = t.TempDir()
	record = filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> \"" + record + "\"\necho \"ck-refused: up\"\n"
	if err := os.WriteFile(filepath.Join(dir, tunnelTool), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir, record
}

func TestTunnelAutoUpRunsDBTunnelOnceAndRetries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the db-tunnel stand-in below is a POSIX shell script")
	}
	_, record := tunnelStandIn(t)
	ini := filepath.Join(t.TempDir(), "db.ini")
	os.WriteFile(ini, []byte(fmt.Sprintf(
		"[ck-refused]\ntype = clickhouse\nhost = db.example\npersistent_port = %d\ntunnel_auto_up = true\n", freePort(t))), 0o600)
	opts := fastOptions()
	opts.MaxTimeout = 30 * time.Second
	e := New(ini, opts)
	s := newStubState()
	opens := 0
	e.open = func(tg target, o *Options) (dialect, *sql.DB, error) {
		opens++
		if opens == 1 {
			return openClickHouse(tg, o)
		}
		db := sql.OpenDB(stubConnector{s})
		db.SetMaxOpenConns(tg.maxPool)
		db.SetMaxIdleConns(tg.pool)
		return &stubDialect{s: s}, db, nil
	}
	defer e.Close()
	res, err := e.Query(context.Background(), "ck-refused", "SELECT 1", 20*time.Second)
	if err != nil {
		t.Fatalf("the retry after db-tunnel up did not succeed: %v", err)
	}
	if res.RowCount != 2 || opens != 2 {
		t.Fatalf("rows = %d, pools opened = %d; want 2 and 2", res.RowCount, opens)
	}
	calls, _ := os.ReadFile(record)
	if string(calls) != "up ck-refused\n" {
		t.Fatalf("db-tunnel was called as %q; want exactly once with the section name", calls)
	}
}

func TestWithoutTunnelAutoUpTheRefusedTunnelStaysAnError(t *testing.T) {
	_, record := tunnelStandIn(t)
	ini := filepath.Join(t.TempDir(), "db.ini")
	os.WriteFile(ini, []byte(fmt.Sprintf(
		"[ck-refused]\ntype = clickhouse\nhost = db.example\npersistent_port = %d\n", freePort(t))), 0o600)
	e := New(ini, fastOptions())
	defer e.Close()
	_, err := e.Query(context.Background(), "ck-refused", "SELECT 1", 0)
	var fail *Error
	if !errors.As(err, &fail) || fail.Kind != KindTransport || !strings.Contains(fail.Hint, "db-tunnel up ck-refused") {
		t.Fatalf("got %v, want a transport error naming the command", err)
	}
	if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
		t.Fatal("db-tunnel must not run unless tunnel_auto_up is set")
	}
}

func TestValuesAreJSONReady(t *testing.T) {
	day := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	stamp := time.Date(2026, 12, 18, 16, 56, 0, 123456000, time.UTC)
	cases := []struct {
		in   any
		want string
	}{
		{nil, "null"},
		{int64(-5), "-5"},
		{uint64(18446744073709551615), "18446744073709551615"},
		{[]byte("text"), `"text"`},
		{day, `"2026-12-18"`},
		{stamp, `"2026-12-18 16:56:00.123456"`},
		{math.NaN(), `"nan"`},
		{math.Inf(-1), `"-inf"`},
		{decimal.RequireFromString("12.50"), "12.5"},
		{decimal.RequireFromString("123456789012345678.9"), `"123456789012345678.9"`},
		{"plain", `"plain"`},
	}
	for _, tc := range cases {
		got, err := MarshalCompact([]any{jsonValue(tc.in)})
		if err != nil {
			t.Fatal(err)
		}
		if want := "[" + tc.want + "]"; string(got) != want {
			t.Errorf("jsonValue(%v) = %s, want %s", tc.in, got, want)
		}
	}
	if got := decimalColumnValue("12.34"); got != 12.34 {
		t.Fatalf("decimal column value = %v (%T)", got, got)
	}
	if got := decimalColumnValue("not-a-number"); got != "not-a-number" {
		t.Fatalf("decimal column value = %v", got)
	}
	if !isDecimalTypeName("Nullable(Decimal(18, 2))") || isDecimalTypeName("String") {
		t.Fatal("decimal type names")
	}
	if got, want := fmt.Sprint(clickHouseSeconds(time.Duration(59.9874*float64(time.Second)))), "59.988"; got != want {
		t.Fatalf("clickHouseSeconds = %s, want %s", got, want)
	}
	if got := clickHouseSeconds(time.Microsecond); got != 0.001 {
		t.Fatalf("clickHouseSeconds floor = %s", fmt.Sprint(got))
	}
}

func TestTheSettingsClausePositionIsWhereItStarts(t *testing.T) {
	statement := "SELECT a FROM t WHERE b = 'SETTINGS c=1' SETTINGS d = 2"
	if got := SettingsClauseAt(statement); got != len("SELECT a FROM t WHERE b = 'SETTINGS c=1' ") {
		t.Fatalf("SettingsClauseAt = %d, clause starts at %d", got, len("SELECT a FROM t WHERE b = 'SETTINGS c=1' "))
	}
}
