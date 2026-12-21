package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/security"
	"github.com/yyx462/sql-buddy/go/internal/tools"
)

type fakeDB struct {
	cfg         *config.File
	seen        []string
	pingTimeout time.Duration
}

func (f *fakeDB) Query(ctx context.Context, connection, statement string, _ time.Duration) (*engine.Result, error) {
	if _, err := security.CheckQuery(statement); err != nil {
		return nil, err
	}
	f.seen = append(f.seen, connection+" | "+statement)
	if strings.Contains(statement, "slow") {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	if strings.Contains(statement, "system.") {
		return &engine.Result{Columns: []string{"db_name", "tbl_name", "engine"}, Rows: [][]any{{"shop", "orders", "MergeTree"}}, RowCount: 1}, nil
	}
	return &engine.Result{Columns: []string{"n"}, Rows: [][]any{{int64(1)}}, RowCount: 1}, nil
}

func (f *fakeDB) Ping(_ context.Context, _ string, timeout time.Duration) (time.Duration, error) {
	f.pingTimeout = timeout
	return 12 * time.Millisecond, nil
}

func (f *fakeDB) File() (*config.File, error) { return f.cfg, nil }

func (f *fakeDB) Sanitize(text string) string { return text }

const testINI = `[ck-one]
type = clickhouse
host = db.example
`

func connect(t *testing.T) (*mcp.ClientSession, *fakeDB, *bytes.Buffer, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.ini")
	if err := os.WriteFile(path, []byte(testINI), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeDB{cfg: cfg}
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	server := New(tools.New(db, filepath.Join(t.TempDir(), "v2"), logger), "test", logger)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	return session, db, logs, func() {
		session.Close()
		serverSession.Close()
	}
}

func textOf(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("content = %+v", res.Content)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func TestTheEightToolsAreListedWithTheirSchemas(t *testing.T) {
	session, _, _, close := connect(t)
	defer close()
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %q has no description", tool.Name)
		}
	}
	if strings.Join(names, ",") == "" || len(names) != 8 {
		t.Fatalf("tools = %v", names)
	}
	for _, want := range []string{"query", "check_connection", "get_table_definition", "get_info", "list_tables_tool", "list_connections_tool", "find_table", "explain"} {
		found := false
		for _, name := range names {
			found = found || name == want
		}
		if !found {
			t.Errorf("tool %q is missing: %v", want, names)
		}
	}
	prompts, err := session.ListPrompts(context.Background(), nil)
	if err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "setup" {
		t.Fatalf("prompts = %+v, %v; want the setup guide as a prompt", prompts, err)
	}
	guide, err := session.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "setup"})
	if err != nil || !strings.Contains(guide.Messages[0].Content.(*mcp.TextContent).Text, "jump host") {
		t.Fatalf("setup prompt = %v", err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "query" {
			continue
		}
		encoded, _ := json.Marshal(tool.InputSchema)
		for _, key := range []string{`"sql"`, `"connection"`, `"timeout_s"`, `"required":["sql"]`} {
			if !strings.Contains(string(encoded), key) {
				t.Errorf("query schema lacks %s: %s", key, encoded)
			}
		}
	}
}

// The health check takes timeout_s the way a query does, and its schema says so.
func TestTheHealthCheckTakesATimeoutAndItsSchemaSaysSo(t *testing.T) {
	session, db, _, close := connect(t)
	defer close()
	ctx := context.Background()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "check_connection" {
			continue
		}
		encoded, _ := json.Marshal(tool.InputSchema)
		for _, key := range []string{`"connection"`, `"timeout_s"`, `15 by default, 60 at most`} {
			if !strings.Contains(string(encoded), key) {
				t.Errorf("check_connection schema lacks %s: %s", key, encoded)
			}
		}
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "check_connection", Arguments: map[string]any{"connection": "ck_one", "timeout_s": 45}})
	if err != nil {
		t.Fatal(err)
	}
	if out := textOf(t, res); !strings.Contains(out, `"status":"ok"`) {
		t.Fatalf("check = %s", out)
	}
	if db.pingTimeout != 45*time.Second {
		t.Fatalf("timeout_s 45 reached the engine as %s", db.pingTimeout)
	}
}

func TestACallTravelsTheWholeWayAndIsLogged(t *testing.T) {
	session, db, logs, close := connect(t)
	defer close()
	ctx := context.Background()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "SELECT 1", "connection": "ck_one", "timeout_s": 2.5}})
	if err != nil {
		t.Fatal(err)
	}
	if out := textOf(t, res); !strings.Contains(out, `"row_count":1`) || !strings.Contains(out, `"auto_limit":10`) {
		t.Fatalf("query = %s", out)
	}
	if out := textOf(t, res); strings.Contains(out, `\"`) || !strings.HasPrefix(out, "{") {
		t.Fatalf("the answer must be plain JSON text, not JSON inside a string: %s", out)
	}
	if res.IsError {
		t.Fatalf("a plain answer must not be flagged as a tool error: %+v", res)
	}
	if seen := db.seen[len(db.seen)-1]; seen != "ck-one | SELECT 1 LIMIT 10" {
		t.Fatalf("the driver saw %q", seen)
	}

	blocked, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "DROP TABLE t"}})
	if err != nil {
		t.Fatal(err)
	}
	if out := textOf(t, blocked); !strings.Contains(out, `"kind":"blocked"`) || !strings.Contains(out, `"hint"`) {
		t.Fatalf("blocked = %s", out)
	}
	ok, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "check_connection", Arguments: map[string]any{"connection": "ck_one"}})
	if err != nil || !strings.Contains(textOf(t, ok), `"status":"ok"`) {
		t.Fatalf("check_connection = %v, %v", ok, err)
	}
	found, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "find_table", Arguments: map[string]any{"search": "ord"}})
	if err != nil || !strings.Contains(textOf(t, found), `"qualified_name":"shop.orders"`) {
		t.Fatalf("find_table = %v, %v", found, err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "no_such_tool", Arguments: map[string]any{}}); err == nil {
		t.Fatal("an unknown tool must be an error")
	}

	calls := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, `"msg":"call"`) {
			calls++
		}
	}
	if calls != 4 {
		t.Fatalf("one structured line per call, got %d:\n%s", calls, logs.String())
	}
	for _, want := range []string{`"msg":"call"`, `"tool":"query"`, `"status":"ok"`, `"status":"blocked"`, `"ms":`, `"bytes":`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s", want)
		}
	}
	if strings.Contains(logs.String(), "DROP TABLE") {
		t.Fatalf("the call log must not carry statement text:\n%s", logs.String())
	}
}

func TestACallTheCallerCancelsDoesNotHang(t *testing.T) {
	session, _, _, close := connect(t)
	defer close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "SELECT slow"}})
	elapsed := time.Since(start)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("a cancelled call ran for %s", elapsed)
	}
	if err == nil && res != nil {
		if out := textOf(t, res); !strings.Contains(out, `"kind":"cancelled"`) && !strings.Contains(out, `"kind":"timeout"`) {
			t.Fatalf("cancelled call answered %s", out)
		}
	}
}
