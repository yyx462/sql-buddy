package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/tools"
)

const testINI = `[ssh:bastion]
host = bastion.example

[ck-one]
type = clickhouse
host = db.example

[web]
type = http
host = web.example
`

func call(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errOut strings.Builder
	code := run(args, strings.NewReader(""), &out, &errOut)
	return out.String(), errOut.String(), code
}

func withConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.ini")
	if err := os.WriteFile(path, []byte(testINI), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQL_BUDDY_CONFIG", path)
	t.Setenv(tools.HistoryEnvOverride, filepath.Join(t.TempDir(), "cache"))
	return path
}

func TestVersionPrintsTheVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-V"} {
		out, errOut, code := call(t, arg)
		if code != 0 || out != Version+"\n" || errOut != "" {
			t.Errorf("%s: code = %d, out = %q, err = %q", arg, code, out, errOut)
		}
	}
}

func TestAnUnknownCommandIsRefusedWithTheCommandList(t *testing.T) {
	for _, args := range [][]string{{"http"}, {"mcp", "bogus"}, {"serve", "extra"}, {"version", "extra"}} {
		_, errOut, code := call(t, args...)
		if code != 2 || !strings.Contains(errOut, "sql-buddy") {
			t.Errorf("%q: code = %d, stderr = %q", args, code, errOut)
		}
	}
	out, _, code := call(t, "help")
	if code != 0 || !strings.Contains(out, "usage") || !strings.Contains(out, "serve") {
		t.Fatalf("help: code = %d, out = %q", code, out)
	}
}

func TestMCPPrintGivesEachClientItsOwnShape(t *testing.T) {
	t.Setenv("SQL_BUDDY_CONFIG", "/tmp/example-config")
	for _, tc := range []struct{ client, want string }{
		{"opencode", `"type": "remote"`},
		{"claude", `"type": "http"`},
	} {
		out, _, code := call(t, "mcp", "print", "--client", tc.client, "--port", "7900")
		var block struct {
			MCPServers map[string]map[string]any `json:"mcpServers"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &block) != nil {
			t.Fatalf("%s: code = %d, out = %q", tc.client, code, out)
		}
		entry := block.MCPServers["sql-buddy"]
		if entry["url"] != "http://127.0.0.1:7900/mcp" || !strings.Contains(out, tc.want) {
			t.Errorf("%s: entry = %v", tc.client, entry)
		}
	}
	out, _, code := call(t, "mcp", "print", "--client", "stdio")
	if code != 0 || !strings.Contains(out, `"args": [`) || !strings.Contains(out, `"SQL_BUDDY_CONFIG": "/tmp/example-config"`) {
		t.Fatalf("stdio block = %s", out)
	}
	if _, errOut, code := call(t, "mcp", "print", "--client", "trae"); code != 2 || !strings.Contains(errOut, "unknown client") {
		t.Fatalf("unknown client: code = %d, err = %q", code, errOut)
	}
}

func TestServePrintsAReadyLaunchdUnit(t *testing.T) {
	t.Setenv("SQL_BUDDY_CONFIG", "/tmp/a&b/config")
	out, _, code := call(t, "serve", "--print-launchd", "--port", "7900")
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	for _, want := range []string{"<string>serve</string>", "<string>--port</string>", "<string>7900</string>", "<key>KeepAlive</key>", "/tmp/a&amp;b/config", "Library/Logs/sql-buddy.log"} {
		if !strings.Contains(out, want) {
			t.Errorf("launchd unit lacks %q:\n%s", want, out)
		}
	}
}

func TestUsageAndHistoryReadTheQueryLog(t *testing.T) {
	withConfig(t)
	now := time.Now()
	for i, tool := range []string{"query", "query", "find_table", "check_connection"} {
		if err := tools.AppendLog(tools.DefaultDir(), tools.LogRow{At: now.Add(-time.Duration(i) * time.Minute), Tool: tool,
			Connection: "ck-one", MS: float64(10 * (i + 1)), Rows: 2, Bytes: 90, Status: tools.StatusOK, SQL: "SELECT " + tool + " FROM orders"}); err != nil {
			t.Fatal(err)
		}
	}
	out, _, code := call(t, "usage")
	if code != 0 || !strings.Contains(out, "4 calls") || !strings.Contains(out, "query") || !strings.Contains(out, "ck-one") || !strings.Contains(out, "slowest") {
		t.Fatalf("usage =\n%s", out)
	}
	out, _, _ = call(t, "usage", "--tool", "find_table", "--json")
	var report tools.Report
	if json.Unmarshal([]byte(out), &report) != nil || report.LogRows != 1 {
		t.Fatalf("usage --json = %s", out)
	}
	out, _, code = call(t, "history", "--last", "2")
	if code != 0 || strings.Count(out, "\n") != 2 || !strings.HasPrefix(out, now.Local().Format("2006-01-02")) {
		t.Fatalf("history =\n%s", out)
	}
	out, _, _ = call(t, "history", "--connection", "ck_one", "--table", "find_table")
	if !strings.Contains(out, "find_table FROM orders") || strings.Count(out, "\n") != 1 {
		t.Fatalf("history filtered =\n%s", out)
	}
}

func TestDoctorDescribesTheSetupWithoutTouchingTheNetwork(t *testing.T) {
	withConfig(t)
	out, _, code := call(t, "doctor")
	if code != 0 || !strings.Contains(out, "config:") || !strings.Contains(out, "cache:") || !strings.Contains(out, "ck-one") || !strings.Contains(out, "not checked") {
		t.Fatalf("doctor =\n%s", out)
	}
	out, _, code = call(t, "doctor", "--connect")
	if code != 1 || !strings.Contains(out, "FAIL") || !strings.Contains(out, "ck-one") {
		t.Fatalf("doctor --connect must report the unreachable database:\n%s", out)
	}
	t.Setenv("SQL_BUDDY_CONFIG", filepath.Join(t.TempDir(), "missing.ini"))
	if out, _, code := call(t, "doctor"); code != 1 || !strings.Contains(out, "not usable yet") || !strings.Contains(out, "sql-buddy init") {
		t.Fatalf("doctor with a missing config = %d %q", code, out)
	}
}
