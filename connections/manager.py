"""DBManager: builds and caches DB clients from db.ini sections.

`DBManager` returns raw driver clients; `LockedDBManager` returns clients
wrapped by the read-only guard (the "Locked" layer). Both honor the
self-managed SSH tunnel (`tunnel.py`): a tunneled connection connects to
`localhost:local_port`, and the cached client is rebuilt whenever the tunnel's
generation bumps (the previous TCP socket is dead after a restart).
"""

import configparser
import inspect
import logging
import os
import sys
from contextlib import contextmanager
from typing import Any, Dict, FrozenSet, Tuple

import pymysql
from clickhouse_driver import Client, errors
from clickhouse_driver.connection import Connection

from .config_util import read_config, resolve_env, config_path
from .runtime import get_windows_host_ip, is_wsl
from .wrappers import (
    LockedClickHouseClient,
    LockedMySQLConnectionWrapper,
    MySQLConnectionWrapper,
)

# tunnel.py lives at the repo root; make sure it's importable regardless of cwd.
_REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _REPO_ROOT not in sys.path:
    sys.path.insert(0, _REPO_ROOT)

logger = logging.getLogger(__name__)

# db.ini is shared with other tools (db-tunnel keeps `persistent_port` per
# section). sql-buddy hands a section to the driver as kwargs, so a key that
# belongs to another tool reached the driver and killed every connection
# (`Connection.__init__() got an unexpected keyword argument 'persistent_port'`,
# receipt 2026-12-02). The accepted-key set is therefore read from the drivers
# themselves: sql-buddy stays independent of whatever else writes the file,
# and a driver upgrade is followed without an edit here.
#
# `Client.__init__` is `(self, *args, **kwargs)` — not introspectable — so its
# own keyword names (the ones it pops before forwarding to `Connection`) are
# listed by hand. These are the driver's vocabulary, not another tool's; keep
# in step with clickhouse_driver/client.py `__init__`.
_CLICKHOUSE_CLIENT_KEYS: FrozenSet[str] = frozenset({
    'alt_hosts', 'round_robin', 'settings',
    'insert_block_size', 'strings_as_bytes', 'strings_encoding', 'use_numpy',
    'opentelemetry_traceparent', 'opentelemetry_tracestate', 'quota_key',
    'input_format_null_as_default', 'namedtuple_as_json', 'server_side_params',
})


def _accepted_keywords(callable_, *extra: str) -> FrozenSet[str]:
    """Keyword names `callable_` accepts, plus `extra`; empty if it accepts any.

    A signature with a bare `**kwargs` accepts everything, so no filtering is
    possible (or needed) — returns an empty set, which callers treat as 'all'.
    """
    params = inspect.signature(callable_).parameters
    if any(p.kind is inspect.Parameter.VAR_KEYWORD for p in params.values()):
        return frozenset()
    return frozenset(
        name for name, p in params.items()
        if p.kind in (inspect.Parameter.POSITIONAL_OR_KEYWORD,
                      inspect.Parameter.KEYWORD_ONLY)
    ) | frozenset(extra)


# pymysql.connect has a real signature. Client forwards to Connection, whose
# signature is real too, after popping its own keys.
_MYSQL_KEYS: FrozenSet[str] = _accepted_keywords(pymysql.connect)
# `inspect.signature(Connection)` is the constructor signature — no `self`.
_CLICKHOUSE_KEYS: FrozenSet[str] = _accepted_keywords(
    Connection, *_CLICKHOUSE_CLIENT_KEYS)
assert 'self' not in _CLICKHOUSE_KEYS


def _get_tunnel_manager():
    """Return the process-wide TunnelManager (imported lazily).

    A module-level `from tunnel import get_manager` here creates a genuine
    import cycle: `import tunnel` -> `connections.config_util` ->
    `connections/__init__` -> manager -> `from tunnel import get_manager`
    while tunnel is still mid-initialization. tunnel.py's `except ImportError`
    then silently swallows the collision and its config helpers stay None,
    breaking every TunnelManager built in that process. Deferring the import
    to call time breaks the cycle, so `import tunnel` works in any order.
    """
    from tunnel import get_manager
    return get_manager()


DEFAULT_REMOTE_DB_CREDS: Dict[str, Tuple[str, str]] = {}

DEFAULT_HANDSHAKE_TIMEOUT = 15

# Read by sql-buddy before the section is handed to a driver (see _resolve_conn_config).
_SQL_BUDDY_KEYS: FrozenSet[str] = frozenset({'handshake_timeout'})


def connection_type(cfg, section: str) -> str:
    """Resolve a connection's DBMS type.

    Reads an explicit `type = clickhouse|mysql` from the section; falls back to
    inferring from the section-name prefix so older configs keep working.
    """
    explicit = cfg.get(section, 'type', fallback=None)
    if explicit:
        return explicit.strip().lower()
    if section.startswith("ck"):
        return 'clickhouse'
    if section.startswith("db") or section.startswith("mysql"):
        return 'mysql'
    raise ValueError(
        f"Unknown connection type for [{section}]; set `type = clickhouse|mysql` in db.ini"
    )


class DBManager:
    """Unlocked DBManager - returns raw connections."""

    def __init__(self, config_file: str = None, remote_db_creds: Dict[str, Tuple[str, str]] = None, wsl_host_override: bool = True):
        if config_file is None:
            config_file = config_path()
        if not os.path.exists(config_file):
            raise FileNotFoundError(f"Config file not found: {config_file}")

        cfg = read_config(config_file)
        self.config_file = config_file
        self._cfg = cfg
        self._cache = {}
        self._remote_db_creds = remote_db_creds or DEFAULT_REMOTE_DB_CREDS
        self._wsl_host_override = wsl_host_override

    @classmethod
    def get(cls, name: str, config_file: str = None, **kwargs):
        return cls(config_file, **kwargs).getattr(name)

    @staticmethod
    def load_config(config_file: str) -> configparser.RawConfigParser:
        if config_file is None:
            config_file = config_path()
        if not os.path.exists(config_file):
            raise FileNotFoundError(f"Config file not found: {config_file}")
        return read_config(config_file)

    def __getattr__(self, name: str):
        section = name.replace("_", "-")
        if section not in self._cfg:
            raise AttributeError(f"No section [{section}] in config")

        tm = _get_tunnel_manager()
        block = tm.block_for(section)
        if block is not None:
            # Bring up (or confirm) the self-managed SSH tunnel before connecting.
            tm.ensure_for(section)
        # Generation changes when the tunnel was (re)started -> the cached client's
        # TCP socket is dead and must be rebuilt. 0 for non-tunneled connections.
        gen = tm.generation(block) if block is not None else 0

        cached = self._cache.get(name)
        if cached is not None and cached['gen'] == gen:
            return cached['client']

        ctype = connection_type(self._cfg, section)
        if ctype == 'clickhouse':
            client = self._create_clickhouse_client(section)
        elif ctype in ('mysql', 'mariadb'):
            client = self._create_mysql_client(section)
        else:
            raise ValueError(f"Unsupported connection type '{ctype}' for [{section}]")

        self._cache[name] = {'client': client, 'gen': gen}
        return client

    def _resolve_conn_config(self, section: str, default_port: int,
                             accepts: FrozenSet[str] = frozenset()) -> dict:
        """Build driver kwargs for a section: keep only keys the driver takes,
        resolve host/port.

        `accepts` is the driver's keyword set. Section keys outside it are
        dropped — any key another tool keeps in db.ini alike — and logged by
        NAME only (values may be passwords). An empty `accepts` means the
        driver takes anything: nothing is dropped. Keys in `_SQL_BUDDY_KEYS`
        are read by sql-buddy itself: neither forwarded nor logged.

        Self-tunneled connections connect to localhost:local_port (the SSH forward).
        Otherwise the legacy WSL host-override applies when running inside WSL.
        """
        conn_config = {}
        ignored = []
        for k, v in self._cfg[section].items():
            if k in _SQL_BUDDY_KEYS:
                continue
            if accepts and k not in accepts:
                ignored.append(k)
                continue
            conn_config[k] = resolve_env(str(v))
        if ignored:
            logger.info(
                "db.ini [%s]: ignoring keys the driver does not accept: %s",
                section, ', '.join(sorted(ignored)))

        if _get_tunnel_manager().block_for(section) is not None:
            conn_config['host'] = 'localhost'
            conn_config['port'] = int(_get_tunnel_manager().local_port_for(section))
        else:
            if self._wsl_host_override and is_wsl():
                windows_ip = get_windows_host_ip()
                if windows_ip:
                    conn_config['host'] = windows_ip
            conn_config['port'] = int(conn_config.get('port', default_port))
        return conn_config

    def _create_clickhouse_client(self, section: str) -> Client:
        cfg = self._resolve_conn_config(section, 9000, _CLICKHOUSE_KEYS)
        # Default timeouts: a black-holed endpoint (dead tunnel forward, silent
        # DB) must raise instead of parking the caller's worker thread in a
        # socket read forever. Explicit keys in the db.ini section win.
        cfg.setdefault('connect_timeout', 10)
        cfg.setdefault('send_receive_timeout', 900)
        for k in ('connect_timeout', 'send_receive_timeout'):
            cfg[k] = int(cfg[k])  # ini values arrive as strings; drivers want ints
        client = Client(**cfg)
        self._connect_bounded(
            client,
            self._handshake_timeout(section, cfg['send_receive_timeout']),
            cfg['send_receive_timeout'],
        )
        return client

    @staticmethod
    def _connect_bounded(client: Client, handshake: float, query_timeout: int) -> None:
        """Connect `client` now - each host's hello under `handshake` seconds -
        then put the live connection back on `query_timeout`.

        clickhouse-driver connects lazily, inside the first execute(), and
        reads that first hello under send_receive_timeout: the long timeout
        meant for queries. Doing the connect here is what lets the hello have
        a bound of its own. Connection.connect() touches no query state (the
        driver's establish_connection() cannot be reused - it marks the
        connection mid-query), and get_connection() rotates hosts exactly as
        that method does, so an alt_hosts section keeps its failover.
        """
        for connection in (client.connection, *client.connections):
            connection.send_receive_timeout = handshake
        error = None
        for _ in range(1 + len(client.connections)):
            client.connection = connection = client.get_connection()
            try:
                connection.connect()
                error = None
                break
            except (errors.SocketTimeoutError, errors.NetworkError) as e:
                error = e
        if error is not None:
            raise error
        client.connection.send_receive_timeout = query_timeout
        client.connection.socket.settimeout(query_timeout)

    def _create_mysql_client(self, section: str) -> MySQLConnectionWrapper:
        cfg = self._resolve_conn_config(section, 3306, _MYSQL_KEYS)
        # Same bounds for MySQL; read/write must exceed the 600s
        # innodb_lock_wait_timeout the locked wrapper sets, so legit
        # lock-waits are not cut short.
        cfg.setdefault('connect_timeout', 10)
        cfg.setdefault('read_timeout', 900)
        cfg.setdefault('write_timeout', 900)
        for k in ('connect_timeout', 'read_timeout', 'write_timeout'):
            cfg[k] = int(cfg[k])  # ini values arrive as strings; drivers want ints
        handshake = self._handshake_timeout(section, cfg['read_timeout'])
        # pymysql connects inside connect() and reads the server greeting
        # under read_timeout, so the handshake bound goes in as read_timeout;
        # the live connection is then switched to the long one for queries.
        conn = pymysql.connect(**{**cfg, 'read_timeout': handshake})
        conn._read_timeout = cfg['read_timeout']
        conn._sock.settimeout(cfg['read_timeout'])
        return MySQLConnectionWrapper(conn)

    def _handshake_timeout(self, section: str, ceiling) -> float:
        """Seconds the first reply (the driver handshake) may take.

        `handshake_timeout` from the section, DEFAULT_HANDSHAKE_TIMEOUT when
        unset. Never above `ceiling` (the long timeout), so the hello can
        never outlast a query. The value is never echoed back: a misplaced
        line in db.ini may hold anything.
        """
        raw = self._cfg[section].get('handshake_timeout')
        if raw is None:
            return min(DEFAULT_HANDSHAKE_TIMEOUT, ceiling)
        try:
            bound = float(resolve_env(raw))
        except ValueError:
            bound = 0
        if bound <= 0:
            raise ValueError(
                f"[{section}] handshake_timeout must be a number of seconds > 0"
            )
        return min(bound, ceiling)

    def all_clients(self) -> Dict[str, Any]:
        return {name: entry['client'] for name, entry in self._cache.items()}

    def close_all(self):
        for entry in self._cache.values():
            client = entry['client']
            if hasattr(client, "disconnect"):
                client.disconnect()
            elif hasattr(client, "close"):
                client.close()

    @contextmanager
    def transaction_scope(self, connection: str):
        conn = getattr(self, connection)
        cursor = conn.cursor()
        cursor.execute("SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED")
        cursor.execute("SET SESSION innodb_lock_wait_timeout = 600")
        cursor.close()
        try:
            yield conn
            conn.commit()
        except Exception:
            conn.rollback()
            raise


class LockedDBManager(DBManager):
    """Returns read-only wrapped connections."""

    def _create_clickhouse_client(self, section: str) -> LockedClickHouseClient:
        return LockedClickHouseClient(super()._create_clickhouse_client(section))

    def _create_mysql_client(self, section: str) -> LockedMySQLConnectionWrapper:
        return LockedMySQLConnectionWrapper(super()._create_mysql_client(section))
