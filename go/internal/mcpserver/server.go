package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yyx462/sql-buddy/go/internal/agentguide"
	"github.com/yyx462/sql-buddy/go/internal/tools"
)

const Instructions = "Read-only access to MySQL and ClickHouse for AI agents. " +
	"Tools: query, get_table_definition, get_info, list_tables_tool, find_table, list_connections_tool, explain, check_connection. " +
	"A statement must start with SELECT, SHOW, DESCRIBE, DESC, EXPLAIN, USE or EXISTS; writes are blocked before they leave this process. " +
	"Every call has one time budget (timeout_s: 60 s by default, 900 s at most) and the database stops the statement at it. " +
	"A failure returns JSON with error, kind and hint: follow the hint. timeout: narrow the statement or raise timeout_s. " +
	"pool_busy: retry. transport: the tunnel is down, run db-tunnel status <connection>. missing_table: call find_table. " +
	"unknown_column: call get_table_definition. auth: ask the user to check db.ini. blocked: the statement is a write. " +
	"Name a connection as list_connections_tool prints it, and a table as database.table. " +
	"If no connection works yet, open the `setup` prompt (or run `sql-buddy agents` in a shell): it says what to ask the user and how to write db.ini with `sql-buddy init --json-stdin`."

var descriptions = map[string]string{
	"query":                 "Run one read-only SQL statement. Returns compact JSON: columns, rows, row_count, elapsed_ms. LIMIT is added when missing (10 rows, 2000 at most).",
	"check_connection":      "Check that a connection answers, waiting up to timeout_s (15 s by default, 60 s at most). Returns status ok with latency_ms, or the error with its kind and hint; for a connection behind a tunnel the hint says whether the tunnel is up or down. Use it when a call fails with kind transport or timeout.",
	"get_table_definition":  "Columns (name, type, comment) and the keys of one table: engine, partition, order_by, primary_key. Cached for 3 days; include_ddl adds the CREATE statement.",
	"get_info":              "Size of one table without scanning it. ClickHouse: row_count, bytes_on_disk, partitions. MySQL: row_estimate and the indexes.",
	"list_tables_tool":      "Table names of one database, newest names capped at 2000. Pass like (for example '%order%') to filter on the server.",
	"list_connections_tool": "The configured connections with their type.",
	"find_table":            "Find a table by name across every connection at once; each match names its connection and qualified_name. Use it when a table is missing on a guessed connection.",
	"explain":               "EXPLAIN a statement without running it (EXPLAIN ANALYZE does run it). ClickHouse returns plan lines; MySQL returns the plan table.",
}

type queryInput struct {
	SQL        string   `json:"sql" jsonschema:"One read-only statement."`
	Connection string   `json:"connection,omitempty" jsonschema:"Connection name as list_connections_tool prints it; omit for the default."`
	TimeoutS   *float64 `json:"timeout_s,omitempty" jsonschema:"Seconds this call may take: 60 by default, 900 at most."`
}

type connectionInput struct {
	Connection string   `json:"connection,omitempty" jsonschema:"Connection name; omit for the default."`
	TimeoutS   *float64 `json:"timeout_s,omitempty" jsonschema:"Seconds this check may take: 15 by default, 60 at most."`
}

type definitionInput struct {
	TableName    string `json:"table_name" jsonschema:"Table name, optionally database.table."`
	Connection   string `json:"connection,omitempty" jsonschema:"Connection name; omit for the default."`
	ForceRefresh bool   `json:"force_refresh,omitempty" jsonschema:"Read the database again instead of the 3-day cache."`
	IncludeDDL   bool   `json:"include_ddl,omitempty" jsonschema:"Add the CREATE TABLE statement."`
}

type infoInput struct {
	TableName    string `json:"table_name" jsonschema:"Table name, optionally database.table."`
	Connection   string `json:"connection,omitempty" jsonschema:"Connection name; omit for the default."`
	ForceRefresh bool   `json:"force_refresh,omitempty" jsonschema:"Read the database again instead of the 3-day cache."`
}

type listTablesInput struct {
	Connection string `json:"connection,omitempty" jsonschema:"Connection name; omit for the default."`
	Database   string `json:"database,omitempty" jsonschema:"Database inside the connection; omit for its default."`
	Like       string `json:"like,omitempty" jsonschema:"SQL LIKE pattern on the table name, for example '%order%'."`
}

type findInput struct {
	Search string `json:"search" jsonschema:"Table name or part of one."`
	Limit  int    `json:"limit,omitempty" jsonschema:"Matches to return: 10 by default, 200 at most."`
}

type explainInput struct {
	SQL        string   `json:"sql" jsonschema:"The read-only statement to plan."`
	Connection string   `json:"connection,omitempty" jsonschema:"Connection name; omit for the default."`
	TimeoutS   *float64 `json:"timeout_s,omitempty" jsonschema:"Seconds this call may take: 60 by default, 900 at most."`
}

func New(t *tools.Server, version string, logger *slog.Logger) *mcp.Server {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "sql-buddy", Version: version},
		&mcp.ServerOptions{Instructions: Instructions, Logger: logger, HasTools: true})
	add(server, logger, "query", func(ctx context.Context, in queryInput) string {
		return t.Query(ctx, in.SQL, in.Connection, seconds(in.TimeoutS))
	})
	add(server, logger, "check_connection", func(ctx context.Context, in connectionInput) string {
		return t.CheckConnection(ctx, in.Connection, seconds(in.TimeoutS))
	})
	add(server, logger, "get_table_definition", func(ctx context.Context, in definitionInput) string {
		return t.GetTableDefinition(ctx, in.TableName, in.Connection, in.ForceRefresh, in.IncludeDDL)
	})
	add(server, logger, "get_info", func(ctx context.Context, in infoInput) string {
		return t.GetInfo(ctx, in.TableName, in.Connection, in.ForceRefresh)
	})
	add(server, logger, "list_tables_tool", func(ctx context.Context, in listTablesInput) string {
		return t.ListTables(ctx, in.Connection, in.Database, in.Like)
	})
	add(server, logger, "list_connections_tool", func(ctx context.Context, _ struct{}) string {
		return t.ListConnections(ctx)
	})
	add(server, logger, "find_table", func(ctx context.Context, in findInput) string {
		return t.FindTable(ctx, in.Search, in.Limit)
	})
	add(server, logger, "explain", func(ctx context.Context, in explainInput) string {
		return t.Explain(ctx, in.SQL, in.Connection, seconds(in.TimeoutS))
	})
	server.AddPrompt(&mcp.Prompt{Name: "setup",
		Description: "Walk an agent through giving the user a working connection: what to ask, how to write db.ini, how to check it."},
		func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{Description: "Set up SQL Buddy", Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: agentguide.Text}},
			}}, nil
		})
	return server
}

func seconds(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func add[In any](server *mcp.Server, logger *slog.Logger, name string, run func(context.Context, In) string) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: descriptions[name]},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			start := time.Now()
			out := run(ctx, in)
			var probe struct {
				Error json.RawMessage `json:"error"`
				Kind  string          `json:"kind"`
			}
			_ = json.Unmarshal([]byte(out), &probe)
			level, status := slog.LevelInfo, tools.StatusOK
			if len(probe.Error) > 0 {
				level, status = slog.LevelWarn, probe.Kind
				if status == "" {
					status = tools.StatusError
				}
			}
			logger.LogAttrs(ctx, level, "call",
				slog.String("tool", name),
				slog.Float64("ms", float64(time.Since(start).Microseconds())/1000),
				slog.Int("bytes", len(out)),
				slog.String("status", status))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil, nil
		})
}
