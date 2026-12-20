package mcpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/tools"
)

func TestLiveGate(t *testing.T) {
	var names []string
	for _, name := range strings.Split(os.Getenv("SQL_BUDDY_LIVE_CONNECTIONS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		t.Skip("set SQL_BUDDY_LIVE_CONNECTIONS=name1,name2 to drive the server against real databases")
	}
	eng := engine.New("", engine.Options{})
	t.Cleanup(eng.Close)
	server := New(tools.New(eng, filepath.Join(t.TempDir(), "v2"), slog.New(slog.NewJSONHandler(os.Stderr, nil))), "test", nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		start := time.Now()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(textOf(t, res)), &body); err != nil {
			t.Fatalf("%s: not JSON: %v", tool, err)
		}
		if body["error"] != nil {
			t.Fatalf("%s failed after %s: %v", tool, time.Since(start).Round(time.Millisecond), body)
		}
		t.Logf("%s %v: %d bytes in %s", tool, args["connection"], len(textOf(t, res)), time.Since(start).Round(time.Millisecond))
		return body
	}
	for _, name := range names {
		call("check_connection", map[string]any{"connection": name})
		one := call("query", map[string]any{"connection": name, "sql": "SELECT 1 AS one"})
		if one["row_count"] != float64(1) {
			t.Fatalf("query = %v", one)
		}
		found := call("find_table", map[string]any{"search": "t", "limit": 50})
		for _, match := range found["matches"].([]any) {
			if m := match.(map[string]any); m["connection"] == name {
				table := m["qualified_name"].(string)
				def := call("get_table_definition", map[string]any{"connection": name, "table_name": table, "include_ddl": true})
				if def["ddl"] == "" || len(def["columns"].([]any)) == 0 {
					t.Fatalf("get_table_definition(%s) = %v", table, def)
				}
				call("get_info", map[string]any{"connection": name, "table_name": table})
				break
			}
		}
		call("explain", map[string]any{"connection": name, "sql": "SELECT 1"})
	}
	call("list_connections_tool", nil)
}

func TestLiveDaemonServesTwoClientsOverHTTP(t *testing.T) {
	var names []string
	for _, name := range strings.Split(os.Getenv("SQL_BUDDY_LIVE_CONNECTIONS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		t.Skip("set SQL_BUDDY_LIVE_CONNECTIONS=name1,name2 to drive the daemon against real databases")
	}
	eng := engine.New("", engine.Options{})
	t.Cleanup(eng.Close)
	server := New(tools.New(eng, filepath.Join(t.TempDir(), "v2"), nil), "test", nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(listener, mux)
	endpoint := "http://" + listener.Addr().String() + "/mcp"

	type client struct {
		session *mcp.ClientSession
		results chan string
	}
	var clients []*client
	for range 2 {
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(context.Background(),
			&mcp.StreamableClientTransport{Endpoint: endpoint}, nil)
		if err != nil {
			t.Fatalf("client %d could not connect to %s: %v", len(clients)+1, endpoint, err)
		}
		clients = append(clients, &client{session: session, results: make(chan string, len(names))})
	}
	defer func() {
		for _, c := range clients {
			c.session.Close()
		}
	}()
	start := time.Now()
	for _, c := range clients {
		go func(c *client) {
			for _, name := range names {
				res, err := c.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "check_connection", Arguments: map[string]any{"connection": name}})
				if err != nil {
					c.results <- "error: " + err.Error()
					continue
				}
				c.results <- textOf(t, res)
			}
		}(c)
	}
	for _, c := range clients {
		for range names {
			if got := <-c.results; !strings.Contains(got, `"status":"ok"`) {
				t.Fatalf("a client got %s", got)
			}
		}
	}
	list, err := clients[1].session.ListTools(context.Background(), nil)
	if err != nil || len(list.Tools) != 8 {
		t.Fatalf("tools over HTTP = %d, %v", len(list.Tools), err)
	}
	t.Logf("daemon at %s: %d clients × %d connections answered in %s", endpoint, len(clients), len(names), time.Since(start).Round(time.Millisecond))
}
