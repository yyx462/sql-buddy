package engine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestAMySQLLineCarriesANonDefaultBudgetAndResetsIt(t *testing.T) {
	s := newStubState()
	db := sql.OpenDB(stubConnector{s})
	defer db.Close()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d := &mysqlDialect{session: newMySQLSession(nil, 60*time.Second), defaultBudget: 60 * time.Second}

	_, cleanup, err := d.prepare(context.Background(), c, 90*time.Second, 89*time.Second, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	if execs := s.view().Execs; len(execs) != 1 || execs[0] != "SET SESSION max_execution_time = 89000" {
		t.Fatalf("execs = %v", execs)
	}
	cleanup()
	if execs := s.view().Execs; len(execs) != 2 || execs[1] != "SET SESSION max_execution_time = 60000" {
		t.Fatalf("execs after the statement = %v", execs)
	}

	_, cleanup, err = d.prepare(context.Background(), c, 60*time.Second, 59*time.Second, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if execs := s.view().Execs; len(execs) != 2 {
		t.Fatalf("the default budget must not cost a statement: %v", execs)
	}

	d.session.maxExecution.Store(false)
	_, cleanup, err = d.prepare(context.Background(), c, 90*time.Second, 90*time.Second, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if execs := s.view().Execs; len(execs) != 2 {
		t.Fatalf("a server without the variable must not be asked again: %v", execs)
	}
}

type rejectingSessionConn struct {
	stubConn
	statements []string
	err        error
}

func (c *rejectingSessionConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.statements = append(c.statements, query)
	return nil, c.err
}

type fixedConnector struct{ conn driver.Conn }

func (c fixedConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }

func (c fixedConnector) Driver() driver.Driver { return stubDriver{} }

func TestAMySQLServerWithoutTheSessionVariablesStillConnects(t *testing.T) {
	conn := &rejectingSessionConn{stubConn: stubConn{s: newStubState()}, err: &mysql.MySQLError{Number: 1193}}
	session := newMySQLSession(fixedConnector{conn}, 60*time.Second)
	ci, err := session.Connect(context.Background())
	if err != nil {
		t.Fatalf("an unknown system variable must not block the line: %v", err)
	}
	ci.Close()
	if len(conn.statements) != 2 {
		t.Fatalf("statements = %v; both variables must be tried once", conn.statements)
	}
	if session.readOnlyMode.Load() || session.maxExecution.Load() {
		t.Fatal("both variables must be marked unsupported")
	}
	if _, err := session.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(conn.statements) != 2 {
		t.Fatalf("statements = %v; an unsupported variable must not be asked for again", conn.statements)
	}
}

func TestAMySQLServerThatRejectsTheVariableForAnotherReasonFailsTheLine(t *testing.T) {
	conn := &rejectingSessionConn{
		stubConn: stubConn{s: newStubState()},
		err:      &mysql.MySQLError{Number: 1045, Message: "Access denied"},
	}
	session := newMySQLSession(fixedConnector{conn}, 60*time.Second)
	if _, err := session.Connect(context.Background()); err == nil {
		t.Fatal("a real error from the session variable must fail the connection")
	}
	if !session.readOnlyMode.Load() {
		t.Fatal("only an unknown variable may be marked unsupported")
	}
}

func TestMySQLReportsItsOwnConnectionAndKillsOnlyThatOne(t *testing.T) {
	s := newStubState()
	db := sql.OpenDB(stubConnector{s})
	defer db.Close()
	d := &mysqlDialect{db: db, session: newMySQLSession(nil, 60*time.Second), defaultBudget: 60 * time.Second}
	s.mu.Lock()
	s.columns, s.data = []string{"id"}, [][]driver.Value{{int64(7)}}
	s.mu.Unlock()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.ping(context.Background(), c)
	c.Close()
	if err != nil || id != 7 {
		t.Fatalf("ping = %d, %v; want the line's own connection id", id, err)
	}
	if statements := s.view().SQL; len(statements) != 1 || statements[0] != "SELECT CONNECTION_ID()" {
		t.Fatalf("ping statement = %v", statements)
	}
	if err := d.abort(context.Background(), 4242); err != nil {
		t.Fatal(err)
	}
	if execs := s.view().Execs; len(execs) != 1 || execs[0] != "KILL QUERY 4242" {
		t.Fatalf("abort statements = %v; want exactly one, for the engine's own connection id", execs)
	}
}
