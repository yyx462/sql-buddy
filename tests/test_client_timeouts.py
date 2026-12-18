"""Writer/reader contract: _create_* injects default timeouts, db.ini wins.

Receipt (2026-11-04): a sql-buddy MCP process pinned the mini at ~950% CPU
with 83 worker threads parked forever in socket reads — pymysql/clickhouse
clients were built with no connect/read timeouts, so a black-holed tunnel
endpoint parked every calling thread permanently. These tests pin the fix:
defaults are injected, explicit section keys override them.

Receipt (2026-12-18): the same class came back as silence. The 900 s read
timeout also covered the first hello (the driver handshake), so on a tunnel
whose local listener accepts but whose ssh connection is half-dead, a tool
call waited up to 15 minutes for a reply that never came; three calls in a
row had to be interrupted by a human. The handshake now has its own bound
(`handshake_timeout`, default 15 s) and the long read timeout stays for
queries. The silent-listener tests below are that incident on the real
drivers: they fail, not hang, when the bound is missing.
"""

import socket
import threading
import time

import pytest

from connections.manager import DEFAULT_HANDSHAKE_TIMEOUT, DBManager


class _Capture:
    """Records the kwargs it was constructed with; never touches a network."""

    def __init__(self, **kwargs):
        self.kwargs = kwargs


class _FakeSocket:
    def __init__(self):
        self.timeouts = []

    def settimeout(self, timeout):
        self.timeouts.append(timeout)


class _FakeClickHouseConnection:
    """Mirrors clickhouse_driver 0.2.11: the handshake reads under whatever
    send_receive_timeout the connection carries when connect() runs."""

    def __init__(self):
        self.socket = _FakeSocket()
        self.send_receive_timeout = None
        self.connected = False

    def connect(self):
        self.socket.settimeout(self.send_receive_timeout)
        self.connected = True


class _FakeClickHouseClient(_Capture):
    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self.connection = _FakeClickHouseConnection()


def _fake_pymysql(seen):
    class _Conn(_Capture):
        pass

    return type("P", (), {"connect": staticmethod(lambda **kw: seen.update(kw) or _Conn(**kw))})


def _tunnels_off(monkeypatch):
    # No tunnels in these sections -> TunnelManager stays idle.
    import connections.manager as m
    monkeypatch.setattr(m, "_get_tunnel_manager",
                        lambda: type("T", (), {"block_for": staticmethod(lambda s: None),
                                               "local_port_for": staticmethod(lambda s: None),
                                               "generation": staticmethod(lambda b: 0)})())


_BASE_INI = (
    "[ck-default]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "\n"
    "[ck-explicit]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "connect_timeout = 3\n"
    "send_receive_timeout = 60\n"
    "\n"
    "[ck-handshake]\n"
    "type = clickhouse\n"
    "host = db.example\n"
    "handshake_timeout = 4\n"
    "\n"
    "[mysql-default]\n"
    "type = mysql\n"
    "host = db.example\n"
    "\n"
    "[mysql-explicit]\n"
    "type = mysql\n"
    "host = db.example\n"
    "connect_timeout = 2\n"
    "read_timeout = 30\n"
    "\n"
    "[mysql-short-read]\n"
    "type = mysql\n"
    "host = db.example\n"
    "read_timeout = 5\n"
    "\n"
    "[mysql-handshake]\n"
    "type = mysql\n"
    "host = db.example\n"
    "handshake_timeout = 2\n"
)


def _manager(tmp_path, monkeypatch, extra=""):
    ini = tmp_path / "db.ini"
    ini.write_text(_BASE_INI + extra)
    _tunnels_off(monkeypatch)
    return DBManager(str(ini))


@pytest.fixture
def manager(tmp_path, monkeypatch):
    return _manager(tmp_path, monkeypatch)


# ---------------------------------------------------------------- ClickHouse

def test_clickhouse_defaults_injected(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-default")
    assert client.kwargs["connect_timeout"] == 10
    assert client.kwargs["send_receive_timeout"] == 900
    # The hello is read under the handshake bound; queries get the long timeout.
    assert client.connection.socket.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 900]
    assert client.connection.send_receive_timeout == 900


def test_clickhouse_section_overrides(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-explicit")
    assert client.kwargs["connect_timeout"] == 3
    assert client.kwargs["send_receive_timeout"] == 60
    assert client.connection.socket.timeouts == [DEFAULT_HANDSHAKE_TIMEOUT, 60]
    assert client.connection.send_receive_timeout == 60


def test_clickhouse_handshake_key_overrides(manager, monkeypatch):
    monkeypatch.setattr("connections.manager.Client", _FakeClickHouseClient)
    client = manager._create_clickhouse_client("ck-handshake")
    # sql-buddy's own key: consumed here, never forwarded to the driver.
    assert "handshake_timeout" not in client.kwargs
    assert client.connection.socket.timeouts == [4, 900]


# -------------------------------------------------------------------- MySQL

def test_mysql_defaults_injected(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-default")
    assert seen["connect_timeout"] == 10
    # pymysql reads the server greeting under read_timeout inside connect().
    assert seen["read_timeout"] == DEFAULT_HANDSHAKE_TIMEOUT
    assert seen["write_timeout"] == 900
    assert wrapper._conn._read_timeout == 900


def test_mysql_section_overrides(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-explicit")
    assert seen["connect_timeout"] == 2
    assert seen["read_timeout"] == DEFAULT_HANDSHAKE_TIMEOUT
    # Not set in the section -> default still injected alongside overrides.
    assert seen["write_timeout"] == 900
    assert wrapper._conn._read_timeout == 30


def test_mysql_short_read_timeout_also_bounds_the_handshake(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-short-read")
    assert seen["read_timeout"] == 5
    assert wrapper._conn._read_timeout == 5


def test_mysql_handshake_key_overrides(manager, monkeypatch):
    seen = {}
    monkeypatch.setattr("connections.manager.pymysql", _fake_pymysql(seen))
    wrapper = manager._create_mysql_client("mysql-handshake")
    assert "handshake_timeout" not in seen
    assert seen["read_timeout"] == 2
    assert wrapper._conn._read_timeout == 900


# ----------------------------------------------- real drivers, silent listener

@pytest.fixture
def silent_listener():
    """Accepts TCP connections and never sends a byte: the local listener of
    a tunnel whose ssh connection is half-dead."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(16)
    held = []

    def accept_loop():
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                return
            held.append(conn)

    threading.Thread(target=accept_loop, daemon=True).start()
    yield srv.getsockname()[1]
    srv.close()
    for conn in held:
        conn.close()


def _bounded(build, ceiling):
    """Run build() in a daemon thread so an unbounded call fails the test at
    the ceiling instead of hanging the suite."""
    box = {}

    def run():
        t0 = time.monotonic()
        try:
            build()
            box["outcome"] = "returned"
        except Exception as e:  # noqa: BLE001
            box["outcome"] = f"raised {type(e).__name__}: {e}"
        box["elapsed"] = round(time.monotonic() - t0, 2)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    thread.join(ceiling)
    if thread.is_alive():
        pytest.fail(f"still blocked after {ceiling}s: the handshake is not bounded")
    return box


def test_clickhouse_handshake_is_bounded_on_a_silent_listener(tmp_path, monkeypatch, silent_listener):
    manager = _manager(tmp_path, monkeypatch, extra=(
        f"[ck-hang]\ntype = clickhouse\nhost = 127.0.0.1\nport = {silent_listener}\nhandshake_timeout = 1\n"))

    def build():
        manager._create_clickhouse_client("ck-hang").execute("SELECT 1")

    box = _bounded(build, ceiling=5)
    assert box["outcome"].startswith("raised")
    assert box["elapsed"] < 5


def test_mysql_handshake_is_bounded_on_a_silent_listener(tmp_path, monkeypatch, silent_listener):
    manager = _manager(tmp_path, monkeypatch, extra=(
        f"[mysql-hang]\ntype = mysql\nhost = 127.0.0.1\nport = {silent_listener}\nhandshake_timeout = 1\n"))

    def build():
        manager._create_mysql_client("mysql-hang").query_rows("SELECT 1")

    box = _bounded(build, ceiling=5)
    assert box["outcome"].startswith("raised")
    assert box["elapsed"] < 5
