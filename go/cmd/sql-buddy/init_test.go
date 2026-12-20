package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func initCall(t *testing.T, stdin string, args ...string) (string, string, int) {
	t.Helper()
	var out, errOut strings.Builder
	code := run(args, strings.NewReader(stdin), &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestInitWritesAConfigOnlyItsOwnerCanRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SQL_BUDDY_CONFIG", filepath.Join(dir, "db.ini"))
	out, errOut, code := initCall(t, `[
		{"type": "MySQL", "name": "orders", "host": "127.0.0.1", "port": 13306, "user": "reader", "password": "a-Secret_Passw0rd", "database": "shop"},
		{"type": "clickhouse", "name": "events", "user": "reader", "password": "x"}
	]`, "init", "--json-stdin")
	if code != 0 {
		t.Fatalf("code = %d, out = %q, err = %q", code, out, errOut)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "db.ini"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, want := range []string{"[orders]\ntype = mysql\nhost = 127.0.0.1\nport = 13306\nuser = reader\npassword = a-Secret_Passw0rd\ndatabase = shop\n",
		"[events]\ntype = clickhouse\nhost = 127.0.0.1\nport = 9000\nuser = reader\npassword = x\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("db.ini lacks %q:\n%s", want, content)
		}
	}
	assertOwnerOnly(t, filepath.Join(dir, "db.ini"))
	for _, printed := range []string{out, errOut} {
		if strings.Contains(printed, "a-Secret_Passw0rd") || !strings.Contains(out, "doctor --connect") {
			if printed == out && strings.Contains(printed, "a-Secret_Passw0rd") {
				t.Fatalf("the password was printed back: %q", printed)
			}
		}
	}
}

func TestInitKeepsTheOtherConnectionsAndTightensAnOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.ini")
	t.Setenv("SQL_BUDDY_CONFIG", path)
	old := "[reporting]\ntype = mysql\nhost = db.example\nuser = someone\npassword = theirs\n\n[orders]\ntype = mysql\nhost = old.example\nport = 3306\nuser = old\npassword = old\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := initCall(t, `{"type": "mysql", "name": "orders", "host": "db.example", "user": "reader", "password": "new"}`, "init", "--json-stdin")
	if code != 1 || !strings.Contains(errOut, `add "replace": true`) {
		t.Fatalf("an existing connection must not be overwritten silently: code = %d, err = %q", code, errOut)
	}
	_, _, code = initCall(t, `{"type": "mysql", "name": "orders", "host": "db.example", "user": "reader", "password": "new", "replace": true}`, "init", "--json-stdin")
	if code != 0 {
		t.Fatalf("replace failed: code = %d", code)
	}
	raw, _ := os.ReadFile(path)
	content := string(raw)
	if !strings.Contains(content, "[reporting]\ntype = mysql\nhost = db.example\nuser = someone\npassword = theirs\n") ||
		!strings.Contains(content, "[orders]\ntype = mysql\nhost = db.example\nport = 3306\nuser = reader\npassword = new\n") ||
		strings.Contains(content, "old.example") {
		t.Fatalf("db.ini =\n%s", content)
	}
	assertOwnerOnly(t, path)
}

func TestInitRejectsWhatItCannotWriteSafely(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SQL_BUDDY_CONFIG", dir)
	cases := map[string]string{
		"not json": "not the expected JSON",
		`{"type": "sqlite", "name": "a", "user": "u"}`:               "type must be",
		`{"type": "mysql", "name": "a b]", "user": "u"}`:             "use letters, digits",
		`{"type": "mysql", "name": "a", "user": ""}`:                 "user is required",
		`{"type": "mysql", "name": "a", "user": "u\nx"}`:             "must be one line",
		`{"type": "mysql", "name": "a", "user": "u", "port": 70000}`: "port must be",
	}
	for stdin, want := range cases {
		_, errOut, code := initCall(t, stdin, "init", "--json-stdin")
		if code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("%q: code = %d, err = %q; want it to say %q", stdin, code, errOut, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "db.ini")); !os.IsNotExist(err) {
		t.Fatal("a rejected request must not leave a db.ini behind")
	}
}

func TestAgentsPrintsTheGuideThatShipsInside(t *testing.T) {
	out, _, code := call(t, "agents")
	if code != 0 || !strings.HasPrefix(out, "# SQL Buddy: the guide for agents") || !strings.Contains(out, "jump host") ||
		!strings.Contains(out, "sql-buddy init --json-stdin") || !strings.Contains(out, "CREATE USER") {
		t.Fatalf("agents: code = %d, %d bytes", code, len(out))
	}
}

func assertOwnerOnly(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("%s has mode %o; want 600 so only the owner can read the password", path, mode)
	}
}
