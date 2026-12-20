package security

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// resetForTest empties the process-wide registry so a test sees only the
// values it registers itself, the way a fresh Python process would.
func resetForTest(t *testing.T) {
	t.Helper()
	t.Setenv("SQL_BUDDY_ENV_FILE", "")
	register(nil)
	t.Cleanup(func() { register(nil) })
}

func TestCollectSensitiveMatchesPython(t *testing.T) {
	// db_security._collect_sensitive: an env var whose upper-cased NAME
	// contains one of the tags is sensitive; an empty value is not recorded.
	// Order is the environment's order, which is also the replacement order.
	environ := []string{
		"PATH=/usr/bin",
		"API_KEY=fake-key-1",
		"db_password=fake-pw-2",
		"EMPTY_TOKEN=",
		"MY_SECRET_THING=fake-secret-3",
		"MONKEY=not-a-key",
		"TOKENIZER=not-a-token",
		"SSH_KEY_PATH=/keys/fake-key",
		"X_CREDENTIALS=fake-creds-4",
		"DB_PASSWD=fake-passwd-5",
		"HOME=/home/tester",
	}
	want := []string{
		"fake-key-1", "fake-pw-2", "fake-secret-3", "/keys/fake-key",
		"fake-creds-4", "fake-passwd-5",
	}
	if got := collectSensitive(environ); !reflect.DeepEqual(got, want) {
		t.Errorf("collectSensitive = %q, want %q", got, want)
	}
}

func TestSanitizeTextReplacesEveryRegisteredValue(t *testing.T) {
	resetForTest(t)
	register([]string{"fake-pw-2", "/keys/fake-key"})

	cases := map[string]string{
		"connect to db with password=fake-pw-2 ok":   "connect to db with password=*** ok",
		"ssh -i /keys/fake-key user@bastion.example": "ssh -i *** user@bastion.example",
		"both: fake-pw-2 and /keys/fake-key":         "both: *** and ***",
		"already masked: ***":                        "already masked: ***", // idempotent
		"no secret here":                             "no secret here",
		"":                                           "", // empty text comes back as-is
	}
	for in, want := range cases {
		if got := SanitizeText(in); got != want {
			t.Errorf("SanitizeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeTextReplacesInRegistrationOrder(t *testing.T) {
	// db_security.sanitize_text walks _SENSITIVE_VALUES in order and replaces
	// each occurrence, so when one value contains another the earlier one
	// wins and the remainder stays. Pinned so the Go output is byte-identical.
	resetForTest(t)
	register([]string{"fake-ab", "fake-abc"})
	if got, want := SanitizeText("x fake-abc y fake-ab"), "x ***c y ***"; got != want {
		t.Errorf("SanitizeText = %q, want %q", got, want)
	}

	resetForTest(t)
	register([]string{"fake-abc", "fake-ab"})
	if got, want := SanitizeText("x fake-abc y fake-ab"), "x *** y ***"; got != want {
		t.Errorf("SanitizeText = %q, want %q", got, want)
	}
}

func TestInstallRegistersValuesFromTheEnvironment(t *testing.T) {
	resetForTest(t)
	// A fake value under a sensitive NAME; nothing real is read.
	t.Setenv("SB_TEST_DB_PASSWORD", "fake-installed-pw")

	if got := SanitizeText("password=fake-installed-pw"); got != "password=fake-installed-pw" {
		t.Fatalf("before Install nothing is masked, got %q", got)
	}
	Install()
	if got, want := SanitizeText("password=fake-installed-pw"), "password=***"; got != want {
		t.Errorf("after Install: SanitizeText = %q, want %q", got, want)
	}
	// A second Install (a re-read, a reload) never double-registers.
	Install()
	if got, want := SanitizeText("password=fake-installed-pw"), "password=***"; got != want {
		t.Errorf("after a second Install: SanitizeText = %q, want %q", got, want)
	}
}

func writeEnv(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadEnvMatchesPython(t *testing.T) {
	// db_security._load_env: blank and `#` lines and lines without `=` are
	// skipped; the key is trimmed; the value is trimmed then stripped of
	// quotes; a variable that is already set is never overridden — even
	// when it is set to the empty string.
	path := writeEnv(t, strings.Join([]string{
		"# a comment",
		"",
		"   ",
		"NO_EQUALS_LINE",
		"SB_PLAIN = fake-plain",
		`SB_DQ = "fake-double-quoted"`,
		"SB_SQ = 'fake-single-quoted'",
		`SB_BOTH = "'fake-both'"`,
		"SB_SPACES =   fake-spaced   ",
		"SB_EMPTY_KEY_VALUE = fake-set-below",
		"SB_ALREADY_SET = fake-from-file",
		"SB_PRESENT_BUT_EMPTY = fake-should-not-apply",
		" = fake-empty-key",
	}, "\n"))
	t.Setenv("SB_ALREADY_SET", "fake-from-environ")
	t.Setenv("SB_PRESENT_BUT_EMPTY", "")
	t.Cleanup(func() {
		for _, k := range []string{"SB_PLAIN", "SB_DQ", "SB_SQ", "SB_BOTH", "SB_SPACES", "SB_EMPTY_KEY_VALUE"} {
			os.Unsetenv(k)
		}
	})

	loadEnv(path)
	want := map[string]struct {
		value string
		set   bool
	}{
		"SB_PLAIN":             {"fake-plain", true},
		"SB_DQ":                {"fake-double-quoted", true},
		"SB_SQ":                {"fake-single-quoted", true},
		"SB_BOTH":              {"fake-both", true},
		"SB_SPACES":            {"fake-spaced", true},
		"SB_EMPTY_KEY_VALUE":   {"fake-set-below", true},
		"SB_ALREADY_SET":       {"fake-from-environ", true},
		"SB_PRESENT_BUT_EMPTY": {"", true},
		"NO_EQUALS_LINE":       {"", false},
		"fake-empty-key":       {"", false},
	}
	for k, w := range want {
		if got, ok := os.LookupEnv(k); got != w.value || ok != w.set {
			t.Errorf("after loadEnv, %s = (%q, set=%v), want (%q, set=%v)", k, got, ok, w.value, w.set)
		}
	}

	// A missing file is a no-op, never an error.
	loadEnv(filepath.Join(t.TempDir(), "absent.env"))
}

func TestLoadEnvFileHonoursTheOverrideAndNothingElse(t *testing.T) {
	resetForTest(t)

	// $SQL_BUDDY_ENV_FILE names the file (with `~` expanded) and is returned.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "shared.env")
	if err := os.WriteFile(path, []byte("SB_FROM_ENV_FILE=fake-env-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Unsetenv("SB_FROM_ENV_FILE") })
	t.Setenv("SQL_BUDDY_ENV_FILE", filepath.Join("~", "shared.env"))
	if got := loadEnvFile(); got != path {
		t.Errorf("loadEnvFile() = %q, want %q", got, path)
	}
	if v, ok := os.LookupEnv("SB_FROM_ENV_FILE"); !ok || v != "fake-env-file" {
		t.Errorf("SB_FROM_ENV_FILE = (%q, %v), want it loaded", v, ok)
	}

	// Unset: nothing is loaded — not even a .env in the working directory.
	// The Go tool does not scan for .env files the way the Python package
	// dir does (ADR 0006): a binary has no source dir, and the cwd is
	// wherever the MCP client launched it from.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SB_FROM_CWD_DOTENV=fake-cwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Cleanup(func() { os.Unsetenv("SB_FROM_CWD_DOTENV") })
	t.Setenv("SQL_BUDDY_ENV_FILE", "")
	if got := loadEnvFile(); got != "" {
		t.Errorf("loadEnvFile() without the override = %q, want \"\"", got)
	}
	if v, ok := os.LookupEnv("SB_FROM_CWD_DOTENV"); ok {
		t.Errorf("a .env in the working directory was loaded without the override: %q", v)
	}
}

func TestRedactingWriterMasksEveryRecord(t *testing.T) {
	resetForTest(t)
	register([]string{"fake-pw-2", "fake-key-1"})

	var out strings.Builder
	w := RedactingWriter{Writer: &out}
	// Each Write is one log record, as log/slog emit them.
	for _, line := range []string{
		"connecting user=reader password=fake-pw-2\n",
		"ssh -i /keys/fake-key-1\n",
		"clean line\n",
	} {
		n, err := w.Write([]byte(line))
		if err != nil || n != len(line) {
			t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", line, n, err, len(line))
		}
	}
	want := "connecting user=reader password=***\nssh -i /keys/***\nclean line\n"
	if got := out.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}
