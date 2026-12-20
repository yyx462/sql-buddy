package engine

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/yyx462/sql-buddy/go/internal/config"
)

const (
	tunnelOwnedByDBTunnel = "db-tunnel"
	tunnelOwnedByPython   = "the Python sql-buddy"
	defaultClickHousePort = 9000
	defaultMySQLPort      = 3306
)

var engineKeys = config.NewKeySet(
	"type", "user", "password", "database", "host", "port",
	"persistent_port", "local_port", "pool", "max_pool", "tunnel_auto_up",
)

type target struct {
	name     string
	section  string
	kind     string
	host     string
	port     int
	user     string
	password string
	database string
	pool     int
	maxPool  int
	autoUp   bool
	tunnel   string
}

func (t target) addr() string {
	return net.JoinHostPort(t.host, strconv.Itoa(t.port))
}

func (t target) tunnelHint() string {
	switch t.tunnel {
	case tunnelOwnedByDBTunnel:
		return " It sits behind a tunnel: run `db-tunnel status " + t.section + "`, then `db-tunnel up " +
			t.section + "` when it is down."
	case tunnelOwnedByPython:
		return " This address is the Python sql-buddy's own tunnel, open only while that tool runs; a `persistent_port` with db-tunnel is the steady path."
	}
	return " Check that the database is up."
}

func (e *Engine) resolve(cfg *config.File, name string) (target, []string, error) {
	t := target{name: name}
	section, err := cfg.Connection(name)
	if err != nil {
		return t, nil, e.newFailure(&t, KindUnknownConnection, err.Error(), "")
	}
	t.section = section.Name
	kind, err := cfg.ConnectionType(section.Name)
	if err != nil {
		return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
	}
	if kind != config.TypeClickHouse && kind != config.TypeMySQL {
		return t, nil, e.newFailure(&t, KindUnsupportedType,
			"section ["+section.Name+"] has type '"+kind+"', which is not a database", "")
	}
	t.kind = kind
	kept, ignored, err := section.DriverKeys(engineKeys)
	if err != nil {
		return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
	}
	values := make(map[string]string, len(kept))
	for _, kv := range kept {
		values[kv.Key] = kv.Value
	}
	pp, hasPersistentPort, err := optionalPort(values, "persistent_port")
	if err != nil {
		return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
	}
	lp, hasLocalPort, err := optionalPort(values, "local_port")
	if err != nil {
		return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
	}
	if hasPersistentPort && hasLocalPort && pp == lp {
		return t, nil, e.newFailure(&t, KindConfig,
			"persistent_port and local_port must differ: the first is db-tunnel's, the second the Python sql-buddy's", "")
	}
	t.host = values["host"]
	if t.host == "" {
		t.host = "127.0.0.1"
	}
	switch {
	case hasPersistentPort:
		t.host, t.port, t.tunnel = "127.0.0.1", pp, tunnelOwnedByDBTunnel
	case hasLocalPort:
		t.host, t.port, t.tunnel = "127.0.0.1", lp, tunnelOwnedByPython
	default:
		t.port = defaultClickHousePort
		if kind == config.TypeMySQL {
			t.port = defaultMySQLPort
		}
		if raw, ok := values["port"]; ok {
			t.port, err = wholeNumber("port", raw)
			if err != nil {
				return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
			}
		}
	}
	t.user, t.password, t.database = values["user"], values["password"], values["database"]
	t.maxPool = e.opts.DefaultMaxPool
	if raw, ok := values["max_pool"]; ok {
		t.maxPool, err = wholeNumber("max_pool", raw)
		if err != nil {
			return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
		}
	}
	t.pool = e.opts.DefaultPool
	if raw, ok := values["pool"]; ok {
		t.pool, err = wholeNumber("pool", raw)
		if err != nil {
			return t, nil, e.newFailure(&t, KindConfig, err.Error(), "")
		}
	}
	t.maxPool = max(1, t.maxPool)
	t.pool = min(max(1, t.pool), t.maxPool)
	switch strings.ToLower(values["tunnel_auto_up"]) {
	case "1", "true", "yes", "on":
		t.autoUp = true
	}
	e.redact.add(t.password)
	return t, ignored, nil
}

func optionalPort(values map[string]string, key string) (int, bool, error) {
	raw, ok := values[key]
	if !ok || raw == "" {
		return 0, false, nil
	}
	n, err := wholeNumber(key, raw)
	return n, true, err
}

func wholeNumber(key, raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s must be a whole number from 1 to 65535", key)
	}
	return n, nil
}
