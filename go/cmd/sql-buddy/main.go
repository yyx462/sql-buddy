package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/mcpserver"
	"github.com/yyx462/sql-buddy/go/internal/tools"
)

var Version = "2.0.0-dev"

const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 7801
	ServerName  = "sql-buddy"
)

var commands = []string{
	"mcp                      MCP server over stdio (also the default with no command)",
	"serve [--host H] [--port P]   one shared MCP server over HTTP, at http://H:P/mcp",
	"serve --print-launchd    a launchd unit that keeps `serve` running",
	"mcp print [--client opencode|claude|stdio]   the config block for an MCP client",
	"usage [--days N] [--connection NAME] [--tool NAME] [--json]   what was called and how slow",
	"history [--last N] [--connection NAME]    the newest query log rows",
	"init                      ask a few questions and write db.ini (--json-stdin to send JSON)",
	"agents                    print the guide that shows an agent how to set this up",
	"doctor [--connect]        config, cache, connections; --connect pings each one",
	"version                   print the version",
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	command, rest := "mcp", []string(nil)
	if len(args) > 0 {
		command, rest = args[0], args[1:]
	}
	switch command {
	case "version", "--version", "-V":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "sql-buddy version: unexpected argument %q\n", rest[0])
			return 2
		}
		fmt.Fprintln(stdout, Version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	case "mcp":
		return runMCP(rest, stdout, stderr)
	case "serve":
		return runServe(rest, stdout, stderr)
	case "usage":
		return runUsage(rest, stdout, stderr)
	case "history":
		return runHistory(rest, stdout, stderr)
	case "doctor":
		return runDoctor(rest, stdout, stderr)
	case "init":
		return runInit(rest, stdin, stdout, stderr)
	case "agents":
		return runAgents(stdout)
	}
	fmt.Fprintf(stderr, "sql-buddy: unknown command %q\n\n", command)
	printUsage(stderr)
	return 2
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, "sql-buddy — read-only MySQL and ClickHouse access for AI agents (MCP)")
	fmt.Fprintln(out, "environment: SQL_BUDDY_CONFIG names db.ini or its folder; SQL_BUDDY_DEFAULT_CONNECTION sets the default")
	fmt.Fprintln(out, "commands:")
	for _, line := range commands {
		fmt.Fprintln(out, "  "+line)
	}
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags
}

func runMCP(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return serveProcess(stderr, false, func(ctx context.Context, server *mcp.Server) error {
			return server.Run(ctx, &mcp.StdioTransport{})
		})
	}
	if args[0] != "print" {
		fmt.Fprintf(stderr, "sql-buddy mcp: unknown argument %q; only `print` is accepted\n", args[0])
		return 2
	}
	return runMCPPrint(args[1:], stdout, stderr)
}

func serveProcess(stderr io.Writer, stopOnSignal bool, listen func(context.Context, *mcp.Server) error) int {
	ctx, cancel := context.WithCancel(context.Background())
	if stopOnSignal {
		ctx, cancel = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	}
	defer cancel()
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	eng := engine.New("", engine.Options{Logger: logger})
	defer eng.Close()
	server := mcpserver.New(tools.New(eng, "", logger), Version, logger)
	if err := listen(ctx, server); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "sql-buddy:", err)
		return 1
	}
	return 0
}

func runServe(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("serve", stderr)
	host := flags.String("host", DefaultHost, "address to listen on")
	port := flags.Int("port", DefaultPort, "port to listen on")
	printUnit := flags.Bool("print-launchd", false, "print a launchd unit that keeps this server running, then exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "sql-buddy serve: unexpected argument %q\n", flags.Arg(0))
		return 2
	}
	if *printUnit {
		fmt.Fprint(stdout, launchdUnit(*host, *port))
		return 0
	}
	return serveProcess(stderr, true, func(ctx context.Context, server *mcp.Server) error {
		mux := http.NewServeMux()
		mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "sql-buddy %s: the MCP endpoint is /mcp\n", Version)
		})
		httpServer := &http.Server{Handler: mux}
		listener, err := net.Listen("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "sql-buddy %s: serving MCP at http://%s/mcp\n", Version, listener.Addr())
		go func() {
			<-ctx.Done()
			httpServer.Close()
		}()
		return httpServer.Serve(listener)
	})
}

func launchdUnit(host string, port int) string {
	program := "/absolute/path/to/sql-buddy"
	if exe, err := os.Executable(); err == nil {
		program = exe
	}
	home, _ := os.UserHomeDir()
	logPath := filepath.Join(home, "Library", "Logs", "sql-buddy.log")
	field := func(name, value string) string {
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(value))
		return "    <key>" + name + "</key>\n    <string>" + escaped.String() + "</string>\n"
	}
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("    <key>Label</key>\n    <string>com.sqlbuddy.serve</string>\n")
	b.WriteString("    <key>ProgramArguments</key>\n    <array>\n")
	for _, arg := range []string{program, "serve", "--host", host, "--port", strconv.Itoa(port)} {
		b.WriteString("        <string>")
		_ = xml.EscapeText(&b, []byte(arg))
		b.WriteString("</string>\n")
	}
	b.WriteString("    </array>\n")
	if cfg := os.Getenv(config.EnvOverride); cfg != "" {
		b.WriteString("    <key>EnvironmentVariables</key>\n    <dict>\n" + field(config.EnvOverride, cfg) + "    </dict>\n")
	}
	b.WriteString("    <key>RunAtLoad</key>\n    <true/>\n")
	b.WriteString("    <key>KeepAlive</key>\n    <true/>\n")
	b.WriteString("    <key>StandardErrorPath</key>\n    <string>" + logPath + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func runMCPPrint(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("mcp print", stderr)
	client := flags.String("client", "opencode", "opencode, claude or stdio")
	host := flags.String("host", DefaultHost, "host the shared server listens on")
	port := flags.Int("port", DefaultPort, "port the shared server listens on")
	url := flags.String("url", "", "the full MCP endpoint; overrides --host and --port")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *url == "" {
		*url = fmt.Sprintf("http://%s/mcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
	}
	var entry map[string]any
	switch *client {
	case "opencode":
		entry = map[string]any{"type": "remote", "url": *url, "enabled": true}
	case "claude":
		entry = map[string]any{"type": "http", "url": *url}
	case "stdio":
		exe, err := os.Executable()
		if err != nil {
			exe = "/absolute/path/to/sql-buddy"
		}
		entry = map[string]any{"command": exe, "args": []string{"mcp"}}
		if cfg := os.Getenv(config.EnvOverride); cfg != "" {
			entry["env"] = map[string]string{config.EnvOverride: cfg}
		}
	default:
		fmt.Fprintf(stderr, "sql-buddy mcp print: unknown client %q; use opencode, claude or stdio\n", *client)
		return 2
	}
	encoded, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{ServerName: entry}}, "", "  ")
	fmt.Fprintln(stdout, string(encoded))
	return 0
}

func runUsage(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("usage", stderr)
	days := flags.Int("days", 7, "how many days back to read")
	connection := flags.String("connection", "", "only this connection")
	tool := flags.String("tool", "", "only this tool")
	asJSON := flags.Bool("json", false, "print the report as JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	rows, err := tools.ReadLog(tools.DefaultDir(), time.Now().AddDate(0, 0, -*days))
	if err != nil {
		fmt.Fprintln(stderr, "sql-buddy usage:", err)
		return 1
	}
	rows = filterRows(rows, *connection, *tool, "")
	report := tools.BuildReport(rows)
	if *asJSON {
		encoded, _ := json.MarshalIndent(report, "", "  ")
		fmt.Fprintln(stdout, string(encoded))
		return 0
	}
	fmt.Fprintf(stdout, "sql-buddy usage: %d calls", report.LogRows)
	if report.LogRows > 0 {
		fmt.Fprintf(stdout, " from %s to %s", report.Since, report.Until)
	}
	fmt.Fprintln(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tCALLS\tERRORS\tP50_MS\tP99_MS\tROWS\tOUT_BYTES")
	for _, tool := range sortedTools(report.Tools) {
		stat := report.Tools[tool]
		fmt.Fprintf(tw, "%s\t%d\t%d\t%.1f\t%.1f\t%d\t%d\n", tool, stat.Calls, stat.Errors, stat.P50MS, stat.P99MS, stat.Rows, stat.Bytes)
	}
	tw.Flush()
	fmt.Fprintln(stdout, "connections:")
	for _, name := range sortedKeys(report.Connections) {
		fmt.Fprintf(stdout, "  %-24s %d\n", name, report.Connections[name])
	}
	if len(report.ErrorKinds) > 0 {
		fmt.Fprintln(stdout, "error kinds:")
		for _, kind := range sortedKeys(report.ErrorKinds) {
			fmt.Fprintf(stdout, "  %-24s %d\n", kind, report.ErrorKinds[kind])
		}
	}
	if len(report.Slowest) > 0 {
		fmt.Fprintln(stdout, "slowest:")
		for _, row := range report.Slowest[:min(5, len(report.Slowest))] {
			fmt.Fprintf(stdout, "  %9.0f ms  %-22s %-12s %s\n", row.MS, row.Tool, row.Connection, oneLine(row.SQL, 90))
		}
	}
	return 0
}

func runHistory(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("history", stderr)
	last := flags.Int("last", 20, "how many rows, newest first")
	connection := flags.String("connection", "", "only this connection")
	table := flags.String("table", "", "only statements naming this table")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	rows, err := tools.ReadLog(tools.DefaultDir(), time.Now().AddDate(0, 0, -tools.LogRetentionDays))
	if err != nil {
		fmt.Fprintln(stderr, "sql-buddy history:", err)
		return 1
	}
	rows = filterRows(rows, *connection, "", *table)
	for i, j := 0, len(rows)-1; i < *last && j >= 0; i, j = i+1, j-1 {
		row := rows[j]
		fmt.Fprintf(stdout, "%s  %-22s %-14s %8.1f ms  %-12s %s\n", row.At.Local().Format("2006-01-02 15:04:05"), row.Tool, row.Connection, row.MS, row.Status, oneLine(row.SQL, 110))
	}
	return 0
}

func filterRows(rows []tools.LogRow, connection, tool, table string) []tools.LogRow {
	kept := rows[:0]
	for _, row := range rows {
		if connection != "" && row.Connection != connection && row.Connection != strings.ReplaceAll(connection, "_", "-") {
			continue
		}
		if tool != "" && row.Tool != tool {
			continue
		}
		if table != "" && !strings.Contains(strings.ToLower(row.SQL), strings.ToLower(table)) {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

func oneLine(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > max {
		return text[:max] + "…"
	}
	return text
}

func sortedTools(stats map[string]tools.ToolStat) []string {
	names := sortedKeys(stats)
	sort.Slice(names, func(i, j int) bool {
		if stats[names[i]].Calls != stats[names[j]].Calls {
			return stats[names[i]].Calls > stats[names[j]].Calls
		}
		return names[i] < names[j]
	})
	return names
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("doctor", stderr)
	connect := flags.Bool("connect", false, "also ping every database connection")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	cfgPath := config.Path()
	fmt.Fprintf(stdout, "config:   %s\n", cfgPath)
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		fmt.Fprintf(stdout, "          not usable yet: %v\n", err)
		fmt.Fprintln(stdout, "next:  sql-buddy init            answer a few questions and write the file")
		fmt.Fprintln(stdout, "       sql-buddy agents          the guide (what to ask, what a jump host is)")
		return 1
	}
	fmt.Fprintf(stdout, "cache:    %s\n", tools.DefaultDir())
	if tool, err := exec.LookPath("db-tunnel"); err == nil {
		fmt.Fprintf(stdout, "tunnel:   db-tunnel at %s\n", tool)
	} else {
		fmt.Fprintln(stdout, "tunnel:   db-tunnel is not on PATH; a connection behind a tunnel must be opened another way")
	}
	eng := engine.New(cfgPath, engine.Options{})
	defer eng.Close()
	status := 0
	for _, section := range cfg.Sections() {
		if config.IsBastionBlock(section) {
			continue
		}
		kind, _ := cfg.ConnectionType(section)
		line := fmt.Sprintf("%-18s %-11s", section, kind)
		if kind == config.TypeClickHouse || kind == config.TypeMySQL {
			if !*connect {
				line += "not checked (run with --connect)"
			} else if latency, err := eng.Ping(context.Background(), section, tools.PingTimeout); err != nil {
				var fail *engine.Error
				if errors.As(err, &fail) {
					line += fmt.Sprintf("FAIL %s [%s] %s", fail.Message, fail.Kind, fail.Hint)
				} else {
					line += "FAIL " + err.Error()
				}
				status = 1
			} else {
				line += fmt.Sprintf("ok in %s", latency.Round(time.Millisecond))
			}
		}
		fmt.Fprintln(stdout, line)
	}
	return status
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
