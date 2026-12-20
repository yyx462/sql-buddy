package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/yyx462/sql-buddy/go/internal/agentguide"
	"github.com/yyx462/sql-buddy/go/internal/config"
)

type connectionSpec struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Database string `json:"database"`
	Replace  bool   `json:"replace"`
}

const defaultPortClickHouse, defaultPortMySQL = 9000, 3306

func runInit(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := newFlags("init", stderr)
	fromStdin := flags.Bool("json-stdin", false, "read the connections as JSON from standard input instead of asking")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	var specs []connectionSpec
	var err error
	if *fromStdin {
		specs, err = readSpecs(stdin)
	} else {
		specs, err = askSpecs(stdin, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "sql-buddy init:", err)
		return 1
	}
	path := configWritePath()
	added, err := writeConfig(path, specs)
	if err != nil {
		fmt.Fprintln(stderr, "sql-buddy init:", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s to %s\n", strings.Join(added, ", "), path)
	fmt.Fprintln(stdout, "next:  sql-buddy doctor --connect        checks each connection")
	fmt.Fprintln(stdout, "       sql-buddy mcp print              the block for your MCP client")
	return 0
}

func configWritePath() string {
	if raw := os.Getenv(config.EnvOverride); raw != "" {
		expanded := os.ExpandEnv(raw)
		if info, err := os.Stat(expanded); err == nil && info.IsDir() {
			return filepath.Join(expanded, config.FileName)
		}
		return expanded
	}
	return filepath.Join(config.DefaultDir(), config.FileName)
}

func readSpecs(r io.Reader) ([]connectionSpec, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("could not read standard input: %w", err)
	}
	var one connectionSpec
	var many []connectionSpec
	switch {
	case json.Unmarshal(raw, &many) == nil:
	case json.Unmarshal(raw, &one) == nil:
		many = []connectionSpec{one}
	default:
		return nil, fmt.Errorf("standard input is not the expected JSON: a connection object or a list of them")
	}
	for i := range many {
		if err := many[i].fill(); err != nil {
			return nil, err
		}
	}
	return many, nil
}

func (s *connectionSpec) fill() error {
	s.Type = strings.ToLower(strings.TrimSpace(s.Type))
	s.Name = strings.TrimSpace(s.Name)
	if s.Type != config.TypeClickHouse && s.Type != config.TypeMySQL {
		return fmt.Errorf("connection %q: type must be %q or %q", s.Name, config.TypeMySQL, config.TypeClickHouse)
	}
	if s.Name == "" {
		return fmt.Errorf("every connection needs a name")
	}
	if strings.ContainsAny(s.Name, "[]=\"'\n\r\t ") {
		return fmt.Errorf("connection name %q: use letters, digits, - and _ only", s.Name)
	}
	for _, field := range []struct{ name, value string }{{"user", s.User}, {"password", s.Password}, {"host", s.Host}, {"database", s.Database}} {
		if strings.ContainsAny(field.value, "\n\r") {
			return fmt.Errorf("connection %q: %s must be one line", s.Name, field.name)
		}
	}
	if s.User == "" {
		return fmt.Errorf("connection %q: user is required", s.Name)
	}
	if s.Host == "" {
		s.Host = "127.0.0.1"
	}
	if s.Port == 0 {
		s.Port = defaultPortMySQL
		if s.Type == config.TypeClickHouse {
			s.Port = defaultPortClickHouse
		}
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("connection %q: port must be between 1 and 65535", s.Name)
	}
	return nil
}

func askSpecs(stdin io.Reader, stdout io.Writer) ([]connectionSpec, error) {
	in := bufio.NewReader(stdin)
	ask := func(prompt string) (string, error) {
		fmt.Fprint(stdout, prompt+" ")
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("no answer; run `sql-buddy agents` for the guide")
		}
		return strings.TrimSpace(line), nil
	}
	kind, err := ask("Database type: clickhouse or mysql?")
	if err != nil {
		return nil, err
	}
	name, err := ask("Connection name (one word your agent will use, for example orders):")
	if err != nil {
		return nil, err
	}
	host, err := ask("Database host (name or address as reached from this computer, Enter for 127.0.0.1):")
	if err != nil {
		return nil, err
	}
	portText, err := ask("Port (Enter for the default: 3306 for mysql, 9000 for clickhouse):")
	if err != nil {
		return nil, err
	}
	user, err := ask("Database user (a read-only account):")
	if err != nil {
		return nil, err
	}
	fmt.Fprint(stdout, "Database password (typing is hidden): ")
	passwordBytes, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Fprintln(stdout)
	if err != nil {
		return nil, fmt.Errorf("could not read the password hidden; use --json-stdin instead: %w", err)
	}
	database, err := ask("Default database (Enter to skip):")
	if err != nil {
		return nil, err
	}
	port := 0
	if portText != "" {
		if port, err = strconv.Atoi(portText); err != nil {
			return nil, fmt.Errorf("port %q is not a number", portText)
		}
	}
	spec := connectionSpec{Type: kind, Name: name, Host: host, Port: port, User: user, Password: string(passwordBytes), Database: database}
	if err := spec.fill(); err != nil {
		return nil, err
	}
	return []connectionSpec{spec}, nil
}

func (s connectionSpec) section() string {
	lines := []string{"[" + s.Name + "]", "type = " + s.Type, "host = " + s.Host, "port = " + strconv.Itoa(s.Port), "user = " + s.User}
	if s.Password != "" {
		lines = append(lines, "password = "+s.Password)
	}
	if s.Database != "" {
		lines = append(lines, "database = "+s.Database)
	}
	return strings.Join(lines, "\n") + "\n"
}

func writeConfig(path string, specs []connectionSpec) ([]string, error) {
	content := ""
	if raw, err := os.ReadFile(path); err == nil {
		content = string(raw)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	added := []string{}
	for _, spec := range specs {
		block, rest, found := cutSection(content, spec.Name)
		if found && !spec.Replace {
			return nil, fmt.Errorf("connection %q already exists in %s; add \"replace\": true to change it", spec.Name, path)
		}
		if found {
			content = block + spec.section() + rest
		} else {
			if content != "" && !strings.HasSuffix(content, "\n") {
				content += "\n"
			}
			content += "\n" + spec.section()
		}
		added = append(added, "["+spec.Name+"]")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(strings.TrimPrefix(content, "\n")), 0o600); err != nil {
		return nil, err
	}
	return added, os.Chmod(path, 0o600)
}

func cutSection(content, name string) (before, after string, found bool) {
	header := "[" + name + "]"
	start := 0
	for {
		at := indexOfLine(content[start:], header)
		if at < 0 {
			return content, "", false
		}
		start += at
		if start == 0 || content[start-1] == '\n' {
			break
		}
		start += len(header)
	}
	end := len(content)
	if next := strings.IndexByte(content[start+len(header):], '\n'); next >= 0 {
		rest := content[start+len(header)+next+1:]
		if at := indexOfLine(rest, "["); at >= 0 {
			end = start + len(header) + next + 1 + at
		}
	}
	return content[:start], content[end:], true
}

func indexOfLine(text, prefix string) int {
	at := strings.Index(text, prefix)
	for at > 0 && text[at-1] != '\n' {
		next := strings.Index(text[at+1:], prefix)
		if next < 0 {
			return -1
		}
		at += 1 + next
	}
	return at
}

func runAgents(stdout io.Writer) int {
	fmt.Fprint(stdout, agentguide.Text)
	return 0
}
