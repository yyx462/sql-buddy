// Package config reads the db.ini that SQL Buddy shares with other tools.
//
// The file is owned by the user and written by several tools (db-tunnel keeps
// keys in it too), so this package mirrors the Python reader —
// connections/config_util.py plus the config half of connections/manager.py —
// rule for rule: the same section names, the same key names, [DEFAULT]
// inheritance, `$env:NAME` references, and the PR #36 rule that a key the
// driver does not accept is ignored, never forwarded. ini.go carries the
// configparser port and lists the rules it pins.
//
// Nothing is resolved before it is needed: a section with an unknown type or
// an unset `$env:` reference fails when THAT Connection is used, exactly as
// it does in Python, so one bad section never takes the others down.
//
// No error from this package carries a value from db.ini: a value may be a
// password. Foreign keys and parse errors are reported by name and line
// number only.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/yyx462/sql-buddy/go/internal/pystr"
)

// FileName is the config file's name inside the config dir.
const FileName = "db.ini"

// EnvOverride names the db.ini — or the directory holding it — explicitly.
// When set it is strict: a missing file is an error, never a fallback.
const EnvOverride = "SQL_BUDDY_CONFIG"

// Connection types (UBIQUITOUS_LANGUAGE.md: "Connection type").
const (
	TypeClickHouse = "clickhouse"
	TypeMySQL      = "mysql"
)

// File is a parsed db.ini: the RawConfigParser read_config returns.
type File struct {
	Path string

	order    []string
	sections map[string]*sectionData
	defaults *sectionData
}

// Load reads the db.ini at Path(): what DBManager() with no argument does.
func Load() (*File, error) {
	return LoadFile(Path())
}

// LoadFile reads and parses the db.ini at path. A missing file is a
// *FileNotFoundError — DBManager's own check, which list_connections turns
// into an empty listing; a malformed file is a parse error.
func LoadFile(path string) (*File, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, &FileNotFoundError{Path: path}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	order, sections, defaults, err := parseINI(decodeINI(raw))
	if err != nil {
		return nil, err
	}
	return &File{Path: path, order: order, sections: sections, defaults: defaults}, nil
}

// Sections lists the section names in file order, without [DEFAULT]:
// cfg.sections(). Bastion blocks ([ssh:*]) are sections too; skip them with
// IsBastionBlock where Python does.
func (f *File) Sections() []string { return slices.Clone(f.order) }

// HasSection reports whether name is a section of the file — the exact
// name, case-sensitive. [DEFAULT] counts, as it does for `name in cfg`.
func (f *File) HasSection(name string) bool {
	return name == defaultSection || f.sections[name] != nil
}

// Section returns the section with exactly this name, or a *NoSectionError
// (configparser's own error for cfg.get / cfg.options).
func (f *File) Section(name string) (*Section, error) {
	if !f.HasSection(name) {
		return nil, &NoSectionError{Section: name}
	}
	return f.section(name), nil
}

// Connection returns the section a Connection name refers to. Connection
// names use `_` where db.ini sections use `-` — DBManager.__getattr__ — so
// `ck_prod` is the section `[ck-prod]`. An unknown name is an
// *UnknownConnectionError, the AttributeError that lookup raises and one of
// the classes server.py's hint logic keys on.
func (f *File) Connection(name string) (*Section, error) {
	section := strings.ReplaceAll(name, "_", "-")
	if !f.HasSection(section) {
		return nil, &UnknownConnectionError{Section: section}
	}
	return f.section(section), nil
}

// ConnectionType resolves a section's DBMS type: connections.manager.
// connection_type. An explicit `type` wins, trimmed and lower-cased;
// otherwise it is inferred from the section-name prefix, case-sensitively
// (`ck*` → clickhouse, `db*` and `mysql*` → mysql); otherwise it is an error
// carrying Python's exact text.
func (f *File) ConnectionType(section string) (string, error) {
	if !f.HasSection(section) {
		return "", &NoSectionError{Section: section}
	}
	if explicit, ok := f.section(section).Get("type"); ok && explicit != "" {
		return strings.ToLower(pystr.Strip(explicit)), nil
	}
	switch {
	case strings.HasPrefix(section, "ck"):
		return TypeClickHouse, nil
	case strings.HasPrefix(section, "db"), strings.HasPrefix(section, "mysql"):
		return TypeMySQL, nil
	}
	return "", fmt.Errorf("Unknown connection type for [%s]; set `type = clickhouse|mysql` in db.ini", section)
}

// IsBastionBlock reports whether a section is an `[ssh:*]` bastion
// definition rather than a Connection: the prefix test list_connections,
// find_table and the tunnel manager all apply, case-insensitively.
func IsBastionBlock(section string) bool {
	return strings.HasPrefix(strings.ToLower(section), "ssh:")
}

func (f *File) section(name string) *Section {
	own, ok := f.sections[name]
	if !ok { // [DEFAULT]: its own keys are the defaults
		own = f.defaults
	}
	return &Section{Name: name, own: own, defaults: f.defaults}
}

// Section is one db.ini section with its [DEFAULT] keys folded in.
type Section struct {
	Name string

	own      *sectionData
	defaults *sectionData
}

// KeyValue is one `key = value` of a section, the key lower-cased.
type KeyValue struct {
	Key   string
	Value string
}

// Get returns the value of key, found whatever its case in the file and
// through [DEFAULT]: cfg[section][key] / cfg.get(section, key, fallback=None).
func (s *Section) Get(key string) (string, bool) {
	return s.at(strings.ToLower(key))
}

func (s *Section) at(key string) (string, bool) {
	if v, ok := s.own.get(key); ok {
		return v, true
	}
	return s.defaults.get(key)
}

// Keys lists the section's key/value pairs in file order — the section's own
// keys, then the ones it inherits from [DEFAULT] without overriding — the
// order of cfg[section].items().
func (s *Section) Keys() []KeyValue {
	out := make([]KeyValue, 0, len(s.own.order)+len(s.defaults.order))
	for _, k := range s.own.keysWithDefaults(s.defaults) {
		v, _ := s.at(k)
		out = append(out, KeyValue{Key: k, Value: v})
	}
	return out
}

// DriverKeys applies the PR #36 rule to the section: only the keys in
// accepts are returned, every other key is reported by NAME in ignored
// (sorted). The returned values have their `$env:NAME` references resolved
// from the environment; an unset reference fails this section only, with
// Python's message.
//
// A nil or empty accepts means the driver takes anything: nothing is dropped.
//
// ignored is the list to log, names only — a value may be a password. The
// Python manager logs it as:
//
//	db.ini [<section>]: ignoring keys the driver does not accept: <sorted, ", "-joined>
//
// It is the driver layer that names its vocabulary; this package only
// enforces it, so the Go drivers declare their own keys rather than copying
// the Python drivers' (manager._resolve_conn_config).
func (s *Section) DriverKeys(accepts KeySet) (kept []KeyValue, ignored []string, err error) {
	for _, k := range s.own.keysWithDefaults(s.defaults) {
		if len(accepts) > 0 {
			if _, ok := accepts[k]; !ok {
				ignored = append(ignored, k)
				continue
			}
		}
		raw, _ := s.at(k)
		v, err := ResolveEnv(raw)
		if err != nil {
			return nil, nil, err
		}
		kept = append(kept, KeyValue{Key: k, Value: v})
	}
	slices.Sort(ignored)
	return kept, ignored, nil
}

// KeySet is the set of key names a driver accepts.
type KeySet map[string]struct{}

// NewKeySet builds a KeySet from key names, folding each to lower case the
// way configparser stores them.
func NewKeySet(keys ...string) KeySet {
	set := make(KeySet, len(keys))
	for _, k := range keys {
		set[strings.ToLower(k)] = struct{}{}
	}
	return set
}

// ResolveEnv resolves a `$env:NAME` reference against the environment:
// connections.config_util.resolve_env. Any other value comes back as is. An
// unset variable is an error naming the variable and nothing else.
func ResolveEnv(value string) (string, error) {
	varName, ok := strings.CutPrefix(value, "$env:")
	if !ok {
		return value, nil
	}
	resolved, set := os.LookupEnv(varName)
	if !set {
		return "", fmt.Errorf("[配置缺失] $env:%s 未在环境中设置。请确认 .env 文件存在（参考 .env.example）或手动设置该环境变量。", varName)
	}
	return resolved, nil
}

// FileNotFoundError reports a db.ini that is not there: the error
// DBManager.__init__ raises. errors.Is(err, fs.ErrNotExist) holds.
type FileNotFoundError struct {
	Path string
}

func (e *FileNotFoundError) Error() string { return "Config file not found: " + e.Path }

func (e *FileNotFoundError) Unwrap() error { return fs.ErrNotExist }

// NoSectionError reports a lookup against a section the file does not have:
// configparser.NoSectionError.
type NoSectionError struct {
	Section string
}

func (e *NoSectionError) Error() string { return "No section: " + pystr.Repr(e.Section) }

// UnknownConnectionError reports a Connection name with no section behind
// it: the AttributeError DBManager.__getattr__ raises.
type UnknownConnectionError struct {
	Section string
}

func (e *UnknownConnectionError) Error() string {
	return fmt.Sprintf("No section [%s] in config", e.Section)
}
