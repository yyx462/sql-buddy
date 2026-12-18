package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// writeINI writes a scratch db.ini with fake values and returns its dir.
func writeINI(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadReturnsOneConnectionPerSection(t *testing.T) {
	// A UTF-8 BOM (as Windows editors write it) must not leak into the first
	// section name, and keys are case-insensitive like configparser's.
	dir := writeINI(t, "\ufeff[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"User = reader\n"+
		"password = fake-password-1\n"+
		"\n"+
		"[mysql]\n"+
		"type = mysql\n"+
		"host = db.example\n"+
		"user = report_ro\n"+
		"password = fake-password-2\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Connections) != 2 {
		t.Fatalf("want 2 connections, got %d", len(cfg.Connections))
	}
	ck := cfg.Connections["ck"]
	if ck == nil {
		t.Fatal("connection \"ck\" missing")
	}
	if ck.Name != "ck" || ck.Type != TypeClickHouse {
		t.Fatalf("ck = %q type %q", ck.Name, ck.Type)
	}
	if got := ck.Values["host"]; got != "db.example" {
		t.Errorf("ck host = %q", got)
	}
	if got := ck.Values["user"]; got != "reader" {
		t.Errorf("ck user (written as \"User\") = %q", got)
	}
	if got := ck.Values["password"]; got != "fake-password-1" {
		t.Errorf("ck password = %q", got)
	}
	my := cfg.Connections["mysql"]
	if my == nil {
		t.Fatal("connection \"mysql\" missing")
	}
	if my.Type != TypeMySQL {
		t.Errorf("mysql type = %q", my.Type)
	}
	if got := my.Values["password"]; got != "fake-password-2" {
		t.Errorf("mysql password = %q", got)
	}
}

func TestDriverDefaultsAreAppliedAndOverridden(t *testing.T) {
	dir := writeINI(t, "[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"\n"+
		"[tuned]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"port = 19100\n"+
		"connect_timeout = 3\n"+
		"send_receive_timeout = 30\n"+
		"\n"+
		"[mysql]\n"+
		"type = mysql\n"+
		"host = db.example\n"+
		"\n"+
		"[db_fast]\n"+
		"type = mysql\n"+
		"host = db.example\n"+
		"port = 13306\n"+
		"connect_timeout = 2\n"+
		"read_timeout = 15\n"+
		"write_timeout = 20\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// The documented defaults: manager.py _create_clickhouse_client /
	// _create_mysql_client.
	want := map[string]map[string]string{
		"ck":      {"port": "9000", "connect_timeout": "10", "send_receive_timeout": "900"},
		"tuned":   {"port": "19100", "connect_timeout": "3", "send_receive_timeout": "30"},
		"mysql":   {"port": "3306", "connect_timeout": "10", "read_timeout": "900", "write_timeout": "900"},
		"db_fast": {"port": "13306", "connect_timeout": "2", "read_timeout": "15", "write_timeout": "20"},
	}
	for name, kv := range want {
		c := cfg.Connections[name]
		if c == nil {
			t.Fatalf("connection %q missing", name)
		}
		for k, v := range kv {
			if got := c.Values[k]; got != v {
				t.Errorf("[%s] %s = %q, want %q", name, k, got, v)
			}
		}
	}
}

func TestKeysTheDriverDoesNotAcceptAreDropped(t *testing.T) {
	// Same shape as tests/test_ini_foreign_keys.py: db-tunnel's keys and a
	// typo sit next to real driver keys in a shared db.ini.
	dir := writeINI(t, "[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"local_port = 10021\n"+
		"persistent_port = 20021\n"+
		"some_future_tool_key = whatever\n"+
		"connect_timeout = 3\n"+
		"\n"+
		"[mysql]\n"+
		"type = mysql\n"+
		"host = db.example\n"+
		"persistent_port = 20095\n"+
		"some_future_tool_key = whatever\n"+
		"typo_key = S3CRET-value-must-not-leak\n"+
		"password = S3CRET-value-must-not-leak\n"+
		"read_timeout = 30\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	ck := cfg.Connections["ck"]
	for _, foreign := range []string{"local_port", "persistent_port", "some_future_tool_key", "type"} {
		if _, kept := ck.Values[foreign]; kept {
			t.Errorf("[ck] foreign key %q was forwarded", foreign)
		}
	}
	// Driver keys survive, with the default port filled in.
	for k, v := range map[string]string{"host": "db.example", "connect_timeout": "3", "port": "9000"} {
		if got := ck.Values[k]; got != v {
			t.Errorf("[ck] %s = %q, want %q", k, got, v)
		}
	}
	if want := []string{"local_port", "persistent_port", "some_future_tool_key", "type"}; !slices.Equal(ck.Dropped, want) {
		t.Errorf("[ck] dropped = %v, want %v", ck.Dropped, want)
	}

	my := cfg.Connections["mysql"]
	for _, foreign := range []string{"persistent_port", "some_future_tool_key", "typo_key", "type"} {
		if _, kept := my.Values[foreign]; kept {
			t.Errorf("[mysql] foreign key %q was forwarded", foreign)
		}
	}
	// The password is a driver key and is kept; the dropped list names keys
	// only — a value may be a password.
	if got := my.Values["password"]; got != "S3CRET-value-must-not-leak" {
		t.Errorf("[mysql] password = %q", got)
	}
	if want := []string{"persistent_port", "some_future_tool_key", "type", "typo_key"}; !slices.Equal(my.Dropped, want) {
		t.Errorf("[mysql] dropped = %v, want %v", my.Dropped, want)
	}
	for _, name := range my.Dropped {
		if strings.Contains(name, "S3CRET") {
			t.Errorf("dropped list carries a value: %q", name)
		}
	}
}

func TestConnectionTypeFallsBackToTheSectionNamePrefix(t *testing.T) {
	dir := writeINI(t, "[ck-legacy]\n"+
		"host = db.example\n"+
		"\n"+
		"[db01]\n"+
		"host = db.example\n"+
		"\n"+
		"[MariaDB]\n"+
		"type = MariaDB\n"+
		"host = db.example\n"+
		"\n"+
		"[queue]\n"+
		"host = db.example\n")

	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), "Unknown connection type for [queue]") {
		t.Fatalf("want unknown-type error for [queue], got %v", err)
	}
	if strings.Contains(err.Error(), "db.example") {
		t.Errorf("error carries a value: %v", err)
	}

	// Same file without the unresolvable section loads; older sections keep
	// working off their name prefix, and `mariadb` speaks MySQL.
	dir = writeINI(t, "[ck-legacy]\n"+
		"host = db.example\n"+
		"\n"+
		"[db01]\n"+
		"host = db.example\n"+
		"\n"+
		"[MariaDB]\n"+
		"type = MariaDB\n"+
		"host = db.example\n")
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	legacy := cfg.Connections["ck-legacy"]
	if legacy.Type != TypeClickHouse {
		t.Errorf("ck-legacy type = %q", legacy.Type)
	}
	if got := legacy.Values["port"]; got != "9000" {
		t.Errorf("ck-legacy port = %q (clickhouse default not applied)", got)
	}
	if _, kept := legacy.Values["read_timeout"]; kept {
		t.Errorf("ck-legacy carries the MySQL-only read_timeout default")
	}
	db01 := cfg.Connections["db01"]
	if db01.Type != TypeMySQL {
		t.Errorf("db01 type = %q", db01.Type)
	}
	if got := db01.Values["port"]; got != "3306" {
		t.Errorf("db01 port = %q (mysql default not applied)", got)
	}
	mdb := cfg.Connections["MariaDB"]
	if mdb.Type != "mariadb" {
		t.Errorf("MariaDB type = %q, want lower-cased \"mariadb\"", mdb.Type)
	}
	if got := mdb.Values["read_timeout"]; got != "900" {
		t.Errorf("MariaDB read_timeout = %q (mysql defaults not applied)", got)
	}
}

func TestEnvOverrideNamesTheFileOrItsDirAndIsStrict(t *testing.T) {
	dir := writeINI(t, "[ck]\ntype = clickhouse\nhost = db.example\n")
	file := filepath.Join(dir, FileName)

	t.Setenv(EnvOverride, dir) // a directory holding db.ini
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with %s=<dir>: %v", EnvOverride, err)
	}
	if cfg.Path != file {
		t.Errorf("Path = %q, want %q", cfg.Path, file)
	}
	if cfg.Connections["ck"] == nil {
		t.Error("connection \"ck\" missing under the env override")
	}

	t.Setenv(EnvOverride, file) // the file itself
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load with %s=<file>: %v", EnvOverride, err)
	}
	if cfg.Path != file {
		t.Errorf("Path = %q, want %q", cfg.Path, file)
	}

	// Explicit means explicit: a missing override is an error, never a
	// silent fallback to the per-user dir.
	t.Setenv(EnvOverride, filepath.Join(dir, "missing.ini"))
	if _, err = Load(""); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load with a missing %s: got %v, want fs.ErrNotExist", EnvOverride, err)
	}
}

func TestDefaultDirMatchesPlatformdirs(t *testing.T) {
	// platformdirs.user_config_dir("sql-buddy") on each OS — the Python
	// tool's per-user config dir. Both tools must resolve the same file.
	t.Setenv(EnvOverride, "")
	var want string
	switch runtime.GOOS {
	case "windows":
		t.Setenv("USERPROFILE", `C:\Users\tester`)
		t.Setenv("LOCALAPPDATA", `C:\Users\tester\AppData\Local`)
		want = `C:\Users\tester\AppData\Local\sql-buddy\sql-buddy`
	case "darwin":
		t.Setenv("HOME", "/Users/tester")
		want = "/Users/tester/Library/Application Support/sql-buddy"
	default:
		// platformdirs' Unix reader ignores XDG_CONFIG_HOME.
		t.Setenv("HOME", "/home/tester")
		t.Setenv("XDG_CONFIG_HOME", "/home/tester/.xdg")
		want = "/home/tester/.config/sql-buddy"
	}
	if got := DefaultDir(); got != want {
		t.Errorf("DefaultDir() = %q, want %q", got, want)
	}
	if got, want := Path(), filepath.Join(want, FileName); got != want {
		t.Errorf("Path() = %q, want %q", got, want)
	}

	// `~` expands, and an existing directory resolves to the db.ini in it.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(EnvOverride, filepath.Join("~", "override"))
	if got, want := Path(), filepath.Join(home, "override"); got != want {
		t.Errorf("Path() with %s=~/override (no such dir) = %q, want %q", EnvOverride, got, want)
	}
	if err := os.Mkdir(filepath.Join(home, "override"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := Path(), filepath.Join(home, "override", FileName); got != want {
		t.Errorf("Path() with %s=~/override (existing dir) = %q, want %q", EnvOverride, got, want)
	}
}

func TestMissingFileIsAnErrorNamingThePath(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(dir)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load(empty dir): got %v, want fs.ErrNotExist", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(dir, FileName)) {
		t.Errorf("error does not name the missing file: %v", err)
	}
}

func TestErrorsNeverCarryAValue(t *testing.T) {
	// A malformed line may be a password missing its `=`; the error cites
	// the line, never its text.
	dir := writeINI(t, "[ck]\n"+
		"type = clickhouse\n"+
		"password S3CRET-value-must-not-leak\n"+
		"host db.example\n")
	_, err := Load(dir)
	if err == nil {
		t.Fatal("want a parse error")
	}
	if strings.Contains(err.Error(), "S3CRET") || strings.Contains(err.Error(), "db.example") {
		t.Errorf("parse error carries a value: %v", err)
	}
	if !strings.Contains(err.Error(), "line 3") {
		t.Errorf("parse error does not cite the line: %v", err)
	}
}

func TestEnvPrefixedValuesResolveFromTheEnvironment(t *testing.T) {
	dir := writeINI(t, "[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"password = $env:SB_TEST_PASSWORD\n")

	t.Setenv("SB_TEST_PASSWORD", "fake-from-env")
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Connections["ck"].Values["password"]; got != "fake-from-env" {
		t.Errorf("password = %q, want the environment's value", got)
	}

	// An unset variable is an error naming the variable — the value in the
	// file is only a reference, so there is nothing to redact, but the
	// message still carries nothing from the file beyond that name.
	const missing = "SB_TEST_UNSET_FOR_THIS_TEST"
	t.Setenv(missing, "x")
	os.Unsetenv(missing)
	dir = writeINI(t, "[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"password = $env:"+missing+"\n")
	_, err = Load(dir)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("want an error naming %s, got %v", missing, err)
	}
	if strings.Contains(err.Error(), "db.example") {
		t.Errorf("error carries a value: %v", err)
	}
}

func TestDefaultSectionAppliesToEveryConnection(t *testing.T) {
	dir := writeINI(t, "[DEFAULT]\n"+
		"user = reader\n"+
		"connect_timeout = 4\n"+
		"persistent_port = 20021\n"+
		"\n"+
		"[ck]\n"+
		"type = clickhouse\n"+
		"host = db.example\n"+
		"\n"+
		"[mysql]\n"+
		"type = mysql\n"+
		"host = db.example\n"+
		"connect_timeout = 7\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Connections) != 2 {
		t.Fatalf("want 2 connections (DEFAULT is not one), got %d", len(cfg.Connections))
	}
	ck, my := cfg.Connections["ck"], cfg.Connections["mysql"]
	if ck.Values["user"] != "reader" || my.Values["user"] != "reader" {
		t.Errorf("DEFAULT user not applied: ck=%q mysql=%q", ck.Values["user"], my.Values["user"])
	}
	if ck.Values["connect_timeout"] != "4" || my.Values["connect_timeout"] != "7" {
		t.Errorf("connect_timeout: ck=%q (DEFAULT), mysql=%q (own)", ck.Values["connect_timeout"], my.Values["connect_timeout"])
	}
	// A foreign key inherited from DEFAULT is dropped per connection too.
	for name, c := range cfg.Connections {
		if _, kept := c.Values["persistent_port"]; kept {
			t.Errorf("[%s] DEFAULT's persistent_port was forwarded", name)
		}
		if !slices.Contains(c.Dropped, "persistent_port") {
			t.Errorf("[%s] dropped = %v, want persistent_port named", name, c.Dropped)
		}
	}
}
