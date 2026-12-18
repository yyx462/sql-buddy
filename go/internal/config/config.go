// Package config reads the db.ini that SQL Buddy shares with other tools.
//
// The file is owned by the user and written by several tools (db-tunnel keeps
// keys in it too), so this package mirrors the Python reader
// (connections/config_util.py + connections/manager.py) exactly: same
// section names, same defaults, and the PR #36 rule — a key the driver does
// not accept is dropped, never forwarded.
//
// No error from this package ever carries a value from db.ini: a value may
// be a password. Foreign keys are reported by name only.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FileName is the config file's name inside the config dir.
const FileName = "db.ini"

// Connection types (UBIQUITOUS_LANGUAGE.md: "Connection type").
const (
	TypeClickHouse = "clickhouse"
	TypeMySQL      = "mysql"
	TypeMariaDB    = "mariadb"
)

// Connection is one db.ini section: a configured, named DB endpoint.
type Connection struct {
	Name string
	// Type is the resolved Connection type: `clickhouse`, `mysql` or
	// `mariadb` from the section, else inferred from the section-name prefix.
	Type string
	// Values holds only the keys the driver accepts (plus the defaults),
	// with keys lower-cased and `$env:NAME` references resolved from the
	// environment. Nothing else in the section is forwarded.
	Values map[string]string
	// Dropped names, sorted, the section keys the driver does not accept —
	// other tools' keys, typos and sql-buddy's own `type`. Names only.
	Dropped []string
}

// Config is a parsed db.ini.
type Config struct {
	Path        string
	Connections map[string]*Connection
}

// mysqlKeys and clickhouseKeys are the db.ini vocabulary: the keyword names
// the Python drivers accept, frozen from inspect.signature(pymysql.connect)
// and from clickhouse_driver.connection.Connection plus the keywords
// Client.__init__ pops itself (pymysql 2.2.8, clickhouse-driver 0.2.10).
// Python reads these from the driver at import; Go carries the copy so a
// config read never imports a driver (ADR 0006).
var (
	mysqlKeys = map[string]bool{
		"auth_plugin_map": true, "autocommit": true, "binary_prefix": true,
		"bind_address": true, "charset": true, "client_flag": true,
		"collation": true, "compress": true, "connect_timeout": true,
		"conv": true, "cursorclass": true, "database": true, "db": true,
		"defer_connect": true, "host": true, "init_command": true,
		"local_infile": true, "max_allowed_packet": true, "named_pipe": true,
		"passwd": true, "password": true, "port": true, "program_name": true,
		"read_default_file": true, "read_default_group": true,
		"read_timeout": true, "server_public_key": true, "sql_mode": true,
		"ssl": true, "ssl_ca": true, "ssl_cert": true, "ssl_disabled": true,
		"ssl_key": true, "ssl_key_password": true, "ssl_verify_cert": true,
		"ssl_verify_identity": true, "unix_socket": true, "use_unicode": true,
		"user": true, "write_timeout": true,
	}
	clickhouseKeys = map[string]bool{
		"alt_hosts": true, "ca_certs": true, "certfile": true,
		"check_hostname": true, "ciphers": true, "client_name": true,
		"client_revision": true, "compress_block_size": true,
		"compression": true, "connect_timeout": true, "database": true,
		"disable_reconnect": true, "host": true,
		"input_format_null_as_default": true, "insert_block_size": true,
		"keyfile": true, "keypass": true, "namedtuple_as_json": true,
		"opentelemetry_traceparent": true, "opentelemetry_tracestate": true,
		"password": true, "port": true, "quota_key": true,
		"round_robin": true, "secure": true, "send_receive_timeout": true,
		"server_hostname": true, "server_side_params": true, "settings": true,
		"settings_is_important": true, "ssl_version": true,
		"strings_as_bytes": true, "strings_encoding": true,
		"sync_request_timeout": true, "tcp_keepalive": true,
		"use_numpy": true, "user": true, "verify": true,
	}
)

// driverDefaults are what the Python client factories set when a section
// omits them (manager.py _create_clickhouse_client / _create_mysql_client).
var driverDefaults = map[string]map[string]string{
	TypeClickHouse: {"port": "9000", "connect_timeout": "10", "send_receive_timeout": "900"},
	TypeMySQL:      {"port": "3306", "connect_timeout": "10", "read_timeout": "900", "write_timeout": "900"},
}

// Load reads the db.ini in dir. dir may be the directory holding db.ini or
// the file itself; an empty dir means Path(). A missing file is an error
// wrapping fs.ErrNotExist.
func Load(dir string) (*Config, error) {
	if dir == "" {
		dir = Path()
	}
	path := dir
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		path = filepath.Join(dir, FileName)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sections, order, err := parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// configparser folds [DEFAULT] into every section; it is not a section.
	defaults := sections["DEFAULT"]
	delete(sections, "DEFAULT")
	order = slices.DeleteFunc(order, func(name string) bool { return name == "DEFAULT" })
	cfg := &Config{Path: path, Connections: map[string]*Connection{}}
	for _, name := range order {
		for k, v := range defaults {
			if _, ok := sections[name][k]; !ok {
				sections[name][k] = v
			}
		}
		c, err := build(name, sections[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		cfg.Connections[name] = c
	}
	return cfg, nil
}

// build turns one raw section into a Connection: resolve the type, keep only
// the keys its driver accepts, apply the defaults.
func build(name string, section map[string]string) (*Connection, error) {
	ctype, err := resolveType(name, section)
	if err != nil {
		return nil, err
	}
	var accepts map[string]bool
	var defaults map[string]string
	switch ctype {
	case TypeClickHouse:
		accepts, defaults = clickhouseKeys, driverDefaults[TypeClickHouse]
	case TypeMySQL, TypeMariaDB:
		accepts, defaults = mysqlKeys, driverDefaults[TypeMySQL]
	default:
		return nil, fmt.Errorf("Unsupported connection type '%s' for [%s]", ctype, name)
	}
	c := &Connection{Name: name, Type: ctype, Values: map[string]string{}}
	for k, v := range section {
		if !accepts[k] {
			c.Dropped = append(c.Dropped, k)
			continue
		}
		if env, ok := strings.CutPrefix(v, "$env:"); ok {
			resolved, set := os.LookupEnv(env)
			if !set {
				return nil, fmt.Errorf("[%s] $env:%s is not set in the environment; set the variable (or the .env file) and retry", name, env)
			}
			v = resolved
		}
		c.Values[k] = v
	}
	slices.Sort(c.Dropped)
	for k, v := range defaults {
		if _, ok := c.Values[k]; !ok {
			c.Values[k] = v
		}
	}
	return c, nil
}

// resolveType reads an explicit `type = clickhouse|mysql|mariadb`; older
// sections without one are inferred from the section-name prefix.
func resolveType(name string, section map[string]string) (string, error) {
	if explicit, ok := section["type"]; ok && explicit != "" {
		return strings.ToLower(strings.TrimSpace(explicit)), nil
	}
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "ck"):
		return TypeClickHouse, nil
	case strings.HasPrefix(lower, "db"), strings.HasPrefix(lower, "mysql"):
		return TypeMySQL, nil
	}
	return "", fmt.Errorf("Unknown connection type for [%s]; set `type = clickhouse|mysql` in db.ini", name)
}

// parse reads INI text the way configparser.RawConfigParser does: `[section]`
// headers, `key = value` (or `key: value`), `#`/`;` comment lines, keys
// lower-cased, and a duplicate section or key is an error. Parse errors cite
// the line number, never the line: a malformed line may hold a password.
func parse(src []byte) (sections map[string]map[string]string, order []string, err error) {
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))
	sections = map[string]map[string]string{}
	current := ""
	for n, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") || len(line) < 2 {
				return nil, nil, fmt.Errorf("line %d: bad section header", n+1)
			}
			current = line[1 : len(line)-1]
			if _, dup := sections[current]; dup {
				return nil, nil, fmt.Errorf("line %d: duplicate section [%s]", n+1, current)
			}
			sections[current] = map[string]string{}
			order = append(order, current)
			continue
		}
		if current == "" {
			return nil, nil, fmt.Errorf("line %d: content before the first section header", n+1)
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			if key, value, ok = strings.Cut(line, ":"); !ok {
				return nil, nil, fmt.Errorf("line %d: expected `key = value`", n+1)
			}
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			return nil, nil, fmt.Errorf("line %d: empty key", n+1)
		}
		if _, dup := sections[current][key]; dup {
			return nil, nil, fmt.Errorf("line %d: duplicate key %q in section [%s]", n+1, key, current)
		}
		sections[current][key] = strings.TrimSpace(value)
	}
	return sections, order, nil
}
