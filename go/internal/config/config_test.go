package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// writeINI writes a scratch db.ini with fake values and returns its path.
// Nothing here touches the real db.ini: every test resolves its own file.
func writeINI(t *testing.T, body string) string {
	t.Helper()
	return writeBytes(t, []byte(body))
}

func writeBytes(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, body string) *File {
	t.Helper()
	f, err := LoadFile(writeINI(t, body))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	return f
}

// kv is the [key, value] shape the expected tables below are written in.
type kv = [2]string

func sectionKV(t *testing.T, f *File, name string) []kv {
	t.Helper()
	s, err := f.Section(name)
	if err != nil {
		t.Fatalf("Section(%q): %v", name, err)
	}
	out := make([]kv, 0, len(s.Keys()))
	for _, p := range s.Keys() {
		out = append(out, kv{p.Key, p.Value})
	}
	return out
}

// oracleINI exercises every configparser rule db.ini relies on. The expected
// values were recorded from connections.config_util.read_config (CPython
// 3.13), not derived: full-line comments, `key: value`, a `=` inside a value,
// multi-line values with blank lines and a comment inside, an indented
// `key = value` that is therefore a continuation, [DEFAULT], key
// case-folding, and a section header with trailing junk.
const oracleINI = "[ssh:prod]\n" +
	"host = bastion.example.com       # inline stays\n" +
	"port: 22222\n" +
	"key  = ~/.ssh/id_ed25519   ; also stays\n" +
	"[ck]\n" +
	"type = clickhouse\n" +
	"empty =\n" +
	"multi = line one\n" +
	"  line two\n" +
	"\n" +
	"  line after blank\n" +
	"# a comment inside the value is dropped\n" +
	"  last line\n" +
	"   indented-key = indented value\n" +
	"[DEFAULT]\n" +
	"user = reader\n" +
	"[ck-two]\n" +
	"TYPE = MySQL\n" +
	"host = db.example\n" +
	"[weird]\n" +
	"key: a=b\n" +
	"url = http://db.example:9000/x\n" +
	"[a] junk\n" +
	"x = 1\n"

var oracleSections = map[string][]kv{
	"ssh:prod": {
		{"host", "bastion.example.com       # inline stays"},
		{"port", "22222"},
		{"key", "~/.ssh/id_ed25519   ; also stays"},
		{"user", "reader"}, // from [DEFAULT], listed after the section's own keys
	},
	"ck": {
		{"type", "clickhouse"},
		{"empty", ""},
		{"multi", "line one\nline two\n\nline after blank\nlast line\nindented-key = indented value"},
		{"user", "reader"},
	},
	"ck-two": {
		{"type", "MySQL"}, // the key is lower-cased, the value is not
		{"host", "db.example"},
		{"user", "reader"},
	},
	"weird": {
		{"key", "a=b"}, // the first delimiter wins: `key: a=b`
		{"url", "http://db.example:9000/x"},
		{"user", "reader"},
	},
	"a": { // `[a] junk` is section "a"
		{"x", "1"},
		{"user", "reader"},
	},
}

func TestLoadFileReadsWhatConfigparserReads(t *testing.T) {
	f := mustLoad(t, oracleINI)
	if got, want := f.Sections(), []string{"ssh:prod", "ck", "ck-two", "weird", "a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Sections() = %q, Python says %q", got, want)
	}
	for name, want := range oracleSections {
		if got := sectionKV(t, f, name); !reflect.DeepEqual(got, want) {
			t.Errorf("[%s] keys = %q, Python says %q", name, got, want)
		}
	}
	// `in cfg` answers for DEFAULT and for real sections; the name is
	// case-sensitive; DEFAULT is not listed as a section.
	for name, want := range map[string]bool{"ck": true, "DEFAULT": true, "nope": false, "CK": false} {
		if got := f.HasSection(name); got != want {
			t.Errorf("HasSection(%q) = %v, want %v", name, got, want)
		}
	}
	// Get finds a key whatever its case in the file, and falls through to
	// [DEFAULT]; a missing key is reported as absent, not "".
	s, _ := f.Section("ck-two")
	if v, ok := s.Get("type"); !ok || v != "MySQL" {
		t.Errorf("[ck-two] type = (%q, %v), want (%q, true)", v, ok, "MySQL")
	}
	if v, ok := s.Get("user"); !ok || v != "reader" {
		t.Errorf("[ck-two] user from [DEFAULT] = (%q, %v), want (%q, true)", v, ok, "reader")
	}
	if _, ok := s.Get("nope"); ok {
		t.Errorf("[ck-two] nope reported present")
	}

	// A UTF-8 BOM, as Windows editors write it, is stripped before parsing
	// (read_config decodes with utf-8-sig first): the first section name
	// does not carry it.
	bommed := mustLoad(t, "\ufeff"+oracleINI)
	if got, want := bommed.Sections(), f.Sections(); !reflect.DeepEqual(got, want) {
		t.Errorf("Sections() with a BOM = %q, want %q", got, want)
	}
}

func TestConfigparserEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		body string
		want map[string][]kv
	}{
		// An indented `key = value` after an option is a continuation of
		// that option's value, not a new key — also under CRLF line endings.
		{"crlf and tab-indented continuation", "[a]\r\nk = v\r\n\tm = w\r\n", map[string][]kv{"a": {{"k", "v\nm = w"}}}},
		{"indented header is not a header inside a value", "[a]\nk = 1\n    [b]\n", map[string][]kv{"a": {{"k", "1\n[b]"}}}},
		{"an indented section header still starts a section", "  [a]\nk = 1\n  cont\n", map[string][]kv{"a": {{"k", "1\ncont"}}}},
		{"a semicolon mid-line is not a comment", "[a]\nk = a ; b\n", map[string][]kv{"a": {{"k", "a ; b"}}}},
		{"comment-only file has no sections", "# nothing\n; here\n", map[string][]kv{}},
		{"empty file has no sections", "", map[string][]kv{}},
		{"only DEFAULT", "[DEFAULT]\nuser = reader\n", map[string][]kv{}},
		{"DEFAULT applies to sections defined before it", "[a]\nx = 1\n[DEFAULT]\nuser = reader\n", map[string][]kv{"a": {{"x", "1"}, {"user", "reader"}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := LoadFile(writeINI(t, c.body))
			if err != nil {
				t.Fatalf("LoadFile: %v", err)
			}
			var names []string
			if len(c.want) > 0 {
				names = f.Sections()
			}
			if len(names) != len(c.want) {
				t.Fatalf("Sections() = %q, Python says %d sections", names, len(c.want))
			}
			for _, name := range names {
				if got := sectionKV(t, f, name); !reflect.DeepEqual(got, c.want[name]) {
					t.Errorf("[%s] keys = %q, Python says %q", name, got, c.want[name])
				}
			}
		})
	}
}

func TestParseErrorsMatchPythonWithoutEchoingTheLine(t *testing.T) {
	// Python raises for each of these. Its messages quote the offending line
	// — a malformed password line would come back to the agent in the error
	// JSON — so the Go reader keeps the class, the line number and the
	// wording, and withholds the content (ADR 0006).
	cases := []struct {
		name     string
		body     string
		wantMsg  string
		notInMsg []string
	}{
		{"duplicate option", "[a]\nk = 1\nk = 2\n",
			"While reading from '<string>' [line  3]: option 'k' in section 'a' already exists", nil},
		{"duplicate section", "[a]\nk = 1\n[a]\n",
			"While reading from '<string>' [line  3]: section 'a' already exists", nil},
		{"content before the first header", "password = S3CRET-value-must-not-leak\n[a]\n",
			"File contains no section headers.\nfile: '<string>', line: 1\n",
			[]string{"S3CRET"}},
		{"unclosed header", "[a\nk = 1\n",
			"File contains no section headers.\nfile: '<string>', line: 1\n", nil},
		{"empty header", "[]\nk = 1\n",
			"File contains no section headers.\nfile: '<string>', line: 1\n", nil},
		{"a key without a value", "[a]\nx\npassword S3CRET-value-must-not-leak\n",
			"Source contains parsing errors: '<string>'\n\t[line  2]:",
			[]string{"S3CRET"}},
		{"a value without a key", "[a]\n= S3CRET-value-must-not-leak\n",
			"Source contains parsing errors: '<string>'\n\t[line  2]:",
			[]string{"S3CRET"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadFile(writeINI(t, c.body))
			if err == nil {
				t.Fatalf("LoadFile accepted %q", c.body)
			}
			msg := err.Error()
			if !strings.Contains(msg, c.wantMsg) {
				t.Errorf("message = %q, want it to carry %q", msg, c.wantMsg)
			}
			for _, secret := range c.notInMsg {
				if strings.Contains(msg, secret) {
					t.Errorf("parse error carries a value: %q", msg)
				}
			}
		})
	}
	// Both bad lines are collected into one error, each with its number.
	_, err := LoadFile(writeINI(t, "[a]\nx\ny\n"))
	msg := err.Error()
	if !strings.Contains(msg, "[line  2]:") || !strings.Contains(msg, "[line  3]:") {
		t.Errorf("message does not cite both lines: %q", msg)
	}
}

func TestConnectionTypeMatchesPython(t *testing.T) {
	f := mustLoad(t, "[ck-legacy]\nhost = db.example\n"+
		"[db01]\nhost = db.example\n"+
		"[mysql-ro]\nhost = db.example\n"+
		"[MariaDB]\ntype = MariaDB\nhost = db.example\n"+
		"[padded]\ntype =   ClickHouse  \n"+
		"[blank]\ntype =\n"+
		"[CK-upper]\nhost = db.example\n"+
		"[ssh:prod]\nhost = bastion.example.com\n")

	// An explicit type wins, trimmed and lower-cased; without one the type
	// comes from the section-name prefix — case-sensitively, as in Python,
	// where `CK-upper` and an empty `type` are both unresolvable.
	for name, want := range map[string]string{
		"ck-legacy": TypeClickHouse, "db01": TypeMySQL, "mysql-ro": TypeMySQL,
		"MariaDB": "mariadb", "padded": TypeClickHouse,
	} {
		if got, err := f.ConnectionType(name); err != nil || got != want {
			t.Errorf("ConnectionType(%q) = (%q, %v), want (%q, nil)", name, got, err, want)
		}
	}
	for _, name := range []string{"blank", "CK-upper", "ssh:prod"} {
		_, err := f.ConnectionType(name)
		want := "Unknown connection type for [" + name + "]; set `type = clickhouse|mysql` in db.ini"
		if err == nil || err.Error() != want {
			t.Errorf("ConnectionType(%q) error = %v, Python says %q", name, err, want)
		}
	}

	// cfg.get(section, …) does not fall back for a missing section.
	_, err := f.ConnectionType("zz-nope")
	var nse *NoSectionError
	if !errors.As(err, &nse) || err.Error() != "No section: 'zz-nope'" {
		t.Errorf("ConnectionType on a missing section = %v (%T), Python raises NoSectionError: No section: 'zz-nope'", err, err)
	}
}

func TestConnectionLookupNormalizesUnderscoresLikeDBManager(t *testing.T) {
	f := mustLoad(t, "[ck-prod]\ntype = clickhouse\nhost = db.example\n")

	// Connection names use `_` where db.ini sections use `-`.
	s, err := f.Connection("ck_prod")
	if err != nil || s.Name != "ck-prod" {
		t.Fatalf("Connection(\"ck_prod\") = (%v, %v), want the [ck-prod] section", s, err)
	}
	if v, _ := s.Get("host"); v != "db.example" {
		t.Errorf("host = %q", v)
	}

	// An unknown Connection is DBManager.__getattr__'s AttributeError — the
	// class (and the "no section" text) server.py's hint logic keys on.
	_, err = f.Connection("ck_nope")
	var uce *UnknownConnectionError
	if !errors.As(err, &uce) || err.Error() != "No section [ck-nope] in config" {
		t.Errorf("Connection(\"ck_nope\") = %v (%T), want UnknownConnectionError: No section [ck-nope] in config", err, err)
	}

	// Section is the exact-name lookup (cfg[name]): no `_`/`-` folding, and
	// configparser's own NoSectionError for a miss.
	_, err = f.Section("ck_prod")
	var nse *NoSectionError
	if !errors.As(err, &nse) || err.Error() != "No section: 'ck_prod'" {
		t.Errorf("Section(\"ck_prod\") = %v (%T), want NoSectionError: No section: 'ck_prod'", err, err)
	}
}

func TestDriverKeysDropsForeignKeysByNameOnly(t *testing.T) {
	// The same scratch file as tests/test_ini_foreign_keys.py: db-tunnel's
	// keys and a typo sit next to real driver keys in a shared db.ini. PR
	// #36: a key the driver does not accept is ignored, never forwarded,
	// and logged by NAME only — its value may be a password.
	f := mustLoad(t, "[ck]\n"+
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
	accepts := NewKeySet("host", "port", "user", "password", "connect_timeout",
		"send_receive_timeout", "read_timeout", "write_timeout", "database")

	ck, _ := f.Connection("ck")
	kept, ignored, err := ck.DriverKeys(accepts)
	if err != nil {
		t.Fatalf("DriverKeys: %v", err)
	}
	if want := []kv{{"host", "db.example"}, {"connect_timeout", "3"}}; !reflect.DeepEqual(keyValues(kept), want) {
		t.Errorf("[ck] kept = %v, want %v", keyValues(kept), want)
	}
	if want := []string{"local_port", "persistent_port", "some_future_tool_key", "type"}; !reflect.DeepEqual(ignored, want) {
		t.Errorf("[ck] ignored = %q, want %q (sorted names)", ignored, want)
	}

	my, _ := f.Connection("mysql")
	kept, ignored, err = my.DriverKeys(accepts)
	if err != nil {
		t.Fatalf("DriverKeys: %v", err)
	}
	// The password is a driver key and is kept; the dropped list names keys.
	if want := []kv{{"host", "db.example"}, {"password", "S3CRET-value-must-not-leak"}, {"read_timeout", "30"}}; !reflect.DeepEqual(keyValues(kept), want) {
		t.Errorf("[mysql] kept = %v, want %v", keyValues(kept), want)
	}
	if want := []string{"persistent_port", "some_future_tool_key", "type", "typo_key"}; !reflect.DeepEqual(ignored, want) {
		t.Errorf("[mysql] ignored = %q, want %q", ignored, want)
	}
	for _, name := range ignored {
		if strings.Contains(name, "S3CRET") {
			t.Errorf("ignored list carries a value: %q", name)
		}
	}

	// An empty accept set means the driver takes anything: nothing is dropped.
	kept, ignored, err = ck.DriverKeys(nil)
	if err != nil || len(ignored) != 0 || len(kept) != len(ck.Keys()) {
		t.Errorf("DriverKeys(nil) kept %d, ignored %q, err %v; want every key kept", len(kept), ignored, err)
	}
}

func keyValues(keys []KeyValue) []kv {
	out := make([]kv, 0, len(keys))
	for _, p := range keys {
		out = append(out, kv{p.Key, p.Value})
	}
	return out
}

func TestDriverKeysResolvesEnvReferences(t *testing.T) {
	f := mustLoad(t, "[ck]\ntype = clickhouse\nhost = db.example\npassword = $env:SB_TEST_PASSWORD\n")
	ck, _ := f.Connection("ck")
	accepts := NewKeySet("host", "password")

	t.Setenv("SB_TEST_PASSWORD", "fake-from-env")
	kept, _, err := ck.DriverKeys(accepts)
	if err != nil {
		t.Fatalf("DriverKeys: %v", err)
	}
	if want := []kv{{"host", "db.example"}, {"password", "fake-from-env"}}; !reflect.DeepEqual(keyValues(kept), want) {
		t.Errorf("kept = %v, want %v", keyValues(kept), want)
	}

	// An unset variable fails that Connection only — never the whole file —
	// with Python's message, which names the variable and nothing else.
	os.Unsetenv("SB_TEST_PASSWORD")
	_, _, err = ck.DriverKeys(accepts)
	want := "[配置缺失] $env:SB_TEST_PASSWORD 未在环境中设置。请确认 .env 文件存在（参考 .env.example）或手动设置该环境变量。"
	if err == nil || err.Error() != want {
		t.Errorf("DriverKeys with an unset variable = %v, Python raises %q", err, want)
	}
	if strings.Contains(err.Error(), "db.example") {
		t.Errorf("error carries a value: %v", err)
	}
}

func TestResolveEnvMatchesPython(t *testing.T) {
	t.Setenv("SB_SET", "fake-resolved")
	t.Setenv("SB_EMPTY", "")
	os.Unsetenv("SB_UNSET")
	for in, want := range map[string]string{
		"$env:SB_SET":   "fake-resolved",
		"$env:SB_EMPTY": "",             // set-but-empty resolves to ""
		"plain":         "plain",        // not a reference
		"$ENV:SB_SET":   "$ENV:SB_SET",  // the prefix is case-sensitive
		"x$env:SB_SET":  "x$env:SB_SET", // and only at the start
		"":              "",
	} {
		if got, err := ResolveEnv(in); err != nil || got != want {
			t.Errorf("ResolveEnv(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, in := range []string{"$env:SB_UNSET", "$env:"} {
		varName := strings.TrimPrefix(in, "$env:")
		want := "[配置缺失] $env:" + varName + " 未在环境中设置。请确认 .env 文件存在（参考 .env.example）或手动设置该环境变量。"
		_, err := ResolveEnv(in)
		if err == nil || err.Error() != want {
			t.Errorf("ResolveEnv(%q) = %v, Python raises %q", in, err, want)
		}
	}
}

func TestBastionBlocksLoadLikeAnyOtherSection(t *testing.T) {
	// The documented Auto-mode layout (connections/config/db.ini.example):
	// an [ssh:*] bastion block next to the Connections that use it. It must
	// load — the block is a section like any other; it is the callers
	// (list_connections, find_table) that skip it by prefix.
	f := mustLoad(t, "[ssh:prod]\nhost = bastion.example.com\nport = 22222\nuser = your_ssh_user\nkey = ~/.ssh/id_ed25519\n"+
		"[ck]\ntype = clickhouse\ntunnel = ssh:prod\nremote_host = 198.51.100.21\nremote_port = 9000\nlocal_port = 10021\n"+
		"[mysql-rw]\ntype = mysql\ntunnel = ssh:prod\nremote_host = 198.51.100.95\nremote_port = 3306\nlocal_port = 10095\n"+
		"[local-db]\ntype = mysql\nhost = localhost\nport = 3306\n")
	want := []string{"ssh:prod", "ck", "mysql-rw", "local-db"}
	if got := f.Sections(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Sections() = %q, want %q", got, want)
	}
	for name, want := range map[string]bool{"ssh:prod": true, "SSH:PROD": true, "ck": false, "sshlive": false} {
		if got := IsBastionBlock(name); got != want {
			t.Errorf("IsBastionBlock(%q) = %v, want %v", name, got, want)
		}
	}
	if got, err := f.ConnectionType("local-db"); err != nil || got != TypeMySQL {
		t.Errorf("ConnectionType(\"local-db\") = (%q, %v)", got, err)
	}
	ck, _ := f.Connection("ck")
	if v, _ := ck.Get("tunnel"); v != "ssh:prod" {
		t.Errorf("[ck] tunnel = %q", v)
	}
}

func TestOneBadSectionNeverBreaksTheFile(t *testing.T) {
	// Python resolves the type and the $env: references when a Connection is
	// USED, not when db.ini is read: one misconfigured section must not
	// take the others down with it.
	f := mustLoad(t, "[queue]\nhost = db.example\n"+
		"[ck]\ntype = clickhouse\nhost = db.example\npassword = $env:SB_TEST_UNSET_VARIABLE\n"+
		"[db01]\nhost = db.example\n")
	if got := f.Sections(); len(got) != 3 {
		t.Fatalf("Sections() = %q, want all three", got)
	}
	if _, err := f.ConnectionType("queue"); err == nil {
		t.Error("ConnectionType(\"queue\") should fail: no type, no known prefix")
	}
	ck, _ := f.Connection("ck")
	if _, _, err := ck.DriverKeys(NewKeySet("host", "password")); err == nil {
		t.Error("DriverKeys on [ck] should fail: its password references an unset variable")
	}
	// The other Connections are unaffected, and so is the failing section's
	// own non-env key.
	if v, _ := ck.Get("host"); v != "db.example" {
		t.Errorf("[ck] host = %q", v)
	}
	if got, err := f.ConnectionType("db01"); err != nil || got != TypeMySQL {
		t.Errorf("ConnectionType(\"db01\") = (%q, %v)", got, err)
	}
}

func TestReplaceInvalidUTF8MatchesPython(t *testing.T) {
	// CPython's bytes.decode("utf-8", errors="replace"): one U+FFFD per
	// maximal invalid subpart. Every want is that decode's output.
	cases := map[string]string{
		"\xff\x80":                     "\uFFFD\uFFFD", // two invalid start bytes
		"\xc3(":                        "\uFFFD(",      // a 2-byte lead cut short
		"a\xe4":                        "a\uFFFD",      // truncated at the end
		"\x80":                         "\uFFFD",       // a stray continuation byte
		"\xe4\xb8A":                    "\uFFFDA",      // a well-formed prefix of a 3-byte sequence
		"\xf0\x9f\x92":                 "\uFFFD",       // … of a 4-byte one
		"\xc0\x80":                     "\uFFFD\uFFFD", // overlong leads are invalid start bytes
		"\xc1\xbf":                     "\uFFFD\uFFFD",
		"\xed\xa0\x80":                 "\uFFFD\uFFFD\uFFFD", // a surrogate
		"\xf4\x90\x80\x80":             "\uFFFD\uFFFD\uFFFD\uFFFD",
		"\xf5\x80\x80\x80":             "\uFFFD\uFFFD\uFFFD\uFFFD", // above U+10FFFF
		"\xe0\x9f\x80":                 "\uFFFD\uFFFD\uFFFD",       // overlong 3-byte form
		"ok\xff\xfemid\xfe":            "ok\uFFFD\uFFFDmid\uFFFD",
		"\xf0\x80\x80\x80":             "\uFFFD\uFFFD\uFFFD\uFFFD",
		"valid \u4e2d text \U0001F600": "valid \u4e2d text \U0001F600",
		"":                             "",
	}
	for in, want := range cases {
		if got := replaceInvalidUTF8([]byte(in)); got != want {
			t.Errorf("replaceInvalidUTF8(% x) = %q, Python says %q", in, got, want)
		}
	}
}

func TestEncodingsFollowReadConfig(t *testing.T) {
	// read_config tries utf-8-sig, utf-8, gbk (then mbcs on Windows), and
	// only then falls back to utf-8 with replacement. A GBK file — the
	// reason the fallback exists — must read correctly.
	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("[ck]\ntype = clickhouse\nhost = db.example\npassword = 假密码\n"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := LoadFile(writeBytes(t, gbk))
	if err != nil {
		t.Fatalf("LoadFile(gbk): %v", err)
	}
	ck, _ := f.Connection("ck")
	if v, _ := ck.Get("password"); v != "假密码" {
		t.Errorf("GBK password = %q, want the encoded text", v)
	}

	// Bytes that are neither valid UTF-8 nor GBK still load, with each
	// invalid byte replaced, exactly as the last resort does in Python.
	junk := writeBytes(t, []byte("[ck]\nk = \xff\x80\n"))
	f, err = LoadFile(junk)
	if err != nil {
		t.Fatalf("LoadFile(undecodable): %v", err)
	}
	ck, _ = f.Connection("ck")
	if v, _ := ck.Get("k"); v != "\uFFFD\uFFFD" {
		t.Errorf("value = %q, want two replacement characters", v)
	}
}

func TestPathAndLoadHonourTheOverrideAndAreStrict(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, FileName)
	if err := os.WriteFile(file, []byte("[ck]\ntype = clickhouse\nhost = db.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// $SQL_BUDDY_CONFIG may name the directory holding db.ini …
	t.Setenv(EnvOverride, dir)
	if got, want := Path(), file; got != want {
		t.Errorf("Path() with %s=<dir> = %q, want %q", EnvOverride, got, want)
	}
	f, err := Load()
	if err != nil || f.Path != file || len(f.Sections()) != 1 {
		t.Errorf("Load() with %s=<dir> = (%v, %v), want the one section from %q", EnvOverride, f, err, file)
	}

	// … or the file itself, with `~` expanded either way.
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(EnvOverride, filepath.Join("~", FileName))
	if got, want := Path(), file; got != want {
		t.Errorf("Path() with %s=~/db.ini = %q, want %q", EnvOverride, got, want)
	}

	// Explicit means explicit: a missing override is an error, never a
	// silent fallback to the per-user dir — DBManager's FileNotFoundError.
	t.Setenv(EnvOverride, filepath.Join(dir, "missing.ini"))
	_, err = Load()
	var fnf *FileNotFoundError
	if !errors.As(err, &fnf) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load() with a missing %s = %v (%T), want *FileNotFoundError / fs.ErrNotExist", EnvOverride, err, err)
	}
	if want := "Config file not found: " + filepath.Join(dir, "missing.ini"); err.Error() != want {
		t.Errorf("message = %q, Python says %q", err.Error(), want)
	}
}

func TestDefaultDirMatchesPlatformdirs(t *testing.T) {
	// platformdirs.user_config_dir("sql-buddy") on each OS — the Python
	// tool's per-user config dir. Both tools must resolve the same file.
	t.Setenv(EnvOverride, "")
	switch runtime.GOOS {
	case "windows":
		t.Setenv("USERPROFILE", `C:\Users\tester`)
		t.Setenv("LOCALAPPDATA", `C:\Users\tester\AppData\Local`)
		want := `C:\Users\tester\AppData\Local\sql-buddy\sql-buddy`
		if got := DefaultDir(); got != want {
			t.Errorf("DefaultDir() = %q, want %q", got, want)
		}
		// Without LOCALAPPDATA the OS API answers; the profile's AppData\Local is that answer.
		t.Setenv("LOCALAPPDATA", "")
		want = `C:\Users\tester\AppData\Local\sql-buddy\sql-buddy`
		if got := DefaultDir(); got != want {
			t.Errorf("DefaultDir() without LOCALAPPDATA = %q, want %q", got, want)
		}
	case "darwin":
		t.Setenv("HOME", "/Users/tester")
		// platformdirs' macOS reader ignores XDG_CONFIG_HOME.
		t.Setenv("XDG_CONFIG_HOME", "/Users/tester/.xdg")
		want := "/Users/tester/Library/Application Support/sql-buddy"
		if got := DefaultDir(); got != want {
			t.Errorf("DefaultDir() = %q, want %q", got, want)
		}
	default:
		// The Unix reader honours $XDG_CONFIG_HOME when it is non-blank.
		t.Setenv("HOME", "/home/tester")
		t.Setenv("XDG_CONFIG_HOME", "/home/tester/.xdg")
		if got, want := DefaultDir(), "/home/tester/.xdg/sql-buddy"; got != want {
			t.Errorf("DefaultDir() with XDG_CONFIG_HOME = %q, want %q", got, want)
		}
		t.Setenv("XDG_CONFIG_HOME", "   ")
		if got, want := DefaultDir(), "/home/tester/.config/sql-buddy"; got != want {
			t.Errorf("DefaultDir() with a blank XDG_CONFIG_HOME = %q, want %q", got, want)
		}
	}

	// Without the override, Path and Load fall to the per-user db.ini, and
	// its absence is the same FileNotFoundError.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	want := filepath.Join(DefaultDir(), FileName)
	if got := Path(); got != want {
		t.Errorf("Path() = %q, want %q", got, want)
	}
	_, err := Load()
	var fnf *FileNotFoundError
	if !errors.As(err, &fnf) || err.Error() != "Config file not found: "+want {
		t.Errorf("Load() without a config = %v (%T), want FileNotFoundError: Config file not found: %s", err, err, want)
	}
}
