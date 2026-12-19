package security

import (
	"io"
	"os"
	"strings"
	"sync"

	"github.com/yyx462/sql-buddy/go/internal/homepath"
	"github.com/yyx462/sql-buddy/go/internal/pystr"
)

// This file ports db_security.py, the layer that keeps passwords, keys and
// tokens out of logs, error output and anything persisted. The rule is the
// Python tool's: every environment variable whose NAME contains a sensitive
// tag is a secret, and its value is replaced with `***` wherever it appears.
//
// What has no Go counterpart is listed in ADR 0006: Python's sys.excepthook
// and logging.Filter are replaced here by SanitizeText at the points that
// write, and by RedactingWriter around a log sink.

// envFileOverride names a file whose KEY=VALUE lines seed the environment
// before the sensitive values are collected.
const envFileOverride = "SQL_BUDDY_ENV_FILE"

// sensitiveTags: an environment variable whose upper-cased NAME contains one
// of these substrings holds a secret.
var sensitiveTags = [...]string{"_PASS", "_PASSWORD", "_KEY", "_TOKEN", "_SECRET", "_CRED"}

var (
	redactMu     sync.RWMutex
	redactValues []string // ≙ _SENSITIVE_VALUES, in collection (replacement) order
)

// Install activates the protections: it loads the file named by
// $SQL_BUDDY_ENV_FILE (if any) and registers every sensitive value in the
// environment. Call once, before anything logs or answers a tool. It returns
// the path of the environment file it loaded, or "".
//
// Unlike the Python tool it does not look for .env files on its own: a binary
// has no source directory to look next to, and the working directory is
// wherever the MCP client launched it from.
func Install() (envFile string) {
	envFile = loadEnvFile()
	redactMu.Lock()
	defer redactMu.Unlock()
	seen := make(map[string]bool, len(redactValues))
	for _, v := range redactValues {
		seen[v] = true
	}
	for _, v := range collectSensitive(os.Environ()) {
		if v != "" && !seen[v] {
			redactValues = append(redactValues, v)
			seen[v] = true
		}
	}
	return envFile
}

// SanitizeText replaces every registered sensitive value in text with `***`.
// Call it before persisting a Query to the history, returning data in an MCP
// response, or writing to a durable log. Idempotent, and safe for concurrent
// use. Empty text comes back unchanged.
func SanitizeText(text string) string {
	if text == "" {
		return text
	}
	redactMu.RLock()
	defer redactMu.RUnlock()
	for _, v := range redactValues {
		text = strings.ReplaceAll(text, v, "***")
	}
	return text
}

// collectSensitive returns the values of the environment entries whose NAME
// carries a sensitive tag, in the environment's order (db_security.
// _collect_sensitive). An empty value is not a secret worth masking.
func collectSensitive(environ []string) []string {
	var values []string
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		if value == "" {
			continue
		}
		upper := strings.ToUpper(key)
		for _, tag := range sensitiveTags {
			if strings.Contains(upper, tag) {
				values = append(values, value)
				break
			}
		}
	}
	return values
}

// register replaces the registry; Install is the production caller.
func register(values []string) {
	redactMu.Lock()
	redactValues = values
	redactMu.Unlock()
}

// RedactingWriter masks every registered sensitive value in what reaches the
// wrapped Writer. It stands in for db_security.SensitiveValueFilter: wrap the
// sink a log.Logger or slog.Handler writes to and no record can carry a
// secret. Each Write is sanitized whole — one log record per Write, as
// log/slog emit them; a secret split across two Writes is not matched.
type RedactingWriter struct {
	io.Writer
}

func (w RedactingWriter) Write(p []byte) (int, error) {
	_, err := w.Writer.Write([]byte(SanitizeText(string(p))))
	return len(p), err
}

// loadEnvFile loads the file named by $SQL_BUDDY_ENV_FILE and returns its
// path; "" when the variable is unset or empty (db_security._load_env_file).
func loadEnvFile() string {
	raw := os.Getenv(envFileOverride)
	if raw == "" {
		return ""
	}
	path := homepath.ExpandUser(raw)
	loadEnv(path)
	return path
}

// loadEnv sets every KEY=VALUE pair in the file that is not already in the
// environment: an existing variable always wins (db_security._load_env).
// Blank lines, `#` comments and lines without `=` are skipped; the value is
// trimmed, then stripped of double and then single quotes. A missing file is
// a no-op.
func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = pystr.Strip(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = pystr.Strip(key)
		value = strings.Trim(strings.Trim(pystr.Strip(value), `"`), "'")
		if key == "" {
			continue
		}
		if _, set := os.LookupEnv(key); !set {
			os.Setenv(key, value)
		}
	}
}
